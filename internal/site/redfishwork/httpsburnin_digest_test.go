package redfishwork

import (
	"context"
	"testing"
)

// TestASiteNamesABurnInImageOnlyWhenItRunsBurnIns: a site with no HTTPS boot
// settings, or with settings it refuses, names none, whatever the endpoint
// serves.
func TestASiteNamesABurnInImageOnlyWhenItRunsBurnIns(t *testing.T) {
	endpoint := &fakeEndpoint{burnIn: "sha256:example"}
	for name, test := range map[string]struct {
		boot *HTTPSInstall
		want string
	}{
		"a site that burns in":  {&HTTPSInstall{Endpoint: endpoint}, "sha256:example"},
		"no boot settings":      {nil, ""},
		"refused boot settings": {&HTTPSInstall{Refuse: "the boot root is unreadable"}, ""},
	} {
		if got, err := (HTTPSBurnIn{Boot: test.boot}).ImageDigest(context.Background()); err != nil || got != test.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, test.want)
		}
	}
	endpoint.unreachable = true
	if _, err := (HTTPSBurnIn{Boot: &HTTPSInstall{Endpoint: endpoint}}).ImageDigest(context.Background()); err == nil {
		t.Error("an endpoint that cannot be asked is not an error")
	}
}
