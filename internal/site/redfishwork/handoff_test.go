package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

func TestScopedWithdrawalRetainsPersistentRuntime(t *testing.T) {
	gate := newGate(t)
	boot := gate.admit("operation", 1, address)
	boot.Scope, boot.SubnetID = "boot", 1
	if err := gate.store.PutRecord(device, 1, bootRecords, boot.Operation, boot); err != nil {
		t.Fatal(err)
	}
	gate.server.BootScope, gate.server.BootSubnetID = "boot", 1
	gate.server.DHCPBaseRevision = strings.Repeat("a", 64)
	gate.server.DHCPInstances = []string{"dhcp-a"}
	gate.server.RuntimeReservations = func() ([]bootnet.Reservation, error) {
		return []bootnet.Reservation{{Scope: "runtime", SubnetID: 2, Purpose: "runtime", OwnerUID: "claim", MAC: mac, Address: "198.51.100.20"}}, nil
	}
	gate.config.DHCPBaseRevision = gate.server.DHCPBaseRevision
	gate.config.DHCPInstances = gate.server.DHCPInstances
	var err error
	gate.handler, err = gate.server.DHCPHandler(syncToken)
	if err != nil {
		t.Fatal(err)
	}
	apply := func() bootnet.Feed {
		fetch := gate.serve("GET", "/dhcp/v2/reservations", "dhcp-a", "")
		var feed bootnet.Feed
		if fetch.Code != http.StatusOK || json.Unmarshal(fetch.Body.Bytes(), &feed) != nil {
			t.Fatalf("fetch: %s", fetch.Body)
		}
		encoded, _ := json.Marshal(bootnet.Applied{Instance: "dhcp-a", Feed: feed})
		if post := gate.serve("POST", "/dhcp/v2/applied", "", string(encoded)); post.Code != http.StatusNoContent {
			t.Fatalf("post: %s", post.Body)
		}
		return feed
	}
	apply()
	if err := gate.reserved(boot); err != nil {
		t.Fatal(err)
	}
	gate.close(boot)
	feed := apply()
	if err := gate.withdrawn(boot); err != nil {
		t.Fatal(err)
	}
	if !feed.HasScoped("runtime", "runtime", "claim", mac, "198.51.100.20") {
		t.Fatal("runtime reservation was withdrawn with boot")
	}
	if response := gate.serve("GET", "/dhcp/v1/reservations", "dhcp-a", ""); response.Code != http.StatusNotFound {
		t.Fatal("v1 served scoped feed")
	}
	gate.server.RuntimeReservations = func() ([]bootnet.Reservation, error) { return nil, errors.New("provider unreachable") }
	if _, err := gate.server.Reservations(); err == nil {
		t.Fatal("unavailable allocation source became empty feed")
	}
}

func TestTransitionReceiptBindsEveryHandoffIdentity(t *testing.T) {
	work := &site.Work{Assignment: site.Assignment{Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "install"}, Fence: 3, Snapshot: ops.DeviceSnapshot{BootMACAddress: mac}}}
	input := ops.RuntimeNetworkInput{Scope: "runtime", SubnetID: 2, Claim: ops.RuntimeClaimReference{UID: "claim"}, Address: "192.0.2.20"}
	receipt := NetworkTransitionReceipt{Operation: work.Key(), Fence: 3, ClaimUID: "claim", Scope: "runtime", SubnetID: 2, MAC: mac, Address: input.Address, BackendRevision: "readback-revision", Readback: true}
	if !receipt.matches(work, input) {
		t.Fatal("exact receipt refused")
	}
	for name, mutate := range map[string]func(*NetworkTransitionReceipt){
		"operation": func(value *NetworkTransitionReceipt) { value.Operation = "other" },
		"fence":     func(value *NetworkTransitionReceipt) { value.Fence++ },
		"claim":     func(value *NetworkTransitionReceipt) { value.ClaimUID = "other" },
		"scope":     func(value *NetworkTransitionReceipt) { value.Scope = "boot" },
		"subnet":    func(value *NetworkTransitionReceipt) { value.SubnetID++ },
		"MAC":       func(value *NetworkTransitionReceipt) { value.MAC = "02:00:00:00:00:02" },
		"address":   func(value *NetworkTransitionReceipt) { value.Address = "192.0.2.21" },
		"revision":  func(value *NetworkTransitionReceipt) { value.BackendRevision = "" },
		"readback":  func(value *NetworkTransitionReceipt) { value.Readback = false },
	} {
		changed := receipt
		mutate(&changed)
		if changed.matches(work, input) {
			t.Errorf("%s mismatch accepted", name)
		}
	}
}

