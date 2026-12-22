package siteapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// TestASiteSaysWhetherSSHFromTheInternetWasTested reports the runner's
// setting, and a site built before the report, which answers 404, was not
// tested. Any other failure decides nothing.
func TestASiteSaysWhetherSSHFromTheInternetWasTested(t *testing.T) {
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
		dispatcher *Dispatcher
		want       bool
	}{
		"tested":        {&Dispatcher{Runner: &site.Runner{InternetSSH: true}}, true},
		"not tested":    {&Dispatcher{Runner: &site.Runner{}}, false},
		"no runner":     {&Dispatcher{}, false},
		"no dispatcher": {nil, false},
	} {
		remote := client(Handler(test.dispatcher, site.NewStore(nil), nil, custody.NetworkBootOnly, "", func() (string, error) { return token, nil }))
		if tested, err := remote.InternetSSH(context.Background(), device); err != nil || tested != test.want {
			t.Errorf("%s: %v, %v", name, tested, err)
		}
	}
	for status, wantErr := range map[int]bool{http.StatusNotFound: false, http.StatusInternalServerError: true, http.StatusUnauthorized: true, http.StatusServiceUnavailable: true} {
		remote := client(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "refused", status) }))
		if tested, err := remote.InternetSSH(context.Background(), device); tested || (err != nil) != wantErr {
			t.Errorf("status %d: %v, %v", status, tested, err)
		}
	}
	// The report needs the site's token, like every other.
	handler := Handler(&Dispatcher{Runner: &site.Runner{InternetSSH: true}}, site.NewStore(nil), nil, custody.NetworkBootOnly, "", func() (string, error) { return token, nil })
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/internet-ssh", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d %s", recorder.Code, recorder.Body)
	}
}
