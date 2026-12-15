package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
)

// generation is one generation of boot files: a loader and an installer,
// each with bytes that name the generation.
type generation struct {
	name                          string
	loader, loaderDigest          string
	installer, installerDigest    string
	loaderBytes, kernel, initrd   string
	loaderHex, installerDigestHex string
}

func (s *site) generation(t *testing.T, name string) generation {
	t.Helper()
	g := generation{name: name, loaderBytes: "loader " + name, kernel: "kernel " + name, initrd: "initrd " + name}
	g.loader = filepath.Join(s.dir, name+".efi")
	if err := os.WriteFile(g.loader, []byte(g.loaderBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	g.loaderHex = hexSum(g.loaderBytes)
	g.loaderDigest = "sha256:" + g.loaderHex
	g.installer, g.installerDigest = s.image(t, name)
	g.installerDigestHex = strings.TrimPrefix(g.installerDigest, "sha256:")
	return g
}

// carried writes a -previous-dir that holds the generations, as the image
// build lays them out: each loader and installer in a directory named by
// its digest.
func (s *site) carried(t *testing.T, name string, held ...generation) string {
	t.Helper()
	dir := filepath.Join(s.dir, name)
	for _, g := range held {
		loader := filepath.Join(dir, "loader", g.loaderHex)
		installer := filepath.Join(dir, "installer", g.installerDigestHex)
		for _, made := range []string{loader, installer} {
			if err := os.MkdirAll(made, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		copies := map[string]string{g.loader: filepath.Join(loader, "ipxe.efi")}
		for _, file := range []string{httpsboot.InstallerKernelFile, httpsboot.InstallerInitrdFile, httpsboot.InstallerSumsFile} {
			copies[filepath.Join(g.installer, file)] = filepath.Join(installer, file)
		}
		for from, to := range copies {
			data, err := os.ReadFile(from)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(to, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

// requestFor is the open a site built with the generation sends.
func (s *site) requestFor(g generation, operation, device, mac string) httpsboot.OpenRequest {
	request := s.request(operation, mac)
	request.Device, request.LoaderDigest, request.InstallerDigest = device, g.loaderDigest, g.installerDigest
	return request
}

// installed takes a window from its loader to its close on one replica and
// checks every byte against the generation the window was opened for.
func installed(t *testing.T, s *site, r *replica, namespace string, opened httpsboot.OpenedWindow, request httpsboot.OpenRequest, want generation) {
	t.Helper()
	ctx := context.Background()
	key := httpsboot.WindowKey(request.Operation)
	mac := request.MACs[0]
	if got := r.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != want.loaderBytes {
		t.Fatalf("the loader served to a window of the %s generation: %q", want.name, got)
	}
	script := r.settled("the next script", http.MethodGet, httpsboot.NextPath(mac), nil, http.StatusOK)
	match := scriptCapability.FindSubmatch(script)
	if match == nil {
		t.Fatalf("the next script names no capability: %q", script)
	}
	capability := string(match[1])
	if got := r.settled("the kernel", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowKernel), nil, http.StatusOK); string(got) != want.kernel {
		t.Fatalf("the kernel served to a window of the %s generation: %q", want.name, got)
	}
	if got := r.settled("the initrd", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowInitrd), nil, http.StatusOK); string(got) != want.initrd {
		t.Fatalf("the initrd served to a window of the %s generation: %q", want.name, got)
	}
	config := r.settled("the config", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), nil, http.StatusOK)
	if !strings.Contains(string(config), request.Config.Report.Token) {
		t.Fatal("the served config does not carry the report token")
	}
	for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
		r.settled("the installer status "+state, http.MethodPost, httpsboot.WindowPath(capability, httpsboot.WindowStatusFile), []byte(state), http.StatusNoContent)
	}
	report, err := json.Marshal(httpsboot.InstallReport{Token: request.Config.Report.Token, SystemUUID: request.Config.SystemUUID, RootDiskSerial: request.Config.TargetDisk.Serial,
		ImageDigest: request.Config.Image.Digest, BootMode: httpsboot.BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"})
	if err != nil {
		t.Fatal(err)
	}
	status := retried(t, "the worker's read", func() (httpsboot.WindowStatus, error) {
		status, found, err := r.worker.Window(ctx, key)
		if err == nil && !found {
			err = errors.New("the replica answered that there is no window")
		}
		return status, err
	})
	if status.BootSecretSHA256 != opened.BootSecretSHA256 || status.Installer.State != httpsboot.InstallerWritten ||
		status.Served != (httpsboot.Served{Loader: true, LoaderDigest: want.loaderDigest, Script: true, Vmlinuz: true, Initrd: true, Config: true}) {
		t.Fatalf("the window after its fetches: %+v", status)
	}
	owner := httpsboot.DiskBootConfirmation{Operation: request.Operation, Fence: request.Fence, BootSecretSHA256: opened.BootSecretSHA256}
	retried(t, "the disk boot confirmation", func() (struct{}, error) { return struct{}{}, r.worker.ConfirmDiskBoot(ctx, key, owner) })
	r.settled("the report", http.MethodPost, httpsboot.ReportPath(key), report, http.StatusOK)
	retried(t, "the close", func() (struct{}, error) { return struct{}{}, r.worker.CloseOwnedWindow(ctx, key, owner) })
	object := s.window(t, namespace, key)
	if object.Spec.LoaderDigest != want.loaderDigest || object.Spec.ImageDigest != want.installerDigest || object.Status.Report == nil || !object.Status.Closed {
		t.Fatalf("the window after the install names the loader %s and the image %s: %+v", object.Spec.LoaderDigest, object.Spec.ImageDigest, object.Status)
	}
}

// rolledAcrossGenerations rolls the endpoint from one generation of boot
// files to the next while installs are in flight. The new replica's image
// carries the generation before its own, so it alone finishes a window the
// old replica opened, byte for byte with the files that window pinned, and
// opens a window for a site that still runs the older build. A window is
// never served files of the newer generation in their place, and a digest
// no replica holds is answered 503.
func rolledAcrossGenerations(t *testing.T, s *site) {
	ctx := context.Background()
	namespace := s.namespace(t)
	older, newer, unknown := s.generation(t, "older"), s.generation(t, "newer"), s.generation(t, "unknown")
	old := s.start(t, "old", namespace, older.installer, nil, "-loader="+older.loader)
	next := s.start(t, "next", namespace, newer.installer, nil, "-loader="+newer.loader, "-previous-dir="+s.carried(t, "carried", older))
	wait(t, "both replicas to be ready", func() bool { return old.ready() && next.ready() }, old, next)
	for _, want := range []string{
		`"loaderSHA256":"` + newer.loaderDigest + `"`, `"loadersHeld":"` + newer.loaderDigest + "," + older.loaderDigest + `"`,
		`"installerSHA256SUMS":"` + newer.installerDigest + `"`, `"installersHeld":"` + newer.installerDigest + "," + older.installerDigest + `"`,
	} {
		if !strings.Contains(next.out.String(), want) {
			t.Fatalf("the new replica's serving event lacks %s:\n%s", want, next.out.String())
		}
	}

	// The site still runs the older build and opens at the old replica.
	const inFlight = "deviceinstallation.server-example-install-gen-a.7"
	first := s.requestFor(older, inFlight, "default/server-example", rolloutMAC)
	opened, err := old.worker.OpenWindow(ctx, httpsboot.WindowKey(inFlight), first)
	if err != nil {
		t.Fatal(err)
	}
	// A site that already runs the newer build reaches the old replica: it
	// holds neither file, says so with an answer to send again, and writes
	// nothing. The same site is told the new replica holds its loader.
	const ahead = "deviceinstallation.server-example-install-gen-b.7"
	second := s.requestFor(newer, ahead, "default/server-example-two", "02:00:00:00:00:02")
	if _, err := old.worker.OpenWindow(ctx, httpsboot.WindowKey(ahead), second); !errors.Is(err, httpsboot.ErrEndpointUnavailable) || !errors.Is(err, httpsboot.ErrLoaderImage) {
		t.Fatalf("an open for the newer generation at the old replica: %v, want one to send again that names the loader", err)
	}
	if err := old.worker.HoldsLoader(ctx, newer.loaderDigest); !errors.Is(err, httpsboot.ErrEndpointUnavailable) || !errors.Is(err, httpsboot.ErrLoaderImage) {
		t.Fatalf("the old replica on the newer loader: %v", err)
	}
	for name, digest := range map[string]string{"its own": newer.loaderDigest, "the one it carries": older.loaderDigest} {
		if err := next.worker.HoldsLoader(ctx, digest); err != nil {
			t.Fatalf("the new replica on %s loader: %v", name, err)
		}
	}
	if err := old.worker.HoldsLoader(ctx, older.loaderDigest); err != nil {
		t.Fatalf("the old replica on its own loader: %v", err)
	}

	// The rollout finishes: only the new replica is left.
	old.stop()
	installed(t, s, next, namespace, opened, first, older)

	// A site that has not rolled yet opens at the new replica, and is served
	// the older generation. A site that has is served the newer one.
	const behind = "deviceinstallation.server-example-install-gen-c.7"
	third := s.requestFor(older, behind, "default/server-example-three", "02:00:00:00:00:03")
	late, err := next.worker.OpenWindow(ctx, httpsboot.WindowKey(behind), third)
	if err != nil {
		t.Fatalf("an open for the generation the new replica carries: %v", err)
	}
	installed(t, s, next, namespace, late, third, older)
	current, err := next.worker.OpenWindow(ctx, httpsboot.WindowKey(ahead), second)
	if err != nil {
		t.Fatal(err)
	}
	installed(t, s, next, namespace, current, second, newer)

	// A generation no replica holds is refused, whichever file is unknown.
	const lost = "deviceinstallation.server-example-install-gen-d.7"
	for name, scenario := range map[string]struct {
		loader, installer string
		want              error
	}{
		"an unknown installer": {older.loaderDigest, unknown.installerDigest, httpsboot.ErrInstallerImage},
		"an unknown loader":    {unknown.loaderDigest, newer.installerDigest, httpsboot.ErrLoaderImage},
	} {
		request := s.requestFor(unknown, lost, "default/server-example-four", "02:00:00:00:00:04")
		request.LoaderDigest, request.InstallerDigest = scenario.loader, scenario.installer
		if _, err := next.worker.OpenWindow(ctx, httpsboot.WindowKey(lost), request); !errors.Is(err, httpsboot.ErrEndpointUnavailable) || !errors.Is(err, scenario.want) {
			t.Errorf("an open with %s: %v", name, err)
		}
		if _, found, err := next.worker.Window(ctx, httpsboot.WindowKey(lost)); err != nil || found {
			t.Errorf("an open with %s left a window: %v %v", name, found, err)
		}
	}
}
