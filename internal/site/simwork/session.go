package simwork

import (
	"context"
	"errors"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/redfishview"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
)

// BootTargets are the one-time boot targets the simulated server offers.
var BootTargets = []string{"Pxe", "Hdd"}

// BMC is a simulated server's BMC, as a management session reaches it. It
// reads and changes the server record in the site's store at the Device's
// stored fence, so a session's commands act on the same server the other
// simulator workers do.
type BMC struct {
	Store  *site.Store
	Device string
}

// SessionBMC is the session worker's adapter for the simulator: what the
// simulator's Access prepared, as a BMC on the store.
func SessionBMC(store *site.Store) func(prepared any) (BMC, bool) {
	return func(prepared any) (BMC, bool) {
		connection, ok := prepared.(*fixture.Connection)
		if !ok {
			return BMC{}, false
		}
		return BMC{Store: store, Device: connection.Device}, true
	}
}

func (b BMC) Observe(context.Context) (redfish.Power, error) {
	server, err := ReadServer(b.Store, b.Device)
	if err != nil {
		return redfish.Power{}, err
	}
	power := redfish.Power{State: string(State(server)), OverrideEnabled: "Disabled", OverrideTarget: "None"}
	if server.BootOnce != "" {
		power.OverrideEnabled, power.OverrideTarget = "Once", server.BootOnce
	}
	if server.LastReset != nil {
		power.LastResetTime = server.LastReset.Time
	}
	return power, nil
}

func (b BMC) Reset(_ context.Context, kind string) error {
	if !slices.Contains(ResetTypes, kind) {
		return redfish.ErrUnsupported
	}
	server, err := ReadServer(b.Store, b.Device)
	if err != nil || server.Unresponsive {
		return err
	}
	switch ops.PowerAction(kind) {
	case ops.PowerForceOff:
		server.Power = string(ops.PowerStateOff)
	case ops.PowerOn:
		if State(server) == ops.PowerStateOn {
			return nil
		}
		fallthrough
	default:
		// A boot consumes the one-time override. The reset time keeps
		// whole seconds, so it moves at least one second each reset.
		server.Power, server.BootOnce = string(ops.PowerStateOn), ""
		now := time.Now().UTC().Truncate(time.Second)
		if server.LastReset != nil && !now.After(server.LastReset.Time) {
			now = server.LastReset.Add(time.Second)
		}
		at := metav1.NewTime(now)
		server.LastReset = &at
	}
	return WriteServer(b.Store, b.Device, server)
}

func (b BMC) SetBootOnce(_ context.Context, target string) error {
	if !slices.Contains(BootTargets, target) {
		return errors.New("simwork: the simulated server offers no such boot target")
	}
	server, err := ReadServer(b.Store, b.Device)
	if err != nil {
		return err
	}
	server.BootOnce = target
	return WriteServer(b.Store, b.Device, server)
}

func (BMC) Capabilities() redfishview.Capabilities {
	return redfishview.Capabilities{ResetTypes: slices.Clone(ResetTypes), BootTargets: slices.Clone(BootTargets)}
}
