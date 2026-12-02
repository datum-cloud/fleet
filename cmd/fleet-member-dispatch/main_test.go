package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	auth "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReviewAuthority(t *testing.T) {
	for _, test := range []struct {
		name, user               string
		decision, called, denied bool
	}{
		{"exact launch", "system:serviceaccount:workers:launch", true, true, false},
		{"revoked launch", "system:serviceaccount:workers:launch", false, true, true},
		{"unrelated namespace", "system:serviceaccount:workers-other:launch", true, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			review := auth.SubjectAccessReview{TypeMeta: metav1.TypeMeta{Kind: "SubjectAccessReview", APIVersion: "authorization.k8s.io/v1"}, Spec: auth.SubjectAccessReviewSpec{User: test.user, ResourceAttributes: &auth.ResourceAttributes{Resource: "secrets"}}, Status: auth.SubjectAccessReviewStatus{Allowed: true}}
			data, err := json.Marshal(review)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest("POST", "/review", bytes.NewReader(data))
			out := httptest.NewRecorder()
			called := false
			reviewHandler("workers", func(context.Context, auth.SubjectAccessReviewSpec) bool { called = true; return test.decision })(out, request)
			var result auth.SubjectAccessReview
			if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if called != test.called || result.Status.Denied != test.denied || result.Status.Allowed != (called && test.decision) {
				t.Fatalf("unexpected decision: %+v", result.Status)
			}
		})
	}
}
