package custody

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// failedUnchanged runs a disk wipe that fails with the proof that its
// installer's configuration was never handed out, and returns its status as
// the API server stores it, and the window the status evidence kept.
func (e *env) failedUnchanged(n int, name string) (*ops.OperationStatus, *ops.BootWindowEvidence) {
	e.t.Helper()
	device := e.wipeDevice(name, uid(n), strings.Repeat("0", 60)+name[len(name)-4:])
	spec := diskWipeSpec(device)
	operation := e.diskWipe(spec)
	e.settle(device.Name)
	data, err := json.Marshal(ops.DiskWipeEvidence{Requester: spec.Creator, Window: &ops.BootWindowEvidence{Opened: true, Closed: true}})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.result(device.Name, ops.PhaseFailed, string(data)); err != nil {
		e.t.Fatal(err)
	}
	e.settle(device.Name)
	status := e.requirePhase(operation, ops.PhaseFailed, "")
	if status.Outcome == nil || status.Outcome.DiskEffect != ops.DiskUnchanged || status.Outcome.DiskProof != ops.ProofInstallerConfigNeverTaken {
		e.t.Fatalf("outcome = %+v", status.Outcome)
	}
	var evidence ops.DiskWipeEvidence
	if status.Evidence == nil || json.Unmarshal(status.Evidence.Raw, &evidence) != nil || evidence.Requester != spec.Creator {
		e.t.Fatalf("evidence = %+v", status.Evidence)
	}
	return &status, evidence.Window
}

// The API server drops a field that the kind's schema does not declare. The
// status of a failed disk wipe keeps the window its outcome rests on.
func TestAFailedDiskWipesWindowIsStored(t *testing.T) {
	e := startEnv(t)
	if status, window := e.failedUnchanged(1701, "server-window-1701"); window == nil || !window.Opened || !window.Closed || window.ConfigHandedOut {
		t.Fatalf("the stored evidence is %s", status.Evidence.Raw)
	}
}

// A cluster whose schema is from before the field drops the window from the
// wipe's status. Nothing else changes: the outcome is decided from custody's
// own copy, so it still says that the disks are unchanged and why, and the
// coordinator does not write the status again.
func TestAnEarlierSchemaKeepsADiskWipesOutcome(t *testing.T) {
	e := startEnv(t)
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	if err := e.admin.Get(e.ctx, types.NamespacedName{Name: "devicediskwipes.fleet.datumapis.com"}, crd); err != nil {
		t.Fatal(err)
	}
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil {
		t.Fatal(err)
	}
	evidence := []string{"schema", "openAPIV3Schema", "properties", "status", "properties", "evidence", "properties"}
	version := versions[0].(map[string]any)
	if _, declared, err := unstructured.NestedMap(version, append(evidence, "window")...); err != nil || !declared {
		t.Fatalf("the schema declares no window: %v", err)
	}
	unstructured.RemoveNestedField(version, append(evidence, "window")...)
	if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Update(e.ctx, crd); err != nil {
		t.Fatal(err)
	}
	// The API server takes a moment to serve the changed schema.
	probe := e.diskWipe(diskWipeSpec(e.wipeDevice("server-window-1702", uid(1702), strings.Repeat("0", 60)+"1702")))
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(probe), probe); err != nil {
			t.Fatal(err)
		}
		probe.Status.Phase, probe.Status.Evidence = ops.PhasePending, &runtime.RawExtension{Raw: []byte(`{"window":{"opened":true}}`)}
		if err := e.admin.Status().Update(e.ctx, probe, client.DryRunAll); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(probe.Status.Evidence.Raw), "window") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the API server still serves the schema with the window")
		}
	}
	status, window := e.failedUnchanged(1703, "server-window-1703")
	if window != nil {
		t.Fatalf("the stored evidence is %s", status.Evidence.Raw)
	}
}
