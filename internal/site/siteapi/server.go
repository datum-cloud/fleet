// Package siteapi is a site's HTTP API for a coordinator that reaches it
// directly, as the simulator site does in the standalone smoke test and in
// synthetic staging. The coordinator delivers assignments and reads the
// site's fence reports and results. The site holds no credential that can
// change custody: it only answers.
package siteapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// Dispatcher runs each delivered assignment once at a time. A redelivery of
// an assignment that is running is ignored; one that finished returns its
// stored result through the runner.
type Dispatcher struct {
	Runner *site.Runner
	// Context ends every worker. A worker stopped this way stores no
	// result, so the next site process resumes from the journal.
	Context context.Context
	Logger  *slog.Logger

	mu      sync.Mutex
	running map[string]bool
	wg      sync.WaitGroup
}

func key(assignment site.Assignment) string {
	return assignment.Device + "/" + assignment.Key()
}

func jsonInt(value int64) string { data, _ := json.Marshal(value); return string(data) }

// Dispatch starts the assignment unless it runs already.
func (d *Dispatcher) Dispatch(assignment site.Assignment) error {
	if err := assignment.Validate(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running == nil {
		d.running = map[string]bool{}
	}
	id := key(assignment)
	if d.running[id] {
		return nil
	}
	d.running[id] = true
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.mu.Lock()
			delete(d.running, id)
			d.mu.Unlock()
		}()
		_, err := d.Runner.Run(d.Context, assignment)
		if err != nil && !errors.Is(err, site.ErrAlreadyRunning) && d.Logger != nil {
			d.Logger.Info("assignment stopped without a stored result", "device", assignment.Device, "operation", assignment.Operation.Name, "fence", assignment.Fence, "reason", err.Error())
		}
	}()
	return nil
}

// Wait returns once every worker stopped.
func (d *Dispatcher) Wait() { d.wg.Wait() }

// Delivery is one assignment and, beside it, its bootstrap payload.
type Delivery struct {
	Assignment site.Assignment `json:"assignment"`
	Payload    *site.Payload   `json:"payload,omitempty"`
}

// FenceReport is the site's fence report for one Device.
type FenceReport struct {
	Seen int64 `json:"seen"`
}

// RelayReport is the site's relay endpoint. An empty endpoint reports none.
type RelayReport struct {
	Endpoint string `json:"endpoint,omitempty"`
}

// WipeReport is what the site's release wipe erases. A report with no
// capability, or one that erases nothing, says the site does not wipe.
type WipeReport struct {
	ReleaseWipe *custody.WipeCapability `json:"releaseWipe,omitempty"`
}

// UserDataReport says whether the site's installs carry public user-data.
type UserDataReport struct {
	PublicUserData bool `json:"publicUserData"`
}

// InternetSSHReport says whether SSH from the internet to the site's servers
// was tested.
type InternetSSHReport struct {
	InternetSSH bool `json:"internetSSH"`
}

