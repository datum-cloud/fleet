package redfishwork

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

func (r *installRun) storedURI() string {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	var uri string
	json.Unmarshal(r.bmc.uri, &uri)
	return uri
}

func (r *installRun) storeURI(uri string) {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	r.bmc.uri, _ = json.Marshal(uri)
}

func TestBootURISecret(t *testing.T) {
	secret := strings.Repeat("ab", 32)
	for stored, want := range map[string]bool{
		"https://192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi":                  true,
		"https://192.0.2.200:443/boot/v1/b/" + secret + "/ipxe.efi":              true,
		"HTTPS://192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi":                  true,
		"https://192.0.2.200:8443/boot/v1/b/" + secret + "/ipxe.efi":             false,
		"http://192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi":                   false,
		"https://192.0.2.153/boot/v1/b/" + secret + "/ipxe.efi":                  false,
		"https://192.0.2.200/boot/v1/b/" + secret + "/other.efi":                 false,
		"https://192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi?a=b":              false,
		"https://192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi#a":                false,
		"https://u@192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi":                false,
		"https://192.0.2.200/boot/v1/b/" + strings.ToUpper(secret) + "/ipxe.efi": false,
		"https://192.0.2.200/boot/v1/b/" + secret[:63] + "/ipxe.efi":             false,
		"https://192.0.2.200/boot/v1/b/%61" + secret[1:] + "/ipxe.efi":           false,
		"https://192.0.2.200/boot/v1/b/" + secret + "/ipxe.efi/..":               false,
		"https://192.0.2.200/boot/v1/b/[redacted]/ipxe.efi":                      false,
		diagURL: false,
		"https://192.0.2.200/boot/v1/ipxe.efi?secret=" + secret: false,
		"": false,
	} {
		got, ok := bootURISecret(stored, installBootURL)
		if ok != want || (ok && got != secret) {
			t.Errorf("bootURISecret(%q) = %q %v", stored, got, ok)
		}
	}
	short := strings.Repeat("a2", 13)
	for stored, want := range map[string]bool{
		"https://192.0.2.200/b/" + short + ".efi":                  true,
		"HTTPS://192.0.2.200:443/b/" + short + ".efi":              true,
		"https://192.0.2.153/b/" + short + ".efi":                  false,
		"https://192.0.2.200/b/" + short + ".efi?a=b":              false,
		"https://192.0.2.200/b/" + strings.ToUpper(short) + ".efi": false,
		"https://192.0.2.200/b/[redacted].efi":                     false,
	} {
		if got, ok := bootURISecret(stored, installBootURL); ok != want || (ok && got != short) {
			t.Errorf("bootURISecret(%q) = %q %v", stored, got, ok)
		}
	}
}

func TestHTTPSInstallArmsNoLoaderURLOverTheLimit(t *testing.T) {
	r := newInstallRun(t)
	r.endpoint.longSecrets = true
	r.bmc.lab.power = "On"
	r.bmc.certificate = false
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || !strings.Contains(result.Message, "Update the boot endpoint to this site's version") {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 0 || len(resets) != 0 || len(r.enrollments()) != 0 {
		t.Fatalf("the server was changed: %d patches, resets %v, %d enrollments", len(patches), resets, len(r.enrollments()))
	}
	if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
		t.Fatal("the window was left open")
	}
}

func TestHTTPSBurnInArmsNoLoaderURLOverTheLimit(t *testing.T) {
	r := newBurnInTest(t)
	r.endpoint.longSecrets = true
	result, _ := r.run(t)
	if patches, _ := r.bmc.counts(); result.Phase != ops.PhaseFailed || patches != 0 || !strings.Contains(result.Message, "Update the boot endpoint to this site's version") {
		t.Fatalf("%+v after %d patches", result, patches)
	}
}

