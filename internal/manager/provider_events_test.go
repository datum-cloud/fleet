package manager

import (
	"context"
	"errors"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
)

func TestProviderMachineEventWakesEveryConsumerClaimWithoutPolling(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	first := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "first", UID: "first-uid"}}
	second := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "second", UID: "second-uid"}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second).Build()
	consumer := controller.ProjectIdentity{AuthorityID: "staging", RouteName: "project-consumer", UID: "consumer-uid"}
	provider := controller.ProjectIdentity{AuthorityID: "staging", RouteName: "datum-cloud", UID: "provider-uid"}
	seen := map[types.UID]bool{}
	verifier := ProjectVerifierFunc(func(_ context.Context, _ controller.ProjectIdentity) error { return nil })
	reconciler := ProviderEventReconciler{Consumer: consumer, Provider: provider, ConsumerVerifier: verifier, ProviderVerifier: verifier, Reader: reader, Handler: HandlerFunc(func(_ context.Context, request ProjectRequest) Outcome {
		seen[request.UID] = true
		return Outcome{}
	})}
	request := ProviderEventRequest{AuthorityID: provider.AuthorityID, ProjectUID: provider.UID, Namespace: "default", Name: "machine", UID: "machine-uid"}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if !seen[first.UID] || !seen[second.UID] || len(seen) != 2 {
		t.Fatalf("woken claims = %#v", seen)
	}
}

func TestProviderEventWakesEveryConsumerInstallationAfterItsMachines(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "machine", UID: "machine-uid"}}
	first := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "first", UID: "first-uid"}}
	second := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "second", UID: "second-uid"}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, first, second).Build()
	consumer := controller.ProjectIdentity{AuthorityID: "staging", RouteName: "project-consumer", UID: "consumer-uid"}
	provider := controller.ProjectIdentity{AuthorityID: "staging", RouteName: "datum-cloud", UID: "provider-uid"}
	verifier := ProjectVerifierFunc(func(_ context.Context, _ controller.ProjectIdentity) error { return nil })
	request := ProviderEventRequest{AuthorityID: provider.AuthorityID, ProjectUID: provider.UID, Namespace: "fleet-provider", Name: "install", UID: "operation-uid"}
	var order []string
	record := func(kind string) Handler {
		return HandlerFunc(func(_ context.Context, request ProjectRequest) Outcome {
			order = append(order, kind+"/"+request.Namespace+"/"+request.Name)
			if request.AuthorityID != consumer.AuthorityID || request.ProjectUID != consumer.UID || request.UID == "" {
				t.Errorf("%s request = %+v", kind, request)
			}
			return Outcome{}
		})
	}
	reconciler := ProviderEventReconciler{Consumer: consumer, Provider: provider, ConsumerVerifier: verifier, ProviderVerifier: verifier, Reader: reader, Handler: record("machine"), Installation: record("installation")}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if len(order) != 3 || order[0] != "machine/default/machine" || !slices.Contains(order, "installation/default/first") || !slices.Contains(order, "installation/other/second") {
		t.Fatalf("woken = %v", order)
	}

	// A consumer with no Installation handler wakes only its Machines.
	order = nil
	reconciler.Installation = nil
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil || len(order) != 1 {
		t.Fatalf("without a handler: woken %v, %v", order, err)
	}

	// An Installation handler's retry error is returned for requeue.
	retry := errors.New("retry")
	reconciler.Installation = HandlerFunc(func(context.Context, ProjectRequest) Outcome { return Outcome{RetryError: retry} })
	if _, err := reconciler.Reconcile(context.Background(), request); !errors.Is(err, retry) {
		t.Fatalf("err = %v, want the handler's retry error", err)
	}
}

func TestProviderMachineEventProcessesEveryClaimWhenSomeFail(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	alpha := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "alpha", UID: "alpha-uid"}}
	bravo := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bravo", UID: "bravo-uid"}}
	charlie := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "charlie", UID: "charlie-uid"}}
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "install", UID: "install-uid"}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(alpha, bravo, charlie, installation).Build()
	consumer := controller.ProjectIdentity{AuthorityID: "staging", RouteName: "project-consumer", UID: "consumer-uid"}
	provider := controller.ProjectIdentity{AuthorityID: "staging", RouteName: "datum-cloud", UID: "provider-uid"}
	alphaErr := errors.New("alpha retry")
	charlieErr := errors.New("charlie retry")
	failures := map[types.UID]error{alpha.UID: alphaErr, charlie.UID: charlieErr}
	seen := map[types.UID]int{}
	handle := HandlerFunc(func(_ context.Context, request ProjectRequest) Outcome {
		seen[request.UID]++
		return Outcome{RetryError: failures[request.UID]}
	})
	verifier := ProjectVerifierFunc(func(_ context.Context, _ controller.ProjectIdentity) error { return nil })
	reconciler := ProviderEventReconciler{Consumer: consumer, Provider: provider, ConsumerVerifier: verifier, ProviderVerifier: verifier, Reader: reader, Handler: handle, Installation: handle}
	request := ProviderEventRequest{AuthorityID: provider.AuthorityID, ProjectUID: provider.UID, Namespace: "default", Name: "machine", UID: "machine-uid"}
	_, err := reconciler.Reconcile(context.Background(), request)
	if !errors.Is(err, alphaErr) || !errors.Is(err, charlieErr) {
		t.Fatalf("reconcile error = %v, want both claim failures", err)
	}
	// A failing claim holds back neither the other claims nor the
	// Installations.
	for _, uid := range []types.UID{alpha.UID, bravo.UID, charlie.UID, installation.UID} {
		if seen[uid] != 1 {
			t.Fatalf("%s handled %d times, want 1: %#v", uid, seen[uid], seen)
		}
	}
}
