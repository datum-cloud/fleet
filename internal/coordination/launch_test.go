package coordination

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	auth "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestLaunchCredentialLifetime(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	now := time.Now().UTC()
	ledger := t.TempDir()
	must(os.WriteFile(filepath.Join(ledger, "owner.lock"), nil, 0600))
	api := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{Resource: Kind + "List"})
	cell := Cell{API: api, Namespace: "coordination", Name: "site-a", Now: func() time.Time { return now }}
	entries := []site.MemberEnrollment{}
	objects := []*unstructured.Unstructured{}
	publish := func(entries []site.MemberEnrollment) {
		value, err := json.Marshal(entries)
		must(err)
		must(os.WriteFile(filepath.Join(ledger, "confirmed.json"), value, 0600))
	}
	for index := 1; index <= 2; index++ {
		device := fmt.Sprintf("assets/server-%d", index)
		uid := fmt.Sprintf("device-%d", index)
		entry := site.MemberEnrollment{Binding: site.MemberBinding{Project: "project", Cell: cell.Name, Device: device, UID: uid}, Target: redfish.Target{Device: device, Endpoint: fmt.Sprintf("https://192.0.2.%d:443", index), SystemID: "System.1", SystemUUID: fmt.Sprintf("00000000-0000-4000-8000-%012d", index)}, Pin: strings.Repeat("a", 64), JournalSHA256: strings.Repeat("b", 64), CredentialUID: "secret-" + uid, CredentialNamespace: "vault"}
		entry.JournalUID = "journal-" + uid
		if index == 1 {
			entry.CredentialName = fmt.Sprintf("vault-entry-%d", index)
		}
		entries = append(entries, entry)
		assignment := site.Assignment{Device: device, Fence: 5, AdmittedAt: now, Deadline: now.Add(time.Hour), Inputs: json.RawMessage(`{}`), InputDigest: "sha256:" + Digest("{}"), Operation: ops.OperationReference{Kind: "DeviceCommissioning", Name: "op"}, Snapshot: ops.DeviceSnapshot{BMCEndpoint: entry.Target.Endpoint, SystemUUID: entry.Target.SystemUUID, BMCPublicKeySHA256: entry.Pin, Extra: map[string]string{custody.PhysicalRouteKey: "route", custody.PhysicalDeviceUIDKey: uid, custody.PhysicalOperationUIDKey: "op-" + uid, custody.PhysicalCustodyUIDKey: "custody-" + uid}}}
		value, err := json.Marshal(assignment)
		must(err)
		obj := newObject(cell.Namespace, AssignmentName(assignment), RoleAssignment, Spec{Cell: cell.Name, Device: device, AssignmentJSON: string(value)})
		obj.SetUID(types.UID("handoff-" + uid))
		_, err = cell.api().Create(ctx, obj, metav1.CreateOptions{})
		must(err)
		objects = append(objects, obj)
	}
	publish(entries)
	desired, err := cell.DesiredLaunches(ctx, ledger, "project")
	must(err)
	if len(desired) != 2 {
		t.Fatalf("wanted two launch intents, got %d", len(desired))
	}
	pods := api.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace("workers")
	requests := []auth.SubjectAccessReviewSpec{}
	allow := func(request auth.SubjectAccessReviewSpec) bool {
		return cell.AllowsCredential(ctx, ledger, "project", "workers", request)
	}
	for index, obj := range objects {
		launch, err := cell.CurrentLaunch(ctx, ledger, "project", obj.GetName())
		must(err)
		expectedName := entries[index].CredentialName
		if expectedName == "" {
			expectedName = site.CredentialSecretName(entries[index].Binding.Device)
		}
		if launch.CredentialName != expectedName {
			t.Fatal("not the retained Secret name")
		}
		pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{"serviceAccountName": launch.Account}, "status": map[string]any{"phase": "Running"}}}
		pod.SetNamespace("workers")
		pod.SetName(obj.GetName())
		pod.SetUID(types.UID("pod-" + obj.GetName()))
		_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
		must(err)
		request := auth.SubjectAccessReviewSpec{User: "system:serviceaccount:workers:" + launch.Account, Extra: map[string]auth.ExtraValue{"authentication.kubernetes.io/pod-name": {pod.GetName()}, "authentication.kubernetes.io/pod-uid": {string(pod.GetUID())}}, ResourceAttributes: &auth.ResourceAttributes{Namespace: launch.CredentialNamespace, Resource: "secrets", Verb: "get", Name: launch.CredentialName}}
		if !allow(request) {
			t.Fatal("exact credential denied")
		}
		requests = append(requests, request)
	}
	first := requests[0]
	unpinned := append([]site.MemberEnrollment(nil), entries...)
	unpinned[0].JournalUID = ""
	publish(unpinned)
	remaining, err := cell.DesiredLaunches(ctx, ledger, "project")
	must(err)
	if len(remaining) != 1 || remaining[0].UID != string(objects[1].GetUID()) {
		t.Fatal("discovery did not exclude only the unpinned enrollment")
	}
	if _, err := cell.CurrentLaunch(ctx, ledger, "project", objects[0].GetName()); err != ErrNotDelivered || allow(first) {
		t.Fatalf("unpinned enrollment permitted launch or credential access: %v", err)
	}
	publish(entries)
	derived := first.DeepCopy()
	derived.ResourceAttributes.Name = site.CredentialSecretName(entries[0].Binding.Device)
	if allow(*derived) {
		t.Fatal("authorized derived-name fallback")
	}
	other := *requests[1].ResourceAttributes
	wrong := first.DeepCopy()
	wrong.ResourceAttributes = &other
	if allow(*wrong) {
		t.Fatal("cross-device credential")
	}
	wrong = first.DeepCopy()
	wrong.ResourceAttributes.Verb = "list"
	if allow(*wrong) {
		t.Fatal("collection grant")
	}
	wrong = first.DeepCopy()
	wrong.Extra = nil
	if allow(*wrong) {
		t.Fatal("unbound token")
	}
	update := func(obj *unstructured.Unstructured) {
		_, err := cell.api().Update(ctx, obj, metav1.UpdateOptions{})
		must(err)
	}
	original := objects[0]
	for _, observation := range []map[string]any{{"result": map[string]any{}}, {"fence": map[string]any{"seen": int64(6)}}} {
		changed := original.DeepCopy()
		changed.Object["status"] = map[string]any{"observation": observation}
		update(changed)
		remaining, err := cell.DesiredLaunches(ctx, ledger, "project")
		must(err)
		if allow(first) || len(remaining) != 1 || remaining[0].UID != string(objects[1].GetUID()) {
			t.Fatal("finished or superseded assignment remained authorized")
		}
		update(original)
	}
	checkIndeterminate := func() {
		remaining, err := cell.DesiredLaunches(ctx, ledger, "project")
		if err == nil || remaining != nil || allow(first) {
			t.Fatal("indeterminate read yielded a snapshot or authorized a credential")
		}
	}
	must(os.Remove(filepath.Join(ledger, "confirmed.json")))
	checkIndeterminate()
	publish(entries)
	failedRead := true
	readError := fmt.Errorf("handoff read unavailable")
	api.PrependReactor("get", Resource.Resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
		if failedRead && action.(clienttesting.GetAction).GetName() == original.GetName() {
			return true, nil, readError
		}
		return false, nil, nil
	})
	checkIndeterminate()
	readError = apierrors.NewNotFound(Resource.GroupResource(), "")
	checkIndeterminate()
	failedRead = false
	publish(entries[1:])
	switched := false
	api.PrependReactor("get", Resource.Resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
		if !switched {
			publish(entries[:1])
			switched = true
		}
		return false, nil, nil
	})
	beforeSwitch, err := cell.DesiredLaunches(ctx, ledger, "project")
	must(err)
	if !switched || len(beforeSwitch) != 1 || beforeSwitch[0].UID != string(objects[1].GetUID()) {
		t.Fatal("scan lost the original enrollment snapshot")
	}
	afterSwitch, err := cell.DesiredLaunches(ctx, ledger, "project")
	must(err)
	if len(afterSwitch) != 1 || afterSwitch[0].UID != string(original.GetUID()) {
		t.Fatal("next scan missed new enrollment")
	}
	publish(entries)
	for _, change := range []func(*unstructured.Unstructured){func(obj *unstructured.Unstructured) { obj.SetUID("replacement") }, func(obj *unstructured.Unstructured) {
		spec := obj.Object["spec"].(map[string]any)
		spec["assignmentJSON"] = " " + spec["assignmentJSON"].(string)
	}, func(obj *unstructured.Unstructured) {
		labels := obj.GetLabels()
		labels[AnsweredLabel] = "true"
		obj.SetLabels(labels)
	}, func(obj *unstructured.Unstructured) { obj.SetDeletionTimestamp(&metav1.Time{Time: now}) }} {
		obj := original.DeepCopy()
		change(obj)
		update(obj)
		if allow(first) {
			t.Fatal("obsolete handoff retained grant")
		}
		update(original)
	}
	publish(entries[1:])
	if allow(first) || !allow(requests[1]) {
		t.Fatal("revocation crossed lifetimes")
	}
	changed := append([]site.MemberEnrollment(nil), entries...)
	changed[0].CredentialUID = "new-secret"
	publish(changed)
	if allow(first) {
		t.Fatal("rebound enrollment")
	}
	publish(entries)
	now = now.Add(time.Hour)
	if allow(first) {
		t.Fatal("expired grant")
	}
	now = now.Add(-time.Hour)
	must(pods.Delete(ctx, original.GetName(), metav1.DeleteOptions{}))
	if allow(first) {
		t.Fatal("deleted pod retained grant")
	}
	for _, action := range api.Actions() {
		if action.GetResource().Resource == "secrets" {
			t.Fatal("issuer accessed a Secret")
		}
	}
}