// An override is this install's only when the URI the BMC stores carries
// the boot secret whose digest the install recorded.
func TestOwnedByInstallNeedsTheArmedSecret(t *testing.T) {
	secret, other := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	digest := httpsboot.SecretSHA256(secret)
	armed := redfish.BootSettings{OverrideEnabled: "Once", OverrideTarget: "UefiHttp", OverrideMode: "UEFI", URIState: redfish.URIValue, URI: installBootURL.WindowURL(secret)}
	if !ownedByInstall(armed, installBootURL, digest) {
		t.Fatal("the install's own armed override is not its own")
	}
	consumed := armed
	consumed.OverrideEnabled, consumed.OverrideTarget = "Disabled", "None"
	if !ownedByInstall(consumed, installBootURL, digest) {
		t.Fatal("the install's own consumed override is not its own")
	}
	for name, change := range map[string]func(*redfish.BootSettings, *string){
		"another window's URL":  func(b *redfish.BootSettings, _ *string) { b.URI = installBootURL.WindowURL(other) },
		"the public loader URL": func(b *redfish.BootSettings, _ *string) { b.URI = installBootURL.URL },
		"the redacted URL":      func(b *redfish.BootSettings, _ *string) { b.URI = installBootURL.RedactedWindowURL() },
		"no recorded digest":    func(_ *redfish.BootSettings, d *string) { *d = "" },
		"the public loader URL and the digest of no secret": func(b *redfish.BootSettings, d *string) {
			b.URI, *d = installBootURL.URL, httpsboot.SecretSHA256("")
		},
		"the secret as the digest": func(_ *redfish.BootSettings, d *string) { *d = secret },
		"another digest":           func(_ *redfish.BootSettings, d *string) { *d = httpsboot.SecretSHA256(other) },
		"another endpoint": func(b *redfish.BootSettings, _ *string) {
			b.URI = strings.Replace(b.URI, "192.0.2.200", "192.0.2.153", 1)
		},
		"no URI":                func(b *redfish.BootSettings, _ *string) { b.URIState, b.URI = redfish.URINull, "" },
		"legacy mode":           func(b *redfish.BootSettings, _ *string) { b.OverrideMode = "Legacy" },
		"a continuous override": func(b *redfish.BootSettings, _ *string) { b.OverrideEnabled = "Continuous" },
		"another target":        func(b *redfish.BootSettings, _ *string) { b.OverrideTarget = "Pxe" },
	} {
		settings, want := armed, digest
		change(&settings, &want)
		if ownedByInstall(settings, installBootURL, want) {
			t.Errorf("%s: the override counts as the install's own", name)
		}
	}
}

// An endpoint that answers the open without a usable boot secret, as one
// from before boot secrets would, fails the install before anything is sent
// to the BMC, and the window it opened is closed.
func TestHTTPSInstallNeedsTheOpensBootSecret(t *testing.T) {
	for name, secret := range map[string]string{
		"none":                   "",
		"malformed":              strings.Repeat("A", 64),
		"another window's":       strings.Repeat("ab", 32),
		"the secret's own hash?": "digest",
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.endpoint.openSecret = &secret
			if secret == "digest" {
				r.endpoint.afterOpen = func() {
					r.endpoint.mu.Lock()
					defer r.endpoint.mu.Unlock()
					digest := r.endpoint.windows[r.bmc.key].BootSecretSHA256
					r.endpoint.openSecret = &digest
				}
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.HasPrefix(result.Message, "the install window was requested and its outcome is unknown") {
				t.Fatalf("%+v", result)
			}
			if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
				t.Fatalf("the BMC was touched without a boot secret: %d patches, resets %v", len(patches), resets)
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed || status.Source != "" {
				t.Fatalf("the undo did not close the unusable window: %+v", status)
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("the report token outlived the run")
			}
		})
	}
}

// A lost answer to the open loses the boot secret with it: no later read
// returns it, so the worker cannot arm, never touches the BMC and closes
// the window.
func TestHTTPSInstallCannotArmAfterALostOpen(t *testing.T) {
	r := newInstallRun(t)
	r.endpoint.dropOpen = true
	if _, err := r.runWith(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.endpoint.mu.Lock()
	r.endpoint.dropOpen = false
	r.endpoint.mu.Unlock()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
		t.Fatalf("the BMC was touched after a lost open: %d patches, resets %v", len(patches), resets)
	}
	if opens, _ := r.endpoint.counts(); opens != 1 {
		t.Fatalf("%d opens: a lost open was sent again", opens)
	}
}

