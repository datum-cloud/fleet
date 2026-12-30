package manager

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
)

func endedInstallation(result string) (*fleetv1.Installation, *fleetv1.InstallationStatus) {
	completed := metav1.NewTime(time.Date(2026, 12, 24, 14, 43, 12, 0, time.UTC))
	installation := &fleetv1.Installation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-1-x7k2p", UID: "9e8d7c6b-5a4f-4e3d-2c1b-0a9f8e7d6c5b"},
		Spec: fleetv1.InstallationSpec{Creator: &fleetv1.MachineCreator{Username: "alice@example.com", UID: "user-3f9a"},
			MachineRef: fleetv1.MachineReference{Name: "web-1"}, ImageRef: fleetv1.LocalReference{Name: "debian-12-20261215"},
			ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}},
	}
	steps := make([]fleetv1.InstallationStep, 0, len(fleetv1.InstallSteps)+1)
	for _, name := range fleetv1.InstallSteps {
		steps = append(steps, fleetv1.InstallationStep{Name: name, State: fleetv1.InstallStepDone, StartedAt: &completed, EndedAt: &completed})
	}
	status := &fleetv1.InstallationStatus{MachineUID: "0b6d9c4e-1f2a-4c3d-8e5f-7a9b0c1d2e3f", CompletedAt: &completed,
		ResolvedImage: &fleetv1.ResolvedImage{Name: "debian-12-20261215", Digest: "sha256:" + strings.Repeat("ab", 32), DisplayName: "Debian 12"},
		Outcome:       &fleetv1.InstallationOutcome{Result: result}, Progress: &fleetv1.InstallationProgress{Steps: steps}}
	return installation, status
}

// Every outcome result has a reason, a type and a fixed sentence that names
// the image's label and nothing internal.
func TestEveryInstallOutcomeHasAResultEvent(t *testing.T) {
	want := map[string]string{
		fleetv1.InstallResultInstalled: EventInstallSucceeded, fleetv1.InstallResultFailed: EventInstallFailed,
		fleetv1.InstallResultNotAccepted: EventInstallNotAccepted, fleetv1.InstallResultNotConfirmed: EventInstallNotConfirmed,
		fleetv1.InstallResultInterrupted: EventInstallInterrupted, fleetv1.InstallResultCancelled: EventInstallCancelled,
	}
	names := map[string]bool{}
	for result, reason := range want {
		installation, status := endedInstallation(result)
		event, ok := InstallResult(installation, status)
		if !ok || event.Reason != reason || (event.Type == corev1.EventTypeNormal) != (reason == EventInstallSucceeded) {
			t.Fatalf("%s: %+v", result, event)
		}
		if !strings.HasPrefix(event.Message, "Debian 12 install ") || strings.Contains(event.Message, installation.Name) || strings.Contains(event.Message, "Fleet") {
			t.Fatalf("%s: message %q", result, event.Message)
		}
		if event.Key != string(installation.UID) || event.MachineUID != types.UID(status.MachineUID) || event.Installation == nil || event.Installation.UID != installation.UID {
			t.Fatalf("%s: %+v", result, event)
		}
		names[event.Name()] = true
	}
	if len(names) != len(want) {
		t.Fatalf("names %v are not one per reason", names)
	}
	installation, status := endedInstallation("Newer")
	if _, ok := InstallResult(installation, status); ok {
		t.Fatal("an unknown result has an Event")
	}
	status.Outcome = nil
	if _, ok := InstallResult(installation, status); ok {
		t.Fatal("an Installation that has not ended has an Event")
	}
}

