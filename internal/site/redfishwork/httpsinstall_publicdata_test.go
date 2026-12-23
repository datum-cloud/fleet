package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
)

const publicUserData = "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys:\n      - \"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleOnly <ops@example>\"\n"

// newPublicDataRun is an allocation's install that sets public user-data,
// against an installer that reports its digest verified on disk. The site
// holds no payload for it.
func newPublicDataRun(t *testing.T) (*installRun, *countedPayloads, *httpsboot.BootstrapConfig) {
	t.Helper()
	r := newInstallRun(t)
	r.spec.PublicUserData = publicUserData
	r.customer(t)
	payloads := &countedPayloads{}
	r.runner.Payloads = payloads
	salt, data, digest := sealed.PublicUserData(r.work.Operation.Name, publicUserData)
	r.bmc.installer = installsVerifying(digest)
	return r, payloads, &httpsboot.BootstrapConfig{Digest: digest, Salt: salt, Data: data}
}

// recordedOpens records every open the worker sends. lose, when set, keeps
// the next open from the endpoint and stops the worker.
type recordedOpens struct {
	InstallEndpoint
	sent [][]byte
	lose context.CancelFunc
}

func (e *recordedOpens) OpenWindow(ctx context.Context, key string, request httpsboot.OpenRequest) (httpsboot.OpenedWindow, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return httpsboot.OpenedWindow{}, err
	}
	e.sent = append(e.sent, data)
	if e.lose != nil {
		e.lose()
		e.lose = nil
		return httpsboot.OpenedWindow{}, httpsboot.ErrEndpointUnavailable
	}
	return e.InstallEndpoint.OpenWindow(ctx, key, request)
}

func requireBootstrap(t *testing.T, sent []byte, want *httpsboot.BootstrapConfig) {
	t.Helper()
	var request httpsboot.OpenRequest
	if err := json.Unmarshal(sent, &request); err != nil {
		t.Fatal(err)
	}
	got := request.Config.Bootstrap
	if got == nil || got.Digest != want.Digest || !bytes.Equal(got.Salt, want.Salt) || !bytes.Equal(got.Data, want.Data) || !got.Matches() {
		t.Fatalf("the open did not carry the derived bootstrap: %s", sent)
	}
}

