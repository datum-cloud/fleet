package redfish

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/stmcginnis/gofish/schemas"
)

const gracefulRestart = "GracefulRestart"

type BMCManager struct {
	target string
}

func (c *Client) RestartableManager(ctx context.Context, sys System) (BMCManager, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return BMCManager{}, err
	}
	var root struct{ Managers link }
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return BMCManager{}, err
	}
	if root.Managers.ID == "" {
		return BMCManager{}, fmt.Errorf("%w: service root has no Managers collection", ErrUnsupported)
	}
	paths, more, err := walkMembers(api, root.Managers.ID, maxInventoryMembers, maxCollectionPages)
	if err != nil {
		return BMCManager{}, err
	}
	if more || len(paths) != 1 {
		return BMCManager{}, fmt.Errorf("%w: the service does not have exactly one Manager", ErrUnsupported)
	}
	var doc struct {
		ManagerType string
		Links       struct{ ManagerForServers []link }
		Actions     struct {
			Reset struct {
				Target  string   `json:"target"`
				Info    string   `json:"@Redfish.ActionInfo"`
				Allowed []string `json:"ResetType@Redfish.AllowableValues"`
			} `json:"#Manager.Reset"`
		}
	}
	if err := getJSON(api, paths[0], &doc); err != nil {
		return BMCManager{}, err
	}
	servers := doc.Links.ManagerForServers
	if doc.ManagerType != "BMC" || len(servers) != 1 || strings.TrimSuffix(servers[0].ID, "/") != sys.Path {
		return BMCManager{}, fmt.Errorf("%w: the Manager is not shown to be the BMC of the enrolled System alone", ErrUnsupported)
	}
	var raw resetAction
	raw.Actions.Reset.Target = doc.Actions.Reset.Target
	raw.Actions.Reset.Info = doc.Actions.Reset.Info
	raw.Actions.Reset.Allowed = doc.Actions.Reset.Allowed
	target, types, _, err := resetTypes(api, paths[0], raw)
	if err != nil {
		return BMCManager{}, err
	}
	if !contains(types, gracefulRestart) {
		return BMCManager{}, fmt.Errorf("%w: Manager.Reset %s", ErrUnsupported, gracefulRestart)
	}
	return BMCManager{target: target}, nil
}

func (c *Client) RestartManager(ctx context.Context, manager BMCManager) error {
	if manager.target == "" {
		return fmt.Errorf("%w: Manager.Reset", ErrUnsupported)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	resp, err := api.PostWithHeaders(manager.target, map[string]string{"ResetType": gracefulRestart}, nil)
	schemas.DeferredCleanupHTTPResponse(resp)
	return classify(err)
}

var ErrBMCBusy = errors.New("redfish: an update or a task is running")

func (c *Client) NothingRunning(ctx context.Context) error {
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	var root struct{ UpdateService, Tasks link }
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return err
	}
	if root.UpdateService.ID == "" || root.Tasks.ID == "" {
		return fmt.Errorf("%w: service root has no UpdateService or no Tasks", ErrUnsupported)
	}
	type status struct{ Status struct{ State string } }
	var update struct {
		status
		FirmwareInventory link
	}
	if err := getJSON(api, root.UpdateService.ID, &update); err != nil {
		return err
	}
	if !contains([]string{"", "Enabled", "Disabled"}, update.Status.State) {
		return fmt.Errorf("%w: UpdateService", ErrBMCBusy)
	}
	if update.FirmwareInventory.ID != "" {
		paths, err := allMembers(api, update.FirmwareInventory.ID)
		if err != nil {
			return err
		}
		for _, path := range paths {
			var component status
			if err := getJSON(api, path, &component); err != nil {
				return err
			}
			if component.Status.State == "Updating" {
				return fmt.Errorf("%w: firmware component", ErrBMCBusy)
			}
		}
	}
	var service struct{ Tasks link }
	if err := getJSON(api, root.Tasks.ID, &service); err != nil {
		return err
	}
	if service.Tasks.ID == "" {
		return fmt.Errorf("%w: TaskService has no Tasks", ErrUnsupported)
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
			return fmt.Errorf("%w: task", ErrBMCBusy)
		}
	}
	return nil
}
