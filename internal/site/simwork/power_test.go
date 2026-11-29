package simwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
)

const (
	device   = "fleet-provider/server-example-001"
	endpoint = "https://[2001:db8::1]"
	uuid     = "00000000-0000-4000-8000-0000000000a1"
	key      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func powerRunner(t *testing.T) *site.Runner {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := site.OpenStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &site.Runner{Site: "site-example-a", Store: store, Results: site.NewResults(store), Poll: 10 * time.Millisecond,
		Access: fixture.Access{Enrollment: fixture.Enrollment{device: {BMCEndpoint: endpoint, SystemUUID: uuid, BMCPublicKeySHA256: key, Disks: []string{"disk-0"}}}},
		Kinds:  map[string]site.Kind{"DevicePowerOperation": Power{}}}
}

func powerAssignment(uid string, fence int64, action ops.PowerAction) site.Assignment {
	inputs, _ := json.Marshal(ops.DevicePowerOperationSpec{Action: action, MachineGeneration: 2,
		OperationEnvelope: ops.OperationEnvelope{Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: "alloc-example"}}}})
	sum := sha256.Sum256(inputs)
	return site.Assignment{Device: device, Operation: ops.OperationReference{Kind: "DevicePowerOperation", Name: "alloc-example-power-" + uid}, Fence: fence,
		AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Minute), InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: endpoint, SystemUUID: uuid, BMCPublicKeySHA256: key}}
}

// TestARestartIsProvenOnlyByItsResetTime requires a simulated restart to move
// the server's reset time: a server that ignores the reset stays on, which
// proves nothing.
func TestARestartIsProvenOnlyByItsResetTime(t *testing.T) {
	for name, unresponsive := range map[string]bool{"the server restarts": false, "the server ignores the reset": true} {
		t.Run(name, func(t *testing.T) {
			r := powerRunner(t)
			if err := WriteServer(r.Store, device, Server{Power: "On", Unresponsive: unresponsive}); err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(context.Background(), powerAssignment("op-restart", 1, ops.PowerForceRestart))
			if err != nil {
				t.Fatal(err)
			}
			want := ops.PhaseSucceeded
			if unresponsive {
				want = ops.PhaseOutcomeUnknown
			}
			if result.Phase != want {
				t.Fatalf("result = %+v, want %s", result, want)
			}
			if result.Phase == ops.PhaseSucceeded {
				spec := ops.DevicePowerOperationSpec{Action: ops.PowerForceRestart}
				kind, operation := custody.DevicePowerOperationKind(), &ops.DevicePowerOperation{Spec: spec}
				canonical, err := kind.Evidence(operation, result.Evidence)
				if err != nil {
					t.Fatalf("the coordinator would refuse the evidence %s: %v", result.Evidence, err)
				}
				if err := kind.ProvesSuccess(operation, canonical); err != nil {
					t.Fatalf("the coordinator would not count the success %s: %v", result.Evidence, err)
				}
			}
		})
	}
}

// TestAResumedRunReportsTheReadBeforeItsCommand stops a run after its reset
// step is done but before its result is kept. The run that replaces it sends
// nothing and reports the power read made before the command, so custody
// counts the success.
func TestAResumedRunReportsTheReadBeforeItsCommand(t *testing.T) {
	r := powerRunner(t)
	if err := WriteServer(r.Store, device, Server{Power: "Off"}); err != nil {
		t.Fatal(err)
	}
	work := powerAssignment("op-resume", 1, ops.PowerOn)
	first, err := r.Run(context.Background(), work)
	if err != nil || first.Phase != ops.PhaseSucceeded {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if err := r.Results.Forget(device, first); err != nil {
		t.Fatal(err)
	}
	// The replacement reads the server a second later, already on.
	time.Sleep(1100 * time.Millisecond)
	resumed, err := r.Run(context.Background(), work)
	if err != nil || resumed.Phase != ops.PhaseSucceeded {
		t.Fatalf("resumed = %+v, %v", resumed, err)
	}
	spec := ops.DevicePowerOperationSpec{Action: ops.PowerOn}
	kind, operation := custody.DevicePowerOperationKind(), &ops.DevicePowerOperation{Spec: spec}
	canonical, err := kind.Evidence(operation, resumed.Evidence)
	if err != nil {
		t.Fatalf("the coordinator would refuse the evidence %s: %v", resumed.Evidence, err)
	}
	if err := kind.ProvesSuccess(operation, canonical); err != nil {
		t.Fatalf("the coordinator would not count the success %s: %v", resumed.Evidence, err)
	}
	var evidence ops.PowerEvidence
	if err := json.Unmarshal(resumed.Evidence, &evidence); err != nil || evidence.Power.Before.State != ops.PowerStateOff || evidence.RequestSentAt == nil {
		t.Fatalf("evidence = %s", resumed.Evidence)
	}
}

// TestAResumedRunReportsTheJournaledCommand resumes a run whose reset an
// earlier run journaled and sent, left unfinished or finished seconds
// later. The server already shows the effect. The resumed run sends
// nothing, never mistakes the effect for a server that needed no command,
// and proves a restart against the journaled send time.
func TestAResumedRunReportsTheJournaledCommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action ops.PowerAction
		done   bool
	}{
		{"a power on left unfinished", ops.PowerOn, false},
		{"a restart left unfinished", ops.PowerForceRestart, false},
		{"a restart finished seconds after its send", ops.PowerForceRestart, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := powerRunner(t)
			work := powerAssignment("op-journaled", 1, tc.action)
			sent := metav1.NewTime(time.Now().UTC().Add(-3 * time.Second).Truncate(time.Second))
			before := "On"
			if tc.action == ops.PowerOn {
				before = "Off"
			}
			payload, _ := json.Marshal(resetPayload{Before: ops.PowerObservation{State: ops.ObservedPowerState(before), ObservedAt: sent}, SentAt: sent})
			key := custody.OperationKey(work.Operation, work.Fence)
			if err := r.Store.Raise(device, work.Fence); err != nil {
				t.Fatal(err)
			}
			if _, _, err := r.Store.IntendWithPayload(device, work.Fence, key, "reset", payload); err != nil {
				t.Fatal(err)
			}
			if tc.done {
				if err := r.Store.Done(device, work.Fence, key, "reset"); err != nil {
					t.Fatal(err)
				}
			}
			// The earlier run's command took effect.
			if err := WriteServer(r.Store, device, Server{Power: "On", LastReset: &sent}); err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(context.Background(), work)
			if err != nil || result.Phase != ops.PhaseSucceeded {
				t.Fatalf("result = %+v, %v", result, err)
			}
			spec := ops.DevicePowerOperationSpec{Action: tc.action}
			kind, operation := custody.DevicePowerOperationKind(), &ops.DevicePowerOperation{Spec: spec}
			canonical, err := kind.Evidence(operation, result.Evidence)
			if err != nil {
				t.Fatalf("the coordinator would refuse the evidence %s: %v", result.Evidence, err)
			}
			if err := kind.ProvesSuccess(operation, canonical); err != nil {
				t.Fatalf("the coordinator would not count the success %s: %v", result.Evidence, err)
			}
			var evidence ops.PowerEvidence
			if err := json.Unmarshal(result.Evidence, &evidence); err != nil || evidence.RequestSentAt == nil || !evidence.RequestSentAt.Equal(&sent) || string(evidence.Power.Before.State) != before {
				t.Fatalf("evidence = %s", result.Evidence)
			}
		})
	}
}