func TestRuntimeOperationWithoutAdapterSendsNothing(t *testing.T) {
	lab := newLab(t)
	runner := runner(t, lab)
	spec := installSpec()
	spec.RuntimeNetwork = &ops.RuntimeNetworkInput{Scope: "runtime", SubnetID: 2}
	result, err := runner.Run(context.Background(), assignment(lab, "DeviceInstallation", "runtime", 1, spec))
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || lab.effectCount() != 0 {
		t.Fatalf("result=%+v err=%v effects=%d", result, err, lab.effectCount())
	}
}

func TestRuntimePreparationFailurePreventsInstallerEffects(t *testing.T) {
	lab := newLab(t)
	runner := runner(t, lab)
	config := runner.Kinds["DeviceInstallation"].(Installation).Config
	config.RuntimeHandoff = &orderedRuntime{lab: lab, prepareFail: true}
	config.fixtureRuntimeTransport = true
	config.Synced = true
	config.DHCPInstances = []string{"dhcp-a"}
	config.DHCPBaseRevision = strings.Repeat("a", 64)
	config.BootScope, config.BootSubnetID = "boot", 1
	runner.Kinds["DeviceInstallation"] = Installation{config}
	spec := installSpec()
	spec.BootNetwork = bootNetwork()
	spec.RuntimeNetwork = &ops.RuntimeNetworkInput{Scope: "runtime", SubnetID: 2, Interface: spec.BootInterface, Firmware: "bios"}
	result, err := runner.Run(context.Background(), assignment(lab, "DeviceInstallation", "prepare-failure", 1, spec))
	if err != nil || result.Phase != ops.PhaseOutcomeUnknown || lab.effectCount() != 0 {
		t.Fatalf("preparation failure caused installer effects: %+v %v effects=%d", result, err, lab.effectCount())
	}
	records, err := runner.Store.Records(bootRecords)
	if err != nil || len(records) != 0 {
		t.Fatalf("preparation failure published boot: %v %v", records, err)
	}
}

func TestRuntimeDoesNotAcceptOldPoweredOffDiskReceipt(t *testing.T) {
	lab := newLab(t)
	runner := runner(t, lab)
	config := runner.Kinds["DeviceInstallation"].(Installation).Config
	config.RuntimeHandoff = unavailableRuntime{}
	work := &site.Work{Assignment: assignment(lab, "DeviceInstallation", "runtime", 1, installSpec())}
	connection, refusal := runner.Access.Prepare(context.Background(), work.Assignment)
	if refusal != nil {
		t.Fatal(refusal)
	}
	work.Connection = connection
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := config.completeRuntime(ctx, work, ops.RuntimeNetworkInput{}, "disk"); err == nil {
		t.Fatal("Off was accepted as running OS proof")
	}
}

type unavailableRuntime struct{}

func (unavailableRuntime) Prepare(context.Context, *site.Work) error {
	return errors.New("no enrollment")
}

type orderedRuntime struct {
	prepareFail bool
	lab         *lab
	fail        bool
	transitions int
	proofs      int
}

func (runtime *orderedRuntime) Prepare(context.Context, *site.Work) error {
	if runtime.prepareFail {
		return errors.New("enrollment unavailable")
	}
	return nil
}

func (runtime *orderedRuntime) Installed(_ context.Context, work *site.Work) error {
	if runtime.lab.onCount() < 1 {
		return errors.New("installer not run")
	}
	return nil
}

func (runtime *orderedRuntime) Transition(_ context.Context, work *site.Work, input ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error) {
	runtime.transitions++
	if !work.Journaled("installer-verified") {
		return NetworkTransitionReceipt{}, errors.New("checkpoint not retained")
	}
	runtime.lab.mu.Lock()
	defer runtime.lab.mu.Unlock()
	if runtime.lab.power != "Off" {
		return NetworkTransitionReceipt{}, errors.New("transition before power off")
	}
	if runtime.fail {
		return NetworkTransitionReceipt{}, errors.New("unknown switch state")
	}
	runtime.lab.silent = true
	return runtime.receipt(work, input), nil
}

func (runtime *orderedRuntime) receipt(work *site.Work, input ops.RuntimeNetworkInput) NetworkTransitionReceipt {
	return NetworkTransitionReceipt{Operation: work.Key(), Fence: work.Fence, ClaimUID: input.Claim.UID, Scope: input.Scope, SubnetID: input.SubnetID, MAC: mac, Address: input.Address, BackendRevision: "readback", Readback: true}
}

