package custody

import (
	"context"
	"errors"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

// testedSites serves one Device from the sites it names, each reporting
// whether SSH to it was tested.
type testedSites struct {
	twoSites
	tested  map[string]bool
	serving []string
	err     error
}

func (s testedSites) Serving(*inventory.Device) []string { return s.serving }
func (s testedSites) InternetSSH(_ context.Context, site string, _ *inventory.Device) (bool, error) {
	return s.tested[site], s.err
}

// TestSSHCountsAsTestedOnlyWhereEveryServingSiteSaysSo fails closed, also
// with no Sites or Device at all.
func TestSSHCountsAsTestedOnlyWhereEveryServingSiteSaysSo(t *testing.T) {
	device := &inventory.Device{}
	both := []string{"site-a", "site-b"}
	for name, test := range map[string]struct {
		sites Sites
		want  bool
		fails bool
	}{
		"every serving site":        {testedSites{tested: map[string]bool{"site-a": true, "site-b": true}, serving: both}, true, false},
		"one serving site says no":  {testedSites{tested: map[string]bool{"site-a": true}, serving: both}, false, false},
		"the other says no":         {testedSites{tested: map[string]bool{"site-b": true}, serving: both}, false, false},
		"no site serves the Device": {testedSites{tested: map[string]bool{"site-a": true}}, false, false},
		"a site cannot be read":     {testedSites{tested: map[string]bool{"site-a": true}, serving: both[:1], err: errors.New("unreachable")}, false, true},
		"no sites":                  {nil, false, false},
	} {
		tested, err := InternetSSHTested(context.Background(), test.sites, device)
		if tested != test.want || (err != nil) != test.fails {
			t.Errorf("%s: %v, %v", name, tested, err)
		}
	}
	if tested, err := InternetSSHTested(context.Background(), testedSites{tested: map[string]bool{"site-a": true}, serving: both[:1]}, nil); tested || err != nil {
		t.Errorf("no Device: %v, %v", tested, err)
	}
}
