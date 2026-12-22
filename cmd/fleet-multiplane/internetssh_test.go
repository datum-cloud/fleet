package main

import (
	"testing"

	"go.datum.net/fleet/internal/site"
)

// TestAHardwareSiteReportsInternetSSHOnlyWhenItsSettingSaysTested stops the
// site at start on any value it does not know.
func TestAHardwareSiteReportsInternetSSHOnlyWhenItsSettingSaysTested(t *testing.T) {
	t.Setenv("FLEET_SITE_PROVIDER", "hardware")
	for value, want := range map[string]struct{ tested, refuse bool }{
		"":         {},
		"Tested":   {tested: true},
		"tested":   {refuse: true},
		"Tested ":  {refuse: true},
		"true":     {refuse: true},
		"Disabled": {refuse: true},
		"Enabled":  {refuse: true},
		"TESTED":   {refuse: true},
		" Tested":  {refuse: true},
		"Tested\n": {refuse: true},
		" ":        {refuse: true},
		"1":        {refuse: true},
		"false":    {refuse: true},
	} {
		t.Setenv(internetSSHEnv, value)
		runner, _, err := siteRunner(nil, siteOptions{cell: "cell-example", credentialDir: t.TempDir()}, site.NewStore(nil))
		if (err != nil) != want.refuse {
			t.Fatalf("%q: start = %v", value, err)
		}
		if err == nil && runner.InternetSSH != want.tested {
			t.Errorf("%q: tested = %v", value, runner.InternetSSH)
		}
	}
}
