package main

import (
	"context"
	"errors"
	"time"

	"go.datum.net/fleet/internal/ipmi"
	"go.datum.net/fleet/internal/site"
)

const ipmiResetEnv = "FLEET_BMC_IPMI_RESET"

type coldReset = func(ctx context.Context, endpoint, username, password string) error

func ipmiColdReset(getenv func(string) string) (coldReset, error) {
	switch getenv(ipmiResetEnv) {
	case "", "Disabled":
		return nil, nil
	case "Enabled":
	default:
		return nil, errors.New(ipmiResetEnv + " must be Enabled or Disabled")
	}
	dial, err := ipmi.ProxyDial(getenv("FLEET_BMC_PROXY"), 30*time.Second)
	if err != nil {
		return nil, errors.New(ipmiResetEnv + " needs FLEET_BMC_PROXY to be http://host:port, or no proxy")
	}
	return func(ctx context.Context, endpoint, username, password string) error {
		return ipmi.ColdReset(ctx, endpoint, username, password, dial)
	}, nil
}

func withColdReset(access site.Access, reset coldReset) site.Access {
	if redfish, ok := access.(site.RedfishAccess); ok {
		redfish.ColdReset = reset
		return redfish
	}
	return access
}
