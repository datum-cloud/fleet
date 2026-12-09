package registration

import (
	"context"
	"testing"

	"go.datum.net/fleet/internal/allocation"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	services "go.miloapis.com/service-catalog/api/v1alpha1"
	authentication "k8s.io/api/authentication/v1"
	authorization "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReviewMachineBindUsesAuthenticatedCreator(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := services.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	actor := authentication.UserInfo{Username: "customer", UID: "caller", Groups: []string{"users"}, Extra: map[string]authentication.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"trial"}}}
	var reviews int
	var deny bool
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(currentMetal()).WithInterceptorFuncs(interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
		review := obj.(*authorization.SubjectAccessReview)
		if review.Spec.User != actor.Username || review.Spec.UID != actor.UID || len(review.Spec.Groups) != 1 || review.Spec.Groups[0] != "users" || review.Spec.Extra[iam.ParentNameExtraKey][0] != "trial" {
			t.Fatalf("wrong review: %+v", review.Spec)
		}
		reviews++
		review.Status.Allowed = !deny
		return nil
	}}).Build()
	project := Project{Identity: controller.ProjectIdentity{RouteName: "trial", UID: "project", AuthorityID: "milo"}, Client: api}
	machine := &metal.Machine{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "customer", UID: "machine", Finalizers: []string{allocation.MachineFinalizer}}, Spec: metal.MachineSpec{Creator: &metal.MachineCreator{Username: "customer", UID: "caller"}, MachineClassRef: metal.LocalReference{Name: "class"}, MachineProfileRef: metal.LocalReference{Name: "profile"}, LocationRef: metal.LocalReference{Name: "west"}}}
	if err := ReviewMachineBind(t.Context(), project, actor, machine, currentMetal().UID); err != nil || reviews != 3 {
		t.Fatalf("reviews=%d, err=%v", reviews, err)
	}
	if err := ReviewMachineBind(t.Context(), project, actor, machine, "old-entitlement"); err == nil {
		t.Fatal("accepted replacement entitlement")
	}
	deny = true
	if err := ReviewMachineBind(t.Context(), project, actor, machine, currentMetal().UID); err == nil {
		t.Fatal("ignored current permission denial")
	}
	reviews = 0
	actor.UID = "replacement"
	if err := ReviewMachineBind(t.Context(), project, actor, machine, currentMetal().UID); err == nil || reviews != 0 {
		t.Fatal("attempted to authorize another lifetime of the caller")
	}
}
