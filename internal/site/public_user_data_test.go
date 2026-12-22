package site

import (
	"context"
	"encoding/json"
	"testing"

	"go.datum.net/fleet/internal/custody"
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
