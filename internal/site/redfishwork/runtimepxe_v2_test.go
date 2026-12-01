package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"go.datum.net/fleet/internal/site"
)

func runtimePXEFixtureV2(t *testing.T) (RuntimePXEServerV2, runtimeFixtureV2, map[string]string) {
	t.Helper()
	fixture := installerFixtureV2(t)
	artifacts := t.TempDir()
	contents := make(map[string]string)
	var manifest strings.Builder
	for _, name := range runtimePXENamesV2 {
		contents[name] = "synthetic public Go live artifact: " + name
		if err := os.WriteFile(filepath.Join(artifacts, name), []byte(contents[name]), 0600); err != nil {
			t.Fatal(err)
		}
		manifest.WriteString(strings.TrimPrefix(v2.Hash([]byte(contents[name])), "sha256:") + "  " + name + "\n")
	}
	if err := os.WriteFile(filepath.Join(artifacts, "SHA256SUMS"), []byte(manifest.String()), 0600); err != nil {
		t.Fatal(err)
	}
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(fixture.assignment.Inputs, &spec); err != nil {
		t.Fatal(err)
	}
	spec.Image.Digest = v2.Hash([]byte(manifest.String()))
	var err error
	fixture.assignment.Inputs, err = json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	fixture.assignment.InputDigest, err = custody.SpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.delivery.Store, err = site.OpenStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture.adapter.Store = fixture.delivery.Store
	if err := fixture.delivery.Store.Raise(fixture.assignment.Device, fixture.assignment.Fence); err != nil {
		t.Fatal(err)
	}
	if err := fixture.adapter.Retain(context.Background(), fixture.assignment); err != nil {
		t.Fatal(err)
	}
	fixture.boot.Receipt = "private-receipt-never-public"
	fixture.boot.Seed = []byte("private-CA-and-bootstrap-never-public")
	if err := fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, bootRecords, fixture.assignment.Key(), fixture.boot); err != nil {
		t.Fatal(err)
	}
	return RuntimePXEServerV2{Store: fixture.delivery.Store, Current: fixture.delivery.Current, Artifacts: artifacts, Origin: "https://public-boot.invalid", Image: spec.Image.Name + "@" + spec.Image.Digest}, fixture, contents
}

func runtimePXERequestV2(server RuntimePXEServerV2, path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, server.Origin+path, nil)
}

func runtimePXEScriptPathV2(fixture runtimeFixtureV2) string {
	return "/pxe-v2/" + strings.ReplaceAll(fixture.boot.MAC, ":", "-") + "/boot.ipxe"
}

func TestRuntimeV2PXEPublicBytesAndPurposeIsolation(t *testing.T) {
	server, fixture, contents := runtimePXEFixtureV2(t)
	bootServer := BootServer{Store: server.Store, Origin: "https://legacy.invalid", RuntimeV2: &server}
	response := httptest.NewRecorder()
	bootServer.Handler().ServeHTTP(response, runtimePXERequestV2(server, runtimePXEScriptPathV2(fixture)))
	if response.Code != http.StatusOK {
		t.Fatalf("public selection denied: %d", response.Code)
	}
	script := response.Body.String()
	for _, forbidden := range []string{fixture.boot.Token, fixture.boot.Receipt, string(fixture.boot.Seed), fixture.assignment.Key(), fixture.delivery.Origin, "runtime-enroll", "runtime-install", "rdinit=", "installer.gz", "fleet.receipt", "fleet.mode"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("private or legacy input in public script: %q", forbidden)
		}
	}
	manifest, err := server.manifest()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range runtimePXENamesV2 {
		path := "/pxe-v2/artifacts/" + manifest.digest + "/" + manifest.hashes[name] + "/" + name
		if !strings.Contains(script, server.Origin+path) {
			t.Fatalf("missing digest-pinned %s", name)
		}
		public := server
		public.Store, public.Current = nil, nil
		response := httptest.NewRecorder()
		public.Handler().ServeHTTP(response, runtimePXERequestV2(server, path))
		if response.Code != http.StatusOK || response.Body.String() != contents[name] {
			t.Fatalf("independent public %s: %d", name, response.Code)
		}
	}
	if !strings.Contains(script, "boot=live components noeject nopersistence") || !strings.Contains(script, "ip=dhcp fetch=https://") || !strings.HasSuffix(script, "\nboot\n") {
		t.Fatal("not a Go live PXE script")
	}
	for _, path := range []string{"/pxe/" + strings.ReplaceAll(fixture.boot.MAC, ":", "-") + "/boot.ipxe", "/" + Key(fixture.boot.Operation) + "/" + fixture.boot.Token + "/kernel"} {
		response := httptest.NewRecorder()
		bootServer.Handler().ServeHTTP(response, runtimePXERequestV2(server, path))
		if response.Code != http.StatusForbidden {
			t.Fatal("v2 entered legacy route")
		}
	}
	response = httptest.NewRecorder()
	bootServer.Handler().ServeHTTP(response, runtimePXERequestV2(server, "/pxe/boot.ipxe"))
	if response.Body.String() != "#!ipxe\nchain https://legacy.invalid/pxe/${net0/mac:hexhyp}/boot.ipxe\n" {
		t.Fatal("legacy chain bytes changed")
	}
	response = httptest.NewRecorder()
	bootServer.Handler().ServeHTTP(response, runtimePXERequestV2(server, "/pxe-v2/boot.ipxe"))
	if response.Body.String() != "#!ipxe\nchain https://public-boot.invalid/pxe-v2/${net0/mac:hexhyp}/boot.ipxe\n" {
		t.Fatal("wrong v2 chain bytes")
	}
	response = httptest.NewRecorder()
	(BootServer{}).Handler().ServeHTTP(response, runtimePXERequestV2(server, runtimePXEScriptPathV2(fixture)))
	if response.Code != http.StatusForbidden {
		t.Fatal("unconfigured v2 seam enabled")
	}
}

