package redfishwork

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const cloudInitUserData = "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys:\n      - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISyntheticCloudInitMarker ops@example\n"

// countedPayloads is a site's payload store that holds at most one payload
// and counts every read.
type countedPayloads struct {
	mu      sync.Mutex
	payload *site.Payload
	gets    int
}

func (p *countedPayloads) Get(context.Context, site.Assignment) (*site.Payload, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gets++
	if p.payload == nil {
		return nil, nil
	}
	copied := *p.payload
	return &copied, nil
}

func (p *countedPayloads) Delete(context.Context, site.Assignment) error { return nil }
func (p *countedPayloads) Prune(context.Context, string) error           { return nil }

func (p *countedPayloads) reads() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets
}

// cloudInitRun is an install run for an installation that names a bootstrap
// Secret: custody's snapshot records the digest, the site holds the sealed
// payload, and the installer reports that digest verified on disk.
type cloudInitRun struct {
	*installRun
	payloads *countedPayloads
	payload  site.Payload
	logs     *bytes.Buffer
}

func newCloudInitRun(t *testing.T) *cloudInitRun {
	t.Helper()
	r := newInstallRun(t)
	spec := staffInstallSpec()
	spec.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: "edge-worker-cloud-init"}
	r.reassign(t, spec)
	r.work.Deadline = time.Now().Add(custody.ServiceInstallationDeadline)
	data, err := json.Marshal(sealed.Payload{UserData: cloudInitUserData})
	if err != nil {
		t.Fatal(err)
	}
	salt := bytes.Repeat([]byte{0x3c}, 32)
	digest := sealed.Digest(salt, data)
	r.work.Snapshot.Extra = map[string]string{custody.ExtraDeliveryMethod: string(ops.DeliveryNetworkBoot),
		sealed.SnapshotSecretName: "edge-worker-cloud-init", sealed.SnapshotSecretUID: "6f1d2c3b-4a59-4e68-9f70-8192a3b4c5d6",
		sealed.SnapshotSecretResourceVersion: "48213377", sealed.SnapshotDigest: digest, sealed.SnapshotDigestKey: "3fa9c2e1"}
	payload := site.Payload{Ref: sealed.Name(r.work.Operation.Name, digest), Digest: digest, Salt: salt, Data: data}
	payloads := &countedPayloads{payload: &payload}
	r.runner.Payloads = payloads
	logs := &bytes.Buffer{}
	r.runner.Logger = slog.New(slog.NewTextHandler(logs, nil))
	r.bmc.installer = installsVerifying(digest)
	return &cloudInitRun{installRun: r, payloads: payloads, payload: payload, logs: logs}
}

// installsVerifying is installs with the installer's written status naming
// digest as the bootstrap data it verified on disk.
func installsVerifying(digest string) func(*installLab) {
	return func(l *installLab) {
		installs(l)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Installer.Bootstrap = digest })
	}
}

func (r *cloudInitRun) sent() (httpsboot.OpenRequest, bool) {
	r.endpoint.mu.Lock()
	defer r.endpoint.mu.Unlock()
	request, ok := r.endpoint.requests[r.bmc.key]
	return request, ok
}

// leaked names every place outside the open request that holds the
// payload's data, salt or user-data.
func (r *cloudInitRun) leaked(t *testing.T, result custody.SiteResult, stored []byte) []string {
	t.Helper()
	needles := [][]byte{r.payload.Data, r.payload.Salt, []byte(cloudInitUserData), []byte("SyntheticCloudInitMarker"),
		[]byte(base64.StdEncoding.EncodeToString(r.payload.Data)), []byte(base64.StdEncoding.EncodeToString(r.payload.Salt))}
	entries, _ := r.runner.Store.Journal(device)
	journal, _ := json.Marshal(entries)
	var records []byte
	for _, name := range []string{installWindowRecord, installEnrollRecord} {
		all, _ := r.runner.Store.Records(name)
		data, _ := json.Marshal(all)
		records = append(records, data...)
	}
	result.Phase = ops.PhaseSucceeded
	encodedResult, _ := json.Marshal(result)
	var places []string
	for place, haystack := range map[string][]byte{"the stored window record": stored, "the journal": journal, "the store's records": records,
		"the result": encodedResult, "the site log": r.logs.Bytes()} {
		for _, needle := range needles {
			if bytes.Contains(haystack, needle) {
				places = append(places, place)
				break
			}
		}
	}
	slices.Sort(places)
	return places
}

