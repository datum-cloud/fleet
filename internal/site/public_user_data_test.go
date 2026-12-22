package site

import (
	"context"
	"encoding/json"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sealed"
)

// The site takes exactly as many input bytes as admission allows, so no
// admitted installation is too large to deliver.
func TestAnAssignmentTakesInputsAtTheAdmissionLimit(t *testing.T) {
	assignment := newFixture(t, testUUID).assignment(1, "op")
	assignment.Inputs = make(json.RawMessage, custody.MaxAssignmentInputs)
	if err := assignment.Validate(); err != nil {
		t.Fatal(err)
	}
}

// Without an install worker, or with one that does not say, a runner carries
// no public user-data; a static report never does.
func TestARunnerCarriesNoPublicUserDataUnlessItsWorkerSays(t *testing.T) {
	for name, kinds := range map[string]map[string]Kind{
		"no kinds":                   nil,
		"a worker that does not say": {"DeviceInstallation": &fakeKind{}},
	} {
		if (&Runner{Kinds: kinds}).CarriesPublicUserData() {
			t.Errorf("%s: carries", name)
		}
	}
	if carries, err := (Report{}).PublicUserData(context.Background(), "site-example-a", nil); err != nil || carries {
		t.Errorf("a static report: %v, %v", carries, err)
	}
}

// The snapshot records public user-data's digest under a bootstrap Secret's
// key, but the text is in the inputs, so no payload is expected for it.
func TestPublicUserDataExpectsNoPayload(t *testing.T) {
	assignment := newFixture(t, testUUID).assignment(1, "op")
	inputs, err := json.Marshal(ops.DeviceInstallationSpec{PublicUserData: "#cloud-config\n"})
	if err != nil {
		t.Fatal(err)
	}
	assignment.Inputs = inputs
	assignment.Snapshot.Extra = sealed.PublicUserDataSnapshot(assignment.Operation.Name, "#cloud-config\n")
	if sealed.RecordFromSnapshot(&assignment.Snapshot) == nil {
		t.Fatal("the snapshot records no digest")
	}
	if reference := assignment.Sealed(); reference != nil {
		t.Fatalf("the assignment names a payload: %+v", reference)
	}
}
