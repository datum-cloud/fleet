package redfishwork

import (
	"slices"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

// TestANetworkBootInstallReportsEachStepInOrder checks the steps a network
// boot install reports, that each is declared, and that the fetch and
// first-boot steps carry their deadlines.
func TestANetworkBootInstallReportsEachStepInOrder(t *testing.T) {
	r := newInstallRun(t)
	steps := recordRunnerSteps(r.runner)
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	got, reports := steps()
	// The server starts off, so no power off is sent.
	want := []string{ops.StepArmingBoot, ops.StepPoweringOn, ops.StepAwaitingInstaller, ops.StepWritingImage,
		ops.StepRestartingToDisk, ops.StepAwaitingFirstBoot, ops.StepCheckingEvidence}
	if !inOrder(got, want) {
		t.Fatalf("steps = %s, want %s in order", strings.Join(got, ","), strings.Join(want, ","))
	}
	declaredOnly(t, got, ops.InstallSteps)
	if slices.Contains(got, ops.StepUndoing) || slices.Contains(got, ops.StepResuming) {
		t.Fatalf("steps = %v", got)
	}
	for _, report := range reports {
		if (report.Step == ops.StepAwaitingInstaller || report.Step == ops.StepAwaitingFirstBoot) &&
			(report.StepDeadline == nil || !report.StepDeadline.After(report.StepStartedAt)) {
			t.Fatalf("%s = %+v, want its deadline", report.Step, report)
		}
	}
	if last := reports[len(reports)-1]; last.Step != ops.StepCheckingEvidence || len(last.Steps) < len(want) {
		t.Fatalf("the last report = %+v, want CheckingEvidence with the steps it began", last)
	}
}

// TestANetworkBootInstallReportsAWriteBetweenReads covers an installer whose
// image-write posts fall between two reads of its latest status.
func TestANetworkBootInstallReportsAWriteBetweenReads(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   httpsboot.InstallerStatus
		succeeds bool
		want     []string
	}{
		{
			name:     "written",
			status:   httpsboot.InstallerStatus{State: httpsboot.InstallerWritten},
			succeeds: true,
			want:     []string{ops.StepAwaitingInstaller, ops.StepWritingImage, ops.StepRestartingToDisk},
		},
		{
			name:   "first-boot data",
			status: httpsboot.InstallerStatus{State: httpsboot.InstallerStarted, Code: httpsboot.InstallerCodeBootData},
			want:   []string{ops.StepAwaitingInstaller, ops.StepWritingImage, ops.StepWritingBootData, ops.StepUndoing},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newInstallRun(t)
			steps := recordRunnerSteps(r.runner)
			r.bmc.installer = func(l *installLab) {
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
					s.Installer = test.status
				})
				l.powerOff()
			}
			wantPhase := ops.PhaseFailed
			if test.succeeds {
				wantPhase = ops.PhaseSucceeded
			}
			if result, _ := r.run(t); result.Phase != wantPhase {
				t.Fatalf("%+v", result)
			}
			got, _ := steps()
			if !inOrder(got, test.want) {
				t.Fatalf("steps = %s, want %s in order", strings.Join(got, ", "), strings.Join(test.want, ", "))
			}
		})
	}
}

// TestAFailedInstallReportsUndoingLast checks that an install the installer
// refused reports Undoing once it starts to undo.
func TestAFailedInstallReportsUndoingLast(t *testing.T) {
	r := newInstallRun(t)
	steps := recordRunnerSteps(r.runner)
	r.bmc.installer = func(l *installLab) {
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			s.Served.Config = true
			s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "uuid-mismatch"}
		})
	}
	if result, _ := r.run(t); result.Phase != ops.PhaseFailed {
		t.Fatalf("%+v", result)
	}
	got, _ := steps()
	declaredOnly(t, got, ops.InstallSteps)
	if len(got) == 0 || got[len(got)-1] != ops.StepUndoing {
		t.Fatalf("steps = %v, want Undoing last", got)
	}
}

// TestABurnInReportsEachStepInOrder checks the steps a burn-in reports and
// that each is declared.
func TestABurnInReportsEachStepInOrder(t *testing.T) {
	r := newBurnInTest(t)
	steps := recordRunnerSteps(r.runner)
	r.bmc.lab.power, r.bmc.certificate = "On", false
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	got, _ := steps()
	want := []string{ops.StepInspecting, ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepAwaitingInstaller,
		ops.StepBurningIn, ops.StepPoweringOff, ops.StepCheckingEvidence}
	if !inOrder(got, want) {
		t.Fatalf("steps = %s, want %s in order", strings.Join(got, ","), strings.Join(want, ","))
	}
	declaredOnly(t, got, ops.CommissioningSteps)
	if slices.Contains(got, ops.StepUndoing) {
		t.Fatalf("steps = %v", got)
	}
}

// TestAVirtualMediaInstallReportsItsSilentWrite checks the steps a virtual
// media install reports, and that the image write says no report is
// expected from the server.
func TestAVirtualMediaInstallReportsItsSilentWrite(t *testing.T) {
	e := newMediaEnv(t)
	steps := recordRunnerSteps(e.runner)
	if result := e.run(t, "op-media", 1); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v", result)
	}
	got, reports := steps()
	want := []string{ops.StepArmingBoot, ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepWritingImage, ops.StepRestartingToDisk, ops.StepAwaitingFirstBoot, ops.StepCheckingEvidence}
	if !inOrder(got, want) {
		t.Fatalf("steps = %s, want %s in order", strings.Join(got, ","), strings.Join(want, ","))
	}
	declaredOnly(t, got, ops.InstallSteps)
	for _, report := range reports {
		if silent := report.Step == ops.StepWritingImage; report.ServerSilent != silent {
			t.Fatalf("%s reported silent %v", report.Step, report.ServerSilent)
		}
	}
}
