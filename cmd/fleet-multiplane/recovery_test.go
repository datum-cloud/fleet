package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

func TestMemberWorkerResolveWithoutHardwareConfig(t *testing.T) {
	oldProfile := memberProfile
	memberProfile = "commissioning"
	t.Cleanup(func() { memberProfile = oldProfile })
	t.Setenv("FLEET_SITE_PROVIDER", "redfish")
	for _, key := range []string{"FLEET_REDFISH_ENROLLMENT", "FLEET_SITE_CREDENTIALS_NAMESPACE", "FLEET_RECEIPT_ORIGIN", "FLEET_RECEIPT_PKI", "FLEET_BOOT_EVIDENCE"} {
		t.Setenv(key, "")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	binding := site.MemberBinding{Device: "provider/asset", UID: "asset-id", Cell: "cell-example", Project: "provider"}
	root := t.TempDir()
	must(os.Chmod(root, 0700))
	sum := sha256.Sum256([]byte(binding.Device))
	dir := filepath.Join(root, "devices", fmt.Sprintf("%x", sum[:16]))
	must(os.MkdirAll(dir, 0700))
	seed, err := json.Marshal(map[string]any{"device": binding.Device, "memberBinding": binding, "fence": 2, "stopped": 1})
	must(err)
	must(os.WriteFile(filepath.Join(dir, "state.json"), seed, 0600))
	spec := ops.DeviceRecoverySpec{OperationEnvelope: ops.OperationEnvelope{DeviceRef: ops.DeviceReference{Name: "asset"}, Creator: ops.Creator{Username: "operator", UID: "operator-id"}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "verify imported asset"}}}, Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}, Evidence: ops.RecoveryEvidence{ObservedAt: metav1.Now(), Summary: "synthetic inspection"}}
	inputs, err := json.Marshal(spec)
	must(err)
	digest, err := custody.SpecDigest(spec)
	must(err)
	now := time.Now().UTC()
	assignment := site.Assignment{Device: binding.Device, Operation: ops.OperationReference{Kind: "DeviceRecovery", Name: "resolve-example"}, AdmittedAt: now, Deadline: now.Add(time.Hour), Fence: 3, Inputs: inputs, InputDigest: digest, Snapshot: ops.DeviceSnapshot{Extra: map[string]string{custody.PhysicalDeviceUIDKey: binding.UID, custody.PhysicalOperationUIDKey: "operation-id", custody.PhysicalCustodyUIDKey: "custody-id", custody.PhysicalRouteKey: "route-example"}}}
	ctx := t.Context()
	runWorker := func(ctx context.Context, assignment site.Assignment) error {
		t.Helper()
		store, err := site.OpenRetainedStore(root, binding)
		must(err)
		api := fake.NewSimpleDynamicClient(runtime.NewScheme())
		hub := coordination.Hub{API: api, Namespace: coordinationNamespace, Cell: binding.Cell}
		must(hub.Deliver(ctx, assignment, nil))
		name := coordination.AssignmentName(assignment)
		cell := coordination.Cell{API: api, Namespace: coordinationNamespace, Name: binding.Cell, Member: &binding, MemberHandoff: name}
		api.ClearActions()
		err = runSiteWorker(ctx, nil, &cell, name, store)
		if actions := api.Actions(); len(actions) != 1 || !actions[0].Matches("get", coordination.Resource.Resource) {
			t.Fatalf("unexpected worker API actions: %v", actions)
		}
		return err
	}
	checkProof := func(seen, stopped int64, digest string) {
		t.Helper()
		store, err := site.OpenRetainedStore(root, binding)
		must(err)
		report, err := store.PeekFence(binding.Device)
		must(err)
		if report.Seen != seen || report.Stopped != stopped || report.RecoveryDigest != digest {
			t.Fatalf("incorrect retained fence: %+v", report)
		}
		journal, err := store.Journal(binding.Device)
		must(err)
		_, found, err := site.NewResults(store).Get(binding.Device, assignment.Operation, assignment.Fence)
		must(err)
		if len(journal) != 0 || found {
			t.Fatal("recovery produced provider steps or an operation result")
		}
	}
	wrong := assignment
	wrong.InputDigest = "wrong-digest"
	if err := runWorker(ctx, wrong); !errors.Is(err, coordination.ErrNotDelivered) {
		t.Fatalf("altered Resolve inputs: %v", err)
	}
	checkProof(2, 1, "")
	older, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_CREATE|os.O_RDWR, 0600)
	must(err)
	defer older.Close()
	must(unix.Flock(int(older.Fd()), unix.LOCK_EX))
	wait, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	err = runWorker(wait, assignment)
	cancel()
	if err == nil {
		t.Fatal("reported a stop while an older worker held the lock")
	}
	checkProof(3, 1, "")
	must(unix.Flock(int(older.Fd()), unix.LOCK_UN))
	must(runWorker(ctx, assignment))
	must(runWorker(ctx, assignment))
	proof, err := assignment.Digest()
	must(err)
	checkProof(3, 3, proof)
	assignment.Snapshot.Extra[custody.PhysicalOperationUIDKey] = "replacement-id"
	if err := runWorker(ctx, assignment); err == nil {
		t.Fatal("reused stopped proof for a different operation UID")
	}
	checkProof(3, 3, proof)
}