func (runtime *orderedRuntime) ObserveTransition(_ context.Context, work *site.Work, input ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error) {
	if runtime.transitions != 1 || runtime.fail {
		return NetworkTransitionReceipt{}, errors.New("no exact switch readback")
	}
	return runtime.receipt(work, input), nil
}

func (runtime *orderedRuntime) VerifyRuntime(_ context.Context, work *site.Work, _ ops.RuntimeNetworkInput) error {
	if !work.Journaled("runtime-network-transition") || runtime.lab.onCount() != 2 {
		return errors.New("disk boot not authorized")
	}
	runtime.proofs++
	return nil
}

func TestRuntimeHandoffOrdersCheckpointTransitionAndLiveProof(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "unknown transition"
		}
		t.Run(name, func(t *testing.T) {
			lab := newLab(t)
			runner := runner(t, lab)
			runtime := &orderedRuntime{lab: lab, fail: fail}
			config := runner.Kinds["DeviceInstallation"].(Installation).Config
			config.RuntimeHandoff = runtime
			config.fixtureRuntimeTransport = true
			config.Synced = true
			config.DHCPInstances = []string{"dhcp-a"}
			config.DHCPBaseRevision = strings.Repeat("a", 64)
			config.BootScope, config.BootSubnetID = "boot", 1
			config.ContactQuiet = time.Millisecond
			runner.Kinds["DeviceInstallation"] = Installation{config}
			spec := installSpec()
			spec.BootNetwork = bootNetwork()
			spec.RuntimeNetwork = &ops.RuntimeNetworkInput{Scope: "runtime", SubnetID: 2, Interface: "primary", Claim: ops.RuntimeClaimReference{Namespace: "consumer", Name: "claim", UID: "claim-uid"}, Address: "198.51.100.20", ConfigDigest: "sha256:" + strings.Repeat("b", 64), Firmware: "bios"}
			server := BootServer{Store: runner.Store, BootRoot: lab.bootRoot, DHCPInstances: config.DHCPInstances, BootScope: config.BootScope, BootSubnetID: config.BootSubnetID, DHCPBaseRevision: config.DHCPBaseRevision,
				RuntimeReservations: func() ([]bootnet.Reservation, error) {
					return []bootnet.Reservation{{Scope: "runtime", SubnetID: 2, Purpose: "runtime", OwnerUID: "claim-uid", MAC: mac, Address: "198.51.100.20"}}, nil
				}}
			handler, err := server.DHCPHandler(syncToken)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					request, _ := newRequest("GET", "/dhcp/v2/reservations", "")
					request.Header.Set(bootnet.InstanceHeader, "dhcp-a")
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)
					var feed bootnet.Feed
					if response.Code == http.StatusOK && json.Unmarshal(response.Body.Bytes(), &feed) == nil {
						encoded, _ := json.Marshal(bootnet.Applied{Instance: "dhcp-a", Feed: feed})
						post, _ := newRequest("POST", "/dhcp/v2/applied", string(encoded))
						handler.ServeHTTP(httptest.NewRecorder(), post)
					}
					if sleep(ctx, 5*time.Millisecond) != nil {
						return
					}
				}
			}()
			result, err := runner.Run(ctx, assignment(lab, "DeviceInstallation", "runtime", 1, spec))
			if err != nil {
				t.Fatal(err)
			}
			if runtime.transitions != 1 {
				t.Fatalf("transitions=%d result=%+v", runtime.transitions, result)
			}
			if fail {
				if result.Phase != ops.PhaseOutcomeUnknown || lab.onCount() != 1 || runtime.proofs != 0 {
					t.Fatalf("unknown transition booted runtime: %+v", result)
				}
			} else {
				if result.Phase != ops.PhaseSucceeded || lab.onCount() != 2 || runtime.proofs != 1 {
					t.Fatalf("runtime result=%+v proofs=%d", result, runtime.proofs)
				}
				lab.mu.Lock()
				power := lab.power
				lab.mu.Unlock()
				if power != "On" {
					t.Fatal("runtime did not remain on")
				}
			}
		})
	}
}

func (unavailableRuntime) Installed(context.Context, *site.Work) error {
	return errors.New("no receipt")
}
func (unavailableRuntime) Transition(context.Context, *site.Work, ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error) {
	return NetworkTransitionReceipt{}, errors.New("no backend")
}
func (unavailableRuntime) ObserveTransition(context.Context, *site.Work, ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error) {
	return NetworkTransitionReceipt{}, errors.New("no readback")
}
func (unavailableRuntime) VerifyRuntime(context.Context, *site.Work, ops.RuntimeNetworkInput) error {
	return errors.New("no authenticated proof")
}
