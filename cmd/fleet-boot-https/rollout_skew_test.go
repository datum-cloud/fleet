package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// scriptSecond is how long a second of a script's or an installer's pause
// lasts in these tests, as in runScript.
const scriptSecond = 10 * time.Millisecond

// loaderPauses reads the pauses between the chain attempts of the loader
// script the image ships, so the test runs the budget that is built into
// the loader and not a copy of it.
func loaderPauses(t *testing.T) []int {
	t.Helper()
	file, err := os.Open(filepath.Join("..", "..", "build", "boot-https", "diag.ipxe.in"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var pauses []int
	chains := 0
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == ":out":
			if chains != len(pauses)+1 {
				t.Fatalf("the loader script has %d chain attempts and %d pauses between them", chains, len(pauses))
			}
			return pauses
		case strings.HasPrefix(line, "chain ") && strings.Contains(line, "/boot/v1/next/"):
			chains++
		case strings.HasPrefix(line, "sleep ") && chains > 0:
			seconds, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(line, "sleep "), " ||"))
			if err != nil {
				t.Fatalf("the loader script's pause %q", line)
			}
			pauses = append(pauses, seconds)
		}
	}
	t.Fatal("the loader script has no :out")
	return nil
}

// skewFront is a load balancer in front of an old replica and a new one
// during a rollout. It alternates between them, the old one first, unless
// the old one is held: then every connection goes to the old replica until
// the hold ends, as when the new one is not in service yet.
type skewFront struct {
	*front
	mu       sync.Mutex
	heldTill time.Time
	refused  atomic.Int32
}

// hold sends every connection to the old replica for d.
func (f *skewFront) hold(d time.Duration) {
	f.mu.Lock()
	f.heldTill = time.Now().Add(d)
	f.mu.Unlock()
}

func newSkewFront(t *testing.T, old, next *replica) *skewFront {
	f := &skewFront{}
	f.front = newFront(t, func(n int) []string {
		f.mu.Lock()
		held := time.Now().Before(f.heldTill)
		f.mu.Unlock()
		if held || n%2 == 0 {
			return []string{old.boot}
		}
		return []string{next.boot}
	})
	return f
}

// get fetches a path as the booting server does, on a new connection through
// the front. An answer of 503 must close the connection, so the next try
// can reach the other replica.
func (f *skewFront) get(t *testing.T, server *http.Client, url string) ([]byte, error) {
	t.Helper()
	response, err := server.Get(url)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	switch {
	case response.StatusCode == http.StatusServiceUnavailable:
		f.refused.Add(1)
		if !response.Close {
			t.Errorf("a 503 for %s left the connection open", response.Request.URL.Path)
		}
		return nil, errors.New("answered 503")
	case response.StatusCode != http.StatusOK:
		t.Fatalf("%s was answered %d %s: only a 503 may stand in for the file", response.Request.URL.Path, response.StatusCode, data)
	}
	return data, err
}

