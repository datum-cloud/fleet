package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

type syntheticCommission struct {
	sends     int
	unknown   bool
	interrupt context.CancelFunc
}

type journalRoundTrip func(*http.Request) (*http.Response, error)

func (trip journalRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return trip(req) }

func (*syntheticCommission) Prepare(context.Context, site.Assignment) (any, *custody.Refusal) {
	return nil, nil
}
func (*syntheticCommission) Check(context.Context, *site.Work) *custody.Refusal { return nil }
func (kind *syntheticCommission) Run(ctx context.Context, work *site.Work) (any, error) {
	if err := work.Store().PutRecord(work.Device, work.Fence, "preflight", work.Key(), "synthetic"); err != nil {
		return nil, err
	}
	err := work.Step(ctx, site.Step{Name: "synthetic", Send: func(context.Context) error {
		kind.sends++
		if kind.unknown {
			return fmt.Errorf("unconfirmed synthetic effect")
		}
		return nil
	}})
	if err == nil && kind.interrupt != nil {
		kind.interrupt()
		return nil, ctx.Err()
	}
	return "synthetic", err
}

func TestJournalMemberSelectionRBAC(t *testing.T) {
	for _, outcome := range []string{"success", "unknown", "interrupted", "outbox-only"} {
		t.Run(outcome, func(t *testing.T) { testJournalSelection(t, outcome) })
	}
}

