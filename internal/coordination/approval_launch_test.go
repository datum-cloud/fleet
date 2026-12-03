package coordination

import (
	"encoding/json"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/testsupport/credentialauthority"
	auth "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
	"time"
)

func TestApprovalIssuer(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	scheme := runtime.NewScheme()
	must(inventory.AddToScheme(scheme))
	must(ops.AddToScheme(scheme))
	provider := fake.NewClientBuilder().WithScheme(scheme).Build()
	memberAPI := client()
	cell := Cell{ApprovalBMCNamespace: "bmc", Name: "west", Namespace: "coordination", API: memberAPI, ApprovalProviders: map[string]kubeclient.Reader{"provider": provider}, Now: func() time.Time { return now }}
	binding := ops.RunningHostBinding{Cell: "west", DeviceName: "server", DeviceUID: "device", JournalUID: "journal", JournalBindingID: strings.Repeat("a", 64), BMCEndpoint: "https://192.0.2.1:443", BMCPin: strings.Repeat("b", 64), SystemID: "System.1", SystemUUID: "00000000-0000-4000-8000-000000000001", BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "admin", UID: "bmc-secret"}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A", SSHSecret: ops.PinnedSecretReference{Namespace: site.SSHNamespace, Name: "key", UID: "ssh-secret"}}
	device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "assets", UID: "device", Labels: map[string]string{"fleet.datumapis.com/burnin-target": "device"}}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: binding.BMCEndpoint}, Identity: inventory.DeviceIdentity{SystemUUID: binding.SystemUUID}}}
	plan := ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "burn", Namespace: "assets", UID: "plan", Generation: 1}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "author"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: ops.CommissioningPlanContent{BurnIn: ops.CommissioningBurnIn{Method: ops.RunningHostSSH}}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{Endpoint: binding.BMCEndpoint, PublicKeySHA256: binding.BMCPin}}
	operation, err := custody.NewCommissioning(&device, &plan, ops.Creator{Username: "operator"}, "synthetic")
	must(err)
	operation.Name = "commission"
	operation.UID = "operation"
	operation.Status.Phase = ops.PhaseAdmitted
	operation.Status.Admission = &ops.OperationAdmission{Fence: 2}
	digest, err := custody.SpecDigest(operation.Spec)
	must(err)
	active := ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceCommissioning", Name: operation.Name}, Fence: 2, Phase: ops.PhaseAdmitted, InputDigest: digest, AdmittedAt: metav1.NewTime(now), Deadline: metav1.NewTime(now.Add(time.Hour)), Snapshot: ops.DeviceSnapshot{BMCEndpoint: binding.BMCEndpoint, SystemUUID: binding.SystemUUID, BMCPublicKeySHA256: binding.BMCPin, Extra: map[string]string{custody.PhysicalRouteKey: "route", custody.PhysicalCustodyUIDKey: "custody", custody.PhysicalOperationUIDKey: "operation", custody.PhysicalDeviceUIDKey: "device", custody.RunningHostAuthorityUIDKey: "synthetic-authority", custody.RunningHostJournalUIDKey: "journal", custody.RunningHostJournalBindingKey: binding.JournalBindingID, custody.RunningHostCellKey: "west"}}}
	bindingJSON, err := json.Marshal(binding)
	must(err)
	active.Snapshot.Extra[custody.RunningHostBindingKey] = string(bindingJSON)
	state := ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "assets", UID: "custody", Labels: map[string]string{ops.LabelDeviceUID: "device"}}, Spec: ops.DeviceCustodySpec{State: ops.CustodyVerified, Holder: ops.Holder{Type: ops.HolderService}, Fence: 2, ActiveOperation: &active}}
	for _, item := range []kubeclient.Object{&device, &plan, operation, &state} {
		must(provider.Create(ctx, item))
	}
	assignment, err := delivery.Assignment(&state, operation)
	must(err)
	contents, err := json.Marshal(assignment)
	must(err)
	name := AssignmentName(assignment)
	handoff := newObject(cell.Namespace, name, RoleAssignment, Spec{Cell: cell.Name, Device: assignment.Device, AssignmentJSON: string(contents)})
	handoff.SetUID("handoff")
	_, err = cell.api().Create(ctx, handoff, metav1.CreateOptions{})
	must(err)
	journalName := Digest(binding.DeviceUID)
	journal := &unstructured.Unstructured{Object: map[string]any{"apiVersion": site.JournalResource.GroupVersion().String(), "kind": "DeviceCommissioningJournal", "spec": map[string]any{"deviceUID": "device"}}}
	journal.SetName("device-" + journalName[:32] + "." + journalName[32:])
	journal.SetNamespace(cell.Namespace)
	journal.SetUID("journal")
	journal.SetResourceVersion("1")
	status := map[string]any{"device": assignment.Device, "memberBinding": map[string]any{"device": assignment.Device, "deviceUID": "device", "providerProject": "provider", "cell": "west", "enrollmentID": binding.JournalBindingID}, "fence": int64(0), "stopped": int64(0), "claim": "", "finished": false, "journal": []any{}, "completions": map[string]any{}}
	journal.Object["status"] = status
	journals := memberAPI.Resource(site.JournalResource).Namespace(cell.Namespace)
	_, err = journals.Create(ctx, journal, metav1.CreateOptions{})
	must(err)
	if _, err := cell.CurrentLaunch(ctx, "", "provider", name); err == nil {
		t.Fatal("absent cell authority permitted launch")
	}
	secretMetadata := credentialauthority.Publish(t, memberAPI, cell.Namespace, cell.Name, "provider", assignment.Device, &binding)
	cell.CredentialMetadata = secretMetadata
	t.Run("pre-admission observer", func(t *testing.T) { testPinnedObserver(t, &cell, &device, &plan, binding, journal) })
	t.Run("cell owner check isolates routed project", func(t *testing.T) {
		if err := cell.checkCellOwner(ctx, "provider", assignment.Device, "synthetic-authority", binding); err != nil {
			t.Fatalf("owner project denied: %v", err)
		}
		if err := cell.checkCellOwner(ctx, "other", assignment.Device, "synthetic-authority", binding); err != ErrNotDelivered {
			t.Fatalf("other project: got %v, want ErrNotDelivered", err)
		}
	})
	launches, err := cell.DesiredLaunches(ctx, "", "provider")
	_, directErr := cell.CurrentLaunch(ctx, "", "provider", name)
	must(directErr)
	must(err)
	if len(launches) != 1 {
		t.Fatal("no launch")
	}
	launch := launches[0]
	pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{"serviceAccountName": launch.Account, "containers": []any{map[string]any{"args": []any{"site-worker", "--cell", cell.Name, "--handoff", name, "--launch-account", launch.Account}, "env": []any{map[string]any{"name": "FLEET_BURNIN_METHOD", "value": ops.RunningHostSSH}}}}}, "status": map[string]any{"phase": "Running"}}}
	pod.SetName("worker")
	pod.SetNamespace("workers")
	pod.SetUID("pod")
	pod.SetResourceVersion("1")
	_, err = memberAPI.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace("workers").Create(ctx, pod, metav1.CreateOptions{})
	must(err)
	request := auth.SubjectAccessReviewSpec{User: "system:serviceaccount:workers:" + launch.Account, Extra: map[string]auth.ExtraValue{"authentication.kubernetes.io/pod-name": {"worker"}, "authentication.kubernetes.io/pod-uid": {"pod"}}, ResourceAttributes: &auth.ResourceAttributes{Verb: "get", Resource: "secrets", Namespace: site.SSHNamespace, Name: "key"}}
	allowed := func() bool { return cell.AllowsCredential(ctx, "", "provider", "workers", request) }
	checkReview := func(attrs *auth.ResourceAttributes, want bool) {
		t.Helper()
		original := request.ResourceAttributes
		request.ResourceAttributes = attrs
		defer func() { request.ResourceAttributes = original }()
		if got := allowed(); got != want {
			t.Fatalf("review %+v: got %v, want %v", attrs, got, want)
		}
	}
	bmc := &auth.ResourceAttributes{Verb: "get", Version: "v1", Resource: "secrets", Namespace: binding.BMCSecret.Namespace, Name: binding.BMCSecret.Name}
	preclaim := ApprovalReviewAttributes(cell.Namespace, name, false)
	signer := ApprovalReviewAttributes(cell.Namespace, name, true)
	checkReview(preclaim, true)
	checkReview(ApprovalReviewAttributes("other", name, false), false)
	checkReview(ApprovalReviewAttributes(cell.Namespace, "other", false), false)
	checkReview(signer, false)
	checkReview(bmc, false)
	if allowed() {
		t.Fatal("grant before intent")
	}
	assignmentDigest, err := assignment.Digest()
	must(err)
	status["fence"] = int64(2)
	status["claim"] = "claimed"
	status["identity"] = map[string]any{"kind": assignment.Operation.Kind, "name": operation.Name, "operationUID": "operation", "custodyUID": "custody", "assignmentDigest": assignmentDigest, "inputDigest": digest}
	_, err = journals.UpdateStatus(ctx, journal, metav1.UpdateOptions{})
	must(err)
	checkReview(bmc, true)
	cell.ApprovalBMCNamespace = "other"
	checkReview(bmc, false)
	cell.ApprovalBMCNamespace = "bmc"
	checkReview(signer, false)
	status["journal"] = []any{map[string]any{"operation": assignment.Key(), "fence": int64(2), "step": "ssh-burnin", "state": "Intended"}}
	_, err = journals.UpdateStatus(ctx, journal, metav1.UpdateOptions{})
	must(err)
	if !allowed() {
		t.Fatal("exact one-request SSH GET denied")
	}
	checkReview(signer, true)
	t.Run("replacement under the authorized Secret name", func(t *testing.T) {
		resource := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
		for _, ref := range []ops.PinnedSecretReference{binding.SSHSecret, binding.BMCSecret} {
			original, err := secretMetadata.Resource(resource).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
			must(err)
			replacement := original.DeepCopy()
			replacement.UID = "replacement"
			must(secretMetadata.Tracker().Update(resource, replacement, ref.Namespace))
			checkReview(bmc, false)
			if allowed() {
				t.Fatal("released SSH credential after replacement")
			}
			must(secretMetadata.Tracker().Update(resource, original, ref.Namespace))
		}
	})
	t.Run("otherwise valid second project cannot release either credential", func(t *testing.T) {
		const other = "other-project"
		second := cell
		second.ApprovalProviders = map[string]kubeclient.Reader{other: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&device, &plan, operation, &state).Build()}
		if err := custody.CheckRunningHostPlan(ctx, second.ApprovalProviders[other], &device, cell.Name, binding, operation.Spec.Plan); err != nil {
			t.Fatal("invalid second provider fixture:", err)
		}
		if _, err := second.CurrentLaunch(ctx, "", other, name); err == nil {
			t.Fatal("second project received launch")
		}
		account := ApprovalAccount(other, cell.Namespace, cell.Name, name, launch.UID, launch.Assignment, "synthetic-authority")
		otherPod := pod.DeepCopy()
		otherPod.SetName("other-worker")
		otherPod.SetUID("other-pod")
		otherPod.SetResourceVersion("")
		otherPod.Object["spec"].(map[string]any)["serviceAccountName"] = account
		args := otherPod.Object["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["args"].([]any)
		args[len(args)-1] = account
		_, err := memberAPI.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace("workers").Create(ctx, otherPod, metav1.CreateOptions{})
		must(err)
		for _, ref := range []ops.PinnedSecretReference{binding.SSHSecret, binding.BMCSecret} {
			review := request.DeepCopy()
			review.ResourceAttributes.Namespace, review.ResourceAttributes.Name = ref.Namespace, ref.Name
			review.User = "system:serviceaccount:workers:" + account
			review.Extra["authentication.kubernetes.io/pod-name"] = auth.ExtraValue{"other-worker"}
			review.Extra["authentication.kubernetes.io/pod-uid"] = auth.ExtraValue{"other-pod"}
			if second.AllowsCredential(ctx, "", other, "workers", *review) {
				t.Fatalf("second project granted %s/%s", ref.Namespace, ref.Name)
			}
		}
	})
	request.ResourceAttributes.Name = "wrong"
	if allowed() {
		t.Fatal("wrong Secret")
	}
	request.ResourceAttributes.Name = "key"
	journal.SetUID("replacement")
	_, err = journals.Update(ctx, journal, metav1.UpdateOptions{})
	must(err)
	if allowed() {
		t.Fatal("replacement journal")
	}
	journal.SetUID("journal")
	_, err = journals.Update(ctx, journal, metav1.UpdateOptions{})
	must(err)
	step := status["journal"].([]any)[0].(map[string]any)
	step["state"] = "Done"
	_, err = journals.UpdateStatus(ctx, journal, metav1.UpdateOptions{})
	must(err)
	if allowed() {
		t.Fatal("completed intent")
	}
	step["state"] = "Intended"
	_, err = journals.UpdateStatus(ctx, journal, metav1.UpdateOptions{})
	must(err)
	request.Extra["authentication.kubernetes.io/pod-uid"] = auth.ExtraValue{"old"}
	if allowed() {
		t.Fatal("old pod")
	}
	request.Extra["authentication.kubernetes.io/pod-uid"] = auth.ExtraValue{"pod"}
	now = now.Add(time.Hour)
	if allowed() {
		t.Fatal("expired grant")
	}
	now = now.Add(-time.Hour)
	originalPlan := plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
	must(provider.Delete(ctx, &plan))
	checkReview(preclaim, false)
	checkReview(signer, false)
	checkReview(bmc, false)
	plan.ResourceVersion = ""
	plan.UID = "replacement-plan"
	must(provider.Create(ctx, &plan))
	checkReview(preclaim, false)
	checkReview(signer, false)
	checkReview(bmc, false)
	must(provider.Delete(ctx, &plan))
	originalPlan.ResourceVersion = ""
	must(provider.Create(ctx, originalPlan))
	if !allowed() {
		t.Fatal("fixture did not restore the pinned plan")
	}
	authorities := memberAPI.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(cell.Namespace)
	owner, err := authorities.Get(ctx, "fleet-credential-authority", metav1.GetOptions{})
	must(err)
	must(authorities.Delete(ctx, owner.GetName(), metav1.DeleteOptions{}))
	checkReview(preclaim, false)
	checkReview(signer, false)
	checkReview(bmc, false)
	owner.SetUID("replacement")
	owner.SetResourceVersion("")
	_, err = authorities.Create(ctx, owner, metav1.CreateOptions{})
	must(err)
	checkReview(preclaim, false)
	checkReview(signer, false)
	checkReview(bmc, false)
}