func TestRuntimeV2PXESelectionRejectsLostAuthority(t *testing.T) {
	for _, scenario := range []string{"legacy purpose", "v1 purpose", "wrong mode", "wrong phase", "closed", "expired", "stale fence", "missing current", "missing store", "revoked", "revoked before output", "closed during current", "deadline", "image mismatch", "retained device mismatch", "retained key mismatch", "missing retained", "cross device", "ambiguous MAC"} {
		t.Run(scenario, func(t *testing.T) {
			server, fixture, _ := runtimePXEFixtureV2(t)
			recordDevice, recordKey := fixture.assignment.Device, fixture.assignment.Key()
			switch scenario {
			case "legacy purpose":
				fixture.boot.Purpose = ""
			case "v1 purpose":
				fixture.boot.Purpose = BootPurposeRuntimeInstaller
			case "wrong mode":
				fixture.boot.Mode = "wipe"
			case "wrong phase":
				fixture.boot.Phase = "runtime"
			case "closed":
				fixture.boot.Closed = true
			case "expired":
				fixture.boot.Expires = time.Now().Add(-time.Minute)
			case "missing current":
				server.Current = nil
			case "missing store":
				server.Store = nil
			case "revoked":
				server.Current = func(context.Context, site.Assignment) error { return errors.New("source revoked") }
			case "revoked before output":
				calls := 0
				server.Current = func(context.Context, site.Assignment) error {
					calls++
					if calls == 2 {
						return errors.New("source revoked")
					}
					return nil
				}
			case "closed during current":
				server.Current = func(context.Context, site.Assignment) error {
					fixture.boot.Closed = true
					return fixture.delivery.Store.PutRecord(recordDevice, fixture.assignment.Fence, bootRecords, recordKey, fixture.boot)
				}
			case "deadline":
				fixture.assignment.Deadline = time.Now().Add(-time.Second)
			case "image mismatch":
				server.Image = "other-name@" + strings.Split(server.Image, "@")[1]
			case "retained device mismatch":
				fixture.assignment.Device = "other/device"
			case "retained key mismatch":
				fixture.assignment.Operation.Name = "different-operation"
			case "missing retained":
				fixture.boot.Operation = "unretained"
				recordKey = "unretained"
			case "cross device", "ambiguous MAC":
				otherDevice := "provider/other-device"
				if err := fixture.delivery.Store.Raise(otherDevice, fixture.assignment.Fence); err != nil {
					t.Fatal(err)
				}
				if err := fixture.delivery.Store.PutRecord(otherDevice, fixture.assignment.Fence, bootRecords, recordKey, fixture.boot); err != nil {
					t.Fatal(err)
				}
				if scenario == "cross device" {
					fixture.boot.Closed = true
				}
			}
			if err := fixture.delivery.Store.PutRecord(recordDevice, fixture.assignment.Fence, bootRecords, recordKey, fixture.boot); err != nil {
				t.Fatal(err)
			}
			if scenario != "missing retained" {
				if err := fixture.delivery.Store.PutRecord(recordDevice, fixture.assignment.Fence, runtimeAdmissionsV2, recordKey, fixture.assignment); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "stale fence" {
				if err := fixture.delivery.Store.Raise(recordDevice, fixture.assignment.Fence+1); err != nil {
					t.Fatal(err)
				}
			}
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, runtimePXERequestV2(server, runtimePXEScriptPathV2(fixture)))
			if response.Code != http.StatusForbidden {
				t.Fatalf("unsafe selection accepted: %d", response.Code)
			}
		})
	}
}