// A window record that lost its boot secret, or holds another one than the
// journaled arm used, never arms again: the worker fails, clears the
// override the journaled digest proves is its own and closes the window.
func TestHTTPSInstallNeverArmsWithAnotherSecret(t *testing.T) {
	for name, tamper := range map[string]string{"another secret": strings.Repeat("cd", 32), "no secret": ""} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.stopAfterPatch(t, "Once")
			if !r.armed() {
				t.Fatal("the first run did not stop with the override armed")
			}
			armedURI := r.storedURI()
			if armedURI != installBootURL.WindowURL(r.endpoint.bootSecret(r.bmc.key)) {
				t.Fatalf("the first run armed %q", armedURI)
			}
			var window installWindow
			if found, err := r.runner.Store.GetRecord(device, installWindowRecord, r.work.Key(), &window); err != nil || !found || window.BootSecret != r.endpoint.bootSecret(r.bmc.key) {
				t.Fatalf("the window record does not hold the boot secret: %v %v", found, err)
			}
			window.BootSecret = tamper
			if err := r.runner.Store.PutRecord(device, r.work.Fence, installWindowRecord, r.work.Key(), window); err != nil {
				t.Fatal(err)
			}
			patchesBefore, _ := r.bootRequests()
			result, _ := r.run(t)
			want := map[string]string{
				"another secret": "the install window's boot secret is not the one the journaled arm used; the install's outcome is unknown",
				"no secret":      "the install window's boot secret is not recorded, so no boot can be armed for it",
			}[name]
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || result.Message != want {
				t.Fatalf("%+v", result)
			}
			patches, resets := r.bootRequests()
			if len(resets) != 0 || len(patches) != len(patchesBefore)+1 || string(patches[len(patches)-1]["BootSourceOverrideEnabled"]) != `"Disabled"` {
				t.Fatalf("the rerun armed again or changed power: %d patches, resets %v", len(patches)-len(patchesBefore), resets)
			}
			if !r.restored() {
				t.Fatal("the rerun left the override the journal proves is its own")
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed || status.Source != "" {
				t.Fatalf("the rerun left the window open or booted from it: %+v", status)
			}
		})
	}
}

// A site restarted after its arm applied holds neither the journal nor the
// boot secret. The rerun clears the override only when the URI the BMC
// stores carries the secret the endpoint's window names by digest, and says
// so when it cannot tell.
func TestHTTPSInstallAdoptedUndoProvesTheBootURI(t *testing.T) {
	other := installBootURL.WindowURL(strings.Repeat("cd", 32))
	for _, scenario := range []struct {
		name            string
		stored          string
		digestUnread    bool
		cleared, warned bool
	}{
		{name: "its own URL", cleared: true},
		{name: "another window's URL", stored: other},
		{name: "the public loader URL", stored: diagURL},
		{name: "its own URL, digest unreadable", digestUnread: true, warned: true},
		{name: "another window's URL, digest unreadable", stored: other, digestUnread: true, warned: true},
		{name: "the public loader URL, digest unreadable", stored: diagURL, digestUnread: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r := newInstallRun(t)
			r.stopAfterPatch(t, "Once")
			if scenario.stored != "" {
				r.storeURI(scenario.stored)
			}
			stored := r.storedURI()
			r.restartSite()
			if scenario.digestUnread {
				r.endpoint.mu.Lock()
				r.endpoint.failWindowAfter = r.endpoint.windowReads + 1
				r.endpoint.mu.Unlock()
			}
			patchesBefore, _ := r.bootRequests()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "already holds this operation's install window") {
				t.Fatalf("%+v", result)
			}
			if warned := strings.Contains(result.Message, "the boot override could not be shown cleared and may still be armed"); warned != scenario.warned {
				t.Fatalf("warned %v: %q", warned, result.Message)
			}
			patches, resets := r.bootRequests()
			if len(resets) != 0 {
				t.Fatalf("the rerun changed power: %v", resets)
			}
			if scenario.cleared {
				if !r.restored() || len(patches) != len(patchesBefore)+1 {
					t.Fatal("the rerun left its own override armed")
				}
				return
			}
			if !r.armed() || r.storedURI() != stored || len(patches) != len(patchesBefore) {
				t.Fatalf("the rerun wrote over an override it could not prove its own: %q", r.storedURI())
			}
			if journal := r.journal(t); !slices.Contains(journal, stepInstallRestore) {
				t.Fatalf("the rerun never tried the restore: %v", journal)
			}
		})
	}
}

type workProbe struct {
	site.Kind
	probe func(context.Context, *site.Work)
}

func (p workProbe) Run(ctx context.Context, work *site.Work) (any, error) {
	p.probe(ctx, work)
	return nil, &site.Cause{Message: "probed"}
}

func TestArmedSecretComesFromTheWindowRecord(t *testing.T) {
	short, err := httpsboot.NewBootSecret()
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct{ secret, want string }{
		"short":     {short, httpsboot.SecretSHA256(short)},
		"long":      {strings.Repeat("ab", 32), httpsboot.SecretSHA256(strings.Repeat("ab", 32))},
		"malformed": {"AB", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			var got string
			r.runner.Kinds["DeviceInstallation"] = workProbe{r.worker, func(ctx context.Context, work *site.Work) {
				if err := work.Store().PutRecord(device, work.Fence, installWindowRecord, work.Key(), installWindow{BootSecret: test.secret}); err != nil {
					t.Error(err)
				}
				got = r.worker.armedSecretSHA256(ctx, work, installPlan{key: r.bmc.key})
			}}
			if _, err := r.runner.Run(t.Context(), r.work); err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}