func testJournalSelection(t *testing.T, outcome string) {
	unknown, interrupted := outcome == "unknown", outcome == "interrupted"
	orphan := outcome == "outbox-only"
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires local envtest binaries")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	env := envtest.Environment{CRDDirectoryPaths: []string{"../../config/site/commissioning-journal/crd.yaml", "../../config/multiplane/coordination/crd.yaml"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	must(err)
	t.Cleanup(func() { must(env.Stop()) })
	admin, err := kubernetes.NewForConfig(cfg)
	must(err)
	hubAPI, err := dynamic.NewForConfig(cfg)
	must(err)
	ns := coordinationNamespace
	_, err = admin.CoreV1().Namespaces().Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
	must(err)
	blockRecoveryClaim := false
	identity := func(user string, rules []rbac.PolicyRule) dynamic.Interface {
		u, err := env.AddUser(envtest.User{Name: user}, nil)
		must(err)
		config := u.Config()
		if user == "worker" {
			config.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return journalRoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.Method == "PUT" && strings.HasSuffix(req.URL.Path, "/status") {
						data, err := io.ReadAll(req.Body)
						req.Body.Close()
						if err != nil {
							return nil, err
						}
						req.Body = io.NopCloser(bytes.NewReader(data))
						var update struct {
							Status struct {
								Finished bool
								Fence    int64
								Claim    string
							}
						}
						if err := json.Unmarshal(data, &update); err != nil {
							return nil, err
						}
						if (orphan && update.Status.Fence == 1 && update.Status.Finished) || (blockRecoveryClaim && update.Status.Fence == 2 && update.Status.Claim != "") {
							return nil, fmt.Errorf("synthetic interruption before status commit")
						}
					}
					return next.RoundTrip(req)
				})
			})
		}
		api, err := dynamic.NewForConfig(config)
		must(err)
		roles := admin.RbacV1()
		_, err = roles.Roles(ns).Create(ctx, &rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: user}, Rules: rules}, metav1.CreateOptions{})
		must(err)
		_, err = roles.RoleBindings(ns).Create(ctx, &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: user}, Subjects: []rbac.Subject{{Kind: "User", APIGroup: rbac.GroupName, Name: user}}}, metav1.CreateOptions{})
		must(err)
		return api
	}
	journal := site.JournalResource
	rule := func(resource, verb string, names ...string) rbac.PolicyRule {
		return rbac.PolicyRule{APIGroups: []string{journal.Group}, Resources: []string{resource}, Verbs: []string{verb}, ResourceNames: names}
	}
	initializer := identity("initializer", []rbac.PolicyRule{rule(journal.Resource, "create"), rule(journal.Resource+"/status", "update")})
	hub := coordination.Hub{API: hubAPI, Namespace: ns, Cell: "site-a"}
	ledger, root, evidence := t.TempDir(), t.TempDir(), t.TempDir()
	for _, path := range []string{ledger, root, evidence} {
		must(os.Chmod(path, 0700))
	}
	must(os.WriteFile(filepath.Join(ledger, "confirmed.json"), []byte("[]"), 0600))
	var assignments []site.Assignment
	var names []string
	for index := 1; index <= 2; index++ {
		name := fmt.Sprintf("server-%d", index)
		device := "assets/" + name
		binding := site.MemberBinding{Device: device, UID: "uid-" + name, Project: "project-a", Cell: hub.Cell}
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(binding.UID)))
		names = append(names, "device-"+sum[:32]+"."+sum[32:])
		dir := filepath.Join(root, "devices", fmt.Sprintf("%x", sha256.Sum256([]byte(device)))[:32])
		must(os.MkdirAll(dir, 0700))
		seed, err := json.Marshal(map[string]any{"device": device, "memberBinding": binding, "fence": 0, "stopped": 0})
		must(err)
		must(os.WriteFile(filepath.Join(dir, "state.json"), seed, 0600))
		entry := site.MemberEnrollment{Binding: binding, Target: redfish.Target{Device: device, Endpoint: fmt.Sprintf("https://192.0.2.%d:443", index), SystemID: "System.1", SystemUUID: fmt.Sprintf("00000000-0000-4000-8000-%012d", index)}, Pin: strings.Repeat("ab", 32), CredentialNamespace: "credentials", CredentialUID: "secret-" + name, JournalSHA256: fmt.Sprintf("%x", sha256.Sum256(seed))}
		must(site.ConfirmJournalMember(ctx, initializer.Resource(journal).Namespace(ns), ledger, root, entry))
		now := time.Now()
		assignment := site.Assignment{Operation: ops.OperationReference{Kind: "DeviceCommissioning", Name: "commission-" + name}, Device: device, Fence: 1, AdmittedAt: now, Deadline: now.Add(time.Minute), Inputs: json.RawMessage(`{}`), InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{}`))), Snapshot: ops.DeviceSnapshot{BMCEndpoint: entry.Target.Endpoint, SystemUUID: entry.Target.SystemUUID, BMCPublicKeySHA256: entry.Pin}}
		assignments = append(assignments, assignment)
		must(hub.Deliver(ctx, assignment, nil))
	}
	manifest, err := os.ReadFile("../../config/site/commissioning-journal/roles.yaml")
	must(err)
	templates := map[string][]rbac.PolicyRule{}
	for _, doc := range strings.Split(string(manifest), "\n---\n") {
		var role rbac.Role
		must(yaml.Unmarshal([]byte(doc), &role))
		for i := range role.Rules {
			if len(role.Rules[i].ResourceNames) != 1 || role.Rules[i].ResourceNames[0] != "unassigned" {
				t.Fatal("not a scoped role template")
			}
			role.Rules[i].ResourceNames = []string{names[0]}
		}
		templates[role.Name] = role.Rules
	}
	worker := identity("worker", append(templates["commissioning-journal-worker-template"], rule(coordination.Resource.Resource, "get")))
	observer := identity("observer", append(templates["commissioning-journal-observer-template"], rule(coordination.Resource.Resource, "get"), rule(coordination.Resource.Resource+"/status", "update")))
	selectMember := func(api dynamic.Interface, name string, observe bool) (*coordination.Cell, *site.Store, error) {
		cell := &coordination.Cell{API: api, Namespace: ns, Name: hub.Cell, KubernetesJournal: true}
		store, err := cell.SelectMember(ctx, name, ledger, evidence, "project-a", observe)
		return cell, store, err
	}
	assignment := assignments[0]
	handoff := coordination.AssignmentName(assignment)
	kind := &syntheticCommission{unknown: unknown}
	cell, store, err := selectMember(worker, handoff, false)
	must(err)
	runner := &site.Runner{Store: store, Results: site.NewResults(store), Site: hub.Cell, Access: kind, Kinds: map[string]site.Kind{"DeviceCommissioning": kind}}
	if orphan {
		if err := cell.Work(ctx, handoff, runner); err == nil {
			t.Fatal("unconfirmed finish succeeded")
		}
		if err := cell.Work(ctx, handoff, runner); err == nil {
			t.Fatal("orphan outbox replay succeeded")
		}
	} else if interrupted {
		workerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		kind.interrupt = cancel
		if err := cell.Work(workerCtx, handoff, runner); err != context.Canceled {
			t.Fatal("worker not interrupted", err)
		}
		if err := cell.Work(ctx, handoff, runner); err == nil {
			t.Fatal("held claim reopened")
		}
	} else {
		must(cell.Work(ctx, handoff, runner))
		must(cell.Work(ctx, handoff, runner))
	}
	if kind.sends != 1 {
		t.Fatalf("sent %d times", kind.sends)
	}
	for _, role := range []struct {
		api     dynamic.Interface
		observe bool
	}{{worker, false}, {observer, true}} {
		_, _, err := selectMember(role.api, coordination.AssignmentName(assignments[1]), role.observe)
		if !apierrors.IsForbidden(err) {
			t.Fatalf("cross-device selection: %v", err)
		}
		other, err := hubAPI.Resource(journal).Namespace(ns).Get(ctx, names[1], metav1.GetOptions{})
		must(err)
		_, err = role.api.Resource(journal).Namespace(ns).UpdateStatus(ctx, other, metav1.UpdateOptions{})
		if !apierrors.IsForbidden(err) {
			t.Fatalf("cross-device write: %v", err)
		}
	}
	observed, store, err := selectMember(observer, handoff, true)
	must(err)
	journalAPI := observer.Resource(journal).Namespace(ns)
	obj, err := journalAPI.Get(ctx, names[0], metav1.GetOptions{})
	must(err)
	if _, err = journalAPI.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("observer wrote status: %v", err)
	}
	publish := func(cell *coordination.Cell, store *site.Store, name string) *unstructured.Unstructured {
		handoffs := observer.Resource(coordination.Resource).Namespace(ns)
		obj, err := handoffs.Get(ctx, name, metav1.GetOptions{})
		must(err)
		must(cell.Publish(ctx, obj, store, site.NewResults(store)))
		published, err := handoffs.Get(ctx, name, metav1.GetOptions{})
		must(err)
		return published
	}
	commissionName := handoff
	held := func() {
		cell, store, err := selectMember(observer, commissionName, true)
		must(err)
		api := observer.Resource(coordination.Resource).Namespace(ns)
		obj, err := api.Get(ctx, commissionName, metav1.GetOptions{})
		must(err)
		if err := cell.Publish(ctx, obj, store, site.NewResults(store)); err == nil {
			t.Fatal("observer accepted result without matching receipt")
		}
		obj, err = api.Get(ctx, commissionName, metav1.GetOptions{})
		must(err)
		if _, present, err := unstructured.NestedMap(obj.Object, "status", "observation", "result"); err != nil || present {
			t.Fatalf("unexpected observer result: %v %v", obj, err)
		}
	}
	if orphan {
		held()
	} else if !unknown {
		result := publish(observed, store, handoff)
		phase, _, _ := unstructured.NestedString(result.Object, "status", "observation", "result", "phase")
		expected := ops.PhaseSucceeded
		if interrupted {
			expected = ""
		}
		if phase != string(expected) {
			t.Fatalf("result not delivered: %v", result.Object["status"])
		}
	}
}
