package site

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"golang.org/x/sys/unix"
)

type countedMemberAccess struct {
	Access
	calls int
}

func (access *countedMemberAccess) Prepare(ctx context.Context, assignment Assignment) (any, *custody.Refusal) {
	access.calls++
	return access.Access.Prepare(ctx, assignment)
}

func TestMemberAdmissionWaitsForStateBeforeReadingAuthority(t *testing.T) {
	for _, kind := range []string{"DeviceCommissioning", "DeviceRecovery"} {
		edits := []string{"remove", "replace", "reroute", "unchanged"}
		if kind == "DeviceRecovery" {
			edits = append(edits, "expired", "canceled")
		}
		for _, edit := range edits {
			t.Run(kind+"/"+edit, func(t *testing.T) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				fixture := newSharedFixture(t, testUUID)
				fixture.access().CommissioningDevice = testDevice
				runner := fixture.runner
				access := &countedMemberAccess{Access: runner.Access}
				runner.Access = access
				ledger := t.TempDir()
				must(os.Chmod(ledger, 0700))
				binding := MemberBinding{Device: testDevice, UID: "device-uid", Project: "provider", Cell: runner.Site}
				dir := runner.Store.deviceDir(testDevice)
				must(os.MkdirAll(dir, 0700))
				journal := func() []byte { data, err := os.ReadFile(filepath.Join(dir, "state.json")); must(err); return data }
				must(writeAtomic(dir, "state.json", deviceState{Device: testDevice, Binding: &binding, Fence: 4, Stopped: 4}))
				entry := MemberEnrollment{Binding: binding, Target: redfish.Target{Device: testDevice, Endpoint: fixture.bmc.server.URL, SystemUUID: testUUID, SystemID: "A"}, Pin: fixture.bmc.pin(), CredentialNamespace: "credentials", CredentialUID: "secret-uid", JournalSHA256: journalDigest(journal())}
				must(writeAtomic(ledger, "confirmed.json", []MemberEnrollment{}))
				must(ConfirmMember(ledger, runner.Store.root, entry))
				_, store, err := SelectMember(ledger, runner.Store.root, binding.Project, binding.Cell, testDevice)
				must(err)
				runner.Store, runner.Results = store, NewResults(store)
				runner.Kinds[kind] = fixture.kind
				assignment := fixture.assignment(5, "admission")
				assignment.Operation.Kind = kind
				assignment.Snapshot.Extra = map[string]string{custody.PhysicalRouteKey: "route", custody.PhysicalOperationUIDKey: "op", custody.PhysicalCustodyUIDKey: "custody", custody.PhysicalDeviceUIDKey: binding.UID, custody.SnapshotSystemID: "A"}
				if kind == "DeviceRecovery" {
					spec := ops.DeviceRecoverySpec{Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}}
					spec.DeviceRef.Name = deviceName(testDevice)
					spec.Creator.Username, spec.Creator.UID = "staff", "staff-uid"
					spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "inspection"}
					assignment.Inputs, err = json.Marshal(spec)
					must(err)
					assignment.InputDigest, err = custody.SpecDigest(spec)
					must(err)
				}
				before := journal()
				state, err := os.OpenFile(filepath.Join(dir, "state.lock"), os.O_RDWR, 0)
				must(err)
				defer state.Close()
				must(unix.Flock(int(state.Fd()), unix.LOCK_EX))
				waiting := make(chan struct{})
				acquired := make(chan struct{}, 1)
				store.backing.(*directory).flock = func(fd, how int) error {
					select {
					case <-waiting:
					default:
						if err := unix.Flock(fd, how|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
							return errors.New("expected state lock contention")
						}
						close(waiting)
					}
					err := unix.Flock(fd, how)
					select {
					case acquired <- struct{}{}:
					default:
					}
					return err
				}
				done := make(chan error, 1)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var expired atomic.Bool
				if edit == "expired" {
					runner.Now = func() time.Time {
						if expired.Load() {
							return assignment.Deadline
						}
						return assignment.Deadline.Add(-time.Second)
					}
				}
				go func() {
					if kind == "DeviceRecovery" {
						done <- runner.Fence(ctx, assignment)
						return
					}
					result, err := runner.Run(t.Context(), assignment)
					if err == nil && result.Phase != ops.PhaseSucceeded {
						err = errors.New(result.Message)
					}
					done <- err
				}()
				select {
				case <-waiting:
				case err := <-done:
					t.Fatal("did not reach state lock:", err)
				case <-time.After(5 * time.Second):
					t.Fatal("state lock not reached")
				}
				transition, err := os.OpenFile(filepath.Join(ledger, "transition.lock"), os.O_RDWR, 0)
				must(err)
				defer transition.Close()
				must(unix.Flock(int(transition.Fd()), unix.LOCK_EX|unix.LOCK_NB))
				publication, err := os.OpenFile(filepath.Join(ledger, "owner.lock"), os.O_RDWR, 0)
				must(err)
				defer publication.Close()
				must(unix.Flock(int(publication.Fd()), unix.LOCK_EX|unix.LOCK_NB))
				if edit == "remove" {
					must(writeAtomic(ledger, "confirmed.json", []MemberEnrollment{}))
				} else if edit == "replace" {
					entry.CredentialUID = "replacement"
					must(writeAtomic(ledger, "confirmed.json", []MemberEnrollment{entry}))
				} else if edit == "reroute" {
					entry.TCPGateway = "new-gateway.example:8443"
					must(writeAtomic(ledger, "confirmed.json", []MemberEnrollment{entry}))
				}
				must(state.Close())
				select {
				case <-acquired:
				case <-time.After(5 * time.Second):
					t.Fatal("state lock not acquired")
				}
				if edit == "expired" {
					expired.Store(true)
				}
				if edit == "canceled" {
					cancel()
				}
				must(publication.Close())
				must(transition.Close())
				must(os.Chmod(filepath.Join(ledger, "owner.lock"), 0400))
				select {
				case err = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("admission deadlocked")
				}
				if edit != "unchanged" {
					if edit == "expired" && !errors.Is(err, context.DeadlineExceeded) || edit == "canceled" && !errors.Is(err, context.Canceled) {
						t.Fatalf("unexpected refusal: %v", err)
					}
					if err == nil || !bytes.Equal(before, journal()) || access.calls != 0 || fixture.bmc.count(any_) != 0 || fixture.kind.runs.Load() != 0 {
						t.Fatalf("refusal changed state or reached hardware: %v", err)
					}
					_, found, readErr := runner.Results.Get(testDevice, assignment.Operation, assignment.Fence)
					must(readErr)
					if found {
						t.Fatal("refusal emitted a result")
					}
					return
				}
				must(err)
				var retained deviceState
				must(json.Unmarshal(journal(), &retained))
				if retained.Admission == nil || retained.Stopped != 5 || retained.Fence != 5 {
					t.Fatal("authorized admission not retained")
				}
				if kind == "DeviceRecovery" {
					digest, err := assignment.Digest()
					must(err)
					if retained.RecoveryDigest != digest || fixture.bmc.count(any_) != 0 {
						t.Fatal("bad recovery proof or hardware contact")
					}
				} else if fixture.kind.runs.Load() != 1 {
					t.Fatal("commissioning did not run")
				}
			})
		}
	}
}