// Handler serves the site API behind a bearer token. methods is the site's
// enrollment of delivery methods, in its order of preference, and relay is
// the endpoint where a management session's client reaches the site's
// gateway, or "" for a site with none.
func Handler(dispatcher *Dispatcher, store *site.Store, results *site.Results, methods []custody.OfferedMethod, relay string, token func() (string, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/delivery-methods", func(w http.ResponseWriter, _ *http.Request) {
		write(w, struct {
			Methods []custody.OfferedMethod `json:"methods"`
		}{methods})
	})
	mux.HandleFunc("GET /v1/relay-endpoint", func(w http.ResponseWriter, _ *http.Request) {
		write(w, RelayReport{Endpoint: relay})
	})
	mux.HandleFunc("GET /v1/release-wipe", func(w http.ResponseWriter, _ *http.Request) {
		var report WipeReport
		if dispatcher != nil && dispatcher.Runner != nil {
			if capability := dispatcher.Runner.ReleaseWipe(); capability.Wipes() {
				report.ReleaseWipe = &capability
			}
		}
		write(w, report)
	})
	mux.HandleFunc("GET /v1/public-user-data", func(w http.ResponseWriter, _ *http.Request) {
		write(w, UserDataReport{PublicUserData: dispatcher != nil && dispatcher.Runner != nil && dispatcher.Runner.CarriesPublicUserData()})
	})
	mux.HandleFunc("GET /v1/internet-ssh", func(w http.ResponseWriter, _ *http.Request) {
		write(w, InternetSSHReport{InternetSSH: dispatcher != nil && dispatcher.Runner != nil && dispatcher.Runner.InternetSSH})
	})
	mux.HandleFunc("PUT /v1/assignments", func(w http.ResponseWriter, r *http.Request) {
		var delivery Delivery
		if err := decode(r, &delivery); err != nil {
			http.Error(w, "the assignment could not be decoded", http.StatusBadRequest)
			return
		}
		assignment := delivery.Assignment
		if err := assignment.Validate(); err != nil {
			http.Error(w, "the assignment is invalid", http.StatusBadRequest)
			return
		}
		// The payload is stored before the worker starts, and only if it is
		// the one the admitted inputs name.
		if (delivery.Payload != nil) != (assignment.Sealed() != nil) {
			http.Error(w, "the payload does not match the assignment", http.StatusBadRequest)
			return
		}
		if delivery.Payload != nil {
			if err := (site.StorePayloads{Store: store}).Put(assignment, *delivery.Payload); errors.Is(err, site.ErrStaleFence) {
				w.WriteHeader(http.StatusAccepted)
				return
			} else if err != nil {
				http.Error(w, "the payload was refused", http.StatusBadRequest)
				return
			}
		}
		if err := dispatcher.Dispatch(assignment); err != nil {
			http.Error(w, "the assignment is invalid", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /v1/fences/{namespace}/{name}", func(w http.ResponseWriter, r *http.Request) {
		seen, err := store.Current(r.PathValue("namespace") + "/" + r.PathValue("name"))
		if err != nil {
			http.Error(w, "the fence is unreadable", http.StatusInternalServerError)
			return
		}
		write(w, FenceReport{Seen: seen})
	})
	mux.HandleFunc("GET /v1/results", func(w http.ResponseWriter, r *http.Request) {
		held, err := results.Pending()
		if err != nil {
			http.Error(w, "the results are unreadable", http.StatusInternalServerError)
			return
		}
		if held == nil {
			held = []site.Stored{}
		}
		write(w, held)
	})
	mux.HandleFunc("DELETE /v1/results", func(w http.ResponseWriter, r *http.Request) {
		var stored site.Stored
		if err := decode(r, &stored); err != nil || stored.Device == "" || stored.Result.Operation.Name == "" {
			http.Error(w, "the result could not be decoded", http.StatusBadRequest)
			return
		}
		forgotten := custody.SiteResult{Operation: stored.Result.Operation, Fence: stored.Result.Fence, Phase: stored.Result.Phase}
		if err := results.Forget(stored.Device, forgotten); err != nil {
			http.Error(w, "the result could not be deleted", http.StatusInternalServerError)
			return
		}
		// A progress result's operation still runs, and may still read its
		// payload.
		if site.Progressing(forgotten.Phase) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// An answered operation never runs again, so a payload a late
		// redelivery stored is not needed either.
		if err := (site.StorePayloads{Store: store}).Delete(r.Context(), site.Assignment{Device: stored.Device, Operation: stored.Result.Operation, Fence: stored.Result.Fence}); err != nil {
			http.Error(w, "the payload could not be deleted", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return bearer(token, mux)
}

func bearer(token func() (string, error), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		want, err := token()
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if err != nil || want == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// maxBody bounds a request: an assignment's 16 KiB of inputs and a 64 KiB
// bootstrap payload, both base64 or JSON encoded.
const maxBody = 256 << 10

func decode(r *http.Request, into any) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

func write(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