// The annotations carry the requester, the label, whether it reinstalls and
// at most five steps; the label falls back to the image's name.
func TestAnInstallResultCarriesItsSentence(t *testing.T) {
	installation, status := endedInstallation(fleetv1.InstallResultInstalled)
	status.Progress.Steps = append(status.Progress.Steps, fleetv1.InstallationStep{Name: "Extra", State: fleetv1.InstallStepDone})
	event, _ := InstallResult(installation, status)
	got := event.Annotations
	if got[AnnotationRequester] != "alice@example.com" || got[AnnotationRequesterUID] != "user-3f9a" || got[AnnotationImageDisplayName] != "Debian 12" || got[AnnotationReinstall] != "false" {
		t.Fatalf("annotations = %v", got)
	}
	var steps []fleetv1.InstallationStep
	if err := json.Unmarshal([]byte(got[AnnotationSteps]), &steps); err != nil || len(steps) != 5 || steps[4].Name != fleetv1.InstallStepFirstBoot || steps[0].StartedAt == nil {
		t.Fatalf("steps = %s, %v", got[AnnotationSteps], err)
	}
	if !event.At.Equal(status.CompletedAt.Time) {
		t.Fatalf("at = %v", event.At)
	}

	installation.Spec.Creator, installation.Spec.ExpectedPredecessor = nil, fleetv1.InstallationPredecessor{Type: fleetv1.PredecessorExistingWorkload}
	status.ResolvedImage.DisplayName, status.Progress = "", nil
	event, _ = InstallResult(installation, status)
	got = event.Annotations
	if _, ok := got[AnnotationRequester]; ok || got[AnnotationImageDisplayName] != "debian-12-20261215" || got[AnnotationReinstall] != "true" || got[AnnotationSteps] != "" {
		t.Fatalf("without a creator, label or steps: %v", got)
	}

	status.ReplacedAt = &metav1.Time{Time: status.CompletedAt.Add(time.Hour)}
	replaced := InstallReplacedResult(installation, status)
	if replaced.Reason != EventInstallReplaced || replaced.Name() == event.Name() || !replaced.At.Equal(status.ReplacedAt.Time) {
		t.Fatalf("replaced = %+v", replaced)
	}
}

// A name and UID derive from the Machine's UID, the reason and the key, so a
// retry derives them again and another Machine, reason or key does not.
func TestAResultEventsIdentityIsDerived(t *testing.T) {
	base := ResultEvent{Namespace: "default", Machine: "web-1", MachineUID: "0b6d9c4e-1f2a-4c3d-8e5f-7a9b0c1d2e3f", Reason: EventReleased}
	if base.Name() != base.Name() || base.UID() != base.UID() || !strings.HasPrefix(base.Name(), "web-1.") || len(base.Name()) != len("web-1.")+16 {
		t.Fatalf("name %s, uid %s", base.Name(), base.UID())
	}
	if uid := string(base.UID()); len(uid) != 36 || uid[14] != '5' || !strings.ContainsAny(uid[19:20], "89ab") {
		t.Fatalf("uid %s is not a version 5 UUID", uid)
	}
	other := base
	other.MachineUID = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	keyed := base
	keyed.Key = "9e8d7c6b-5a4f-4e3d-2c1b-0a9f8e7d6c5b"
	reason := base
	reason.Reason = EventDisksErased
	for _, e := range []ResultEvent{other, keyed, reason} {
		if e.Name() == base.Name() || e.UID() == base.UID() {
			t.Fatalf("%+v shares the identity of %+v", e, base)
		}
	}
	long := base
	long.Machine = strings.Repeat("a", 252) + "-"
	if name := long.Name(); len(name) > 253 || strings.Contains(name, "-.") {
		t.Fatalf("long name %q", name)
	}
}

// TestAResultEventIsAcceptedOnceByARealAPIServer writes the result Events a
// real API server must accept, twice each, and reads one of each back.
func TestAResultEventIsAcceptedOnceByARealAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	environment := &envtest.Environment{}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	api, err := client.New(config, client.Options{Scheme: scheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	installation, status := endedInstallation(fleetv1.InstallResultFailed)
	failed, _ := InstallResult(installation, status)
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-1", UID: uuid.NewUUID()}}
	events := []ResultEvent{failed, InstallReplacedResult(installation, status), DisksErasedResult(machine, time.Now()), ReleasedResult(machine, time.Now())}
	for _, event := range events {
		for range 2 {
			if err := RecordResult(ctx, api, api, event); err != nil {
				t.Fatalf("%s: %v", event.Reason, err)
			}
		}
		// Without the read, the name taken answers the second create.
		if err := RecordResult(ctx, nil, api, event); err != nil {
			t.Fatalf("%s without a read: %v", event.Reason, err)
		}
	}
	var list corev1.EventList
	if err := api.List(ctx, &list, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != len(events) {
		t.Fatalf("events = %d, want %d", len(list.Items), len(events))
	}
	for _, stored := range list.Items {
		if stored.Source.Component != PowerEventReporter || stored.ReportingController != PowerEventReporter || stored.InvolvedObject.Kind != "Machine" {
			t.Fatalf("stored %+v", stored)
		}
		if stored.Reason == EventInstallFailed && (stored.Type != corev1.EventTypeWarning || stored.Related == nil || stored.Related.Name != installation.Name ||
			stored.Annotations[AnnotationImageDisplayName] != "Debian 12" || !stored.LastTimestamp.Equal(status.CompletedAt)) {
			t.Fatalf("failed install stored as %+v", stored)
		}
	}
}
