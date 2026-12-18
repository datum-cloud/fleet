package machineaction_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmcsession/machineaction"
	"go.datum.net/fleet/internal/bmcsession/sessiontest"
)

func run(t *testing.T, world *sessiontest.World, plan machineaction.Plan) machineaction.Report {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	report, err := machineaction.Run(ctx, machineaction.Options{
		Sessions: world, Namespace: "default", Machine: "worker-01", TTL: 10 * time.Minute,
		Dialer: world.Dialer(), ResultTimeout: 10 * time.Second,
	}, plan)
	if err != nil {
		t.Fatalf("Run: %v (report %+v)", err, report)
	}
	return report
}

func results(report machineaction.Report) []string {
	var out []string
	for _, c := range report.Commands {
		out = append(out, c.Command+"="+c.Result)
	}
	return out
}

func TestStatusReadsWithoutCommands(t *testing.T) {
	world := sessiontest.NewWorld(sessiontest.NewBMC())
	report := run(t, world, machineaction.Plan{Profile: "Observe"})
	if report.System == nil || report.System.PowerState != "On" || report.System.BootOverrideTarget != "None" || len(report.Commands) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if !strings.HasPrefix(report.Session, "worker-01-bmc-") {
		t.Fatalf("session = %q", report.Session)
	}
}

func TestPowerCommandsAreProvenFromTheRecord(t *testing.T) {
	for _, reset := range []string{"ForceOff", "On", "ForceRestart", "PowerCycle"} {
		t.Run(reset, func(t *testing.T) {
			bmc := sessiontest.NewBMC()
			world := sessiontest.NewWorld(bmc)
			report := run(t, world, machineaction.Plan{Profile: "Power", Reset: reset})
			if got := results(report); !slices.Equal(got, []string{reset + "=Proven"}) {
				t.Fatalf("results = %v, report %+v", got, report)
			}
			if report.Outcome != "Succeeded" || report.Commands[0].SentAt == nil {
				t.Fatalf("report = %+v", report)
			}
			if got := bmc.Resets(); !slices.Equal(got, []string{reset}) {
				t.Fatalf("resets = %v", got)
			}
		})
	}
}

// A BMC with no LastResetTime cannot show a restart of a server that stays
// on: the command was sent, and is reported unproven, not failed.
func TestRestartWithoutResetTimeIsUnproven(t *testing.T) {
	for _, reset := range []string{"ForceRestart", "PowerCycle"} {
		t.Run(reset, func(t *testing.T) {
			bmc := sessiontest.NewBMC().WithoutResetTime()
			world := sessiontest.NewWorld(bmc)
			report := run(t, world, machineaction.Plan{Profile: "Power", Reset: reset})
			if got := results(report); !slices.Equal(got, []string{reset + "=Unproven"}) {
				t.Fatalf("results = %v", got)
			}
			if reason := report.Commands[0].Reason; !strings.Contains(reason, "LastResetTime") {
				t.Fatalf("reason = %q", reason)
			}
			if report.Outcome != "Failed" || len(bmc.Resets()) != 1 {
				t.Fatalf("report = %+v, resets %v", report, bmc.Resets())
			}
		})
	}
}

func TestBootOverrideThenRestart(t *testing.T) {
	bmc := sessiontest.NewBMC()
	world := sessiontest.NewWorld(bmc)
	report := run(t, world, machineaction.Plan{Profile: "Boot", Boot: machineaction.BootNetwork, Restart: true})
	if got := results(report); !slices.Equal(got, []string{"BootOncePxe=Proven", "ForceRestart=Proven"}) {
		t.Fatalf("results = %v", got)
	}
	if !slices.Equal(bmc.Boots(), []string{"Pxe"}) || !slices.Equal(bmc.Resets(), []string{"ForceRestart"}) {
		t.Fatalf("boots %v resets %v", bmc.Boots(), bmc.Resets())
	}
}

// A server that is off is powered on, not restarted.
func TestBootRestartPowersOnAServerThatIsOff(t *testing.T) {
	bmc := sessiontest.NewBMC()
	bmc.SetPower("Off")
	world := sessiontest.NewWorld(bmc)
	report := run(t, world, machineaction.Plan{Profile: "Boot", Boot: machineaction.BootHardDisk, Restart: true})
	if got := results(report); !slices.Equal(got, []string{"BootOnceHdd=Proven", "On=Proven"}) {
		t.Fatalf("results = %v", got)
	}
}

func TestBootWithoutRestart(t *testing.T) {
	bmc := sessiontest.NewBMC()
	world := sessiontest.NewWorld(bmc)
	report := run(t, world, machineaction.Plan{Profile: "Boot", Boot: machineaction.BootNetwork})
	if got := results(report); !slices.Equal(got, []string{"BootOncePxe=Proven"}) || len(bmc.Resets()) != 0 {
		t.Fatalf("results = %v, resets %v", got, bmc.Resets())
	}
}

// A session the offering refuses sends nothing, and says why.
func TestProfileNotOfferedRefusesEveryCommand(t *testing.T) {
	bmc := sessiontest.NewBMC()
	world := sessiontest.NewWorld(bmc)
	world.Profiles = []string{"Observe"}
	report := run(t, world, machineaction.Plan{Profile: "Boot", Boot: machineaction.BootNetwork, Restart: true})
	if got := results(report); !slices.Equal(got, []string{"BootOncePxe=Refused", "ForceRestart=Refused"}) {
		t.Fatalf("results = %v", got)
	}
	if report.Outcome != "Cancelled" || report.Reason != "ProfileNotOffered" || !strings.Contains(report.Commands[0].Reason, "ProfileNotOffered") {
		t.Fatalf("report = %+v", report)
	}
	if len(bmc.Boots())+len(bmc.Resets()) != 0 {
		t.Fatal("a refused session reached the BMC")
	}
}

// The Redfish view refuses a command the session's profile does not allow,
// and nothing reaches the BMC.
func TestProfileRefusesTheCommand(t *testing.T) {
	bmc := sessiontest.NewBMC()
	world := sessiontest.NewWorld(bmc)
	report := run(t, world, machineaction.Plan{Profile: "Observe", Reset: "ForceOff"})
	if got := results(report); !slices.Equal(got, []string{"ForceOff=Refused"}) || !strings.Contains(report.Commands[0].Reason, "profile") {
		t.Fatalf("report = %+v", report)
	}
	if len(bmc.Resets()) != 0 {
		t.Fatal("a refused command reached the BMC")
	}
}
