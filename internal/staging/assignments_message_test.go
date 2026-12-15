package staging

import (
	"testing"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// The provider staff UI lists the profiles an assignment names that its
// offering does not support by parsing this message
// (ui/provider/src/lib/offerings.ts, unsupportedProfiles). Changing the
// wording breaks that reading, so it is pinned here.
func TestAssignmentProfileNotOfferedMessageListsProfiles(t *testing.T) {
	provider := providerCatalog(t, assigned("partly", "standard", consumerA.RouteName, []string{"gpu", "small", "storage"}))
	a, aClient := engaged(t, consumerA, &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "small", UID: "customer-small"}})
	publishFor(t, provider, aClient, consumerA)

	partly := reconcileAssignment(t, provider, lookup{"consumer-a": a}, "partly")
	accepted := apiMeta.FindStatusCondition(partly.Status.Conditions, providerv1.ConditionAccepted)
	want := "The offering does not support: gpu, storage. Those profiles grant nothing."
	if accepted == nil || accepted.Reason != "ProfileNotOffered" || accepted.Message != want {
		t.Fatalf("Accepted = %#v, want ProfileNotOffered %q", accepted, want)
	}
}
