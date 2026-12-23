package custody

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// commissioningVectors is read by this test and by the staff portal's
// ui/provider/src/lib/commissioning.test.ts, so the request the portal sends
// and the digest it pins are Go's.
var commissioningVectors = filepath.Join("..", "..", "ui", "provider", "src", "lib", "commissioning-vectors.json")

type commissioningVector struct {
	Name string `json:"name"`
	// Device, Plan, Creator and Reason are the inputs, kept as written.
	Device  json.RawMessage `json:"device"`
	Plan    json.RawMessage `json:"plan"`
	Creator json.RawMessage `json:"creator"`
	Reason  string          `json:"reason"`
	// Digest is PlanDigest of the plan, and Request what
	// hack/commissioning-request prints, without its empty status and
	// creation time.
	Digest  string          `json:"digest"`
	Request json.RawMessage `json:"request"`
}

// TestCommissioningVectors holds the shared vectors to Go's current output.
// After a deliberate change, or a new case, rewrite them with
//
//	UPDATE_COMMISSIONING_VECTORS=1 go test ./internal/custody -run TestCommissioningVectors
func TestCommissioningVectors(t *testing.T) {
	stored, err := os.ReadFile(commissioningVectors)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []commissioningVector `json:"cases"`
	}
	if err := json.Unmarshal(stored, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) == 0 {
		t.Fatal("no vectors")
	}
	for index := range file.Cases {
		vector := &file.Cases[index]
		device, plan, creator := &inventory.Device{}, &ops.DeviceCommissioningPlan{}, ops.Creator{}
		for _, input := range []struct {
			data json.RawMessage
			into any
		}{{vector.Device, device}, {vector.Plan, plan}, {vector.Creator, &creator}} {
			if err := json.Unmarshal(input.data, input.into); err != nil {
				t.Fatalf("%s: %v", vector.Name, err)
			}
		}
		if vector.Digest, err = PlanDigest(plan); err != nil {
			t.Fatalf("%s: %v", vector.Name, err)
		}
		request, err := NewCommissioning(device, plan, creator, vector.Reason)
		if err != nil {
			t.Fatalf("%s: %v", vector.Name, err)
		}
		request.APIVersion, request.Kind = ops.GroupVersion.String(), "DeviceCommissioning"
		if pinned, err := Pins(request.Spec.Plan.ApprovedPlanReference, plan); err != nil || !pinned {
			t.Fatalf("%s: the request does not pin its plan: %v", vector.Name, err)
		}
		vector.Request = withoutServerFields(t, request)
	}
	var want bytes.Buffer
	encoder := json.NewEncoder(&want)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(file); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(stored, want.Bytes()) {
		return
	}
	if os.Getenv("UPDATE_COMMISSIONING_VECTORS") == "" {
		t.Fatalf("%s does not match Go; rewrite it with UPDATE_COMMISSIONING_VECTORS=1 and run the portal's tests", commissioningVectors)
	}
	if err := os.WriteFile(commissioningVectors, want.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// withoutServerFields is the request as a client may send it: Go also prints
// a null creation time and an empty status, which only the server writes.
func withoutServerFields(t *testing.T, request *ops.DeviceCommissioning) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "status")
	delete(fields["metadata"].(map[string]any), "creationTimestamp")
	if data, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	return data
}
