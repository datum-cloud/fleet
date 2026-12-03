package coordination

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/testsupport/credentialauthority"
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
	credentialauthority.Publish(t, api, cell.Namespace, cell.Name, "", "", nil)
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
	t.Run("no legacy release in approval cell", func(t *testing.T) {
		maps := api.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(cell.Namespace)
		must(maps.Delete(ctx, "fleet-credential-authority", metav1.DeleteOptions{}))
		if allow(first) {
			t.Fatal("missing authority released legacy credential")
		}
		credentialauthority.Publish(t, api, cell.Namespace, cell.Name, "project", entries[0].Binding.Device, &ops.RunningHostBinding{BMCSecret: ops.PinnedSecretReference{Namespace: "vault", Name: "admin", UID: "bmc"}, SSHSecret: ops.PinnedSecretReference{Namespace: site.SSHNamespace, Name: "key", UID: "ssh"}})
		if allow(first) {
			t.Fatal("approval authority released legacy credential")
		}
		must(maps.Delete(ctx, "fleet-credential-authority", metav1.DeleteOptions{}))
		credentialauthority.Publish(t, api, cell.Namespace, cell.Name, "", "", nil)
	})
	t.Run("SSH intent and Pod scope", func(t *testing.T) {
		entry := entries[0]
		entry.SSH = site.SSHEnrollment{Endpoint: "192.0.2.20:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), Namespace: site.SSHNamespace, Name: "root-a", UID: "ssh-a", KeyFingerprint: "SHA256:" + strings.Repeat("A", 43)}
		publish([]site.MemberEnrollment{entry})
		defer publish(entries)
		assignment, _, err := cell.assignment(objects[0])
		must(err)
		assignment.Inputs = json.RawMessage(`{"deviceRef":{"name":"server-1"},"plan":{"content":{"burnIn":{"method":"RunningHostSSH"}}}}`)
		for _, kind := range []string{"DeviceRecovery", "DeviceInstallation", "DeviceWipe"} {
			other := assignment
			other.Operation.Kind = kind
			if runningHostAssignment(other) {
				t.Fatalf("SSH granted to %s", kind)
			}
		}
		other := assignment
		other.Inputs = json.RawMessage(`{"deviceRef":{"name":"server-1"},"plan":{"content":{"burnIn":{}}}}`)
		if runningHostAssignment(other) {
			t.Fatal("SSH granted for PXE assignment")
		}
		assignment.InputDigest = "sha256:" + Digest(string(assignment.Inputs))
		value, err := json.Marshal(assignment)
		must(err)
		obj := newObject(cell.Namespace, AssignmentName(assignment), RoleAssignment, Spec{Cell: cell.Name, Device: assignment.Device, AssignmentJSON: string(value)})
		obj.SetUID("ssh-handoff")
		original := objects[0]
		if original.GetName() == obj.GetName() {
			_, err = cell.api().Update(ctx, obj, metav1.UpdateOptions{})
			defer func() { _, err := cell.api().Update(ctx, original, metav1.UpdateOptions{}); must(err) }()
		} else {
			_, err = cell.api().Create(ctx, obj, metav1.CreateOptions{})
			defer func() { must(cell.api().Delete(ctx, obj.GetName(), metav1.DeleteOptions{})) }()
		}
		must(err)
		launch, err := cell.CurrentLaunch(ctx, ledger, "project", obj.GetName())
		must(err)
		args := []any{"site-worker", "--cell", cell.Name, "--handoff", obj.GetName(), "--launch-account", launch.Account}
		env := map[string]any{"name": "FLEET_BURNIN_METHOD", "value": ops.RunningHostSSH}
		container := map[string]any{"args": args, "env": []any{env}}
		pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{"serviceAccountName": launch.Account, "containers": []any{container}}, "status": map[string]any{"phase": "Running"}}}
		pod.SetName("ssh-worker")
		pod.SetNamespace("workers")
		pod.SetUID("pod-ssh")
		_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
		must(err)
		req := *first.DeepCopy()
		req.User = "system:serviceaccount:workers:" + launch.Account
		req.Extra["authentication.kubernetes.io/pod-name"] = auth.ExtraValue{pod.GetName()}
		req.Extra["authentication.kubernetes.io/pod-uid"] = auth.ExtraValue{string(pod.GetUID())}
		req.ResourceAttributes.Namespace = entry.SSH.Namespace
		req.ResourceAttributes.Name = entry.SSH.Name
		if allow(req) {
			t.Fatal("no journal")
		}
		binding := entry.RetainedBinding()
		digest, err := assignment.Digest()
		must(err)
		journal := &unstructured.Unstructured{Object: map[string]any{"apiVersion": site.JournalResource.GroupVersion().String(), "kind": "DeviceCommissioningJournal", "spec": map[string]any{"deviceUID": binding.UID}, "status": map[string]any{"device": binding.Device, "memberBinding": map[string]any{"device": binding.Device, "cell": binding.Cell, "providerProject": binding.Project, "deviceUID": binding.UID, "enrollmentID": binding.EnrollmentID}, "fence": assignment.Fence, "stopped": int64(0), "claim": "running", "finished": false, "journal": []any{map[string]any{"operation": assignment.Key(), "fence": assignment.Fence, "step": "ssh-burnin", "state": "Intended"}}, "identity": map[string]any{"kind": assignment.Operation.Kind, "name": assignment.Operation.Name, "operationUID": assignment.Snapshot.Extra[custody.PhysicalOperationUIDKey], "custodyUID": assignment.Snapshot.Extra[custody.PhysicalCustodyUIDKey], "assignmentDigest": digest, "inputDigest": assignment.InputDigest}}}}
		sum := Digest(binding.UID)
		journal.SetName("device-" + sum[:32] + "." + sum[32:])
		journal.SetNamespace(cell.Namespace)
		journal.SetUID(types.UID(entry.JournalUID))
		journal.SetResourceVersion("1")
		journals := api.Resource(site.JournalResource).Namespace(cell.Namespace)
		_, err = journals.Create(ctx, journal, metav1.CreateOptions{})
		must(err)
		if !allow(req) {
			t.Fatal("valid SSH grant denied")
		}
		t.Run("approval-bound handoff inspects exact history without granting", func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			bound := assignment
			bound.Snapshot.Extra = maps.Clone(assignment.Snapshot.Extra)
			bound.Fence++
			bound.Snapshot.Extra[custody.RunningHostAuthorityUIDKey] = "independent-approval-uid"
			bound.Snapshot.Extra[custody.RunningHostCellKey] = cell.Name
			bound.Snapshot.Extra[custody.RunningHostJournalUIDKey] = entry.JournalUID
			bound.Snapshot.Extra[custody.RunningHostJournalBindingKey] = binding.EnrollmentID
			hub := Hub{API: api, Namespace: cell.Namespace, Cell: cell.Name}
			must(hub.Deliver(ctx, bound, nil))
			name := AssignmentName(bound)
			handoff, err := cell.api().Get(ctx, name, metav1.GetOptions{})
			must(err)
			handoff.SetUID("bound-handoff")
			_, err = cell.api().Update(ctx, handoff, metav1.UpdateOptions{})
			must(err)
			defer func() {
				must(cell.api().Delete(ctx, name, metav1.DeleteOptions{}))
				_, err := journals.Update(ctx, journal, metav1.UpdateOptions{})
				must(err)
			}()
			worker := cell
			worker.KubernetesJournal = true
			root := t.TempDir()
			must(os.Chmod(root, 0700))
			if _, err := worker.SelectMember(ctx, name, "", root, "project", false); err == nil {
				t.Fatal("ignored active prior claim")
			}
			idle := journal.DeepCopy()
			status := idle.Object["status"].(map[string]any)
			status["fence"] = int64(0)
			status["journal"] = []any{}
			status["claim"] = ""
			delete(status, "identity")
			_, err = journals.Update(ctx, idle, metav1.UpdateOptions{})
			must(err)
			if _, err := worker.SelectMember(ctx, name, "", root, "project", false); err == nil {
				t.Fatal("selected idle journal without an issuer-authenticated launch")
			}
			if _, err := cell.CurrentLaunch(ctx, ledger, "project", name); err == nil {
				t.Fatal("legacy issuer accepted bound assignment")
			}
			replay := bound
			replay.Snapshot.Extra = maps.Clone(bound.Snapshot.Extra)
			replay.Snapshot.Extra[custody.RunningHostAuthorityUIDKey] = "replacement"
			if err := hub.Deliver(ctx, replay, nil); !errors.Is(err, ErrConflict) {
				t.Fatalf("changed redelivery: %v", err)
			}
			idle.SetUID("replacement-journal")
			_, err = journals.Update(ctx, idle, metav1.UpdateOptions{})
			must(err)
			fresh := cell
			fresh.KubernetesJournal = true
			if _, err := fresh.SelectMember(ctx, name, "", root, "project", false); err == nil {
				t.Fatal("selected replacement journal")
			}
		})
		t.Run("journal intent alone is not owner authority", func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			worker := cell
			worker.KubernetesJournal = true
			worker.LaunchAccount = launch.Account
			evidence := t.TempDir()
			must(os.Chmod(evidence, 0700))
			store, err := worker.SelectMember(ctx, obj.GetName(), ledger, evidence, "project", false)
			must(err)
			must(worker.CheckWorkerSSH(ctx, entry))
			must(os.Remove(filepath.Join(ledger, "confirmed.json")))
			defer publish([]site.MemberEnrollment{entry})
			if desired, err := cell.DesiredLaunches(ctx, ledger, "project"); err == nil || len(desired) != 0 {
				t.Fatal("dispatcher emitted launches without owner authority")
			}
			if _, err := cell.CurrentLaunch(ctx, ledger, "project", obj.GetName()); err == nil || allow(req) {
				t.Fatal("dispatcher authorized stale launch or credential")
			}
			fresh := cell
			fresh.KubernetesJournal = true
			if _, err := fresh.SelectMember(ctx, obj.GetName(), ledger, evidence, "project", false); err == nil {
				t.Fatal("worker selected from journal status alone")
			}
			if err := worker.CheckWorkerSSH(ctx, entry); err == nil {
				t.Fatal("selected worker retained SSH authority")
			}
			if err := worker.WorkWithRunner(ctx, obj.GetName(), store, func() (*site.Runner, error) {
				t.Fatal("configured executor after owner authority disappeared")
				return nil, nil
			}); err == nil {
				t.Fatal("accepted work after owner authority disappeared")
			}
		})
		args[0] = "site-observer"
		_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
		must(err)
		if allow(req) {
			t.Fatal("observer allowed")
		}
		args[0] = "site-worker"
		env["value"] = ""
		_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
		must(err)
		if allow(req) {
			t.Fatal("PXE worker allowed")
		}
		env["value"] = ops.RunningHostSSH
		_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
		must(err)
		publish(entries)
		if allow(req) {
			t.Fatal("revoked route allowed")
		}
		entry.SSH.Endpoint = "192.0.2.21:22"
		publish([]site.MemberEnrollment{entry})
		if allow(req) {
			t.Fatal("changed route allowed")
		}
		entry.SSH.Endpoint = "192.0.2.20:22"
		publish([]site.MemberEnrollment{entry})
		journal.SetUID("replacement")
		_, err = journals.Update(ctx, journal, metav1.UpdateOptions{})
		must(err)
		if allow(req) {
			t.Fatal("stale journal allowed")
		}
	})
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
