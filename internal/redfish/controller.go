package redfish

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

var ErrManagerUnproven = fmt.Errorf("%w: the Manager is not shown to serve the enrolled System alone", ErrUnsupported)

var ErrManagerMedia = fmt.Errorf("%w: virtual media outside the Manager", ErrUnsupported)

var ErrControllerBusy = errors.New("redfish: the manager shows virtual media inserted, an update or a task running")

var controllerResetPreference = []string{"GracefulRestart", "ForceRestart"}

type Controller struct {
	Path       string
	ResetTypes []string
	target     string
	media      string
}

func SystemFault(err error) bool {
	var status Status
	return errors.As(err, &status) && status.Code >= 500
}

func (c Controller) ResetType() string {
	for _, preferred := range controllerResetPreference {
		if contains(c.ResetTypes, preferred) {
			return preferred
		}
	}
	return ""
}

func (c *Client) Controller(ctx context.Context, t Target) (Controller, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return Controller{}, err
	}
	var root struct{ Systems, Managers link }
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return Controller{}, err
	}
	if root.Managers.ID == "" {
		return Controller{}, fmt.Errorf("%w: service root has no Managers collection", ErrUnsupported)
	}
	if root.Systems.ID == "" {
		return Controller{}, fmt.Errorf("%w: service root has no Systems collection", ErrManagerUnproven)
	}
	systems, err := cleanPath(root.Systems.ID)
	if err != nil {
		return Controller{}, err
	}
	paths, more, err := walkMembers(api, root.Managers.ID, maxInventoryMembers, maxCollectionPages)
	if err != nil {
		return Controller{}, err
	}
	if more || len(paths) != 1 {
		return Controller{}, fmt.Errorf("%w: the service does not have exactly one Manager", ErrManagerUnproven)
	}
	var doc struct {
		ManagerType  string
		VirtualMedia link
		Links        struct{ ManagerForServers []link }
		Actions      struct {
			Reset struct {
				Target  string   `json:"target"`
				Info    string   `json:"@Redfish.ActionInfo"`
				Allowed []string `json:"ResetType@Redfish.AllowableValues"`
			} `json:"#Manager.Reset"`
		}
	}
	if err := getJSON(api, paths[0], &doc); err != nil {
		return Controller{}, err
	}
	if doc.ManagerType != "BMC" {
		return Controller{}, fmt.Errorf("%w: the Manager does not report type BMC", ErrManagerUnproven)
	}
	source := "the Manager names"
	var served []string
	for _, server := range doc.Links.ManagerForServers {
		served = append(served, strings.TrimSuffix(server.ID, "/"))
	}
	if len(served) == 0 {
		source = "the Manager names no server and the Systems collection lists"
		if served, more, err = walkMembers(api, root.Systems.ID, maxInventoryMembers, maxCollectionPages); err != nil {
			return Controller{}, err
		}
		if more {
			return Controller{}, fmt.Errorf("%w: the service has more Systems than the site reads", ErrManagerUnproven)
		}
	}
	if len(served) != 1 {
		return Controller{}, fmt.Errorf("%w: %s %d Systems, not one", ErrManagerUnproven, source, len(served))
	}
	if served[0] != systems+"/"+t.SystemID {
		return Controller{}, fmt.Errorf("%w: %s a System other than the enrolled one", ErrManagerUnproven, source)
	}
	var raw resetAction
	raw.Actions.Reset.Target = doc.Actions.Reset.Target
	raw.Actions.Reset.Info = doc.Actions.Reset.Info
	raw.Actions.Reset.Allowed = doc.Actions.Reset.Allowed
	target, types, _, err := resetTypes(api, paths[0], raw)
	if err != nil {
		// The caller can still ask whether this Manager is idle, media
		// included, before it resets the BMC another way.
		controller := Controller{Path: paths[0]}
		if media, bad := cleanPath(doc.VirtualMedia.ID); bad == nil && strings.HasPrefix(media, paths[0]+"/") {
			controller.media = media
		}
		return controller, err
	}
	controller := Controller{Path: paths[0], ResetTypes: types, target: target}
	if doc.VirtualMedia.ID != "" {
		if controller.media, err = cleanPath(doc.VirtualMedia.ID); err != nil || !strings.HasPrefix(controller.media, paths[0]+"/") {
			return Controller{}, ErrManagerMedia
		}
	}
	return controller, nil
}

// ControllerIdle returns nil only when it read the media of a known Manager,
// the update service and every task, and none is in use. Something it cannot
// read does not hide something in use that it can: the error is then
// ErrControllerBusy too.
func (c *Client) ControllerIdle(ctx context.Context, controller Controller) error {
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	var media error
	if controller.media != "" {
		media = membersIdle(ctx, api, controller.media, func(path string) error {
			var medium struct{ Inserted bool }
			if err := getJSON(api, path, &medium); err != nil {
				return err
			}
			if medium.Inserted {
				return fmt.Errorf("%w: virtual media", ErrControllerBusy)
			}
			return nil
		})
	}
	var root struct{ UpdateService, Tasks link }
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return errors.Join(media, err)
	}
	return errors.Join(media, updateIdle(api, root.UpdateService.ID), tasksIdle(ctx, api, root.Tasks.ID))
}

func updateIdle(api *gofish.APIClient, path string) error {
	if path == "" {
		return nil
	}
	var update struct{ Status struct{ State string } }
	if err := getJSON(api, path, &update); err != nil {
		return err
	}
	if !contains([]string{"", "Enabled", "Disabled", "StandbyOffline"}, update.Status.State) {
		return fmt.Errorf("%w: update service", ErrControllerBusy)
	}
	return nil
}

func tasksIdle(ctx context.Context, api *gofish.APIClient, path string) error {
	if path == "" {
		return nil
	}
	var service struct{ Tasks link }
	if err := getJSON(api, path, &service); err != nil {
		return err
	}
	if service.Tasks.ID == "" {
		return nil
	}
	return membersIdle(ctx, api, service.Tasks.ID, func(path string) error {
		var task struct{ TaskState string }
		if err := getJSON(api, path, &task); err != nil {
			return err
		}
		if !contains([]string{"Completed", "Killed", "Exception", "Cancelled"}, task.TaskState) {
			return fmt.Errorf("%w: task", ErrControllerBusy)
		}
		return nil
	})
}

// membersIdle checks every member it can read, also when it cannot list them
// all. It stops at a request that timed out, since a BMC that does not answer
// would use up the caller's time.
func membersIdle(ctx context.Context, api *gofish.APIClient, collection string, idle func(path string) error) error {
	paths, more, unread := readableMembers(api, collection, maxComponents, maxComponentPages)
	if unread == nil && (more || len(paths) >= maxComponents) {
		unread = ErrTooManyMembers
	}
	for _, path := range paths {
		err := idle(path)
		if errors.Is(err, ErrControllerBusy) || errors.Is(err, ErrPinMismatch) || errors.Is(err, errTimedOut{}) || ctx.Err() != nil {
			return errors.Join(unread, err)
		}
		if unread == nil {
			unread = err
		}
	}
	return unread
}

func (c *Client) ResetController(ctx context.Context, controller Controller) error {
	kind := controller.ResetType()
	if kind == "" || controller.target == "" {
		return fmt.Errorf("%w: Manager.Reset GracefulRestart or ForceRestart", ErrUnsupported)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	resp, err := api.PostWithHeaders(controller.target, map[string]string{"ResetType": kind}, nil)
	schemas.DeferredCleanupHTTPResponse(resp)
	return classify(err)
}
