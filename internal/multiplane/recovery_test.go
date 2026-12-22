package multiplane

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"go.datum.net/fleet/internal/allocation"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
)

// TestLabRecoveryReadsTheMachineLive keeps the lab recoverer's Machine read
// to the manager's rule: a release was asked for only when the project's
// Machine is gone, deleting or another incarnation, and a project the lab
// does not know, or knows as another incarnation, decides nothing.
func TestLabRecoveryReadsTheMachineLive(t *testing.T) {
	live := &fleet.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "allocation", UID: "machine-1"}}
	deleting := &fleet.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "deleting", UID: "machine-2",
		DeletionTimestamp: &metav1.Time{Time: time.Now()}, Finalizers: []string{allocation.MachineFinalizer}}}
	api := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(live, deleting).Build()
	r := &Runner{Consumers: [2]Project{{API: api, Identity: controller.ProjectIdentity{RouteName: "consumer-a", UID: "project-a"}}}}
	owner := func(name string, uid string) allocation.Machine {
		return allocation.Machine{Consumer: tenancy.Project("consumer-a"), ConsumerUID: "project-a", Namespace: Namespace, Name: name, UID: types.UID(uid)}
	}
	for name, test := range map[string]struct {
		owner     allocation.Machine
		requested bool
		fails     bool
	}{
		"a live Machine asked for nothing":       {owner: owner("allocation", "machine-1")},
		"a gone Machine asked for its release":   {owner: owner("gone", "machine-3"), requested: true},
		"a deleting Machine asked for it":        {owner: owner("deleting", "machine-2"), requested: true},
		"another incarnation asked for it":       {owner: owner("allocation", "machine-0"), requested: true},
		"another project incarnation cannot say": {owner: allocation.Machine{Consumer: tenancy.Project("consumer-a"), ConsumerUID: "project-old", Namespace: Namespace, Name: "allocation", UID: "machine-1"}, fails: true},
		"an unknown project cannot say":          {owner: allocation.Machine{Consumer: tenancy.Project("project-z"), ConsumerUID: "project-z", Namespace: Namespace, Name: "allocation"}, fails: true},
	} {
		requested, err := r.machineReleased(context.Background(), test.owner)
		if (err != nil) != test.fails || requested != test.requested {
			t.Errorf("%s: requested %v, error %v", name, requested, err)
		}
	}
}
