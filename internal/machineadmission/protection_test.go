package machineadmission

import (
	"context"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestProtectorAdmitsOnlyTheRemover(t *testing.T) {
	const marked = `{"metadata":{"finalizers":["fleet.datumapis.com/machine-protection"]}}`
	const unmarked = `{"metadata":{}}`
	for name, test := range map[string]struct {
		remover, user, old, new string
		allowed                 bool
	}{
		"the remover":                  {remover: "manager-example", user: "manager-example", old: marked, new: unmarked, allowed: true},
		"a customer":                   {remover: "manager-example", user: "customer-example", old: marked, new: unmarked},
		"no remover configured":        {user: "manager-example", old: marked, new: unmarked},
		"an anonymous caller":          {old: marked, new: unmarked},
		"a differently cased key":      {remover: "manager-example", user: "customer-example", old: marked, new: `{"metadata":{"Finalizers":["fleet.datumapis.com/machine-protection"]}}`},
		"the finalizer is kept":        {user: "customer-example", old: marked, new: marked, allowed: true},
		"there was no finalizer":       {user: "customer-example", old: unmarked, new: unmarked, allowed: true},
		"an undecodable object":        {remover: "manager-example", user: "manager-example", old: marked, new: `[`},
		"an undecodable stored object": {remover: "manager-example", user: "manager-example", old: `[`, new: unmarked},
	} {
		t.Run(name, func(t *testing.T) {
			response := (&Protector{Remover: test.remover}).Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Resource:  metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: "machines"},
				Operation: admissionv1.Update, UserInfo: authenticationv1.UserInfo{Username: test.user},
				Object: runtime.RawExtension{Raw: []byte(test.new)}, OldObject: runtime.RawExtension{Raw: []byte(test.old)},
			}})
			if response.Allowed != test.allowed {
				t.Fatalf("allowed = %v: %+v", response.Allowed, response.Result)
			}
		})
	}
}
