package redfishwork

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

func burnInArmedNIC(t *testing.T, r *burnInTest) string {
	t.Helper()
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Step == burnInFlow.arm+armNIC {
			var bound string
			json.Unmarshal(entry.Payload, &bound)
			return bound
		}
	}
	return ""
}

func newBurnInBootOptionsTest(t *testing.T, change func(*bootOptionsLab)) *burnInTest {
	t.Helper()
	r := newBurnInTest(t)
	if change != nil {
		lab := &bootOptionsLab{installLab: r.bmc}
		change(lab)
		r.bmc.lab.server.Config.Handler = lab
	}
	return r
}

func TestHTTPSBurnInPassesWithTheArmOnAnotherNIC(t *testing.T) {
	r := newBurnInBootOptionsTest(t, func(l *bootOptionsLab) { l.bound = "020000000002" })
	if result, evidence := r.run(t); result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
}

func TestHTTPSBurnInNothingFetchedNamesTheArmedNIC(t *testing.T) {
	const (
		prefix = "the fetch window ended before the burn-in image reported running: firmware never fetched the loader; it may have refused it or booted something else"
		nic    = "; the firmware's HTTP boot option was bound to NIC 02:00:00:00:00:02, not the boot interface " + mac +
			", so the network on that NIC must reach the boot endpoint, or the boot interface must be the NIC the BMC binds HTTP boot to"
		unknown = "; the BMC listed no HTTP boot option for this window's loader, so the NIC firmware booted from is unknown"
		off     = "; the boot override was cleared, the burn-in window was closed, the server was shown powered off"
	)
	for name, test := range map[string]struct {
		lab       func(*bootOptionsLab)
		noBootMAC bool
		message   string
		bound     string
	}{
		"bound to another NIC at the arm": {lab: func(l *bootOptionsLab) { l.bound = "020000000002" }, message: prefix + nic + off, bound: "02:00:00:00:00:02"},
		"listed only after the power on":  {lab: func(l *bootOptionsLab) { l.bound, l.afterPOST = "020000000002", true }, message: prefix + nic + off, bound: "02:00:00:00:00:02"},
		"bound to the boot interface":     {lab: func(l *bootOptionsLab) { l.bound = "020000000001" }, message: prefix + off, bound: mac},
		"an earlier window's option":      {lab: func(l *bootOptionsLab) { l.stale = true }, message: prefix + unknown + off},
		"boot options cannot be read":     {lab: func(l *bootOptionsLab) { l.bound, l.fail = "020000000002", true }, message: prefix + unknown + off},
		"no boot options link":            {message: prefix + unknown + off},
		"no recorded boot MAC":            {lab: func(l *bootOptionsLab) { l.bound = "020000000002" }, noBootMAC: true, message: prefix + off, bound: "02:00:00:00:00:02"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBurnInBootOptionsTest(t, test.lab)
			if test.noBootMAC {
				r.work.Snapshot.BootMACAddress = ""
			}
			var on atomic.Pointer[time.Time]
			r.worker.Boot.Now = func() time.Time {
				started := on.Load()
				if started == nil {
					return time.Now()
				}
				return started.Add(time.Since(*started) * 12000)
			}
			r.bmc.installer, r.bmc.onPower = nil, func() { now := time.Now(); on.CompareAndSwap(nil, &now) }
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
				t.Fatalf("%+v", result)
			}
			if result.Message != test.message {
				t.Fatalf("status message %q, want %q", result.Message, test.message)
			}
			if len(result.Message) > 1024 || strings.Contains(result.Message, "https://") || strings.Contains(result.Message, r.endpoint.bootSecret(r.bmc.key)) {
				t.Fatalf("status message of %d bytes carries the loader URL or exceeds its bound", len(result.Message))
			}
			if bound := burnInArmedNIC(t, r); bound != test.bound {
				t.Fatalf("journaled NIC %q, want %q", bound, test.bound)
			}
			r.endedOff(t, result)
		})
	}
}
