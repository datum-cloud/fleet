package physicalbind

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/registration"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPhysicalBindJournalWriteOnce(t *testing.T) {
	ctx := t.Context()
	api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, api client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if err := api.Create(ctx, obj, opts...); err != nil {
			return err
		}
		return errors.New("lost response")
	}}).Build()
	key := client.ObjectKey{Namespace: journalNamespace, Name: "bind-selection-v1-test"}
	results := make(chan error, 2)
	for _, target := range []string{"device-a", "device-b"} {
		go func() { results <- retainBindEntry(ctx, api, key, target) }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("expected one winner: %v %v", first, second)
	}
	got, err := readBindEntry(ctx, api, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := retainBindEntry(ctx, api, key, strings.Trim(got, `"`)); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	var entry core.ConfigMap
	if err := api.Get(ctx, key, &entry); err != nil {
		t.Fatal(err)
	}
	entry.OwnerReferences = []metav1.OwnerReference{{Name: "customer-controlled"}}
	if err := api.Update(ctx, &entry); err != nil {
		t.Fatal(err)
	}
	if _, err := readBindEntry(ctx, api, key); err == nil {
		t.Fatal("trusted GC-controlled record")
	}
}

func TestPhysicalBindJournalDeadlineAndScope(t *testing.T) {
	provider := controller.ProjectIdentity{AuthorityID: "authority", RouteName: "provider", UID: "provider-uid"}
	consumer := controller.ProjectIdentity{AuthorityID: "authority", RouteName: "customer", UID: "customer-uid"}
	key := IntentKey{provider, consumer, "machine-uid"}
	created := time.Unix(100, 0).UTC()
	now := created
	api := fake.NewClientBuilder().Build()
	journal := Journal{Verifier: Verifier{Provider: provider, Resolve: func(context.Context, string) (registration.Project, error) {
		return registration.Project{Identity: provider, Client: api}, nil
	}}, now: func() time.Time { return now }}
	decision := registration.MachineCreateDecision{Consumer: consumer, MachineUID: key.MachineUID, Namespace: "ns", Name: "server", RequestUID: "request", EntitlementUID: "entitlement", CreatedAt: created, SpecDigest: strings.Repeat("0", 64)}
	decision.Creator.Username, decision.Creator.UID = "caller", "caller-uid"
	if err := retainBindEntry(t.Context(), api, client.ObjectKey{Namespace: journalNamespace, Name: key.name("create")}, decision); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		offset time.Duration
		valid  bool
	}{{-time.Nanosecond, false}, {0, true}, {bindDecisionLifetime - time.Nanosecond, true}, {bindDecisionLifetime, false}} {
		now = created.Add(test.offset)
		got, err := journal.decision(t.Context(), api, key)
		if (err == nil) != test.valid || test.valid && got != decision {
			t.Fatalf("offset %v: %+v %v", test.offset, got, err)
		}
	}
	other := key
	other.Consumer.UID = "new-customer"
	if key.name("selection") == other.name("selection") {
		t.Fatal("project replacement reused selection")
	}
	other = key
	other.MachineUID = "new-machine"
	if key.name("create") == other.name("create") {
		t.Fatal("Machine replacement reused create decision")
	}
	provider.UID = "new-provider"
	if _, err := journal.storage(t.Context(), key); err == nil {
		t.Fatal("accepted replacement provider")
	}
}
