package site

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/redfish"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDiscoveredFirstUse(t *testing.T) {
	for _, scenario := range []string{"two devices", "absent", "ambiguous", "pin mismatch", "replacement after create"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			ledger, root := t.TempDir(), t.TempDir()
			must(os.Chmod(ledger, 0700))
			must(os.Chmod(root, 0700))
			must(writeAtomic(ledger, "confirmed.json", []MemberEnrollment{}))
			scheme := runtime.NewScheme()
			must(inventory.AddToScheme(scheme))
			must(ops.AddToScheme(scheme))
			must(metal.AddToScheme(scheme))
			must(corev1.AddToScheme(scheme))
			var records, secrets []client.Object
			var decisions []MemberEnrollment
			names := []string{"orchid", "violet"}
			for index, name := range names {
				assetName := fmt.Sprintf("asset-%d", index)
				device := "default/" + assetName
				uid := "device-" + assetName
				entry := MemberEnrollment{Binding: MemberBinding{Project: "provider", Cell: "cell-a", Device: device, UID: uid}, Target: redfish.Target{Device: device, Endpoint: fmt.Sprintf("https://192.0.2.%d:443", index+1), SystemID: "System.1", SystemUUID: fmt.Sprintf("00000000-0000-4000-8000-%012d", index+1)}, Pin: strings.Repeat([]string{"a", "b"}[index], 64), FirstUse: FirstUse{ExclusiveIdleFirstUse: true, Evidence: "synthetic owner record", DeviceRevision: "2", CustodyUID: "custody-" + assetName, CustodyRevision: "3"}}
				decisions = append(decisions, entry)
				records = append(records, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: assetName, UID: types.UID(uid), ResourceVersion: "2"}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: entry.Target.Endpoint}, Identity: inventory.DeviceIdentity{SystemUUID: entry.Target.SystemUUID}}}, &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: assetName, UID: types.UID(entry.FirstUse.CustodyUID), ResourceVersion: "3", Labels: map[string]string{ops.LabelDeviceUID: uid}}, Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: assetName}, State: ops.CustodyUnverified, Holder: ops.Holder{Type: ops.HolderNone}}})
				secret := credentialSecret(name, "provider", assetName, map[string]string{bmcdiscovery.UsernameKey: "synthetic", bmcdiscovery.PasswordKey: "identical-test-password", bmcdiscovery.PinKey: entry.Pin})
				if index == 0 {
					switch scenario {
					case "absent":
						secret.Namespace = "other"
					case "ambiguous":
						duplicate := secret.DeepCopy()
						duplicate.Name = "another"
						duplicate.UID = "another-uid"
						secrets = append(secrets, duplicate)
					case "pin mismatch":
						secret.Data[bmcdiscovery.PinKey] = []byte(strings.Repeat("c", 64))
					}
				}
				secrets = append(secrets, secret)
			}
			fleet := fake.NewClientBuilder().WithScheme(scheme).WithObjects(records...).Build()
			credentials := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secrets...).Build()
			for index, entry := range decisions {
				api := &journalAPI{}
				if scenario == "replacement after create" {
					api.beforeUpdate = func() {
						old := secrets[0].(*corev1.Secret)
						must(credentials.Delete(ctx, old))
						replacement := old.DeepCopy()
						replacement.UID = "replacement"
						replacement.ResourceVersion = ""
						must(credentials.Create(ctx, replacement))
					}
				}
				err := BootstrapDiscoveredMember(ctx, api, fleet, credentials, "fleet-site", ledger, root, entry)
				if scenario != "two devices" {
					if err == nil {
						t.Fatal("accepted invalid binding")
					}
					entries, err := readLedger(ledger)
					must(err)
					if len(entries) != 0 || (api.object != nil) != (scenario == "replacement after create") {
						t.Fatal("unexpected publication or journal")
					}
					return
				}
				must(err)
				selected, _, err := SelectJournalMember(ctx, api, ledger, root, "provider", "cell-a", entry.Binding.Device)
				must(err)
				if selected.CredentialNamespace != "fleet-site" || selected.CredentialName != names[index] || selected.CredentialUID != "uid-"+names[index] || selected.Pin != entry.Pin {
					t.Fatal("wrong retained selection")
				}
				reads := 0
				worker := interceptor.NewClient(credentials, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if key != (client.ObjectKey{Namespace: "fleet-site", Name: names[index]}) {
						t.Fatal("worker read another Secret")
					}
					return c.Get(ctx, key, obj, opts...)
				}, List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					t.Fatal("worker listed Secrets")
					return nil
				}})
				access := SecretCredentials{Reader: worker, Approved: &selected, Namespace: "fleet-site", Project: "provider"}
				cred, found, err := access.Lookup(ctx, entry.Binding.Device)
				must(err)
				if !found || cred.Pin != entry.Pin || cred.Password != "identical-test-password" {
					t.Fatal("incorrect bound credential")
				}
				if _, found, err := access.Lookup(ctx, decisions[1-index].Binding.Device); err == nil || found || reads != 1 {
					t.Fatal("cross-device read")
				}
				old := secrets[index].(*corev1.Secret)
				must(credentials.Delete(ctx, old))
				replacement := old.DeepCopy()
				replacement.UID = "new-" + old.UID
				replacement.ResourceVersion = ""
				must(credentials.Create(ctx, replacement))
				if _, found, err := access.Lookup(ctx, entry.Binding.Device); err == nil || found {
					t.Fatal("worker accepted replacement")
				}
			}
		})
	}
}