// workerAheadOfAReplica is the skew a rollout opens when the site worker
// rolls before the last old endpoint replica is replaced. The worker already
// names the newer loader and installer, and the new replica opens its
// window. The old replica holds neither file and is still in service, so the
// server's fetches reach either of them.
//
// Firmware fetches the loader once, and here it reaches the old replica,
// which serves its own loader: the boot goes on. That loader, the script and
// the installer each ask again when the old replica answers 503, on a new
// connection, for longer than a rollout keeps the old replica in service. So
// the install completes with requests alternating between the replicas, and
// it completes when every request of one step reaches the old replica for
// three minutes of the boot's own clock before the new one answers.
func workerAheadOfAReplica(t *testing.T, s *site) {
	ctx := context.Background()
	older, newer := s.generation(t, "skew-older"), s.generation(t, "skew-newer")
	loader := loaderPauses(t)
	slept := func(pauses []int) time.Duration {
		total := 0
		for _, pause := range pauses {
			total += pause
		}
		return time.Duration(total) * time.Second
	}
	// The budgets the test leans on: each is longer than the skew.
	if slept(loader) <= httpsboot.RolloutSkew || slept(httpsboot.ScriptRetryPauses()) <= httpsboot.RolloutSkew {
		t.Fatalf("the loader pauses for %s and the script for %s in all; both must outlast a rollout's %s", slept(loader), slept(httpsboot.ScriptRetryPauses()), httpsboot.RolloutSkew)
	}
	skew := time.Duration(httpsboot.RolloutSkew/time.Second) * scriptSecond

	for name, held := range map[string]string{
		"requests alternate between the replicas":                   "",
		"the next script reaches only the old replica at first":     "script",
		"the kernel reaches only the old replica at first":          "kernel",
		"the initrd reaches only the old replica at first":          "initrd",
		"the config reaches only the old replica at first":          "config",
		"every step reaches only the old replica for three minutes": "all",
	} {
		t.Run(name, func(t *testing.T) {
			namespace := s.namespace(t)
			old := s.start(t, "old", namespace, older.installer, nil, "-loader="+older.loader)
			next := s.start(t, "next", namespace, newer.installer, nil, "-loader="+newer.loader, "-previous-dir="+s.carried(t, "carried-"+namespace, older))
			wait(t, "both replicas to be ready", func() bool { return old.ready() && next.ready() }, old, next)
			balancer := newSkewFront(t, old, next)
			server := balancer.server(t, s)
			base := "https://" + rolloutAddress
			// hold keeps a step at the old replica for the whole skew, from
			// the step's first request.
			hold := func(step string) {
				if held == step || held == "all" {
					balancer.hold(skew)
				}
			}

			operation := fmt.Sprintf("deviceinstallation.server-example-skew-%s.7", namespace)
			key, request := httpsboot.WindowKey(operation), s.requestFor(newer, operation, "default/server-example", rolloutMAC)
			// The worker's open reaches the old replica first, which answers
			// that it holds no such loader, and then the new one.
			if _, err := old.worker.OpenWindow(ctx, key, request); !errors.Is(err, httpsboot.ErrEndpointUnavailable) || !errors.Is(err, httpsboot.ErrLoaderImage) {
				t.Fatalf("the open at the old replica: %v", err)
			}
			opened, err := next.worker.OpenWindow(ctx, key, request)
			if err != nil {
				t.Fatal(err)
			}

			// Firmware's one fetch of the loader reaches the old replica. It
			// is not tried again, so anything but a loader fails the boot.
			balancer.hold(time.Minute)
			got, err := balancer.get(t, server, base+httpsboot.BootSecretPath(opened.BootSecret))
			if err != nil || string(got) != older.loaderBytes {
				t.Fatalf("firmware's loader fetch at the old replica: %q %v; firmware does not ask again", got, err)
			}
			balancer.hold(0)

			// The loader chains the next script, on its shipped schedule, and
			// runs it. A script that gives up is chained again.
			var loaded map[string][]byte
			var script []byte
			hold("script")
			for attempt := 0; ; attempt++ {
				if script, err = balancer.get(t, server, base+httpsboot.NextPath(rolloutMAC)); err == nil {
					first := map[string]bool{}
					loaded, err = runScript(t, script, func(file, url string, attempt int) ([]byte, error) {
						if !first[file] {
							first[file] = true
							hold(file)
						}
						return balancer.get(t, server, url)
					})
					if err == nil {
						break
					}
				}
				if attempt == len(loader) {
					t.Fatalf("the loader gave up after %d tries at the next script: %v", attempt+1, err)
				}
				time.Sleep(time.Duration(loader[attempt]) * scriptSecond)
			}
			if string(loaded["kernel"]) != newer.kernel || string(loaded["initrd"]) != newer.initrd {
				t.Fatalf("the script loaded the kernel %q and the initrd %q, not the window's installer", loaded["kernel"], loaded["initrd"])
			}
			match := scriptCapability.FindSubmatch(script)
			if match == nil {
				t.Fatalf("the next script names no capability: %q", script)
			}
			capability := string(match[1])

			// The installer fetches its config on the same schedule.
			var config []byte
			hold("config")
			for attempt, pauses := 0, httpsboot.ScriptRetryPauses(); ; attempt++ {
				if config, err = balancer.get(t, server, base+httpsboot.WindowPath(capability, httpsboot.WindowConfig)); err == nil {
					break
				}
				if attempt == len(pauses) {
					t.Fatalf("the installer gave up after %d tries at its config: %v", attempt+1, err)
				}
				time.Sleep(time.Duration(pauses[attempt]) * scriptSecond)
			}
			if !strings.Contains(string(config), request.Config.Report.Token) {
				t.Fatal("the served config does not carry the report token")
			}
			if held == "" && balancer.refused.Load() == 0 {
				t.Fatal("the old replica refused nothing: the requests did not alternate")
			}
			if held != "" && balancer.refused.Load() < 10 {
				t.Fatalf("the old replica refused %d requests: the step was not held at it", balancer.refused.Load())
			}

			// The statuses and the report need no boot file: either replica
			// takes them, the old one included.
			for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
				old.settled("the installer status "+state, http.MethodPost, httpsboot.WindowPath(capability, httpsboot.WindowStatusFile), []byte(state), http.StatusNoContent)
			}
			owner := httpsboot.DiskBootConfirmation{Operation: operation, Fence: request.Fence, BootSecretSHA256: opened.BootSecretSHA256}
			retried(t, "the disk boot confirmation", func() (struct{}, error) { return struct{}{}, old.worker.ConfirmDiskBoot(ctx, key, owner) })
			report, err := json.Marshal(httpsboot.InstallReport{Token: request.Config.Report.Token, SystemUUID: request.Config.SystemUUID, RootDiskSerial: request.Config.TargetDisk.Serial,
				ImageDigest: request.Config.Image.Digest, BootMode: httpsboot.BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"})
			if err != nil {
				t.Fatal(err)
			}
			old.settled("the report", http.MethodPost, httpsboot.ReportPath(key), report, http.StatusOK)

			// The window says exactly what happened: the loader the worker
			// named, the loader the boot was served, and the scope both
			// were built for.
			status := retried(t, "the worker's read", func() (httpsboot.WindowStatus, error) {
				status, found, err := next.worker.Window(ctx, key)
				if err == nil && (!found || status.Report == nil) {
					err = fmt.Errorf("%w: the replica has not seen the report", httpsboot.ErrEndpointUnavailable)
				}
				return status, err
			})
			if status.LoaderDigest != newer.loaderDigest || status.BootAddress != rolloutAddress || len(status.BootRootSHA256) != 64 ||
				status.Served != (httpsboot.Served{Loader: true, LoaderDigest: older.loaderDigest, Script: true, Vmlinuz: true, Initrd: true, Config: true}) {
				t.Fatalf("the window after the install: %+v", status)
			}
			retried(t, "the close", func() (struct{}, error) { return struct{}{}, next.worker.CloseOwnedWindow(ctx, key, owner) })
			object := s.window(t, namespace, key)
			if object.Spec.LoaderDigest != newer.loaderDigest || object.Spec.ImageDigest != newer.installerDigest || object.Status.Served.LoaderDigest != older.loaderDigest ||
				object.Status.Report == nil || !object.Status.Closed {
				t.Fatalf("the stored window after the install: %+v %+v", object.Spec, object.Status)
			}
			old.stop()
			next.stop()
		})
	}
}
