package machineaction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A command not sent before the context ends is not reported as possibly
// sent.
func TestSendAfterCancelIsNotSent(t *testing.T) {
	reached := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &localClient{base: server.URL, http: server.Client()}
	a := client.send(ctx, http.MethodPost, systemPath+"/Actions/ComputerSystem.Reset", "ForceOff", map[string]string{"ResetType": "ForceOff"})
	if a.maybeSent || a.reason != "cancelled before it was sent" || reached {
		t.Fatalf("attempt = %+v, reached %v", a, reached)
	}
}
