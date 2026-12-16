package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"

	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
	"go.miloapis.com/service-catalog/pkg/activation"

	"go.datum.net/fleet/internal/bmcsession/machineaction"
)

var metalService = activation.ServiceInfo{
	ObjectName:     "metal",
	CanonicalName:  serviceName,
	DisplayName:    "Bare Metal",
	Description:    "Bare-metal machine allocation and lifecycle management.",
	EnablementMode: servicesv1alpha1.EnablementModeGatedByProvider,
}

// fakeEntitlements is a project's ServiceEntitlements. It cannot write.
type fakeEntitlements struct {
	items   []servicesv1alpha1.ServiceEntitlement
	created int
}

func (f *fakeEntitlements) List(context.Context) (*servicesv1alpha1.ServiceEntitlementList, error) {
	return &servicesv1alpha1.ServiceEntitlementList{Items: f.items}, nil
}

func (f *fakeEntitlements) Get(_ context.Context, name string) (*servicesv1alpha1.ServiceEntitlement, error) {
	for i := range f.items {
		if f.items[i].Name == name {
			return &f.items[i], nil
		}
	}
	return nil, errors.New("not found")
}

func (f *fakeEntitlements) Create(context.Context, *servicesv1alpha1.ServiceEntitlement) error {
	f.created++
	return errors.New("the fake does not create")
}

func (f *fakeEntitlements) Delete(context.Context, *servicesv1alpha1.ServiceEntitlement) error {
	return errors.New("the fake does not delete")
}

func (f *fakeEntitlements) Watch(context.Context, string, string) (watch.Interface, error) {
	return nil, errors.New("the fake does not watch")
}

func entitlement(phase servicesv1alpha1.EntitlementPhase, ready metav1.ConditionStatus, reason string) servicesv1alpha1.ServiceEntitlement {
	e := servicesv1alpha1.ServiceEntitlement{ObjectMeta: metav1.ObjectMeta{Name: "metal", CreationTimestamp: metav1.Now()}}
	e.Spec.ServiceRef.Name = "metal"
	e.Status.ServiceName = serviceName
	e.Status.Phase = phase
	e.Status.Conditions = []metav1.Condition{{Type: servicesv1alpha1.ConditionTypeReady, Status: ready, Reason: reason, Message: "Synthetic status.", LastTransitionTime: metav1.Now()}}
	return e
}

var errSessionsReached = errors.New("synthetic: the session API was reached")

// withProject runs the plugin as datumctl would for project-a, with the
// catalog and entitlements faked and the session API replaced.
func withProject(t *testing.T, entitlements *fakeEntitlements) *[]string {
	t.Helper()
	pluginEnv(t, map[string]string{"DATUM_API_HOST": "api.example.test", "DATUM_PROJECT": "project-a", "DATUM_CREDENTIALS_HELPER": "/bin/false"})
	var calls []string
	stub(t, &resolveService, func(context.Context) (activation.ServiceInfo, error) {
		calls = append(calls, "catalog")
		return metalService, nil
	})
	stub(t, &newEntitlements, func(project string) (activation.EntitlementClient, error) {
		calls = append(calls, "entitlements:"+project)
		return entitlements, nil
	})
	stub(t, &newSessions, func(credentials) (machineaction.Sessions, error) {
		calls = append(calls, "sessions")
		return nil, errSessionsReached
	})
	return &calls
}

func stub[T any](t *testing.T, target *T, value T) {
	t.Helper()
	saved := *target
	*target = value
	t.Cleanup(func() { *target = saved })
}

// TestActivationGate: every session command checks the project's Bare
// Metal entitlement first, and runs only when it is active. It never
// requests access, and exits with the SDK's documented codes.
func TestActivationGate(t *testing.T) {
	cases := []struct {
		name   string
		items  []servicesv1alpha1.ServiceEntitlement
		code   int
		stderr string
	}{
		{"active", []servicesv1alpha1.ServiceEntitlement{entitlement(servicesv1alpha1.EntitlementPhaseActive, metav1.ConditionTrue, "Entitled")}, exitError, errSessionsReached.Error()},
		{"not requested", nil, activation.ExitNotEnabled, "datumctl metal access request"},
		{"pending", []servicesv1alpha1.ServiceEntitlement{entitlement(servicesv1alpha1.EntitlementPhasePendingApproval, metav1.ConditionFalse, "PendingApproval")}, activation.ExitPending, ""},
		{"denied", []servicesv1alpha1.ServiceEntitlement{entitlement(servicesv1alpha1.EntitlementPhaseRejected, metav1.ConditionFalse, "Rejected")}, activation.ExitDeniedOrRevoked, ""},
	}
	commands := [][]string{{"bmc", "machine-a"}, {"power", "status", "machine-a"}, {"power", "cycle", "machine-a"}, {"boot", "pxe", "--restart", "machine-a"}}
	for _, tc := range cases {
		for _, args := range commands {
			t.Run(tc.name+"/"+strings.Join(args[:len(args)-1], " "), func(t *testing.T) {
				entitlements := &fakeEntitlements{items: tc.items}
				calls := withProject(t, entitlements)
				code, _, stderr := execute(args...)
				if code != tc.code || !strings.Contains(stderr, tc.stderr) {
					t.Fatalf("run = %d, want %d; stderr %q", code, tc.code, stderr)
				}
				reached := strings.Join(*calls, ",")
				if want := tc.code == exitError; strings.Contains(reached, "sessions") != want {
					t.Fatalf("calls = %s", reached)
				}
				if !strings.HasPrefix(reached, "catalog,entitlements:project-a") {
					t.Fatalf("calls = %s", reached)
				}
				if entitlements.created != 0 {
					t.Fatal("a session command requested access")
				}
			})
		}
	}
}

// TestKubeconfigSkipsTheGate: a kubeconfig is not a Datum Cloud project,
// so there is no Bare Metal access to check. The standalone smoke runs the
// plugin this way.
func TestKubeconfigSkipsTheGate(t *testing.T) {
	calls := withProject(t, &fakeEntitlements{})
	for _, args := range [][]string{{"bmc", "--kubeconfig", "/nonexistent", "machine-a"}, {"power", "on", "--kubeconfig", "/nonexistent", "--context", "lab", "machine-a"}} {
		*calls = nil
		code, _, stderr := execute(args...)
		if code != exitError || !strings.Contains(stderr, errSessionsReached.Error()) || strings.Join(*calls, ",") != "sessions" {
			t.Fatalf("run(%q) = %d %q, calls %v", args, code, stderr, *calls)
		}
	}
}

// TestAccessIsNotGated: access reports the state, whatever it is.
func TestAccessIsNotGated(t *testing.T) {
	withProject(t, &fakeEntitlements{})
	code, stdout, stderr := execute("access")
	if code != 0 || !strings.Contains(stdout, "Bare Metal (metal.datumapis.com)") || !strings.Contains(stdout, "project-a") {
		t.Fatalf("access = %d %q %q", code, stdout, stderr)
	}
	code, stdout, _ = execute("access", "-o", "json")
	if code != 0 || !strings.Contains(stdout, `"state": "NotRequested"`) {
		t.Fatalf("access -o json = %d %q", code, stdout)
	}
}

func TestAccessRequestAsksTheProvider(t *testing.T) {
	entitlements := &fakeEntitlements{}
	withProject(t, entitlements)
	if code, _, _ := execute("access", "request", "--message", "synthetic reason"); code == 0 || entitlements.created != 1 {
		t.Fatalf("request = %d, created %d", code, entitlements.created)
	}
}