func TestHTTPSInstallCarriesPublicUserData(t *testing.T) {
	r, payloads, want := newPublicDataRun(t)
	opens := &recordedOpens{InstallEndpoint: r.endpoint}
	r.worker.Endpoint = opens
	var stored []byte
	r.endpoint.afterOpen = func() {
		records, _ := r.runner.Store.Records(installWindowRecord)
		if len(records) == 1 {
			stored = append([]byte(nil), records[0].Data...)
		}
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.InstallerVerifiedBootstrap != want.Digest {
		t.Fatalf("%+v %s", result, result.Evidence)
	}
	if len(opens.sent) != 1 {
		t.Fatalf("%d opens", len(opens.sent))
	}
	requireBootstrap(t, opens.sent[0], want)
	var window installWindow
	if err := json.Unmarshal(stored, &window); err != nil || window.Request.Config.Bootstrap != nil {
		t.Fatalf("the stored window record holds bootstrap data (%v)", err)
	}
	if payloads.reads() != 0 {
		t.Fatalf("the site read a payload %d times", payloads.reads())
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
}

// A worker that stored its window record and stopped before journaling the
// open sends the stored request, deriving the same bootstrap bytes again from
// the admitted inputs.
func TestHTTPSInstallResumedSendsTheSamePublicUserData(t *testing.T) {
	r, _, want := newPublicDataRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opens := &recordedOpens{InstallEndpoint: r.endpoint, lose: cancel}
	r.worker.Endpoint = opens
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	// The store as it was between the record and the journaled open.
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	records, err := r.runner.Store.Records(installWindowRecord)
	if err != nil || len(records) != 1 {
		t.Fatalf("the window record: %v %d", err, len(records))
	}
	r.restartSite()
	store := r.runner.Store
	if err := store.Raise(device, r.work.Fence); err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Step == stepInstallWindow {
			continue
		}
		if _, _, err := store.IntendWithPayload(device, entry.Fence, entry.Operation, entry.Step, entry.Payload); err != nil {
			t.Fatal(err)
		}
		if err := store.Done(device, entry.Fence, entry.Operation, entry.Step); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PutRecord(device, r.work.Fence, installWindowRecord, r.work.Key(), json.RawMessage(records[0].Data)); err != nil {
		t.Fatal(err)
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if len(opens.sent) != 2 || !bytes.Equal(opens.sent[0], opens.sent[1]) {
		t.Fatalf("the resumed worker did not send the same request: %q", opens.sent)
	}
	requireBootstrap(t, opens.sent[1], want)
}

// A worker stopped after the endpoint took the open observes it, and still
// holds the disk to the derived digest.
func TestHTTPSInstallResumedPublicUserDataKeepsTheDiskGate(t *testing.T) {
	for name, right := range map[string]bool{"the digest": true, "no digest": false} {
		t.Run(name, func(t *testing.T) {
			r, _, want := newPublicDataRun(t)
			if !right {
				r.bmc.installer = installsVerifying("")
			}
			r.stopAtOpen(t)
			result, evidence := r.run(t)
			if right && (result.Phase != ops.PhaseSucceeded || evidence.InstallerVerifiedBootstrap != want.Digest) {
				t.Fatalf("%+v %s", result, result.Evidence)
			}
			if !right && result.Reason != custody.ReasonBootstrapUnverified {
				t.Fatalf("%+v", result)
			}
		})
	}
}

func TestHTTPSInstallBootsTheDiskOnlyOnThePublicUserDataDigest(t *testing.T) {
	for name, verified := range map[string]string{
		"no digest":      "",
		"another digest": "sha256:" + strings.Repeat("e", 64),
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := newPublicDataRun(t)
			r.bmc.installer = installsVerifying(verified)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBootstrapUnverified ||
				!strings.HasPrefix(result.Message, "the installer did not verify the admitted bootstrap data on disk") {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) {
				t.Fatalf("resets %v: the disk was booted", resets)
			}
			if slices.Contains(r.journal(t), stepDiskPowerOn) {
				t.Fatal("the disk power on was journaled")
			}
			if !r.restored() {
				t.Fatal("the boot settings were not restored")
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
				t.Fatal("the window is still open")
			}
		})
	}
}

// An allocation's install without the field opens with no bootstrap data and
// boots the disk without a digest.
func TestHTTPSInstallWithoutPublicUserDataIsUnchanged(t *testing.T) {
	r := newInstallRun(t)
	r.customer(t)
	opens := &recordedOpens{InstallEndpoint: r.endpoint}
	r.worker.Endpoint = opens
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.InstallerVerifiedBootstrap != "" {
		t.Fatalf("%+v %s", result, result.Evidence)
	}
	if len(opens.sent) != 1 || bytes.Contains(opens.sent[0], []byte("bootstrap")) {
		t.Fatalf("opens %q", opens.sent)
	}
}

// Public user-data is an allocation's only bootstrap data: the worker refuses
// it beside any other, or on a staff installation, before it touches anything.
func TestHTTPSInstallRefusesPublicUserDataBesideOtherBootstrapData(t *testing.T) {
	for name, change := range map[string]func(*installRun){
		"a bootstrap Secret": func(r *installRun) {
			r.spec.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: "example-seed"}
		},
		"a sealed input": func(r *installRun) {
			r.spec.Bootstrap = &ops.SealedInput{Ref: "example-seed", Digest: "sha256:" + installImageHex}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := newPublicDataRun(t)
			change(r)
			// Admit the changed spec, so its inputs match their digest.
			r.customer(t)
			result, _ := r.run(t)
			requireUntouchedRefusal(t, r, result)
		})
	}
	t.Run("a staff installation", func(t *testing.T) {
		r := newInstallRun(t)
		spec := r.spec
		spec.PublicUserData = publicUserData
		r.reassign(t, spec)
		r.work.Deadline = r.work.AdmittedAt.Add(custody.ServiceInstallationDeadline)
		result, _ := r.run(t)
		requireUntouchedRefusal(t, r, result)
		if !strings.Contains(result.Message, "only an allocation's HTTPS installation carries public user-data") {
			t.Fatalf("%+v", result)
		}
	})
}

