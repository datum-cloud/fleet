package dhcpsync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestControlURLBoundary(t *testing.T) {
	for _, endpoint := range []string{"http://127.0.0.1:8000", "http://[::1]:8000/"} {
		if err := validateControlURL(endpoint); err != nil {
			t.Fatal(err)
		}
	}
	for _, endpoint := range []string{"", "http://localhost:8000", "http://192.0.2.1:8000", "https://127.0.0.1:8000", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:65536", "http://user@127.0.0.1:8000", "http://127.0.0.1:8000/path", "http://127.0.0.1:8000/?", "http://127.0.0.1:8000/#fragment", "http://[::ffff:127.0.0.1]:8000", "http://127.0.0.1:8000/%2f"} {
		if err := validateControlURL(endpoint); err == nil {
			t.Fatalf("accepted %q", endpoint)
		}
	}
}

func TestHTTPControlCycle(t *testing.T) {
	syncer, _, site := newSyncer(t)
	var reject atomic.Bool
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.Header.Get("Authorization") != "" || request.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect request or leaked feed credential")
		}
		var command struct {
			Command   string         `json:"command"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.NewDecoder(request.Body).Decode(&command) != nil {
			t.Error("invalid command")
		}
		response := map[string]any{"result": 0}
		switch command.Command {
		case "status-get":
			response["arguments"] = map[string]any{"pid": 1}
		case "config-set":
			if command.Arguments["Dhcp4"] == nil {
				t.Error("missing config")
			}
			writes.Add(1)
			if reject.Load() {
				response["result"] = 1
				response["text"] = "refused"
			}
		default:
			t.Error("unexpected command")
		}
		json.NewEncoder(writer).Encode([]any{response})
	}))
	defer server.Close()
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:9")
	syncer.ControlURL, syncer.Socket = server.URL, ""
	if err := syncer.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 1 || len(site.reported()) != 1 {
		t.Fatal("successful command not reported")
	}
	reject.Store(true)
	site.set(t, reservation)
	if err := syncer.Cycle(context.Background()); err == nil {
		t.Fatal("accepted rejected config")
	}
	if len(site.reported()) != 1 {
		t.Fatal("reported rejected configuration")
	}
	syncer.Socket = "/synthetic/unused"
	if err := syncer.Cycle(context.Background()); err == nil {
		t.Fatal("accepted conflicting transports")
	}
}

func TestHTTPControlRejectsInvalidResponses(t *testing.T) {
	for _, body := range []string{`{}`, `[]`, `[{}]`, `[{"result":0},{"result":0}]`, `[{"result":1}]`, `[{"result":0}] trailing`, strings.Repeat(" ", (4<<20)+1)} {
		t.Run(body[:min(len(body), 32)], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { writer.Write([]byte(body)) }))
			defer server.Close()
			if _, err := httpCommand(context.Background(), server.URL, "status-get", nil); err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}

func TestHTTPControlRefusesRedirectAndHTTPError(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { reached.Store(true) }))
	defer target.Close()
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Location", target.URL)
			writer.WriteHeader(status)
		}))
		_, err := httpCommand(context.Background(), server.URL, "status-get", nil)
		server.Close()
		if err == nil || reached.Load() {
			t.Fatal("accepted failed response or followed redirect")
		}
	}
}

func TestHTTPControlCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { close(started); <-release }))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := httpCommand(ctx, server.URL, "status-get", nil); finished <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request not started")
	}
	cancel()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("cancellation ignored")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not interrupt response")
	}
}

func TestHTTPControlCanceledConfigBodyDoesNotReport(t *testing.T) {
	syncer, _, site := newSyncer(t)
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var command struct {
			Command string `json:"command"`
		}
		if err := json.NewDecoder(request.Body).Decode(&command); err != nil {
			t.Error(err)
			return
		}
		if command.Command == "status-get" {
			writer.Write([]byte(`[{"result":0,"arguments":{"pid":1}}]`))
			return
		}
		if command.Command != "config-set" {
			t.Errorf("unexpected command %q", command.Command)
			return
		}
		writer.Write([]byte(`[{"result":`))
		writer.(http.Flusher).Flush()
		close(started)
		<-release
	}))
	defer server.Close()
	defer close(release)
	syncer.ControlURL, syncer.Socket = server.URL, ""
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- syncer.Cycle(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("config-set response not started")
	}
	cancel()
	select {
	case err := <-finished:
		if err == nil || len(site.reported()) != 0 || syncer.applied != "" {
			t.Fatal("canceled config-set accepted or reported")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not interrupt response body")
	}
}
