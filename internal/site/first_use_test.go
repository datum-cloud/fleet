package site

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestFirstUse(t *testing.T) {
	for _, scenario := range []string{"success and replay", "missing attestation", "wrong device", "different target", "stale custody", "occupied", "prior operation", "prior allocation", "missing ledger", "ledger collision", "old directory", "journal collision", "status failure", "changed after create"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ledger, root := t.TempDir(), t.TempDir()
			must(os.Chmod(ledger, 0700))
			must(os.Chmod(root, 0700))
			entry := MemberEnrollment{Binding: MemberBinding{Device: testDevice, UID: "uid", Project: "provider", Cell: "cell-a"}, Target: redfish.Target{Device: testDevice, Endpoint: "https://192.0.2.1:443", SystemUUID: testUUID, SystemID: "System.1"}, CredentialNamespace: "credentials", CredentialUID: "secret", Pin: strings.Repeat("a", 64), FirstUse: FirstUse{ExclusiveIdleFirstUse: true, Evidence: "synthetic owner record", DeviceRevision: "2", CustodyUID: "custody", CustodyRevision: "3"}}
			api := &journalAPI{}
			asset := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default", UID: "uid", ResourceVersion: "2"}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: entry.Target.Endpoint}, Identity: inventory.DeviceIdentity{SystemUUID: testUUID}}}
			held := &ops.DeviceCustody{ObjectMeta: *asset.ObjectMeta.DeepCopy(), Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: asset.Name}, State: ops.CustodyUnverified, Holder: ops.Holder{Type: ops.HolderNone}}}
			held.UID = "custody"
			held.ResourceVersion = "3"
			held.Labels = map[string]string{ops.LabelDeviceUID: "uid"}
			objects := []client.Object{asset, held}
			entries := []MemberEnrollment{}
			switch scenario {
			case "missing attestation":
				entry.FirstUse.ExclusiveIdleFirstUse = false
			case "wrong device":
				asset.UID = "other"
			case "different target":
				asset.Spec.Identity.SystemUUID = "other"
			case "stale custody":
				held.ResourceVersion = "4"
			case "occupied":
				held.Spec.Holder.Type = ops.HolderAllocation
			case "prior operation":
				objects = append(objects, &ops.DeviceRecovery{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "old", Labels: held.Labels}})
			case "prior allocation":
				objects = append(objects, &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "old"}, Spec: metal.MachineAllocationSpec{DeviceRef: metal.AllocatedDeviceReference{Name: asset.Name}}})
			case "ledger collision":
				old := entry
				old.Binding.UID = "different"
				old.JournalUID = "other"
				entries = append(entries, old)
			case "old directory":
				must(os.MkdirAll((&directory{root: root}).deviceDir(testDevice), 0700))
			case "journal collision":
				_, err := initializeJournal(t.Context(), api, entry)
				must(err)
			case "status failure":
				api.failUpdate = func(*unstructured.Unstructured) bool { return true }
			}
			if scenario != "missing ledger" {
				must(writeAtomic(ledger, "confirmed.json", entries))
			}
			scheme := runtime.NewScheme()
			must(inventory.AddToScheme(scheme))
			must(ops.AddToScheme(scheme))
			must(metal.AddToScheme(scheme))
			fleet := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			if scenario == "changed after create" {
				api.beforeUpdate = func() { held.Spec.Fence++; must(fleet.Update(t.Context(), held)) }
			}
			bootstrap := func() error { return BootstrapJournalMember(t.Context(), api, fleet, ledger, root, entry) }
			err := bootstrap()
			if scenario == "success and replay" {
				must(err)
				selected, _, err := SelectJournalMember(t.Context(), api, ledger, root, "provider", "cell-a", testDevice)
				must(err)
				if selected.JournalUID != "original" || selected.FirstUse != entry.FirstUse {
					t.Fatal("incorrect retained decision")
				}
				if bootstrap() == nil || api.object.GetResourceVersion() != "2" {
					t.Fatal("accepted replay or changed journal")
				}
				return
			}
			if err == nil {
				t.Fatal("unexpected success")
			}
			if scenario != "missing ledger" {
				current, err := readLedger(ledger)
				must(err)
				if len(current) != len(entries) {
					t.Fatal("published failed decision")
				}
			}
			switch scenario {
			case "status failure", "changed after create", "journal collision":
				if api.object == nil {
					t.Fatal("missing journal")
				}
				revision := api.object.GetResourceVersion()
				if bootstrap() == nil || api.object.GetResourceVersion() != revision {
					t.Fatal("adopted incomplete or existing journal")
				}
				if _, err := os.Stat(filepath.Join(ledger, "first-use-pending.json")); err != nil {
					t.Fatal(err)
				}
			default:
				if api.object != nil {
					t.Fatal("unexpected journal creation")
				}
			}
		})
	}
}
