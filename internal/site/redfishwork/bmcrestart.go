package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

const (
	stepInstallRestartBMC = "install-restart-bmc"
	bmcRestartAfter       = 20 * time.Second
	bmcRestartWithin      = 10 * time.Minute
	biosCheckWithin       = time.Minute
)

func bmcFault(err error) bool {
	var status redfish.Status
	return errors.As(err, &status) && status.Code >= 500
}

func (k HTTPSInstall) clearWithBMCRestart(ctx context.Context, work *site.Work, restore site.Step, failed error) (note string, err error) {
	if !k.armUnverified(work) || !bmcFault(failed) || work.Deadline.Before(k.now().Add(bmcRestartAfter+bmcRestartWithin)) {
		return "", failed
	}
	ctx, cancel := context.WithTimeout(ctx, bmcRestartAfter+bmcRestartWithin)
	defer cancel()
	for end := k.now().Add(bmcRestartAfter); redfish.Unrenderable(failed) && k.now().Before(end); {
		if sleep(ctx, k.poll()) != nil {
			return "", failed
		}
		failed = work.Step(ctx, restore)
	}
	if !bmcFault(failed) {
		return "", failed
	}
	connection := conn(work)
	manager, err := connection.BMC.RestartableManager(ctx, connection.System)
	if err != nil {
		return "the BMC was not restarted, because it does not show a graceful restart of a manager that serves this server alone", failed
	}
	var refused redfish.Status
	err = work.Step(ctx, site.Step{Name: stepInstallRestartBMC,
		Send:    func(ctx context.Context) error { return connection.BMC.RestartManager(ctx, manager) },
		Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }})
	switch {
	case errors.As(err, &refused):
		return "the BMC refused a restart with HTTP " + strconv.Itoa(refused.Code), failed
	case err != nil && !redfish.Unrenderable(err):
		return "", failed
	}
	for end := k.now().Add(bmcRestartWithin); redfish.Unrenderable(failed) && k.now().Before(end) && sleep(ctx, k.poll()) == nil; {
		failed = work.Step(ctx, restore)
	}
	if failed != nil {
		return "the worker restarted the BMC", failed
	}
	note = "the worker restarted the BMC, which could not show its boot settings, and cleared the boot override"
	if pending := k.pendingBIOS(ctx, work); pending != "" {
		note += "; " + pending
	}
	return note, nil
}

func (k HTTPSInstall) pendingBIOS(ctx context.Context, work *site.Work) string {
	connection := conn(work)
	bios, err := connection.BMC.Bios(ctx, connection.System)
	for end := k.now().Add(biosCheckWithin); redfish.Unrenderable(err) && k.now().Before(end) && sleep(ctx, k.poll()) == nil; {
		bios, err = connection.BMC.Bios(ctx, connection.System)
	}
	switch changed := bios.PendingChanges(); {
	case errors.Is(err, redfish.ErrUnsupported):
		return ""
	case err != nil:
		return "its pending BIOS settings could not be read, so check them before the next power on"
	case len(changed) == 0:
		return ""
	default:
		slices.Sort(changed)
		var named []string
		for _, name := range changed {
			if name = safeText(name); name != "" && len(named) < maxPendingNamed {
				named = append(named, name)
			}
		}
		if more := len(changed) - len(named); more > 0 {
			named = append(named, strconv.Itoa(more)+" more")
		}
		return "BIOS settings are pending and the next power on applies them: " + strings.Join(named, ", ")
	}
}