func TestRuntimeV2PXERejectsArtifactAndManifestTampering(t *testing.T) {
	for _, scenario := range []string{"manifest digest", "extra file", "duplicate", "wrong order", "missing newline", "path traversal", "uppercase hash", "kernel bytes", "initrd bytes", "squashfs bytes", "symlink", "oversize kernel"} {
		t.Run(scenario, func(t *testing.T) {
			server, fixture, _ := runtimePXEFixtureV2(t)
			raw, err := os.ReadFile(filepath.Join(server.Artifacts, "SHA256SUMS"))
			if err != nil {
				t.Fatal(err)
			}
			manifest := string(raw)
			lines := strings.Split(manifest, "\n")
			switch scenario {
			case "manifest digest", "extra file":
				manifest += strings.Repeat("a", 64) + "  secret-bootstrap\n"
			case "duplicate":
				manifest = lines[0] + "\n" + lines[0] + "\n" + lines[2] + "\n"
			case "wrong order":
				manifest = lines[1] + "\n" + lines[0] + "\n" + lines[2] + "\n"
			case "missing newline":
				manifest = strings.TrimSuffix(manifest, "\n")
			case "path traversal":
				manifest = strings.Replace(manifest, "vmlinuz", "../vmlinuz", 1)
			case "uppercase hash":
				manifest = strings.ToUpper(manifest[:64]) + manifest[64:]
			case "kernel bytes", "initrd bytes", "squashfs bytes":
				name := map[string]string{"kernel bytes": "vmlinuz", "initrd bytes": "initrd", "squashfs bytes": "filesystem.squashfs"}[scenario]
				if err := os.WriteFile(filepath.Join(server.Artifacts, name), []byte("substituted"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				path := filepath.Join(server.Artifacts, "vmlinuz")
				if err := os.Rename(path, path+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".real", path); err != nil {
					t.Fatal(err)
				}
			case "oversize kernel":
				if err := os.Truncate(filepath.Join(server.Artifacts, "vmlinuz"), (128<<20)+1); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(server.Artifacts, "SHA256SUMS"), []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			if scenario != "manifest digest" && manifest != string(raw) {
				server.Image = "go-live-boot@" + v2.Hash([]byte(manifest))
				if _, err := server.manifest(); err == nil {
					t.Fatal("malformed manifest parsed despite explicitly matching digest")
				}
			}
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, runtimePXERequestV2(server, runtimePXEScriptPathV2(fixture)))
			if response.Code != http.StatusForbidden {
				t.Fatal("tampered boot selected")
			}
		})
	}
}

func TestRuntimeV2PXEStrictPublicRequests(t *testing.T) {
	server, fixture, _ := runtimePXEFixtureV2(t)
	manifest, err := server.manifest()
	if err != nil {
		t.Fatal(err)
	}
	path := "/pxe-v2/artifacts/" + manifest.digest + "/" + manifest.hashes["vmlinuz"] + "/vmlinuz"
	for _, mutate := range []func(*http.Request){
		func(request *http.Request) { request.Method = http.MethodPost },
		func(request *http.Request) { request.TLS = nil },
		func(request *http.Request) { request.URL.RawQuery = "token=private" },
		func(request *http.Request) { request.URL.ForceQuery = true },
		func(request *http.Request) { request.URL.RawPath = request.URL.Path },
		func(request *http.Request) {
			request.URL.Path = strings.ReplaceAll(request.URL.Path, manifest.digest, strings.Repeat("0", 64))
		},
		func(request *http.Request) {
			request.URL.Path = strings.ReplaceAll(request.URL.Path, manifest.hashes["vmlinuz"], strings.Repeat("0", 64))
		},
		func(request *http.Request) {
			request.URL.Path = strings.TrimSuffix(request.URL.Path, "vmlinuz") + "seed.cpio"
		},
	} {
		request := runtimePXERequestV2(server, path)
		mutate(request)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Fatal("unsafe public request served")
		}
	}
	for _, origin := range []string{"http://boot.invalid", "https://user:secret@boot.invalid", "https://boot.invalid/path", "https://boot.invalid?", "https://boot.invalid:0", "https://boot.invalid:65536", "https://boot${token}.invalid", "https://boot.invalid\nboot"} {
		if runtimePXEOriginV2(origin) {
			t.Fatalf("unsafe origin accepted: %q", origin)
		}
	}
	fixture.boot.Closed = true
	if err := fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, bootRecords, fixture.assignment.Key(), fixture.boot); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, runtimePXERequestV2(server, path))
	if response.Code != http.StatusOK {
		t.Fatal("public content confused with revocable private capability")
	}
}
