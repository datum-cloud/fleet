package site

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

type journalAPI struct {
	dynamic.ResourceInterface
	object       *unstructured.Unstructured
	beforeUpdate func()
	onGet        func(context.Context)
	failUpdate   func(*unstructured.Unstructured) bool
}

type prepareJournalTest func(context.Context, Assignment) (any, *custody.Refusal)

func (prepare prepareJournalTest) Prepare(ctx context.Context, assignment Assignment) (any, *custody.Refusal) {
	return prepare(ctx, assignment)
}

func TestJournalStatusSubresource(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS for the local API server test")
	}
	data, err := os.ReadFile("../../config/site/commissioning-journal/crd.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensions.CustomResourceDefinition
	if err = yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	environment := envtest.Environment{CRDs: []*apiextensions.CustomResourceDefinition{&crd}}
	cfg, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := client.Resource(JournalResource).Namespace("default")
	ctx := t.Context()
	entry, err := initializeJournal(ctx, api, MemberEnrollment{Binding: MemberBinding{Device: "assets/device-a", UID: "device-uid", Cell: "cell-a", Project: "project-a"}})
	if err != nil {
		t.Fatal(err)
	}
	binding := entry.RetainedBinding()
	store := newSharedStore(t)
	store.binding = &binding
	store.remote = &kubeJournal{ctx, api, entry.JournalUID}
	if _, _, err := store.Peek(binding.Device); err != nil {
		t.Fatal(err)
	}
	name := journalName(binding.UID)
	original, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("simulator cutover reserves the incarnation but cannot publish status", func(t *testing.T) {
		reserved := binding
		reserved.UID = "reserved-device"
		cutover := map[string]any{"custodyUID": "original-custody", "custodyResourceVersion": "85", "coordinatorFence": int64(3), "transferSHA256": strings.Repeat("a", 64)}
		request := &unstructured.Unstructured{Object: map[string]any{"apiVersion": JournalResource.GroupVersion().String(), "kind": "DeviceCommissioningJournal", "metadata": map[string]any{"name": journalName(reserved.UID)}, "spec": map[string]any{"deviceUID": reserved.UID, "simulatorCutover": cutover}}}
		receipt, err := api.Create(ctx, request, metav1.CreateOptions{FieldValidation: "Strict"})
		if err != nil || receipt.GetUID() == "" || receipt.Object["status"] != nil {
			t.Fatalf("expected uninitialized API-assigned incarnation: %v, %v", receipt, err)
		}
		if _, err := initializeJournal(ctx, api, MemberEnrollment{Binding: reserved}); !apierrors.IsAlreadyExists(err) {
			t.Fatalf("competing virgin enrollment: %v", err)
		}
		if _, err := ReadPinnedFence(ctx, api, reserved, string(receipt.GetUID())); !errors.Is(err, errJournalHeld) {
			t.Fatalf("reservation allowed observation: %v", err)
		}
		edit := receipt.DeepCopy()
		unstructured.RemoveNestedField(edit.Object, "spec", "simulatorCutover")
		if _, err := api.Update(ctx, edit, metav1.UpdateOptions{}); !apierrors.IsInvalid(err) {
			t.Fatalf("reservation could be removed: %v", err)
		}
		edit = receipt.DeepCopy()
		edit.Object["status"] = original.Object["status"]
		if _, err := api.UpdateStatus(ctx, edit, metav1.UpdateOptions{}); !apierrors.IsInvalid(err) {
			t.Fatalf("reservation could be initialized: %v", err)
		}
	})
	changed := original.DeepCopy()
	changed.SetAnnotations(map[string]string{"test": "conflict"})
	if _, err := api.Update(ctx, changed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.UpdateStatus(ctx, original, metav1.UpdateOptions{}); !apierrors.IsConflict(err) {
		t.Fatalf("stale status update: %v", err)
	}
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	status := current.Object["status"].(map[string]any)
	status["fence"] = int64(1)
	status["identity"] = map[string]any{"kind": "DeviceCommissioning", "name": "burn", "operationUID": "op-1", "custodyUID": "custody", "assignmentDigest": strings.Repeat("a", 64), "inputDigest": "sha256:" + strings.Repeat("b", 64)}
	status["journal"] = []any{map[string]any{"operation": "burn", "fence": int64(1), "step": "reset", "state": "Intended", "at": "2026-01-01T00:00:00Z", "payload": map[string]any{"requestedAt": "2026-01-01T00:00:00Z"}}}
	current, err = api.UpdateStatus(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"status", "journal", "step", "payload", "operation", "identity", "advance"} {
		t.Run(field, func(t *testing.T) {
			attempt := current.DeepCopy()
			status := attempt.Object["status"].(map[string]any)
			step := status["journal"].([]any)[0].(map[string]any)
			switch field {
			case "status":
				delete(attempt.Object, "status")
			case "journal":
				status["journal"] = []any{}
			case "advance":
				status["fence"] = int64(2)
				status["journal"] = []any{}
			case "step", "operation":
				step[field] = "replacement"
			case "payload":
				delete(step, field)
			case "identity":
				status[field].(map[string]any)["operationUID"] = "replacement"
			}
			if _, err := api.UpdateStatus(ctx, attempt, metav1.UpdateOptions{}); !apierrors.IsInvalid(err) {
				t.Fatalf("rollback: %v", err)
			}
		})
	}
	step := current.Object["status"].(map[string]any)["journal"].([]any)[0].(map[string]any)
	step["state"] = "Done"
	current, err = api.UpdateStatus(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current.Object["status"].(map[string]any)["journal"].([]any)[0].(map[string]any)["state"] = "Intended"
	if _, err = api.UpdateStatus(ctx, current, metav1.UpdateOptions{}); !apierrors.IsInvalid(err) {
		t.Fatal("reopened completed step", err)
	}
}

func (api *journalAPI) Get(ctx context.Context, name string, _ metav1.GetOptions, _ ...string) (*unstructured.Unstructured, error) {
	if api.onGet != nil {
		api.onGet(ctx)
	}
	if api.object == nil || api.object.GetName() != name {
		return nil, apierrors.NewNotFound(JournalResource.GroupResource(), name)
	}
	return api.object.DeepCopy(), nil
}
func (api *journalAPI) Create(_ context.Context, obj *unstructured.Unstructured, _ metav1.CreateOptions, _ ...string) (*unstructured.Unstructured, error) {
	if api.object != nil {
		return nil, apierrors.NewAlreadyExists(JournalResource.GroupResource(), obj.GetName())
	}
	api.object = obj.DeepCopy()
	api.object.SetUID("original")
	api.object.SetResourceVersion("1")
	return api.object.DeepCopy(), nil
}
func (api *journalAPI) UpdateStatus(_ context.Context, obj *unstructured.Unstructured, _ metav1.UpdateOptions) (*unstructured.Unstructured, error) {
	if api.failUpdate != nil && api.failUpdate(obj) {
		return nil, errors.New("unconfirmed write")
	}
	if hook := api.beforeUpdate; hook != nil {
		api.beforeUpdate = nil
		hook()
	}
	if api.object.GetUID() != obj.GetUID() || api.object.GetResourceVersion() != obj.GetResourceVersion() {
		return nil, apierrors.NewConflict(JournalResource.GroupResource(), obj.GetName(), errors.New("stale"))
	}
	revision, _ := strconv.Atoi(obj.GetResourceVersion())
	api.object = obj.DeepCopy()
	api.object.SetResourceVersion(strconv.Itoa(revision + 1))
	return api.object.DeepCopy(), nil
}

func TestJournalCrashHoldsAcrossWorkers(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	fixture := newSharedFixture(t, testUUID)
	binding := MemberBinding{Device: testDevice, UID: "device-uid", Project: "provider", Cell: fixture.runner.Site}
	source := fixture.runner.Store
	dir := source.deviceDir(testDevice)
	must(os.MkdirAll(dir, 0700))
	must(writeAtomic(dir, "state.json", deviceState{Device: testDevice, Binding: &binding}))
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	must(err)
	ledger := t.TempDir()
	must(os.Chmod(ledger, 0700))
	must(writeAtomic(ledger, "confirmed.json", []MemberEnrollment{}))
	entry := MemberEnrollment{Binding: binding, Target: redfish.Target{Device: testDevice, Endpoint: fixture.bmc.server.URL, SystemUUID: testUUID, SystemID: "A"}, Pin: fixture.bmc.pin(), CredentialNamespace: "credentials", CredentialUID: "secret-uid", JournalSHA256: journalDigest(data)}
	api := &journalAPI{}
	entry.SSH = sshExample().SSH
	must(ConfirmJournalMember(ctx, api, ledger, source.root, entry))
	confirmed, err := readLedger(ledger)
	must(err)
	if len(confirmed) != 1 || confirmed[0].SSH != entry.SSH || confirmed[0].JournalUID == "" {
		t.Fatal("SSH enrollment was not confirmed")
	}
	if err := ConfirmJournalMember(ctx, api, ledger, source.root, entry); err == nil {
		t.Fatal("reinitialized enrolled journal")
	}
	open := func() (*Store, error) {
		root := newSharedStore(t).root
		_, store, err := SelectJournalMember(ctx, api, ledger, root, binding.Project, binding.Cell, testDevice)
		return store, err
	}
	first, err := open()
	must(err)
	assignment := fixture.assignment(1, "burnin")
	assignment.Operation.Kind = "DeviceCommissioning"
	assignment.Snapshot.Extra = map[string]string{custody.PhysicalRouteKey: "route", custody.PhysicalOperationUIDKey: "op", custody.PhysicalCustodyUIDKey: "custody", custody.PhysicalDeviceUIDKey: binding.UID}
	pristine := api.object.DeepCopy()
	for _, fault := range []string{"delayed proof GET", "lost proof acknowledgement", "finished proof with active claim", "failed result outbox", "failed claim completion", "missing finished outbox"} {
		t.Run(fault, func(t *testing.T) {
			api.object = pristine.DeepCopy()
			defer func() { api.onGet = nil; api.failUpdate = nil; api.object = pristine.DeepCopy() }()
			store, err := open()
			must(err)
			runner := Runner{Site: binding.Cell, Store: store, Results: NewResults(store)}
			if strings.Contains(fault, "proof") {
				recovery := assignment
				recovery.Operation.Kind = "DeviceRecovery"
				spec := ops.DeviceRecoverySpec{Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}}
				spec.DeviceRef.Name = deviceName(testDevice)
				spec.Creator.Username, spec.Creator.UID = "staff", "uid"
				spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "inspect"}
				recovery.Inputs, err = json.Marshal(spec)
				must(err)
				recovery.InputDigest, err = custody.SpecDigest(spec)
				must(err)
				recovery.Deadline = time.Now().Add(200 * time.Millisecond)
				recovery.AdmittedAt = recovery.Deadline.Add(-time.Minute)
				if fault == "finished proof with active claim" {
					must(runner.Fence(ctx, recovery))
					must(unstructured.SetNestedField(api.object.Object, "contradictory-claim", "status", "claim"))
					revision := api.object.GetResourceVersion()
					if err := runner.Fence(ctx, recovery); err == nil {
						t.Fatal("worker accepted finished recovery with active claim")
					}
					if report, err := store.PeekFence(testDevice); err == nil || report.RecoveryDigest != "" || report.Stopped != 0 {
						t.Fatalf("observer accepted contradictory recovery: %+v, %v", report, err)
					}
					if api.object.GetResourceVersion() != revision {
						t.Fatal("contradictory recovery was rewritten")
					}
					return
				}
				proofWrites := 0
				api.onGet = func(ctx context.Context) {
					claim, _, _ := unstructured.NestedString(api.object.Object, "status", "claim")
					if claim != "" && fault == "delayed proof GET" {
						deadline, ok := ctx.Deadline()
						if !ok || deadline.After(recovery.Deadline) {
							t.Fatal("GET not bounded by assignment")
						}
						<-ctx.Done()
					}
				}
				api.failUpdate = func(obj *unstructured.Unstructured) bool {
					if _, found, _ := unstructured.NestedString(obj.Object, "status", "recoveryDigest"); found {
						proofWrites++
						if fault == "lost proof acknowledgement" {
							api.object = obj.DeepCopy()
							return true
						}
					}
					return false
				}
				if err := runner.Fence(ctx, recovery); err == nil {
					t.Fatal("uncertain recovery succeeded")
				}
				api.onGet = nil
				report, err := store.PeekFence(testDevice)
				must(err)
				if report.Stopped >= recovery.Fence || report.RecoveryDigest != "" || (fault == "delayed proof GET" && proofWrites != 0) || (fault == "lost proof acknowledgement" && proofWrites != 1) {
					t.Fatalf("report %+v, proof writes %d", report, proofWrites)
				}
				return
			}
			switch fault {
			case "failed result outbox":
				runner.Kinds = map[string]Kind{"DeviceCommissioning": fixture.kind}
				runner.Access = prepareJournalTest(func(context.Context, Assignment) (any, *custody.Refusal) {
					dir := store.deviceDir(testDevice)
					must(os.MkdirAll(dir, 0700))
					must(os.WriteFile(filepath.Join(dir, "results"), nil, 0600))
					return nil, &custody.Refusal{Reason: ReasonBMCUnavailable}
				})
			case "failed claim completion":
				api.failUpdate = func(obj *unstructured.Unstructured) bool {
					done, _, _ := unstructured.NestedBool(obj.Object, "status", "finished")
					return done
				}
			}
			_, err = runner.Run(ctx, assignment)
			if fault == "missing finished outbox" {
				must(err)
				must(os.RemoveAll(filepath.Join(store.deviceDir(testDevice), "results")))
			} else if err == nil {
				t.Fatal("unconfirmed result reported")
			}
			if fault == "failed result outbox" {
				must(os.Remove(filepath.Join(store.deviceDir(testDevice), "results")))
			}
			api.failUpdate = nil
			finished, _, _ := unstructured.NestedBool(api.object.Object, "status", "finished")
			claim, _, _ := unstructured.NestedString(api.object.Object, "status", "claim")
			if finished != (fault == "missing finished outbox") || finished != (claim == "") {
				t.Fatalf("claim %q, finished %t", claim, finished)
			}
			if _, err := runner.Run(ctx, assignment); !errors.Is(err, errJournalHeld) {
				t.Fatalf("replacement: %v", err)
			}
		})
	}
	must(first.RetainCommissioning(assignment))
	competitor, err := open()
	must(err)
	var winner *runLock
	api.beforeUpdate = func() { winner, err = competitor.claimAssignment(ctx, assignment); must(err) }
	if _, err := first.claimAssignment(ctx, assignment); !apierrors.IsConflict(err) {
		t.Fatalf("lost concurrent claim: %v", err)
	}
	sends := 0
	work := Work{Assignment: assignment, store: competitor, claim: winner.claim}
	recovery := assignment
	recovery.Fence++
	recovery.Operation = ops.OperationReference{Kind: "DeviceRecovery", Name: "recover"}
	spec := ops.DeviceRecoverySpec{Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}}
	spec.DeviceRef.Name = deviceName(testDevice)
	spec.Creator.Username, spec.Creator.UID = "staff", "staff-uid"
	spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "verified quiescence"}
	recovery.Inputs, err = json.Marshal(spec)
	must(err)
	recovery.InputDigest, err = custody.SpecDigest(spec)
	must(err)
	digest, err := recovery.Digest()
	must(err)
	must(os.Mkdir(filepath.Join(ledger, "quiescence"), 0700))
	review := func() {
		must(writeAtomic(filepath.Join(ledger, "quiescence"), digest+".json", map[string]any{"journalUID": api.object.GetUID(), "resourceVersion": api.object.GetResourceVersion(), "recoveryDigest": digest, "evidence": "synthetic verified drain", "executorAndEffectsQuiescent": true, "status": api.object.Object["status"]}))
	}
	fencer := Runner{Store: first}
	lost := errors.New("reboot response lost")
	err = work.Step(ctx, Step{Name: "reboot", Send: func(context.Context) error {
		entries, err := competitor.Journal(testDevice)
		must(err)
		if len(entries) != 1 || entries[0].State != StepIntended || entries[0].Operation != assignment.Key() {
			t.Fatal("intent absent before reboot")
		}
		review()
		if err := fencer.Fence(ctx, recovery); !errors.Is(err, errJournalHeld) {
			t.Fatalf("paused executor not excluded: %v", err)
		}
		if report, err := first.PeekFence(testDevice); err != nil || report.Seen != assignment.Fence || report.RecoveryDigest != "" {
			t.Fatalf("false stop: %+v, %v", report, err)
		}
		sends++
		return lost
	}})
	if !errors.Is(err, lost) {
		t.Fatal(err)
	}
	restarted, err := open()
	must(err)
	access := &countedMemberAccess{Access: fixture.runner.Access}
	runner := Runner{Store: restarted, Results: NewResults(restarted), Access: access, Site: binding.Cell}
	if _, err := runner.Run(ctx, assignment); !errors.Is(err, errJournalHeld) || access.calls != 0 || sends != 1 {
		t.Fatalf("replacement ran: %v, accesses %d, sends %d", err, access.calls, sends)
	}
	newer := assignment
	newer.Fence++
	if err := restarted.RetainCommissioning(newer); !errors.Is(err, errJournalHeld) {
		t.Fatal(err)
	}
	changed := assignment
	changed.Snapshot.Extra = map[string]string{}
	for key, value := range assignment.Snapshot.Extra {
		changed.Snapshot.Extra[key] = value
	}
	changed.Snapshot.Extra[custody.PhysicalOperationUIDKey] = "replacement"
	if err := restarted.RetainCommissioning(changed); !errors.Is(err, ErrStaleFence) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(restarted.deviceDir(testDevice), "state.json")); !os.IsNotExist(err) {
		t.Fatal("unexpected filesystem journal", err)
	}
	retained := api.object.DeepCopy()
	winner.release()
	t.Run("legacy finished commissioning without receipt", func(t *testing.T) {
		api.object = retained.DeepCopy()
		must(competitor.done(testDevice, assignment.Fence, assignment.Key(), "reboot", winner.claim))
		status := api.object.Object["status"].(map[string]any)
		status["finished"], status["claim"] = true, ""
		delete(status, "completions")
		delete(status, "outcomeUnknown")
		before := api.object.GetResourceVersion()
		if err := restarted.RetainCommissioning(newer); !errors.Is(err, errJournalHeld) {
			t.Fatal("legacy state admitted commissioning", err)
		}
		if err := fencer.Fence(ctx, recovery); !errors.Is(err, errJournalHeld) {
			t.Fatal("legacy state admitted unreviewed recovery", err)
		}
		review()
		path := filepath.Join(ledger, "quiescence", digest+".json")
		valid, err := os.ReadFile(path)
		must(err)
		for field, duplicate := range map[string]string{`"executorAndEffectsQuiescent":`: `"executorAndEffectsQuiescent":false,`, `"finished":`: `"finished":false,`} {
			if !strings.Contains(string(valid), field) {
				t.Fatal("missing fixture field", field)
			}
			must(os.WriteFile(path, []byte(strings.Replace(string(valid), field, duplicate+field, 1)), 0600))
			if err := fencer.Fence(ctx, recovery); !errors.Is(err, errJournalHeld) {
				t.Fatal("ambiguous review accepted", field, err)
			}
		}
		if api.object.GetResourceVersion() != before {
			t.Fatal("held legacy state was modified")
		}
		review()
		must(fencer.Fence(ctx, recovery))
	})
	for _, done := range []bool{false, true} {
		api.object = retained.DeepCopy()
		if done {
			must(competitor.done(testDevice, assignment.Fence, assignment.Key(), "reboot", winner.claim))
		}
		review()
		changedRecovery := recovery
		changedRecovery.Operation.Name = "different"
		if err := fencer.Fence(ctx, changedRecovery); !errors.Is(err, errJournalHeld) {
			t.Fatal("accepted different recovery", err)
		}
		stale := api.object.DeepCopy()
		api.beforeUpdate = func() { _, err := api.UpdateStatus(ctx, stale, metav1.UpdateOptions{}); must(err) }
		if err := fencer.Fence(ctx, recovery); !apierrors.IsConflict(err) {
			t.Fatalf("takeover didn't lose CAS: %v", err)
		}
		if err := fencer.Fence(ctx, recovery); !errors.Is(err, errJournalHeld) {
			t.Fatal("stale owner review accepted", err)
		}
		review()
		must(fencer.Fence(ctx, recovery))
		if _, err := api.UpdateStatus(ctx, stale, metav1.UpdateOptions{}); !apierrors.IsConflict(err) {
			t.Fatal("stale writer", err)
		}
		old := *competitor
		old.claim = winner.claim
		_, resultErr := NewResults(&old).Put(testDevice, custody.SiteResult{Device: deviceName(testDevice), Operation: assignment.Operation, Fence: assignment.Fence})
		for _, err := range []error{
			old.PutRecord(testDevice, assignment.Fence, "preflight", "old", true),
			old.PutRecord(testDevice, recovery.Fence, "preflight", "old", true),
			old.RewriteRecord(testDevice, "preflight", "old", true), old.DeleteRecord(testDevice, "preflight", "old"), resultErr,
			winner.finishClaim(ctx, nil), old.done(testDevice, assignment.Fence, assignment.Key(), "reboot", winner.claim), old.ConfirmStopped(testDevice, recovery.Fence),
		} {
			if !errors.Is(err, errJournalHeld) {
				t.Fatal("late write", err)
			}
		}
		entries, err := first.Journal(testDevice)
		must(err)
		if len(entries) != 1 || entries[0].Fence != assignment.Fence || (entries[0].State == StepDone) != done || sends != 1 {
			t.Fatal("changed or replayed prior step", entries, sends)
		}
	}
	for _, fault := range []string{"missing", "replaced", "blank status", "missing steps"} {
		t.Run(fault, func(t *testing.T) {
			api.object = retained.DeepCopy()
			switch fault {
			case "missing":
				api.object = nil
			case "replaced":
				api.object.SetUID("replacement")
			case "blank status":
				delete(api.object.Object, "status")
			case "missing steps":
				unstructured.RemoveNestedField(api.object.Object, "status", "journal")
			}
			if _, err := open(); err == nil {
				t.Fatal("accepted damaged history")
			}
			if _, err := runner.Run(ctx, assignment); err == nil || access.calls != 0 {
				t.Fatal("existing worker accepted damaged history")
			}
		})
	}
}
