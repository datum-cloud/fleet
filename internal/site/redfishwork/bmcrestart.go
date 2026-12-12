package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
	unauthorizedPolls     = 6
)

func bmcFault(err error) bool {
	var status redfish.Status
	return errors.As(err, &status) && status.Code >= 500
}

var errOverrideLeft = errors.New("the BMC still shows a boot override that is not proven this install's")

func (k HTTPSInstall) clearWithBMCRestart(ctx context.Context, work *site.Work, restore site.Step, failed error) (note string, err error) {
	if !k.RestartBMC || !k.armUnverified(work) || !bmcFault(failed) || work.Deadline.Before(k.now().Add(bmcRestartAfter+bmcRestartWithin)) {
		return "", failed
	}
	if _, sent, err := journalEntry(work, k.as().powerOn); err != nil || (sent && !work.Journaled(k.as().powerOn+neverAccepted)) {
		return "the BMC was not restarted, because the server may have been powered on", failed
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
	if err := connection.BMC.NothingRunning(ctx); err != nil {
		return "the BMC was not restarted, because it did not show that no update or task is running", failed
	}
	if _, err := connection.BMC.BootSettings(ctx, connection.System); !bmcFault(err) {
		return "", work.Step(ctx, restore)
	}
	var answered redfish.Status
	err = work.Step(ctx, site.Step{Name: stepInstallRestartBMC,
		Send:    func(ctx context.Context) error { return connection.BMC.RestartManager(ctx, manager) },
		Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }})
	switch {
	case errors.As(err, &answered) && answered.Code < 500:
		return "the BMC refused a restart with HTTP " + strconv.Itoa(answered.Code), failed
	case err != nil && !redfish.Unrenderable(err):
		return "", failed
	}
	if failed = k.restoreAfterRestart(ctx, work, restore); failed != nil {
		note = "the worker asked the BMC to restart"
		if errors.Is(failed, errOverrideLeft) {
			note += ", and the BMC still shows a boot override that is not proven this install's"
		}
		return note, failed
	}
	note = "the worker asked the BMC, which could not show its boot settings, to restart and cleared the boot override"
	if pending := k.pendingBIOS(ctx, work); pending != "" {
		note += "; " + pending
	}
	return note, nil
}

func (k HTTPSInstall) restoreAfterRestart(ctx context.Context, work *site.Work, restore site.Step) error {
	connection := conn(work)
	var last error
	for end := k.now().Add(bmcRestartWithin); ; {
		wait := k.poll()
		if errors.Is(last, redfish.ErrUnauthorized) {
			wait *= unauthorizedPolls
		}
		if sleep(ctx, wait) != nil {
			return last
		}
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		if err == nil && settings.OverrideEnabled == "" {
			err = redfish.ErrEmptySystem
		}
		if err == nil {
			err = work.Step(ctx, restore)
			if errors.Is(err, redfish.ErrBootChanged) && settings.OverrideEnabled != "Disabled" {
				return errOverrideLeft
			}
		}
		if last = err; !stillStarting(err) || !k.now().Before(end) {
			return err
		}
	}
}

func stillStarting(err error) bool {
	var status redfish.Status
	return redfish.Unrenderable(err) || errors.Is(err, redfish.ErrEmptySystem) ||
		(errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusNotFound))
}

func (k HTTPSInstall) pendingBIOS(ctx context.Context, work *site.Work) string {
	connection := conn(work)
	bios, err := connection.BMC.Bios(ctx, connection.System)
	for end := k.now().Add(biosCheckWithin); stillStarting(err) && k.now().Before(end) && sleep(ctx, k.poll()) == nil; {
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
