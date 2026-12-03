package coordination

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	metadatafake "k8s.io/client-go/metadata/fake"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestSimulatorCutoverRoundTrip(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	env := envtest.Environment{CRDDirectoryPaths: []string{"../../config/components/inventory/crds", "../../config/components/device-operations/crds", "../../config/base/crd", "../../config/site/commissioning-journal", "../../config/multiplane/coordination"}}
	cfg, err := env.Start()
	must(err)
	t.Cleanup(func() { must(env.Stop()) })
	ctx := t.Context()
	scheme := runtime.NewScheme()
	must(inventory.AddToScheme(scheme))
	must(ops.AddToScheme(scheme))
	must(metal.AddToScheme(scheme))
	provider, err := ctrl.New(cfg, ctrl.Options{Scheme: scheme})
	must(err)
	api, err := dynamic.NewForConfig(cfg)
	must(err)
	asset := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "device-a"}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "claim-a"}, Identity: inventory.DeviceIdentity{Model: "example", Serial: "example", SystemUUID: "68e998b9-3071-45c6-9664-518cb5a00315"}, BMC: &inventory.BMC{Endpoint: "https://192.0.2.1:443"}, Interfaces: []inventory.Interface{{Name: "primary", MACAddress: "02:00:00:00:00:01"}}}}
	must(provider.Create(ctx, asset))
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: asset.Name, Namespace: asset.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(asset.UID)}}, Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: asset.Name}, Fence: 7, State: ops.CustodyUnverified, Holder: ops.Holder{Type: ops.HolderNone}, Conflicts: []string{"retained import"}}}
	must(provider.Create(ctx, state))
	registry, err := custody.DefaultRegistry()
	must(err)
	cell := Cell{API: api, Name: "west", Namespace: "default"}
	hub := Hub{API: client(), Namespace: "default", Cell: cell.Name, ProviderProject: "provider", MaxAge: time.Minute}
	pins := FencePins{MemberBinding: site.MemberBinding{Device: "default/device-a", Cell: cell.Name, UID: string(asset.UID), Project: "provider", EnrollmentID: strings.Repeat("a", 64)}}
	transfer := strings.Repeat("b", 64)
	sum := Digest(pins.UID)
	journal, err := api.Resource(site.JournalResource).Namespace("default").Create(ctx, &unstructured.Unstructured{Object: map[string]any{"apiVersion": site.JournalResource.GroupVersion().String(), "kind": "DeviceCommissioningJournal", "metadata": map[string]any{"name": "device-" + sum[:32] + "." + sum[32:]}, "spec": map[string]any{"deviceUID": pins.UID, "simulatorCutover": map[string]any{"custodyUID": string(state.UID), "custodyResourceVersion": state.ResourceVersion, "coordinatorFence": state.Spec.Fence, "transferSHA256": transfer}}}}, metav1.CreateOptions{})
	must(err)
	pins.JournalUID = string(journal.GetUID())
	binding, err := json.Marshal(ops.RunningHostBinding{Cell: cell.Name, DeviceName: asset.Name, DeviceUID: pins.UID, JournalBindingID: pins.EnrollmentID, JournalUID: pins.JournalUID, BMCEndpoint: "https://192.0.2.1:443", BMCPin: transfer, SystemID: "System.1", SystemUUID: asset.Spec.Identity.SystemUUID, BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "management", UID: "example-bmc"}, SSHSecret: ops.PinnedSecretReference{Namespace: site.SSHNamespace, Name: "host", UID: "example-ssh"}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A"})
	must(err)
	mapsAPI := api.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace("default")
	create := func(name string, data map[string]string) (*unstructured.Unstructured, error) {
		object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": name}, "immutable": true}}
		if err := unstructured.SetNestedStringMap(object.Object, data, "data"); err != nil {
			return nil, err
		}
		return mapsAPI.Create(ctx, object, metav1.CreateOptions{})
	}
	owner := map[string]string{"mode": "single-host-v1", "cell": pins.Cell, "project": pins.Project, "device": pins.Device, "binding": string(binding), "cutoverTransferSHA256": transfer, "cutoverDecision": "simulator-only-exclusive-and-drained-v1", "simulatorOnlyEvidence": "archive:simulator", "terminalPhysicalEffectsEvidence": "archive:effects", "exclusiveExecutionEvidence": "archive:owner"}
	authority, err := create("fleet-credential-authority", owner)
	must(err)
	pins.AuthorityUID = string(authority.GetUID())
	for _, field := range []string{"simulatorOnlyEvidence", "terminalPhysicalEffectsEvidence", "exclusiveExecutionEvidence"} {
		saved := owner[field]
		delete(owner, field)
		if _, err := cell.cutoverObservation(ctx, pins, owner); err == nil {
			t.Fatal("missing", field)
		}
		owner[field] = saved
	}
	report := newObject(cell.Namespace, ReportName(pins.Device), RoleReport, Spec{Cell: cell.Name, Device: pins.Device})
	_, err = cell.api().Create(ctx, report.DeepCopy(), metav1.CreateOptions{})
	must(err)
	_, err = hub.api().Create(ctx, report.DeepCopy(), metav1.CreateOptions{})
	must(err)
	observe := func() { must(cell.PublishPinnedFence(ctx, pins)); reflectPinned(t, &cell, &hub, report.GetName()) }
	observe()
	sites := &delivery.Sites{PhysicalCell: cell.Name, Commissioning: true, Sites: map[string]delivery.Site{cell.Name: &hub}, Reader: provider, Registry: registry, Resolve: func(context.Context, *inventory.Device) string { return "placement" }}
	coordinator := &custody.Coordinator{Client: provider, Registry: registry, Sites: sites, Config: custody.Config{Namespace: asset.Namespace}}
	loop := delivery.Loop{Client: provider, Namespace: asset.Namespace, Coordinator: coordinator, Courier: &delivery.Courier{Client: provider, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: asset.Namespace}}
	pass := func() { must(loop.Pass(ctx)); must(provider.Get(ctx, ctrl.ObjectKeyFromObject(asset), state)) }
	pass()
	request := &ops.DeviceRecovery{ObjectMeta: metav1.ObjectMeta{Namespace: asset.Namespace, GenerateName: "resolve-", Labels: state.Labels}, Spec: ops.DeviceRecoverySpec{OperationEnvelope: ops.OperationEnvelope{DeviceRef: state.Spec.DeviceRef, Creator: ops.Creator{Username: "staff", UID: "staff-id"}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "resolve synthetic custody"}}}, Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}, Evidence: ops.RecoveryEvidence{ObservedAt: metav1.Now(), Summary: "synthetic"}}}
	must(provider.Create(ctx, request))
	pass()
	must(provider.Get(ctx, ctrl.ObjectKeyFromObject(request), request))
	if state.Spec.ActiveOperation == nil || state.Spec.ActiveOperation.Fence != 8 || state.Spec.State != ops.CustodyUnverified {
		t.Fatalf("not admitted: %+v / %+v", state.Spec, request.Status)
	}
	assignment, err := delivery.Assignment(state, request)
	must(err)
	digest, err := assignment.Digest()
	must(err)
	pass()
	if state.Spec.State != ops.CustodyUnverified {
		t.Fatal("applied without receipt")
	}
	receipt := map[string]string{"decision": "confirm-resolve-to-none-v1", "authorityUID": pins.AuthorityUID, "journalUID": pins.JournalUID, "custodyUID": string(state.UID), "fence": "8", "transferSHA256": transfer, "assignmentDigest": digest, "confirmationEvidence": "archive:handoff"}
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := create(CutoverReceiptName, receipt); done <- err }()
	}
	first, second := <-done, <-done
	if !(first == nil && apierrors.IsAlreadyExists(second) || second == nil && apierrors.IsAlreadyExists(first)) {
		t.Fatalf("create race: %v, %v", first, second)
	}
	observe()
	reflected, err := hub.api().Get(ctx, report.GetName(), metav1.GetOptions{})
	must(err)
	rows, _, _ := unstructured.NestedSlice(reflected.Object, "status", "reflected")
	wrong := rows[0].(map[string]any)
	must(unstructured.SetNestedField(wrong, strings.Repeat("c", 64), "observation", "fence", "recoveryDigest"))
	must(unstructured.SetNestedSlice(reflected.Object, rows, "status", "reflected"))
	_, err = hub.api().UpdateStatus(ctx, reflected, metav1.UpdateOptions{})
	must(err)
	pass()
	if state.Spec.State != ops.CustodyUnverified || state.Spec.ActiveOperation == nil {
		t.Fatal("accepted another assignment's receipt")
	}
	observe()
	pass()
	if state.Spec.State != ops.CustodyVerified || state.Spec.LastResult == nil || state.Spec.LastResult.Fence != 8 || state.Spec.LastResult.Phase != ops.PhaseSucceeded {
		t.Fatal(state.Spec)
	}
	observe()
	pass()
	if state.Spec.Fence != 8 || state.Spec.ActiveOperation != nil {
		t.Fatal("receipt replay", state.Spec)
	}
	journalAPI := api.Resource(site.JournalResource).Namespace(cell.Namespace)
	asset.Labels = map[string]string{"fleet.datumapis.com/burnin-target": string(asset.UID)}
	must(provider.Update(ctx, asset))
	now := metav1.Now()
	asset.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{Endpoint: asset.Spec.BMC.Endpoint, ObservedAt: now, PublicKeySHA256: transfer}, Inventory: &inventory.ObservedInventory{ObservedAt: now, Endpoint: asset.Spec.BMC.Endpoint}}
	asset.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, ObservedGeneration: asset.Generation, Reason: "Synthetic", LastTransitionTime: now}}
	must(provider.Status().Update(ctx, asset))
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: asset.Namespace}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "author", UID: "author"}, DeviceSelector: metav1.LabelSelector{MatchLabels: asset.Labels}, EvidenceLifetime: metav1.Duration{Duration: time.Hour}, Content: ops.CommissioningPlanContent{Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 2}, Memory: ops.InspectionValue{Capacity: "2Gi"}, Disks: ops.InspectionDisks{Count: 1, MinCapacity: "2Gi"}, Interfaces: ops.InspectionCount{Count: 1}}, BurnIn: ops.CommissioningBurnIn{Method: ops.RunningHostSSH, Image: ops.ImageInput{Name: "test", Digest: "sha256:" + transfer}, Duration: metav1.Duration{Duration: time.Minute}}}}}
	must(provider.Create(ctx, plan))
	operation, err := custody.NewCommissioning(asset, plan, ops.Creator{Username: "operator", UID: "operator"}, "synthetic commissioning")
	must(err)
	input, err := custody.SpecDigest(operation.Spec)
	must(err)
	recorded, err := mapsAPI.Get(ctx, CutoverReceiptName, metav1.GetOptions{})
	must(err)
	grant, err := create(CutoverGrantName, map[string]string{"decision": "run-next-commissioning-v1", "settledRevision": state.ResourceVersion, "authorityUID": pins.AuthorityUID, "journalUID": pins.JournalUID, "receiptUID": string(recorded.GetUID()), "recoveryDigest": digest, "inputDigest": input, "fence": "9", "expiresAt": time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)})
	must(err)
	observe()
	pass()
	must(provider.Create(ctx, operation))
	pass()
	pass()
	must(provider.Get(ctx, ctrl.ObjectKeyFromObject(operation), operation))
	if state.Spec.ActiveOperation == nil || state.Spec.Fence != 9 {
		t.Fatalf("successor not admitted: %+v", operation.Status)
	}
	next, err := delivery.Assignment(state, operation)
	must(err)
	line, ok := custody.SuccessorFrom(next.Snapshot.Extra, next.Fence, next.InputDigest)
	if !ok || line.ReceiptUID != string(recorded.GetUID()) || line.GrantUID != string(grant.GetUID()) || !line.Settled(state) {
		t.Fatal("missing exact recovery lineage", line)
	}
	name := AssignmentName(next)
	handoff, err := hub.api().Get(ctx, name, metav1.GetOptions{})
	must(err)
	handoff.SetUID("")
	handoff.SetResourceVersion("")
	_, err = cell.api().Create(ctx, handoff, metav1.CreateOptions{})
	must(err)
	cell.ApprovalProviders = map[string]ctrl.Reader{pins.Project: provider}
	cell.ApprovalBMCNamespace = "bmc"
	metadata := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	var owned ops.RunningHostBinding
	must(json.Unmarshal(binding, &owned))
	for _, ref := range []ops.PinnedSecretReference{owned.BMCSecret, owned.SSHSecret} {
		must(metadata.Tracker().Create(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: types.UID(ref.UID)}}, ref.Namespace))
	}
	cell.CredentialMetadata = metadata
	authorize := func(ctx context.Context) error {
		_, _, _, err := cell.approvalLaunch(ctx, pins.Project, name)
		return err
	}
	must(authorize(ctx))
	expired := cell
	expired.Now = func() time.Time { return time.Now().Add(11 * time.Minute) }
	if _, err := expired.pinnedObservation(ctx, pins); err == nil {
		t.Fatal("expired grant still offered execution")
	}
	otherReceipt := line
	otherReceipt.ReceiptUID = "recreated"
	if otherReceipt.Settled(state) {
		t.Fatal("accepted replacement receipt")
	}
	outbox := t.TempDir()
	must(os.Chmod(outbox, 0700))
	ready, release := make(chan struct{}, 2), make(chan struct{})
	claimCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	gate := func(ctx context.Context) error {
		if err := authorize(ctx); err != nil {
			return err
		}
		ready <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	worker := &cutoverSyntheticWorker{}
	outcomes := make(chan error, 2)
	for range 2 {
		store, err := site.OpenApprovalJournal(claimCtx, journalAPI, outbox, pins.Project, cell.Name, next, gate)
		must(err)
		go func() {
			runner := site.Runner{Store: store, Results: site.NewResults(store), Site: cell.Name, Access: worker, Kinds: map[string]site.Kind{"DeviceCommissioning": worker}}
			result, err := runner.Run(claimCtx, next)
			if err == nil && result.Phase != ops.PhaseSucceeded {
				err = fmt.Errorf("unexpected result: %+v", result)
			}
			outcomes <- err
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-claimCtx.Done():
			t.Fatal("claims did not reach authorization")
		}
	}
	close(release)
	first, second = <-outcomes, <-outcomes
	if !(first == nil && apierrors.IsConflict(second) || second == nil && apierrors.IsConflict(first)) || worker.calls.Load() != 1 {
		t.Fatalf("claim race: %v, %v, sends %d", first, second, worker.calls.Load())
	}
	if authorize(ctx) == nil {
		t.Fatal("accepted completed launch")
	}
	if _, err := site.OpenApprovalJournal(ctx, journalAPI, outbox, pins.Project, cell.Name, next, authorize); err == nil {
		t.Fatal("reopened completed claim")
	}
}

type cutoverSyntheticWorker struct{ calls atomic.Int64 }

func (*cutoverSyntheticWorker) Prepare(context.Context, site.Assignment) (any, *custody.Refusal) {
	return nil, nil
}
func (*cutoverSyntheticWorker) Check(context.Context, *site.Work) *custody.Refusal { return nil }
func (worker *cutoverSyntheticWorker) Run(ctx context.Context, work *site.Work) (any, error) {
	return nil, work.Step(ctx, site.Step{Name: "synthetic", Payload: map[string]string{"requestedAt": time.Now().UTC().Format(time.RFC3339)}, Send: func(context.Context) error { worker.calls.Add(1); return nil }})
}
