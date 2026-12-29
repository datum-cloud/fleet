package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/sshkeys"
)

// TestInstallAgainstAnAPIServer runs install and reinstall against the
// packaged CRDs, not the fake: the requests pass the CRD's rules, keys go
// with the fixed bootstrapConfigRef, the manager's own check accepts what is
// stored, and reruns find the same requests.
func TestInstallAgainstAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	withProject(t, &fakeEntitlements{items: []servicesv1alpha1.ServiceEntitlement{entitlement(servicesv1alpha1.EntitlementPhaseActive, metav1.ConditionTrue, "Entitled")}})
	stub(t, &newMetalClient, func(credentials) (client.Client, error) { return api, nil })
	stub(t, &isTerminal, func(any) bool { return true })
	stub(t, &pollInterval, time.Millisecond)

	// createWithStatus stores an object, then its status, as the service would.
	createWithStatus := func(object client.Object, setStatus func()) {
		t.Helper()
		if err := api.Create(ctx, object); err != nil {
			t.Fatalf("create %s: %v", object.GetName(), err)
		}
		setStatus()
		if err := api.Status().Update(ctx, object); err != nil {
			t.Fatalf("status %s: %v", object.GetName(), err)
		}
	}
	want := machine("worker-01", "")
	stored := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: want.Namespace, Name: want.Name}}
	createWithStatus(stored, func() { stored.Status = want.Status })
	wantImage := image("debian-12", imageAvailable, true)
	storedImage := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: wantImage.Namespace, Name: wantImage.Name}, Spec: wantImage.Spec}
	storedImage.Spec.Source.PublisherRef = fleetv1.TypedReference{Kind: "Namespace", Name: "publisher"}
	createWithStatus(storedImage, func() { storedImage.Status = wantImage.Status })

	installations := func() []fleetv1.Installation {
		t.Helper()
		var list fleetv1.InstallationList
		if err := api.List(ctx, &list, client.InNamespace(testNamespace)); err != nil {
			t.Fatal(err)
		}
		return list.Items
	}
	run := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := execute(args...)
		if code != 0 {
			t.Fatalf("%v = %d %q %q", args, code, stdout, stderr)
		}
		return stdout
	}

	// The first install, with no keys, and its rerun.
	install := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"}
	run(install...)
	run(install...)
	items := installations()
	if len(items) != 1 || items[0].Spec.BootstrapConfigRef != nil || len(items[0].Spec.SSHAuthorizedKeys) != 0 {
		t.Fatalf("after install: %+v", items)
	}
	first := items[0].Name

	// The service finishes it.
	current := &fleetv1.Machine{}
	if err := api.Get(ctx, client.ObjectKeyFromObject(stored), current); err != nil {
		t.Fatal(err)
	}
	done := items[0]
	now := metav1.Now()
	done.Status = fleetv1.InstallationStatus{Phase: phaseReady, Outcome: outcomeFor(phaseReady, diskWritten), MachineUID: string(current.UID), CompletedAt: &now}
	if err := api.Status().Update(ctx, &done); err != nil {
		t.Fatal(err)
	}
	current.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: first}
	if err := api.Status().Update(ctx, current); err != nil {
		t.Fatal(err)
	}

	// A reinstall with a key, and its rerun as JSON.
	key := keyFile(t)
	reinstall := []string{"reinstall", "worker-01", "--image", "debian-12", "--ssh-key", key, "--replaces", first, "--yes"}
	run(reinstall...)
	out := run(append(reinstall, "-o", "json")...)
	var printed map[string]any
	if err := json.Unmarshal([]byte(out), &printed); err != nil || strings.Contains(out, "managedFields") {
		t.Fatalf("-o json = %q, %v", out, err)
	}
	items = installations()
	if len(items) != 2 {
		t.Fatalf("after reinstall: %d installations", len(items))
	}
	i := slices.IndexFunc(items, func(i fleetv1.Installation) bool { return i.Name != first })
	spec := items[i].Spec
	if spec.ExpectedPredecessor != (fleetv1.InstallationPredecessor{Type: "Installation", Name: first}) ||
		spec.BootstrapConfigRef == nil || spec.BootstrapConfigRef.Name != fleetv1.SSHKeysBootstrapName || len(spec.SSHAuthorizedKeys) != 1 {
		t.Fatalf("reinstall spec = %+v", spec)
	}
	if _, err := sshkeys.ForInstallation(&spec); err != nil {
		t.Fatalf("the manager's check refuses the stored request: %v", err)
	}
}
