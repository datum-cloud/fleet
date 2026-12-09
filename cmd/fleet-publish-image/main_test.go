package main

import (
	"context"
	rmv1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestVerifyProjectPair(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := rmv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	root := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&rmv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "provider", UID: "p"}}, &rmv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "customer", UID: "c"}}).Build()
	provider, customer := project{"provider", "p"}, project{"customer", "c"}
	for _, test := range []struct {
		name               string
		provider, customer project
		valid              bool
	}{
		{"approved", provider, customer, true}, {"stale provider", project{"provider", "old"}, customer, false}, {"stale consumer", provider, project{"customer", "old"}, false}, {"same project", provider, provider, false}, {"missing customer", provider, project{"missing", "missing"}, false}, {"path instead of name", provider, project{"../customer", "c"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := verify(context.Background(), root, "authority", test.provider, test.customer); (err == nil) != test.valid {
				t.Fatalf("verify: %v", err)
			}
		})
	}
}