// The site takes public user-data only with the digest custody recorded for
// it, and takes that record only with the data. The input check and the plan
// each refuse alone, and the run touches nothing.
func TestHTTPSInstallRefusesPublicUserDataWithoutItsRecord(t *testing.T) {
	const missing, other = "records no digest of the public user-data", "is not the public user-data's"
	for name, tc := range map[string]struct {
		change  func(*installRun)
		message string
	}{
		"no record": {func(r *installRun) { delete(r.work.Snapshot.Extra, sealed.SnapshotDigest) }, missing},
		"another digest": {func(r *installRun) {
			r.work.Snapshot.Extra[sealed.SnapshotDigest] = "sha256:" + installImageHex
		}, other},
		"another operation's digest": {func(r *installRun) {
			_, _, digest := sealed.PublicUserData(r.work.Operation.Name+"-other", publicUserData)
			r.work.Snapshot.Extra[sealed.SnapshotDigest] = digest
		}, other},
		"no digest key": {func(r *installRun) { delete(r.work.Snapshot.Extra, sealed.SnapshotDigestKey) }, other},
		"another digest key": {func(r *installRun) {
			r.work.Snapshot.Extra[sealed.SnapshotDigestKey] = "3fa9c2e1"
		}, other},
		"a record that names a Secret": {func(r *installRun) {
			r.work.Snapshot.Extra[sealed.SnapshotSecretName] = "example-seed"
		}, other},
		"the record without the data": {func(r *installRun) {
			record := r.work.Snapshot.Extra[sealed.SnapshotDigest]
			r.spec.PublicUserData = ""
			r.customer(t)
			r.work.Snapshot.Extra[sealed.SnapshotDigest] = record
		}, "supports no bootstrap data but public user-data"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := newPublicDataRun(t)
			if refusal := r.worker.CheckInputs(r.work); refusal != nil {
				t.Fatalf("the admitted assignment: %+v", refusal)
			}
			if plan, refusal := r.worker.plan(&site.Work{Assignment: r.work}); refusal != nil || plan.bootstrap != r.work.Snapshot.Extra[sealed.SnapshotDigest] {
				t.Fatalf("the admitted plan: %q, %+v", plan.bootstrap, refusal)
			}
			tc.change(r)
			_, planned := r.worker.plan(&site.Work{Assignment: r.work})
			for check, refusal := range map[string]*custody.Refusal{"CheckInputs": r.worker.CheckInputs(r.work), "plan": planned} {
				if refusal == nil || refusal.Reason != custody.ReasonBootstrapUnsupported || !strings.Contains(refusal.Message, tc.message) {
					t.Errorf("%s: %+v, want %q", check, refusal, tc.message)
				}
			}
			result, _ := r.run(t)
			requireUntouchedRefusal(t, r, result)
		})
	}
}

func requireUntouchedRefusal(t *testing.T, r *installRun, result custody.SiteResult) {
	t.Helper()
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBootstrapUnsupported {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	if opens, _ := r.endpoint.counts(); opens != 0 || len(patches)+len(resets)+len(r.enrollments()) != 0 {
		t.Fatalf("%d opens, %d patches, resets %v", opens, len(patches), resets)
	}
}

// A site reports that it carries public user-data only while its HTTPS boot
// settings let it run installs.
func TestCarriesPublicUserData(t *testing.T) {
	worker := newInstallRun(t).worker
	if !worker.CarriesPublicUserData() {
		t.Fatal("a configured worker carries none")
	}
	if !(&site.Runner{Kinds: map[string]site.Kind{"DeviceInstallation": worker}}).CarriesPublicUserData() {
		t.Fatal("the runner does not report its install worker")
	}
	for name, change := range map[string]func(*HTTPSInstall){
		"refused":              func(k *HTTPSInstall) { k.Refuse = "installs are off" },
		"root removal refused": func(k *HTTPSInstall) { k.RefuseRootRemoval = "roots cannot be removed" },
		"no endpoint":          func(k *HTTPSInstall) { k.Endpoint = nil },
		"no boot URL":          func(k *HTTPSInstall) { k.BootURL = httpsboot.BootURL{} },
		"no loader digest":     func(k *HTTPSInstall) { k.LoaderDigest = "" },
		"no installer digest":  func(k *HTTPSInstall) { k.InstallerDigest = "" },
		"no root fingerprint":  func(k *HTTPSInstall) { k.RootSHA256 = "" },
		"no root":              func(k *HTTPSInstall) { k.RootPEM = "" },
		"another root": func(k *HTTPSInstall) {
			k.RootSHA256 = strings.Repeat("0", 64)
		},
	} {
		changed := worker
		change(&changed)
		if changed.CarriesPublicUserData() {
			t.Errorf("%s: carries", name)
		}
	}
	if (HTTPSInstall{}).CarriesPublicUserData() {
		t.Error("an unconfigured worker carries")
	}
}
