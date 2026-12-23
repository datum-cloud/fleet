package siteapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// carrying is an installation worker that says whether it carries public
// user-data.
type carrying struct {
	serving
	carries bool
}

func (c *carrying) CarriesPublicUserData() bool { return c.carries }

// TestASiteSaysWhetherItCarriesPublicUserData reports what its install worker
// says, and a site built before the report, which answers 404, carries none.
func TestASiteSaysWhetherItCarriesPublicUserData(t *testing.T) {
	client := func(handler http.Handler) *Client {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		return remote
	}
	for name, test := range map[string]struct {
		kind site.Kind
		want bool
	}{
		"a worker that carries it":       {&carrying{carries: true}, true},
		"a worker that says it does not": {&carrying{}, false},
		"a worker that does not say":     {&serving{}, false},
	} {
		dispatcher := &Dispatcher{Runner: &site.Runner{Kinds: map[string]site.Kind{"DeviceInstallation": test.kind}}}
		remote := client(Handler(dispatcher, site.NewStore(nil), nil, custody.NetworkBootOnly, "", func() (string, error) { return token, nil }))
		if carries, err := remote.PublicUserData(context.Background(), device); err != nil || carries != test.want {
			t.Errorf("%s: %v, %v", name, carries, err)
		}
	}
	for status, wantErr := range map[int]bool{http.StatusNotFound: false, http.StatusInternalServerError: true, http.StatusUnauthorized: true} {
		remote := client(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "refused", status) }))
		if carries, err := remote.PublicUserData(context.Background(), device); carries || (err != nil) != wantErr {
			t.Errorf("status %d: %v, %v", status, carries, err)
		}
	}
}
