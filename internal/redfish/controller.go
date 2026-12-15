package redfish

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
		return Controller{}, err
	}
	controller := Controller{Path: paths[0], ResetTypes: types, target: target}
	if doc.VirtualMedia.ID != "" {
		if controller.media, err = cleanPath(doc.VirtualMedia.ID); err != nil || !strings.HasPrefix(controller.media, paths[0]+"/") {
			return Controller{}, ErrManagerMedia
		}
	}
	return controller, nil
}

func (c *Client) ControllerIdle(ctx context.Context, controller Controller) error {
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	if controller.media != "" {
		paths, err := allMembers(api, controller.media)
		if err != nil {
			return err
		}
		for _, path := range paths {
			var medium struct{ Inserted bool }
			if err := getJSON(api, path, &medium); err != nil {
				return err
			}
			if medium.Inserted {
				return fmt.Errorf("%w: virtual media", ErrControllerBusy)
			}
		}
	}
	var root struct{ UpdateService, Tasks link }
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return err
	}
	if root.UpdateService.ID != "" {
		var update struct{ Status struct{ State string } }
		if err := getJSON(api, root.UpdateService.ID, &update); err != nil {
			return err
		}
		if !contains([]string{"", "Enabled", "Disabled", "StandbyOffline"}, update.Status.State) {
			return fmt.Errorf("%w: update service", ErrControllerBusy)
		}
	}
	if root.Tasks.ID == "" {
		return nil
	}
	var service struct{ Tasks link }
	if err := getJSON(api, root.Tasks.ID, &service); err != nil {
		return err
	}
	if service.Tasks.ID == "" {
		return nil
	}
	paths, err := allMembers(api, service.Tasks.ID)
	if err != nil {
		return err
	}
	for _, path := range paths {
		var task struct{ TaskState string }
		if err := getJSON(api, path, &task); err != nil {
			return err
		}
		if !contains([]string{"Completed", "Killed", "Exception", "Cancelled"}, task.TaskState) {
			return fmt.Errorf("%w: task", ErrControllerBusy)
		}
	}
	return nil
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
