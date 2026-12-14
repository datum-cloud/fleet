package main

import (
	"errors"

	"go.datum.net/fleet/internal/site"
)

const controllerResetEnv = "FLEET_BMC_CONTROLLER_RESET"

func controllerResets(getenv func(string) string) (*site.ControllerResets, error) {
	switch getenv(controllerResetEnv) {
	case "", "Disabled":
		return nil, nil
	case "Enabled":
		return &site.ControllerResets{}, nil
	}
	return nil, errors.New(controllerResetEnv + " must be Enabled or Disabled")
}

func withControllerResets(access site.Access, resets *site.ControllerResets) site.Access {
	if redfish, ok := access.(site.RedfishAccess); ok {
		redfish.ControllerResets = resets
		return redfish
	}
	return access
}
