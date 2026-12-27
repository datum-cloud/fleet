package registration

import (
	"context"
	"testing"

	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
)

// TestReservingCapacityAgainstAnAPIServer runs the reservation rule through
// the packaged webhook, the CRD's defaults and real SubjectAccessReviews: an
// ordinary capacity writer keeps every other edit and is refused a
// reservation, and the same caller is admitted once the reserve verb is
// granted.
func TestReservingCapacityAgainstAnAPIServer(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Capacity reserved before the rule existed.
	before := api.registration(api.device("before", "default", "before-serial", "a1111111-1111-1111-1111-111111111111"))
	reservedFor("consumer-example")(before)
	must(api.admin.Create(ctx, before))
	api.installHandler(&Handler{Projects: []string{"datum-cloud"}, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "datum-cloud", UID: "project-1"}, Client: api.admin}, nil
	}, Authorize: Authorize, Projectors: []string{"capacity-projector"}})

	role := &rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: "capacity-writer", Namespace: "default"}, Rules: []rbac.PolicyRule{
		{APIGroups: []string{"metal.datumapis.com"}, Resources: []string{"machinecapacities"}, Verbs: []string{"get", "list", "create", "update", "patch", "delete"}},
		{APIGroups: []string{"fleet.datumapis.com"}, Resources: []string{"devices", "deviceclaims"}, Verbs: []string{"get"}},
	}}
	must(api.admin.Create(ctx, role))
	must(api.admin.Create(ctx, &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: role.Namespace}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name}, Subjects: []rbac.Subject{{Kind: "User", Name: "writer"}}}))
	writer := api.actor("writer")

	patch := func(name, body string) error {
		return writer.Patch(ctx, &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}, client.RawPatch(types.MergePatchType, []byte(body)))
	}
	const (
		permission = "current reserve permission on machinecapacities is required"
		reserve    = `{"spec":{"reservedFor":{"apiGroup":"resourcemanager.miloapis.com","kind":"Project","name":"consumer-other"},"reservationReleasePolicy":"Retain"}}`
		reclaim    = `{"spec":{"reservationReleasePolicy":"Reclaim"}}`
		release    = `{"spec":{"reservedFor":null,"reservationReleasePolicy":"Reclaim"}}`
		location   = `{"spec":{"locationRef":{"name":"example-location"}}}`
	)
	registered := api.registration(api.device("after", "default", "after-serial", "b1111111-1111-1111-1111-111111111111"))
	reserved := registered.DeepCopyObject().(*metal.MachineCapacity)
	reservedFor("consumer-example")(reserved)
	api.eventually("the writer's grant", func() bool {
		return writer.Get(ctx, client.ObjectKeyFromObject(before), &metal.MachineCapacity{}) == nil
	})
	requireDenied(t, writer.Create(ctx, reserved), permission)
	// The CRD defaults the release policy to Retain, which is not a
	// reservation.
	must(writer.Create(ctx, registered))
	for _, name := range []string{registered.Name, before.Name} {
		requireDenied(t, patch(name, reserve), permission)
		requireDenied(t, patch(name, reclaim), permission)
		requireDenied(t, patch(name, release), permission)
		must(patch(name, location))
	}
	var stored metal.MachineCapacity
	must(api.admin.Get(ctx, client.ObjectKeyFromObject(before), &stored))
	if stored.Spec.ReservedFor == nil || stored.Spec.ReservedFor.Name != "consumer-example" || stored.Spec.ReclaimsOnReservationRelease() {
		t.Fatalf("the reservation changed: %+v", stored.Spec)
	}

	must(api.admin.Get(ctx, client.ObjectKeyFromObject(role), role))
	role.Rules = append(role.Rules, rbac.PolicyRule{APIGroups: []string{"metal.datumapis.com"}, Resources: []string{"machinecapacities"}, Verbs: []string{"reserve"}})
	must(api.admin.Update(ctx, role))
	api.eventually("the reserve grant", func() bool {
		err := patch(before.Name, reserve)
		if err != nil && !apierrors.IsForbidden(err) {
			t.Fatal(err)
		}
		return err == nil
	})
	must(patch(before.Name, reclaim))
	must(patch(before.Name, release))
}