// captureStoredWindow records the window record the worker held when the
// endpoint took the open and at each power on.
func (r *cloudInitRun) captureStoredWindow(t *testing.T) *[]byte {
	t.Helper()
	var stored []byte
	capture := func() {
		records, err := r.runner.Store.Records(installWindowRecord)
		if err != nil || len(records) != 1 {
			t.Errorf("the window record: %v %d", err, len(records))
			return
		}
		stored = append(stored, records[0].Data...)
	}
	r.endpoint.afterOpen, r.bmc.onPower = capture, capture
	return &stored
}

func TestHTTPSInstallSendsTheBootstrapAtTheOpenOnly(t *testing.T) {
	r := newCloudInitRun(t)
	stored := r.captureStoredWindow(t)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	request, _ := r.sent()
	bootstrap := request.Config.Bootstrap
	if bootstrap == nil || bootstrap.Digest != r.payload.Digest || !bytes.Equal(bootstrap.Salt, r.payload.Salt) || !bytes.Equal(bootstrap.Data, r.payload.Data) || !bootstrap.Matches() {
		t.Fatal("the open did not carry the delivered payload's digest, salt and data")
	}
	var payload sealed.Payload
	if err := json.Unmarshal(bootstrap.Data, &payload); err != nil || payload.UserData != cloudInitUserData {
		t.Fatal("the open's bootstrap data is not the sealed store's encoding of the user-data")
	}
	if canonical, _ := json.Marshal(sealed.Payload{UserData: payload.UserData}); !bytes.Equal(canonical, bootstrap.Data) {
		t.Fatal("the open's bootstrap data is not the installer's canonical encoding")
	}
	decoder := json.NewDecoder(bytes.NewReader(*stored))
	for records := 0; ; records++ {
		var window installWindow
		if err := decoder.Decode(&window); err != nil {
			if records < 3 {
				t.Fatalf("%d stored window records: %v", records, err)
			}
			break
		}
		if window.Request.Config.Bootstrap != nil || window.Request.Config.Report.Token == "" {
			t.Fatal("a stored window record holds bootstrap data or no report token")
		}
	}
	if places := r.leaked(t, result, *stored); len(places) != 0 {
		t.Fatalf("the bootstrap data is in %v", places)
	}
	if evidence.InstallerVerifiedBootstrap != r.payload.Digest {
		t.Fatalf("evidence %s", result.Evidence)
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
}

func TestHTTPSInstallRefusesAMissingOrAlteredPayload(t *testing.T) {
	for name, change := range map[string]func(*cloudInitRun){
		"not delivered": func(r *cloudInitRun) { r.payloads.payload = nil },
		"another digest": func(r *cloudInitRun) {
			other := sealed.Digest(r.payload.Salt, []byte(`{"userData":"#cloud-config\n"}`))
			r.work.Snapshot.Extra[sealed.SnapshotDigest] = other
		},
		"altered data": func(r *cloudInitRun) {
			r.payloads.payload.Data = bytes.Replace(r.payload.Data, []byte("ops"), []byte("root"), 1)
		},
		"altered salt": func(r *cloudInitRun) {
			r.payloads.payload.Salt = bytes.Repeat([]byte{0x3d}, 32)
		},
		"no digest in the snapshot": func(r *cloudInitRun) { delete(r.work.Snapshot.Extra, sealed.SnapshotDigest) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newCloudInitRun(t)
			change(r)
			result, _ := r.run(t)
			want := "the bootstrap payload does not match the admitted digest"
			if name == "not delivered" || name == "no digest in the snapshot" {
				want = "the bootstrap payload was not delivered"
			}
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonInputMismatch || result.Message != want {
				t.Fatalf("%+v", result)
			}
			if opens, _ := r.endpoint.counts(); opens != 0 {
				t.Fatalf("%d window opens", opens)
			}
			if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
				t.Fatalf("the BMC was touched: %d patches, resets %v", len(patches), resets)
			}
			if places := r.leaked(t, result, nil); len(places) != 0 {
				t.Fatalf("the bootstrap data is in %v", places)
			}
		})
	}
}

func TestHTTPSInstallNamesTheEndpointsBootstrapMismatch(t *testing.T) {
	r := newCloudInitRun(t)
	r.endpoint.openErr = httpsboot.ErrBootstrapMismatch
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonInputMismatch ||
		result.Message != "the boot endpoint found that the bootstrap data does not match its digest, and refused the install window; nothing was sent to the server" {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
		t.Fatalf("the BMC was touched: %d patches, resets %v", len(patches), resets)
	}
	if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
		t.Fatal("the window record outlived the refused open")
	}
	if places := r.leaked(t, result, nil); len(places) != 0 {
		t.Fatalf("the bootstrap data is in %v", places)
	}
}

