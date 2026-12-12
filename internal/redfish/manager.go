package redfish

import (
	"context"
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
