package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.datum.net/fleet/internal/bmcsession/machineaction"
	"go.datum.net/fleet/internal/bmcsession/sessiontest"
)

// simulated runs the plugin for an active project against a simulated
// session API, relay and site.
func simulated(t *testing.T, bmc *sessiontest.BMC) *sessiontest.World {
	t.Helper()
	withProject(t, &fakeEntitlements{items: []servicesv1alpha1.ServiceEntitlement{entitlement(servicesv1alpha1.EntitlementPhaseActive, metav1.ConditionTrue, "Entitled")}})
	world := sessiontest.NewWorld(bmc)
	stub(t, &newSessions, func(credentials) (machineaction.Sessions, error) { return world, nil })
	stub(t, &relayDialer, world.Dialer())
	return world
}

func TestPowerStatus(t *testing.T) {
	simulated(t, sessiontest.NewBMC())
	code, stdout, stderr := execute("power", "status", "worker-01")
	if code != 0 || !strings.Contains(stdout, "Power:") || !strings.Contains(stdout, "On") || !strings.Contains(stdout, "(Observe)") {
		t.Fatalf("status = %d %q %q", code, stdout, stderr)
	}
}

func TestPowerCommands(t *testing.T) {
	for verb, reset := range map[string]string{"on": "On", "off": "ForceOff", "restart": "ForceRestart", "cycle": "PowerCycle"} {
		t.Run(verb, func(t *testing.T) {
			bmc := sessiontest.NewBMC()
			simulated(t, bmc)
			code, stdout, stderr := execute("power", verb, "worker-01")
			if code != 0 || !strings.Contains(stdout, reset) || !strings.Contains(stdout, "Proven") || !strings.Contains(stdout, "(Power)") {
				t.Fatalf("power %s = %d %q %q", verb, code, stdout, stderr)
			}
			if !slices.Equal(bmc.Resets(), []string{reset}) {
				t.Fatalf("resets = %v", bmc.Resets())
			}
		})
	}
}

// A restart the BMC cannot show is reported as sent and not proven, with a
// distinct exit code, never as success or as a refusal.
func TestPowerRestartNotProven(t *testing.T) {
	simulated(t, sessiontest.NewBMC().WithoutResetTime())
	code, stdout, _ := execute("power", "restart", "-o", "json", "worker-01")
	if code != exitNotProven {
		t.Fatalf("exit = %d, want %d: %s", code, exitNotProven, stdout)
	}
	var report machineaction.Report
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Commands) != 1 || report.Commands[0].Result != machineaction.Unproven || !strings.Contains(report.Commands[0].Reason, "LastResetTime") || report.Outcome != "Failed" {
		t.Fatalf("report = %+v", report)
	}
}

// failingDelete ends the session, then reports that the delete failed.
type failingDelete struct{ *sessiontest.World }

func (f failingDelete) Delete(ctx context.Context, namespace, name string) error {
	return errors.Join(f.World.Delete(ctx, namespace, name), errors.New("delete failed"))
}

// A command that may have had an effect still exits 3 when a later step,
// such as the session delete, also fails; it is never exited as a refusal.
func TestPowerNotProvenOutranksALaterError(t *testing.T) {
	world := simulated(t, sessiontest.NewBMC().WithoutResetTime())
	stub(t, &newSessions, func(credentials) (machineaction.Sessions, error) { return failingDelete{world}, nil })
	code, stdout, stderr := execute("power", "restart", "worker-01")
	if code != exitNotProven || !strings.Contains(stdout, "Unproven") || !strings.Contains(stderr, "delete failed") {
		t.Fatalf("power restart = %d %q %q", code, stdout, stderr)
	}
}

func TestPowerRefusedProfileNotOffered(t *testing.T) {
	world := simulated(t, sessiontest.NewBMC())
	world.Profiles = []string{"Observe"}
	code, stdout, _ := execute("power", "on", "worker-01")
	if code != exitError || !strings.Contains(stdout, "Refused") || !strings.Contains(stdout, "ProfileNotOffered") {
		t.Fatalf("power on = %d %q", code, stdout)
	}
	if len(world.BMC.Resets()) != 0 {
		t.Fatal("a refused session reached the BMC")
	}
}

func TestBootCommands(t *testing.T) {
	for verb, target := range map[string]string{"pxe": "Pxe", "disk": "Hdd"} {
		t.Run(verb, func(t *testing.T) {
			bmc := sessiontest.NewBMC()
			simulated(t, bmc)
			code, stdout, stderr := execute("boot", verb, "--restart", "-o", "yaml", "worker-01")
			if code != 0 || !strings.Contains(stdout, "command: BootOnce"+target) || !strings.Contains(stdout, "command: ForceRestart") || strings.Count(stdout, "result: Proven") != 2 {
				t.Fatalf("boot %s = %d %q %q", verb, code, stdout, stderr)
			}
			if !slices.Equal(bmc.Boots(), []string{target}) || !slices.Equal(bmc.Resets(), []string{"ForceRestart"}) {
				t.Fatalf("boots %v resets %v", bmc.Boots(), bmc.Resets())
			}
		})
	}
}

func TestBootRefusedProfileNotOffered(t *testing.T) {
	world := simulated(t, sessiontest.NewBMC())
	world.Profiles = []string{"Observe", "Power"}
	code, stdout, _ := execute("boot", "pxe", "worker-01")
	if code != exitError || !strings.Contains(stdout, "BootOncePxe") || !strings.Contains(stdout, "Refused") {
		t.Fatalf("boot pxe = %d %q", code, stdout)
	}
	if len(world.BMC.Boots()) != 0 {
		t.Fatal("a refused session reached the BMC")
	}
}
