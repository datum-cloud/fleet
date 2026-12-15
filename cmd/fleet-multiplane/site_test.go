package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/powerwork"
	"go.datum.net/fleet/internal/site/redfishwork"
)

// TestAWorkerRunsOnlyAgainstARuntimeWithItsAccelerator refuses a runtime
// that published nothing or another accelerator.
func TestAWorkerRunsOnlyAgainstARuntimeWithItsAccelerator(t *testing.T) {
	dir := t.TempDir()
	if err := runtimeAccelerator(dir, "kvm"); err == nil {
		t.Fatal("a runtime that published no accelerator was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "accelerator"), []byte("tcg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtimeAccelerator(dir, "kvm"); err == nil {
		t.Fatal("a KVM worker accepted a TCG runtime")
	}
	if err := runtimeAccelerator(dir, "tcg"); err != nil {
		t.Fatalf("a TCG worker refused a TCG runtime: %v", err)
	}
}

// TestARedfishSiteRunsPowerOperations requires the Redfish site's worker kinds,
// which siteRunner installs, to include power beside the install, wipe and
// commissioning workers. siteRunner itself reads the site image's artifacts,
// so the multi-plane Redfish run covers that it uses them.
func TestARedfishSiteRunsPowerOperations(t *testing.T) {
	kinds := redfishKinds(redfishwork.Config{}, "sha256:"+strings.Repeat("0", 64), nil)
	if _, ok := kinds["DevicePowerOperation"].(powerwork.Power); !ok {
		t.Fatalf("kinds = %v", kinds)
	}
	for _, kind := range []string{"DeviceInstallation", "DeviceWipe", "DeviceCommissioning"} {
		if kinds[kind] == nil {
			t.Fatalf("%s is not registered", kind)
		}
	}
}

// syntheticEnrollment is a one-target site enrollment with the given DHCP
// fields.
func syntheticEnrollment(dhcp string) []byte {
	return []byte(`{` + dhcp + `"targets":[{"device":"fleet-provider/server-example-001","endpoint":"https://192.0.2.10:8443","systemID":"System-1",` +
		`"systemUUID":"00000000-0000-4000-8000-000000000001","diskBytes":2147483648,"console":"server-example-001.log"}]}`)
}

// TestTheDHCPFeedStartsOnlyForSyncedDHCP refuses to start the reservation
// feed for an enrollment that leaves DHCP to the site, or names no DHCP
// mode.
func TestTheDHCPFeedStartsOnlyForSyncedDHCP(t *testing.T) {
	networkBoot := []byte(`[{"method":"NetworkBoot"}]`)
	if _, err := feedEnrollment(syntheticEnrollment(`"dhcp":"static",`), networkBoot); err == nil || !strings.Contains(err.Error(), "synced DHCP") {
		t.Errorf("static DHCP: the feed started: %v", err)
	}
	if _, err := feedEnrollment(syntheticEnrollment(``), networkBoot); err == nil {
		t.Error("no DHCP mode: the feed started")
	}
	enrollment, err := feedEnrollment(syntheticEnrollment(synced), networkBoot)
	if err != nil || len(enrollment.DHCPInstances) != 1 {
		t.Fatalf("synced DHCP: %+v, %v", enrollment, err)
	}
}

// synced is the DHCP fields of a synced enrollment with one instance.
const synced = `"dhcp":"synced","dhcpInstances":["fleet-site-dhcp-0"],`

// TestTheDHCPFeedStartsOnlyWhereTheEnrollmentDeclaresNetworkBoot refuses
// to start the feed, even with synced DHCP, for a site whose enrollment
// declares only virtual media, declares nothing, or names no valid
// declaration.
func TestTheDHCPFeedStartsOnlyWhereTheEnrollmentDeclaresNetworkBoot(t *testing.T) {
	for name, declaration := range map[string]string{
		"only virtual media": `[{"method":"VirtualMedia","addresses":"DataNetwork","mediaService":"https://192.0.2.10:8443"}]`,
		"nothing":            `[]`,
		"no declaration":     ``,
		"not a declaration":  `{"method":"NetworkBoot"}`,
	} {
		if _, err := feedEnrollment(syntheticEnrollment(synced), []byte(declaration)); err == nil {
			t.Errorf("%s: the feed started", name)
		}
	}
	for name, declaration := range map[string]string{
		"network boot":                    `[{"method":"NetworkBoot"}]`,
		"virtual media then network boot": `[{"method":"VirtualMedia","addresses":"DataNetwork","mediaService":"https://192.0.2.10:8443"},{"method":"NetworkBoot"}]`,
	} {
		if _, err := feedEnrollment(syntheticEnrollment(synced), []byte(declaration)); err != nil {
			t.Errorf("%s: the feed did not start: %v", name, err)
		}
	}
}

func TestAHardwareSiteServesTheLabProbeOnlyWhenAsked(t *testing.T) {
	store := site.NewStore(nil)
	results := site.NewResults(store)
	for enabled, want := range map[bool]int{false: 0, true: 1} {
		if got := len(hardwareLabProbe(enabled, store, results)); got != want {
			t.Errorf("--lab-store-probe=%t serves %d probes, want %d", enabled, got, want)
		}
	}
}

// TestARedfishSiteRunsOnlyTheDiagnosticWithoutEnrollment requires a Redfish
// site to serve a Device absent from its enrollment only for the HTTPS boot
// diagnostic, on the target the admitted snapshot names, and to refuse a
// snapshot that does not name the target before it reads a credential.
func TestARedfishSiteRunsOnlyTheDiagnosticWithoutEnrollment(t *testing.T) {
	enrollment, err := redfish.ParseEnrollment(syntheticEnrollment(`"dhcp":"static",`))
	if err != nil {
		t.Fatal(err)
	}
	access := enrolledAccess(site.RedfishAccess{Credentials: unreadCredentials{t}}, enrollment)
	if _, ok := access.Targets.Target("fleet-provider/server-example-001"); !ok {
		t.Fatal("the enrollment's target is not served")
	}
	commissioning := func(method string) site.Assignment {
		inputs, err := json.Marshal(ops.DeviceCommissioningSpec{Plan: ops.CommissioningPlanInput{Content: ops.CommissioningPlanContent{BurnIn: ops.CommissioningBurnIn{Method: method}}}})
		if err != nil {
			t.Fatal(err)
		}
		return site.Assignment{Device: "fleet-provider/server-example-002", Operation: ops.OperationReference{Kind: "DeviceCommissioning", Name: "example"}, Inputs: inputs,
			Snapshot: ops.DeviceSnapshot{BMCEndpoint: "https://192.0.2.11:8443", SystemUUID: "00000000-0000-4000-8000-000000000002", BMCPublicKeySHA256: strings.Repeat("1", 64)}}
	}
	if _, refusal := access.Prepare(t.Context(), commissioning(ops.HTTPSBootDiagnostic)); refusal == nil || refusal.Reason != site.ReasonNotEnrolled || !strings.Contains(refusal.Message, "the admission snapshot records no Redfish System ID") {
		t.Fatalf("a diagnostic for a Device with no enrollment = %+v", refusal)
	}
	install := commissioning(ops.HTTPSBootDiagnostic)
	install.Operation.Kind = "DeviceInstallation"
	unreadable := commissioning(ops.HTTPSBootDiagnostic)
	unreadable.Inputs = []byte(`{`)
	for name, assignment := range map[string]site.Assignment{"network-boot burn-in": commissioning(""), "removed method": commissioning(ops.RunningHostSSH), "installation": install, "unreadable inputs": unreadable} {
		if _, refusal := access.Prepare(t.Context(), assignment); refusal == nil || refusal.Reason != site.ReasonNotEnrolled || refusal.Message != "this site does not serve the Device" {
			t.Errorf("%s for a Device with no enrollment = %+v", name, refusal)
		}
	}
}

// unreadCredentials fails a test that reads a credential.
type unreadCredentials struct{ t *testing.T }

func (c unreadCredentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	c.t.Error("a credential was read")
	return bmcdiscovery.Credential{}, false, nil
}

// TestTheSiteServesUntilItsDrainEnds: a stop request does not stop the
// manager. The drain runs first, with the manager still serving, and the
// manager stops when the drain returns, whether it finished or its limit
// passed.
func TestTheSiteServesUntilItsDrainEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		// limit is the drain limit, and finish whether the drain's work ends
		// by itself; otherwise only the limit ends it.
		limit  time.Duration
		finish bool
	}{
		{name: "the drain finishes", limit: time.Hour, finish: true},
		{name: "the limit passes", limit: 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			draining, finish, cut := make(chan struct{}), make(chan struct{}), make(chan struct{})
			drain := func(ctx context.Context) error {
				close(draining)
				select {
				case <-finish:
					return nil
				case <-ctx.Done():
					close(cut)
					return ctx.Err()
				}
			}
			served := make(chan error, 1)
			serving := make(chan context.Context, 1)
			go func() {
				served <- serveUntilDrained(ctx, tc.limit, drain, func(ctx context.Context) error {
					serving <- ctx
					<-ctx.Done()
					return nil
				})
			}()
			manager := <-serving
			stop()
			<-draining
			if tc.finish {
				// The manager serves for as long as the drain runs.
				if manager.Err() != nil {
					t.Fatal("the manager was stopped before the drain ended")
				}
				close(finish)
			} else {
				<-cut
			}
			select {
			case err := <-served:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Minute):
				t.Fatal("the manager was not stopped once the drain ended")
			}
		})
	}
	// A manager that stops by itself ends the site without a drain.
	failed := errors.New("the manager failed")
	err := serveUntilDrained(context.Background(), time.Hour, func(context.Context) error {
		t.Error("a site whose manager failed drained")
		return nil
	}, func(context.Context) error { return failed })
	if !errors.Is(err, failed) {
		t.Fatalf("serveUntilDrained returned %v", err)
	}
}
