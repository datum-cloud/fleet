package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

func TestRuntimeOwnerEnrollmentTwoMemberDevices(t *testing.T) {
	previous := memberProfile
	memberProfile = "commissioning"
	t.Cleanup(func() { memberProfile = previous })
	t.Setenv("FLEET_SITE_PROVIDER", "redfish")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reject := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected refusal")
		}
	}
	ledger, root := t.TempDir(), t.TempDir()
	must(os.Chmod(root, 0700))
	must(os.Chmod(ledger, 0700))
	must(os.WriteFile(filepath.Join(ledger, "confirmed.json"), []byte("[]"), 0600))
	ctx := t.Context()
	api := fake.NewSimpleDynamicClient(runtime.NewScheme())
	hub := coordination.Hub{API: api, Namespace: coordinationNamespace, Cell: "site-a"}
	for i := 1; i <= 2; i++ {
		name := fmt.Sprintf("server-%d", i)
		device := "assets/" + name
		binding := site.MemberBinding{Device: device, UID: "uid-" + name, Project: "project-a", Cell: hub.Cell}
		dir := filepath.Join(root, "devices", fmt.Sprintf("%x", sha256.Sum256([]byte(device)))[:32])
		must(os.MkdirAll(dir, 0700))
		journal := filepath.Join(dir, "state.json")
		seed, err := json.Marshal(map[string]any{"device": device, "memberBinding": binding, "fence": 4, "stopped": 4})
		must(err)
		must(os.WriteFile(journal, seed, 0600))
		entry := site.MemberEnrollment{Binding: binding, Target: redfish.Target{Device: device, Endpoint: fmt.Sprintf("https://192.0.2.%d:443", i), SystemID: "System.1", SystemUUID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i)}, Pin: strings.Repeat(fmt.Sprintf("%02x", i), 32), CredentialNamespace: "credentials", CredentialUID: "secret-" + name, JournalSHA256: fmt.Sprintf("%x", sha256.Sum256(seed))}
		spec := ops.DeviceRecoverySpec{OperationEnvelope: ops.OperationEnvelope{DeviceRef: ops.DeviceReference{Name: name}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "inspect"}}}, Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}, Evidence: ops.RecoveryEvidence{ObservedAt: metav1.Now(), Summary: "synthetic"}}
		spec.Creator.UID = "staff-id"
		spec.Creator.Username = "staff"
		inputs, err := json.Marshal(spec)
		must(err)
		digest, err := custody.SpecDigest(spec)
		must(err)
		now := time.Now().UTC()
		assignment := site.Assignment{Device: device, Operation: ops.OperationReference{Kind: "DeviceRecovery", Name: "recover-" + name}, Fence: 5, AdmittedAt: now, Deadline: now.Add(time.Hour), Inputs: inputs, InputDigest: digest, Snapshot: ops.DeviceSnapshot{Extra: map[string]string{custody.PhysicalOperationUIDKey: "op-" + name, custody.PhysicalCustodyUIDKey: "custody-" + name, custody.PhysicalDeviceUIDKey: binding.UID, custody.PhysicalRouteKey: "route"}}}
		must(hub.Deliver(ctx, assignment, nil))
		handoff := coordination.AssignmentName(assignment)
		cell := coordination.Cell{API: api, Name: hub.Cell, Namespace: coordinationNamespace}
		selectWork := func(project string) (*site.Store, error) {
			return cell.SelectMember(ctx, handoff, ledger, root, project, false)
		}
		_, err = selectWork(binding.Project)
		reject(err)
		wrong := entry
		wrong.JournalSHA256 = strings.Repeat("f", 64)
		reject(site.ConfirmMember(ledger, root, wrong))
		decisionJSON, err := json.Marshal(entry)
		must(err)
		decision, err := site.ParseMemberDecision(strings.NewReader(string(decisionJSON)))
		must(err)
		outcomes := make(chan error, 2)
		for range 2 {
			go func() { outcomes <- site.ConfirmMember(ledger, root, decision) }()
		}
		must(<-outcomes)
		must(<-outcomes)
		wrong = entry
		wrong.CredentialUID += "-replacement"
		reject(site.ConfirmMember(ledger, root, wrong))
		_, err = selectWork("other-project")
		reject(err)
		store, err := selectWork(binding.Project)
		must(err)
		if cell.Enrollment.Target != entry.Target || !store.BoundTo(entry.RetainedBinding()) {
			t.Fatal("incorrect selection")
		}
		ledgerFile := filepath.Join(ledger, "confirmed.json")
		confirmed, err := os.ReadFile(ledgerFile)
		must(err)
		_, _, err = hub.Fence(ctx, device)
		must(err)
		report, err := api.Resource(coordination.Resource).Namespace(coordinationNamespace).Get(ctx, coordination.ReportName(device), metav1.GetOptions{})
		must(err)
		publish := func() error { return cell.Publish(ctx, report.DeepCopy(), store, site.NewResults(store)) }
		changed, err := json.Marshal([]site.MemberEnrollment{wrong})
		must(err)
		for _, invalid := range [][]byte{[]byte("[]"), changed, []byte("{")} {
			must(os.WriteFile(ledgerFile, invalid, 0600))
			cell.ReadBoot = func(context.Context) (*coordination.CommissioningBoot, error) {
				t.Fatal("revoked observer contacted hardware")
				return nil, nil
			}
			reject(publish())
			reject(runSiteWorker(ctx, nil, &cell, handoff, store))
			seen, stopped, err := store.Peek(device)
			must(err)
			if seen != 4 || stopped != 4 {
				t.Fatal("revoked recovery changed fence")
			}
		}
		must(os.WriteFile(ledgerFile, confirmed, 0600))
		resource := api.Resource(coordination.Resource).Namespace(coordinationNamespace)
		object, err := resource.Get(ctx, handoff, metav1.GetOptions{})
		must(err)
		object.SetUID(types.UID("first-" + name))
		_, err = resource.Update(ctx, object, metav1.UpdateOptions{})
		must(err)
		if _, err := cell.CurrentLaunch(ctx, ledger, binding.Project, handoff); err != coordination.ErrNotDelivered {
			t.Fatalf("filesystem-only enrollment authorized launch: %v", err)
		}
		must(runSiteWorker(ctx, nil, &cell, handoff, store))
		seen, stopped, err := store.Peek(device)
		must(err)
		if seen != 5 || stopped != 5 {
			t.Fatal("recovery was not retained")
		}
		settled, err := os.ReadFile(journal)
		must(err)
		for _, change := range []string{"seen", "stopped", "digest", "decision"} {
			cell.ReadBoot = func(context.Context) (*coordination.CommissioningBoot, error) {
				if change == "decision" {
					must(os.WriteFile(ledgerFile, changed, 0600))
				} else {
					var state map[string]json.RawMessage
					must(json.Unmarshal(settled, &state))
					switch change {
					case "seen":
						state["fence"] = json.RawMessage(`6`)
					case "stopped":
						state["stopped"] = json.RawMessage(`4`)
					case "digest":
						delete(state, "recoveryDigest")
					}
					data, err := json.Marshal(state)
					must(err)
					must(os.WriteFile(journal, data, 0600))
				}
				return &coordination.CommissioningBoot{Target: "Pxe", Enabled: "Once"}, nil
			}
			before := len(api.Actions())
			reject(publish())
			if len(api.Actions()) != before {
				t.Fatalf("published changed %s", change)
			}
			must(os.WriteFile(journal, settled, 0600))
			must(os.WriteFile(ledgerFile, confirmed, 0600))
		}
		cell.ReadBoot = nil
		must(site.ConfirmMember(ledger, root, entry))
		assignment.Operation = ops.OperationReference{Kind: "DeviceCommissioning", Name: "commission-" + name}
		assignment.Fence++
		assignment.Snapshot.BMCEndpoint = entry.Target.Endpoint
		assignment.Snapshot.SystemUUID = entry.Target.SystemUUID
		assignment.Snapshot.BMCPublicKeySHA256 = entry.Pin
		must(hub.Deliver(ctx, assignment, nil))
		handoff = coordination.AssignmentName(assignment)
		_, err = selectWork(binding.Project)
		must(err)
		reject(cell.WorkWithRunner(ctx, handoff, store, func() (*site.Runner, error) {
			must(os.WriteFile(ledgerFile, changed, 0600))
			return &site.Runner{Store: store}, nil
		}))
		after, err := os.ReadFile(journal)
		must(err)
		if !bytes.Equal(after, settled) {
			t.Fatal("commissioning retained after owner decision changed")
		}
		must(os.WriteFile(ledgerFile, confirmed, 0600))
		for j, mutate := range []func(*site.Assignment){func(a *site.Assignment) { a.Snapshot.Extra[custody.PhysicalDeviceUIDKey] = "other" }, func(a *site.Assignment) { a.Snapshot.BMCEndpoint = "https://192.0.2.254:443" }, func(a *site.Assignment) { a.Snapshot.SystemUUID = "other" }, func(a *site.Assignment) { a.Snapshot.BMCPublicKeySHA256 = "other" }, func(a *site.Assignment) { a.Snapshot.Extra[custody.SnapshotSystemID] = "other" }} {
			altered := assignment
			altered.Snapshot.Extra = map[string]string{}
			for key, value := range assignment.Snapshot.Extra {
				altered.Snapshot.Extra[key] = value
			}
			altered.Operation.Name += fmt.Sprint(j)
			mutate(&altered)
			must(hub.Deliver(ctx, altered, nil))
			handoff = coordination.AssignmentName(altered)
			_, err = selectWork(binding.Project)
			reject(err)
		}
		defer func() {
			must(os.Remove(journal))
			_, _, err = site.SelectMember(ledger, root, binding.Project, hub.Cell, device)
			reject(err)
			reject(site.ConfirmMember(ledger, root, entry))
		}()
	}
}
