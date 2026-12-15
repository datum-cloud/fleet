package allocation

import (
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

func exampleSession(n int, machine Machine) *fleetv1.MachineManagementSession {
	return &fleetv1.MachineManagementSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: machine.Namespace, Name: "session-example", UID: types.UID(uid(800 + n))},
		Spec: fleetv1.MachineManagementSessionSpec{
			MachineRef: fleetv1.MachineReference{Name: machine.Name}, Profile: ops.ProfileObserve,
			ClientPublicKey: "ed25519:" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" + "=",
		},
	}
}

// TestASessionNeverCrossesProjects covers two projects whose Machines share
// a namespace and name. Project B names project A's Machine, allocation and
// session, and finds nothing of A's.
func TestASessionNeverCrossesProjects(t *testing.T) {
	e := startEnv(t)
	e.server(1)
	e.offering.Spec.Access = fleetv1.AccessPolicy{ManagementSessionProfiles: []ops.ManagementProfile{ops.ProfileObserve}}
	if err := e.admin.Update(e.ctx, e.offering); err != nil {
		t.Fatal(err)
	}
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	a, b := machine(1), machine(2)
	session := exampleSession(1, a)
	machineA := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: a.Namespace, Name: a.Name, UID: a.UID}}

	// Project B's Machine and session do not match A's allocation.
	machineB := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: b.Namespace, Name: b.Name, UID: b.UID}}
	otherNamespace := exampleSession(1, a)
	otherNamespace.Namespace = "elsewhere"
	otherMachine := exampleSession(1, a)
	otherMachine.Spec.MachineRef.Name = "another"
	noUID := exampleSession(1, a)
	noUID.UID = ""
	otherConsumerUID := a
	otherConsumerUID.ConsumerUID = b.ConsumerUID
	otherConsumer := a
	otherConsumer.Consumer = b.Consumer
	otherMachineUID := a
	otherMachineUID.UID = b.UID
	for name, test := range map[string]struct {
		owner   Machine
		machine *fleetv1.Machine
		session *fleetv1.MachineManagementSession
	}{
		"B's Machine on A's allocation":  {b, machineB, exampleSession(2, b)},
		"B's consumer UID":               {otherConsumerUID, machineA, session},
		"B's consumer reference":         {otherConsumer, machineA, session},
		"B's Machine UID":                {otherMachineUID, machineA, session},
		"B's Machine object":             {a, machineB, session},
		"a session in another namespace": {a, machineA, otherNamespace},
		"a session naming another":       {a, machineA, otherMachine},
		"a session with no UID":          {a, machineA, noUID},
	} {
		if _, err := e.allocator.OpenSession(e.ctx, held, test.owner, test.machine, test.session); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if sessions, err := e.allocator.allocationSessions(e.ctx, held.Name); err != nil || len(sessions) != 0 {
		t.Fatalf("a refused session created %d operations, %v", len(sessions), err)
	}

	operation, err := e.allocator.OpenSession(e.ctx, held, a, machineA, session)
	if err != nil {
		t.Fatal(err)
	}
	// Only A's consumer finds A's operation, by A's session UID.
	if found, err := e.allocator.Session(e.ctx, a.ConsumerUID, session.UID); err != nil || found == nil || found.Name != operation.Name {
		t.Fatalf("A's session = %v, %v", found, err)
	}
	if found, err := e.allocator.Session(e.ctx, b.ConsumerUID, session.UID); err != nil || found != nil {
		t.Fatalf("B found A's session: %v, %v", found, err)
	}
}

// TestAWithdrawnProfileStopsNewSessions covers a provider that takes a
// profile away from an offering after a Machine accepted it.
func TestAWithdrawnProfileStopsNewSessions(t *testing.T) {
	e := startEnv(t)
	e.server(1)
	e.offering.Spec.Access = fleetv1.AccessPolicy{PowerControl: true, ManagementSessionProfiles: []ops.ManagementProfile{ops.ProfileObserve, ops.ProfileBoot}}
	if err := e.admin.Update(e.ctx, e.offering); err != nil {
		t.Fatal(err)
	}
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	a := machine(1)
	machineA := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: a.Namespace, Name: a.Name, UID: a.UID}}
	boot := exampleSession(1, a)
	boot.Spec.Profile = ops.ProfileBoot

	e.offering.Spec.Access.ManagementSessionProfiles = []ops.ManagementProfile{ops.ProfileObserve}
	if err := e.admin.Update(e.ctx, e.offering); err != nil {
		t.Fatal(err)
	}
	if _, err := e.allocator.OpenSession(e.ctx, held, a, machineA, boot); !errors.Is(err, ErrSessionProfile) {
		t.Fatalf("a withdrawn profile: err = %v", err)
	}
	observe := exampleSession(2, a)
	if _, err := e.allocator.OpenSession(e.ctx, held, a, machineA, observe); err != nil {
		t.Fatalf("a profile still offered: %v", err)
	}
}