// An installer that reports the disk written without the admitted digest
// did not verify the bootstrap data, so the disk is never booted.
func TestHTTPSInstallBootsTheDiskOnlyOnTheVerifiedDigest(t *testing.T) {
	for name, verified := range map[string]string{
		"no digest":      "",
		"another digest": "sha256:" + strings.Repeat("e", 64),
	} {
		t.Run(name, func(t *testing.T) {
			r := newCloudInitRun(t)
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

// An installation that names no Secret reads no payload and sends the same
// open request it stores, with no bootstrap data, as before.
func TestHTTPSInstallWithoutABootstrapSecretIsUnchanged(t *testing.T) {
	r := newInstallRun(t)
	payloads := &countedPayloads{}
	r.runner.Payloads = payloads
	var stored []byte
	r.endpoint.afterOpen = func() {
		records, _ := r.runner.Store.Records(installWindowRecord)
		if len(records) == 1 {
			stored = append([]byte(nil), records[0].Data...)
		}
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.InstallerVerifiedBootstrap != "" {
		t.Fatalf("%+v %s", result, result.Evidence)
	}
	if payloads.reads() != 0 {
		t.Fatalf("the site read a payload %d times", payloads.reads())
	}
	var window installWindow
	if err := json.Unmarshal(stored, &window); err != nil {
		t.Fatal(err)
	}
	r.endpoint.mu.Lock()
	request := r.endpoint.requests[r.bmc.key]
	r.endpoint.mu.Unlock()
	sent, _ := json.Marshal(request)
	kept, _ := json.Marshal(window.Request)
	if !bytes.Equal(sent, kept) || bytes.Contains(sent, []byte("bootstrap")) {
		t.Fatalf("the open sent %s and stored %s", sent, kept)
	}
}

func TestHTTPSInstallEvidenceCarriesTheInstallersDigest(t *testing.T) {
	r := newCloudInitRun(t)
	reported := "sha256:" + strings.Repeat("e", 64)
	store, key := r.runner.Store, r.work.Key()
	if err := store.Raise(device, r.work.Fence); err != nil {
		t.Fatal(err)
	}
	journal := func(step string, payload any) {
		data, _ := json.Marshal(payload)
		if _, _, err := store.IntendWithPayload(device, r.work.Fence, key, step, data); err != nil {
			t.Fatal(err)
		}
		if err := store.Done(device, r.work.Fence, key, step); err != nil {
			t.Fatal(err)
		}
	}
	report := goodReport()
	journal(stepInstallRecord, installRecord{Enabled: "Disabled", Target: "None", MACs: []string{mac}})
	journal(stepInstallWindow, nil)
	journal(stepInstallArm, nil)
	journal(stepInstallPowerOn, installPowerPayload{SentAt: time.Now()})
	journal(stepInstallRestore, nil)
	journal(stepDiskPowerOn, installPowerPayload{SentAt: time.Now(), BootNext: "Boot0001", BootOrder: []string{"Boot0001"}, InstallerBootstrap: reported})
	journal(stepReportVerified, ops.FirstBootEvidence{SystemUUID: report.SystemUUID, RootDiskSerial: report.RootDiskSerial, ImageDigest: report.ImageDigest, BootMode: report.BootMode,
		ReportedAt: metaNow(report.ReceivedAt), From: report.From})
	journal(stepInstallClose, nil)
	result, err := r.runWith(context.Background())
	if err != nil || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v %v", result, err)
	}
	var evidence ops.InstallationEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || evidence.InstallerVerifiedBootstrap != reported {
		t.Fatalf("evidence %s, want the installer's digest %s", result.Evidence, reported)
	}
	admitted, finished := metav1.NewTime(r.work.AdmittedAt.Truncate(time.Second)), metav1.Now()
	operation := &ops.DeviceInstallation{Spec: r.spec, Status: ops.OperationStatus{Snapshot: &r.work.Snapshot, AdmittedAt: &admitted, FinishedAt: &finished}}
	kind := custody.DeviceInstallationKind()
	canonical, err := kind.Evidence(operation, result.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := kind.ProvesSuccess(operation, canonical); err == nil {
		t.Fatal("custody took another digest than the admitted one as proof")
	}
}
