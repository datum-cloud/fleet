package bmcwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmctest"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

func faultAccess(bmc *bmctest.Server, timeout time.Duration) site.RedfishAccess {
	return site.RedfishAccess{Credentials: credentials{pin: bmc.Pin}, Snapshot: func(site.Assignment) bool { return true },
		Dial: func(endpoint, username, password, pin string) (*redfish.Client, error) {
			return redfish.NewPinnedClient(endpoint, username, password, pin, timeout)
		}}
}

func faultRunner(access site.RedfishAccess) *site.Runner {
	store := site.NewStore(nil)
	return &site.Runner{Site: "site-example-a", Store: store, Results: site.NewResults(store), Begun: &site.ProcessBeginnings{}, Poll: 10 * time.Millisecond, Access: access,
		Kinds: map[string]site.Kind{Kind: Reset{Within: 20 * time.Second, Poll: 10 * time.Millisecond}}}
}

func faultAssignment(t *testing.T, bmc *bmctest.Server, method ops.BMCResetMethod) site.Assignment {
	t.Helper()
	inputs, err := json.Marshal(ops.DeviceBMCResetSpec{OperationEnvelope: ops.OperationEnvelope{Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "the BMC stopped answering"}}},
		ExpectedSystemUUID: bmctest.SystemUUID, Method: method})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(inputs)
	return site.Assignment{Device: device, Operation: ops.OperationReference{Kind: Kind, Name: "server-example-001-bmcreset-a"}, Fence: 1,
		AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Minute), InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: bmc.URL, SystemUUID: bmctest.SystemUUID, BMCPublicKeySHA256: bmc.Pin, Extra: map[string]string{custody.SnapshotSystemID: bmctest.SystemID}}}
}

func TestWhatASiteRecordsForEachBMCFault(t *testing.T) {
	const healthy = 5 * time.Second
	for name, test := range map[string]struct {
		fault     bmctest.Fault
		timeout   time.Duration
		operation string
		reset     string
		posts     []string
		method    ops.BMCResetMethod
	}{
		"the System fails and the rest answers": {fault: bmctest.SystemFails, timeout: healthy, operation: custody.ReasonBMCSystemUnanswered,
			posts: []string{"ForceRestart"}, method: ops.BMCResetRedfish},
		"Redfish refuses everyone with 401": {fault: bmctest.RefusesEveryone, timeout: healthy, operation: custody.ReasonBMCUnavailable,
			method: ops.BMCResetIPMI},
		"Redfish refuses everyone with 403": {fault: bmctest.Fault{RefuseStatus: http.StatusForbidden}, timeout: healthy, operation: custody.ReasonBMCUnavailable,
			method: ops.BMCResetIPMI},
		"Redfish never replies": {fault: bmctest.NeverReplies, timeout: time.Second, operation: custody.ReasonBMCUnavailable,
			reset: custody.ReasonBMCUnavailable},
		"the TLS handshake never finishes": {fault: bmctest.NeverHandshakes, timeout: time.Second, operation: custody.ReasonBMCUnavailable,
			reset: custody.ReasonBMCUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := bmctest.New(t, test.fault)
			access := faultAccess(bmc, test.timeout)
			work := faultAssignment(t, bmc, "")
			if _, refusal := access.Prepare(context.Background(), work); refusal == nil || refusal.Reason != test.operation {
				t.Errorf("an ordinary operation is refused with %+v, want %s", refusal, test.operation)
			}
			coldResets := 0
			access.ColdReset = func(context.Context, string, string, string) error {
				coldResets++
				bmc.Restart()
				return nil
			}
			result, err := faultRunner(access).Run(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			if test.reset != "" {
				if result.Phase != ops.PhaseFailed || result.Reason != test.reset || coldResets != 0 || len(bmc.Resets()) != 0 {
					t.Fatalf("result = %+v, Redfish resets %v, %d over IPMI; want %s and nothing sent", result, bmc.Resets(), coldResets, test.reset)
				}
				requireDeclared(t, result.Reason)
				return
			}
			if result.Phase != ops.PhaseSucceeded || result.Reason != "" {
				t.Fatalf("result = %+v", result)
			}
			if evidence := decoded(t, result); evidence.Method != test.method || evidence.SystemBefore != ops.BMCSystemUnanswered || evidence.Proof != ops.BMCResetSystemRecovered {
				t.Errorf("evidence = %s", result.Evidence)
			}
			if !slices.Equal(bmc.Resets(), test.posts) || (coldResets == 1) != (test.method == ops.BMCResetIPMI) {
				t.Errorf("Redfish resets %v, %d over IPMI", bmc.Resets(), coldResets)
			}
		})
	}
}

func TestStaffCanColdResetABMCThatNeverReplies(t *testing.T) {
	bmc := bmctest.New(t, bmctest.NeverReplies)
	access := faultAccess(bmc, time.Second)
	access.ColdReset = func(context.Context, string, string, string) error {
		bmc.Restart()
		return nil
	}
	result, err := faultRunner(access).Run(context.Background(), faultAssignment(t, bmc, ops.BMCResetIPMI))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || decoded(t, result).Method != ops.BMCResetIPMI || len(bmc.Resets()) != 0 {
		t.Fatalf("result = %+v", result)
	}
}
