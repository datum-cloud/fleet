package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

const (
	releaseDriveBytes = int64(15_700_000_000_000 / 4)
	eraserRun         = "0123456789abcdef"
)

type eraser struct {
	mu      sync.Mutex
	disks   []httpsboot.ErasedDisk
	written []string
	code    string
	failAt  int
	between func(index int)
	silent  bool
	stays   bool
	// poll is how often it asks for its authorization, a millisecond when 0.
	poll time.Duration
	run  string
	// methods, when set, is what the installer reports for each disk in
	// place of the methods the window was opened with, as an installer that
	// another site build configured does.
	methods []string
	// fullChecks, when set, has the installer report every disk checked in
	// full, whatever the window asked for.
	fullChecks bool
	// entries is what the endpoint shows the installer did with the boot
	// entries, or nil as with an installer or an endpoint from before them.
	entries *httpsboot.BootEntries
	// unplanned is the device the endpoint shows stopped the erase, or nil
	// as with an installer or an endpoint from before the record.
	unplanned *httpsboot.UnplannedDisk
}

type releaseTest struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	runner   *site.Runner
	worker   HTTPSDeviceWipe
	spec     ops.DeviceWipeSpec
	work     site.Assignment
	eraser   *eraser
}

func releaseSpec() ops.DeviceWipeSpec {
	spec := ops.DeviceWipeSpec{Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + strings.Repeat("b", 64)}, BootInterface: "primary", Assurance: ops.AssuranceClear}
	spec.DeviceRef.Name, spec.Authority.AllocationRef = "server-example-001", &ops.LocalReference{Name: "allocation-example"}
	for index, name := range []string{"disk-0", "disk-1", "disk-2", "disk-3"} {
		drive := overwriteDrive(name)
		drive.SerialNumber, drive.CapacityBytes, drive.Protocol = "EXAMPLE-NVME-"+string(rune('A'+index)), releaseDriveBytes, ops.ProtocolNVMe
		drive.TimePerTiB = &metav1.Duration{Duration: 6 * time.Hour}
		spec.Drives = append(spec.Drives, drive)
	}
	return spec
}

func (e *eraser) wrote() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.written)
}

func (e *eraser) boot(l *installLab) {
	key := l.key
	post := func(change func(*httpsboot.EraseStatus)) bool {
		accepted := false
		l.endpoint.change(key, func(s *httpsboot.WindowStatus) {
			now := time.Now()
			change(s.Erase)
			s.Erase.LastStatusAt, accepted = &now, true
		})
		return accepted
	}
	time.Sleep(5 * time.Millisecond)
	l.endpoint.change(key, func(s *httpsboot.WindowStatus) {
		s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
	})
	run := e.run
	if run == "" {
		run = eraserRun
	}
	disks := slices.Clone(e.disks)
	l.endpoint.mu.Lock()
	if request, ok := l.endpoint.requests[key]; ok && request.Erase != nil {
		for index := range disks {
			for _, asked := range request.Erase.Disks {
				if asked.Serial == disks[index].Serial {
					disks[index].Method, disks[index].Verify, disks[index].Samples = asked.Method, asked.Verify, asked.Samples
				}
			}
		}
	}
	l.endpoint.mu.Unlock()
	for index, method := range e.methods {
		disks[index].Method = method
	}
	if e.fullChecks {
		for index := range disks {
			disks[index].Verify, disks[index].Samples = httpsboot.EraseVerifyFull, 0
		}
	}
	if e.failAt < 0 {
		l.endpoint.change(key, func(s *httpsboot.WindowStatus) { s.UnplannedDisk = e.unplanned })
		post(func(s *httpsboot.EraseStatus) { s.Run, s.State, s.Code = run, httpsboot.InstallerFailed, e.code })
		return
	}
	post(func(s *httpsboot.EraseStatus) {
		s.Run, s.State, s.Disks = run, httpsboot.EraseReady, slices.Clone(disks)
	})
	for authorized := false; !authorized; time.Sleep(max(e.poll, time.Millisecond)) {
		closed := true
		l.endpoint.change(key, func(s *httpsboot.WindowStatus) { authorized, closed = s.Erase.AuthorizedAt != nil, false })
		if closed || l.power() != "On" {
			return
		}
	}
	for index := range disks {
		if e.between != nil {
			e.between(index)
		}
		if e.silent {
			return
		}
		if l.power() != "On" || !post(func(s *httpsboot.EraseStatus) { s.State, s.Disks = httpsboot.EraseRunning, slices.Clone(disks) }) {
			return
		}
		e.mu.Lock()
		e.written = append(e.written, disks[index].Serial)
		e.mu.Unlock()
		disks[index].WrittenBytes = disks[index].SizeBytes
		if e.code != "" && e.failAt == index {
			l.endpoint.change(key, func(s *httpsboot.WindowStatus) { s.UnplannedDisk = e.unplanned })
			post(func(s *httpsboot.EraseStatus) {
				s.State, s.Code, s.Disks = httpsboot.InstallerFailed, e.code, slices.Clone(disks)
			})
			return
		}
		disks[index].VerifiedBytes = disks[index].VerifyBytes()
		if !post(func(s *httpsboot.EraseStatus) { s.State, s.Disks = httpsboot.EraseRunning, slices.Clone(disks) }) {
			return
		}
	}
	l.endpoint.change(key, func(s *httpsboot.WindowStatus) { s.BootEntries = e.entries })
	if post(func(s *httpsboot.EraseStatus) { s.State, s.Disks = httpsboot.EraseDone, slices.Clone(disks) }) && !e.stays {
		l.powerOff()
	}
}

func newReleaseTest(t *testing.T) *releaseTest {
	t.Helper()
	diag := newDiagBMC(t)
	diag.lab.power = "Off"
	bmc := &installLab{diagBMC: diag, endpoint: newFakeEndpoint()}
	diag.lab.server.Config.Handler = bmc
	return releaseOn(t, bmc, runner(t, diag.lab))
}

// releaseOn is a release wipe of the lab's server.
func releaseOn(t *testing.T, bmc *installLab, runner *site.Runner) *releaseTest {
	t.Helper()
	diag, endpoint := bmc.diagBMC, bmc.endpoint
	diag.resetTypes = []string{"On", "GracefulShutdown", "ForceOff"}
	r := &releaseTest{bmc: bmc, endpoint: endpoint, runner: runner, eraser: &eraser{}}
	bmc.installer = r.eraser.boot
	bmc.restoring = func() bool { return false }
	r.worker = HTTPSDeviceWipe{Boot: &HTTPSInstall{BootURL: installBootURL, LoaderDigest: diagLoader, InstallerDigest: installInstaller, RootPEM: diag.rootPEM, RootSHA256: rootFingerprint(t, diag.rootPEM),
		Endpoint: endpoint, Poll: 5 * time.Millisecond, Settle: 20 * time.Millisecond, OffGrace: 200 * time.Millisecond, ShutdownWait: 300 * time.Millisecond},
		OffObserve: 200 * time.Millisecond, WindowLookup: 50 * time.Millisecond, Follow: 2 * time.Millisecond, Silence: 5 * time.Second, OffRetry: 5 * time.Millisecond}
	r.assign(releaseSpec())
	for _, drive := range r.spec.Drives {
		r.eraser.disks = append(r.eraser.disks, httpsboot.ErasedDisk{Serial: drive.SerialNumber, SizeBytes: drive.CapacityBytes})
	}
	return r
}

func (r *releaseTest) assign(spec ops.DeviceWipeSpec) {
	r.spec = spec
	r.work = assignment(r.bmc.lab, "DeviceWipe", "wipe", 1, spec)
	r.work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: r.bmc.serial, custody.SnapshotWipeDrives: custody.WipeDrivesAccepted, custody.SnapshotWipeWindow: custody.WipeWindowAccepted,
		custody.SnapshotWipeBlockErase: custody.WipeBlockEraseAccepted, custody.SnapshotWipeCanary: custody.WipeCanaryAccepted}
	r.work.Deadline = time.Now().Add(custody.DeviceWipeKind().DeadlineFor(r.operation()))
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
}

func (r *releaseTest) operation() *ops.DeviceWipe { return &ops.DeviceWipe{Spec: r.spec} }

func (r *releaseTest) restart() {
	store := site.NewStore(nil)
	next := &site.Runner{Site: r.runner.Site, Store: store, Results: site.NewResults(store), Begun: r.runner.Begun, Access: r.runner.Access, Kinds: r.runner.Kinds, Poll: r.runner.Poll, ResumeRetry: time.Millisecond}
	r.runner = next
}

func (r *releaseTest) start(ctx context.Context) (custody.SiteResult, error) {
	r.runner.Kinds["DeviceWipe"] = r.worker
	return r.runner.Run(ctx, r.work)
}

func (r *releaseTest) finish(t *testing.T) custody.SiteResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), runBound)
	defer cancel()
	result, err := r.start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Evidence) != 0 {
		if _, err := custody.DeviceWipeKind().Evidence(r.operation(), result.Evidence); err != nil {
			t.Fatalf("custody rejects the evidence: %v\n%s", err, result.Evidence)
		}
	}
	return result
}

func (r *releaseTest) proven(result custody.SiteResult) error {
	return custody.PhysicalWipeProven(r.operation(), &runtime.RawExtension{Raw: result.Evidence})
}

func (r *releaseTest) requireProven(t *testing.T, result custody.SiteResult) {
	t.Helper()
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result %+v", result)
	}
	if err := r.proven(result); err != nil {
		t.Fatalf("the evidence does not prove each drive: %v\n%s", err, result.Evidence)
	}
	if r.bmc.power() != "Off" {
		t.Fatal("the server was left on")
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the erase window is still open")
	}
}

func (r *releaseTest) requireHeld(t *testing.T, result custody.SiteResult, says string) {
	t.Helper()
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, says) {
		t.Fatalf("result %+v, want a failure that says %q", result, says)
	}
	if r.proven(result) == nil {
		t.Fatal("a failed wipe's evidence proves the drives")
	}
	if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
		t.Fatal("the erase window is still open")
	}
}

func (r *releaseTest) authorizations() []httpsboot.EraseAuthorization {
	r.endpoint.mu.Lock()
	defer r.endpoint.mu.Unlock()
	return slices.Clone(r.endpoint.grants)
}

func TestAReleaseWipeErasesEachPlannedDriveAndRecordsItBySerial(t *testing.T) {
	r := newReleaseTest(t)
	result := r.finish(t)
	r.requireProven(t, result)
	request := r.endpoint.requests[r.bmc.key]
	if request.Kind != httpsboot.WindowKindErase || request.Erase == nil || len(request.MACs) != 1 || request.MACs[0] != strings.ToLower(mac) || request.Erase.SystemUUID != strings.ToLower(uuid) ||
		len(request.Erase.Disks) != 4 || request.Erase.Disks[1] != (httpsboot.EraseDisk{Serial: "EXAMPLE-NVME-B", SizeBytes: releaseDriveBytes}) {
		t.Fatalf("window request %+v", request)
	}
	grants := r.authorizations()
	if len(grants) != 1 || grants[0] != (httpsboot.EraseAuthorization{Operation: r.work.Key(), Fence: 1, BootSecretSHA256: httpsboot.SecretSHA256(r.endpoint.bootSecret(r.bmc.key)), Run: eraserRun}) {
		t.Fatalf("authorizations %+v", grants)
	}
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || evidence.SourceAddress != installSource.String() || len(evidence.Drives) != 4 ||
		evidence.Drives[3].SerialNumber != "EXAMPLE-NVME-D" || evidence.Drives[3].Name != "disk-3" {
		t.Fatalf("evidence %+v, %v", evidence, err)
	}
}

// TestAFreeServersWipeErasesAsAReleaseWipeDoes runs the wipe a staff
// DeviceWipeRequest made: it names no allocation, and erases and proves
// each drive the same way.
func TestAFreeServersWipeErasesAsAReleaseWipeDoes(t *testing.T) {
	r := newReleaseTest(t)
	spec := releaseSpec()
	spec.Authority = ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic wipe of a free server"}}
	spec.WipeRequest = &ops.LocalReference{Name: "wipe-free-a"}
	r.assign(spec)
	result := r.finish(t)
	r.requireProven(t, result)
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || len(evidence.Drives) != 4 || evidence.Drives[1].SerialNumber != "EXAMPLE-NVME-B" {
		t.Fatalf("evidence %+v, %v", evidence, err)
	}
}

// blockEraseSpec plans disk-1 for a block erase, with an overwrite to fall
// back on, and the other drives for an overwrite.
func blockEraseSpec() ops.DeviceWipeSpec {
	spec := releaseSpec()
	spec.Drives[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase, ops.MethodOverwrite}
	return spec
}

func (r *releaseTest) erasedBy(t *testing.T, result custody.SiteResult) []ops.CleaningMethod {
	t.Helper()
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
		t.Fatal(err)
	}
	var methods []ops.CleaningMethod
	for _, drive := range evidence.Drives {
		methods = append(methods, drive.Method)
	}
	return methods
}

func (r *releaseTest) asked() []string {
	var methods []string
	for _, disk := range r.endpoint.requests[r.bmc.key].Erase.Disks {
		methods = append(methods, disk.Method)
	}
	return methods
}

func TestAReleaseWipeBlockErasesADriveItsPlanPrefers(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(blockEraseSpec())
	result := r.finish(t)
	r.requireProven(t, result)
	if asked := r.asked(); !slices.Equal(asked, []string{"", httpsboot.EraseBlockErase, "", ""}) {
		t.Fatalf("the installer was asked for %q", asked)
	}
	if methods := r.erasedBy(t, result); !slices.Equal(methods, []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase, ops.MethodOverwrite, ops.MethodOverwrite}) {
		t.Fatalf("the evidence records %v", methods)
	}
}

// canarySpec plans disk-1 for a block erase checked by 64 Canary samples,
// and the other drives for an overwrite.
func canarySpec() ops.DeviceWipeSpec {
	spec := releaseSpec()
	spec.Drives[1].Methods, spec.Drives[1].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
	return spec
}

// TestAReleaseWipeChecksABlockEraseByCanariesWhenItsPlanSaysSo asks the
// installer for a Canary check of the drive whose plan names one, and
// records the check, its samples and the bytes they read in the evidence,
// which custody takes as proof.
func TestAReleaseWipeChecksABlockEraseByCanariesWhenItsPlanSaysSo(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(canarySpec())
	result := r.finish(t)
	r.requireProven(t, result)
	asked := r.endpoint.requests[r.bmc.key].Erase.Disks
	if want := (httpsboot.EraseDisk{Serial: "EXAMPLE-NVME-B", SizeBytes: releaseDriveBytes, Method: httpsboot.EraseBlockErase, Verify: httpsboot.EraseVerifyCanary, Samples: 64}); asked[1] != want ||
		asked[0].Verify != httpsboot.EraseVerifyFull || asked[0].Samples != 0 {
		t.Fatalf("the installer was asked for %+v", asked)
	}
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
		t.Fatal(err)
	}
	canary, full := evidence.Drives[1], evidence.Drives[0]
	if canary.Method != ops.MethodBlockErase || canary.Verify != ops.VerifyCanary || canary.Samples != 64 || canary.OverwrittenBytes != releaseDriveBytes ||
		canary.VerifiedBytes != httpsboot.CanarySampleBytes(releaseDriveBytes, 64) || full.Verify != ops.VerifyFull || full.Samples != 0 || full.VerifiedBytes != releaseDriveBytes {
		t.Fatalf("evidence %+v", evidence.Drives)
	}
	if capability := r.worker.WipeCapability(); !slices.Equal(capability.CanaryMethods, []ops.CleaningMethod{ops.MethodBlockErase}) {
		t.Fatalf("the site reports Canary checks of %v", capability.CanaryMethods)
	}
}

// TestAReleaseWipeAuthorizesOnlyTheCheckItAskedFor stands in for an
// installer that reports a Canary disk checked in full: nothing is written,
// so the drive is never checked another way than its plan says.
func TestAReleaseWipeAuthorizesOnlyTheCheckItAskedFor(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(canarySpec())
	r.eraser.fullChecks = true
	r.requireHeld(t, r.finish(t), "another way than its plan says")
	if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
		t.Fatalf("authorized %v, wrote %v", r.authorizations(), r.eraser.wrote())
	}
}

// TestAReleaseWipeOverwritesWhenTheManagerTakesNoBlockErase checks the
// rollout order: a manager from before block erase refuses its evidence, so
// a wipe it admitted falls back on the overwrite its plan allows.
func TestAReleaseWipeOverwritesWhenTheManagerTakesNoBlockErase(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(blockEraseSpec())
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeBlockErase)
	result := r.finish(t)
	r.requireProven(t, result)
	if asked := r.asked(); !slices.Equal(asked, []string{"", "", "", ""}) {
		t.Fatalf("the installer was asked for %q", asked)
	}
	if methods := r.erasedBy(t, result); !slices.Equal(methods, slices.Repeat([]ops.CleaningMethod{ops.MethodOverwrite}, 4)) {
		t.Fatalf("the evidence records %v", methods)
	}
}

// TestAReleaseWipeAuthorizesOnlyTheMethodItAskedFor stands in for an
// installer that drops the method, as an earlier installer or a BootWindow
// CRD from before the method does: nothing is written.
func TestAReleaseWipeAuthorizesOnlyTheMethodItAskedFor(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(blockEraseSpec())
	r.eraser.methods = []string{"", "", "", ""}
	r.requireHeld(t, r.finish(t), "by another method than this site asked for")
	if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
		t.Fatalf("authorized %v, wrote %v", r.authorizations(), r.eraser.wrote())
	}
}

// TestAReleaseWipeRefusesAMethodTheDrivesPlanDoesNotList stands in for an
// installer that reports a block erase of a drive planned only for an
// overwrite, under an admission that accepts block erases: nothing is
// written.
func TestAReleaseWipeRefusesAMethodTheDrivesPlanDoesNotList(t *testing.T) {
	r := newReleaseTest(t)
	r.eraser.methods = []string{"", httpsboot.EraseBlockErase, "", ""}
	r.requireHeld(t, r.finish(t), "by a method its plan does not list")
	if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
		t.Fatalf("authorized %v, wrote %v", r.authorizations(), r.eraser.wrote())
	}
}

// TestAReleaseWipeTakenOverRecordsWhatTheEarlierProcessAskedFor: the
// earlier process ran under an admission without block erase and overwrote
// every drive; the one that takes over would block erase drive 1.
func TestAReleaseWipeTakenOverRecordsWhatTheEarlierProcessAskedFor(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(blockEraseSpec())
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeBlockErase)
	goOn := r.stopDuring(t, 2)
	r.work.Snapshot.Extra[custody.SnapshotWipeBlockErase] = custody.WipeBlockEraseAccepted
	goOn()
	result := r.finish(t)
	r.requireProven(t, result)
	if methods := r.erasedBy(t, result); !slices.Equal(methods, slices.Repeat([]ops.CleaningMethod{ops.MethodOverwrite}, 4)) {
		t.Fatalf("the evidence records %v", methods)
	}
}

// TestAReleaseWipeTakenOverRefusesAMethodItsAdmissionDoesNotAccept: the
// earlier process block erased drive 1; the one that takes over runs under
// an admission that does not accept a block erase.
func TestAReleaseWipeTakenOverRefusesAMethodItsAdmissionDoesNotAccept(t *testing.T) {
	r := newReleaseTest(t)
	r.assign(blockEraseSpec())
	goOn := r.stopDuring(t, 2)
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeBlockErase)
	goOn()
	r.requireHeld(t, r.finish(t), "the manager that admitted the wipe does not accept")
}

// TestAReleaseWipeMayTakeLongerThanFortyMinutes checks that the deadline and
// the installer's own limit both follow the drives' size and the policy.
func TestAReleaseWipeMayTakeLongerThanFortyMinutes(t *testing.T) {
	r := newReleaseTest(t)
	r.requireProven(t, r.finish(t))
	request := r.endpoint.requests[r.bmc.key]
	if limit := time.Duration(request.Erase.LimitSeconds) * time.Second; limit < 85*time.Hour || limit > 87*time.Hour {
		t.Fatalf("the installer may take %s for 15.7 TB at 6 hours per TiB", limit)
	}
	if left := request.ReportExpires.Sub(request.FetchExpires.Add(-httpsboot.InstallFetchWindow)) - time.Duration(request.Erase.LimitSeconds)*time.Second; left < httpsboot.EraseMargin || left >= httpsboot.EraseMargin+time.Second {
		t.Fatalf("the installer's limit ends %s before the window", left)
	}
	if !request.ReportExpires.Equal(r.work.Deadline) {
		t.Fatalf("the window ends at %s, the wipe at %s", request.ReportExpires, r.work.Deadline)
	}
}

func TestAReleaseWipeThatCouldNotEraseADriveHoldsTheServer(t *testing.T) {
	for name, test := range map[string]struct {
		failAt     int
		code, says string
		wrote      int
	}{
		"a drive that does not read back":   {1, "erase-readback-mismatch", "1 of 4 drives were erased and read back, and not EXAMPLE-NVME-B, EXAMPLE-NVME-C, EXAMPLE-NVME-D", 2},
		"a drive that cannot be written":    {3, "erase-failed", "3 of 4 drives were erased and read back, and not EXAMPLE-NVME-D", 4},
		"a missing drive":                   {-1, "wipe-disk-absent", "no drive was erased", 0},
		"an extra drive":                    {-1, "erase-disk-unplanned", "no drive was erased", 0},
		"a drive of another size":           {-1, "erase-disk-size", "no drive was erased", 0},
		"a drive with unallocated capacity": {-1, "erase-capacity-unallocated", "no drive was erased", 0},
		"a drive with a hidden namespace":   {-1, "erase-namespaces-hidden", "no drive was erased", 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			r.eraser.failAt, r.eraser.code = test.failAt, test.code
			result := r.finish(t)
			r.requireHeld(t, result, test.says)
			if !strings.Contains(result.Message, test.code) || len(r.eraser.wrote()) != test.wrote || r.bmc.power() != "Off" {
				t.Fatalf("result %+v, wrote %v, power %s", result, r.eraser.wrote(), r.bmc.power())
			}
			if test.wrote == 0 && len(r.authorizations()) != 0 {
				t.Fatal("the erase was authorized")
			}
		})
	}
}

// The device that stopped the erase is named in the wipe's message, when
// the endpoint recorded it, and only for erase-disk-unplanned.
func TestAReleaseWipeNamesTheUnplannedDisk(t *testing.T) {
	sata := &httpsboot.UnplannedDisk{Device: "sda", SizeBytes: 240057409536, Serial: "SYNTH0001", Model: "Example SSD", Vendor: "ATA", Transport: httpsboot.TransportSATA}
	for name, test := range map[string]struct {
		failAt    int
		code      string
		unplanned *httpsboot.UnplannedDisk
		says      string
	}{
		"before the authorization": {-1, httpsboot.EraseCodeUnplanned, sata,
			`the installer refused the erase: erase-disk-unplanned (sda, sata, 240057409536 bytes, serial "SYNTH0001", model "ATA Example SSD"); no drive was erased`},
		"after the authorization": {1, httpsboot.EraseCodeUnplanned, &httpsboot.UnplannedDisk{Device: "sdb", Transport: httpsboot.TransportUSB},
			`the installer stopped the erase: erase-disk-unplanned (sdb, usb); 1 of 4 drives were erased`},
		"from an older endpoint": {-1, httpsboot.EraseCodeUnplanned, nil, "the installer refused the erase: erase-disk-unplanned; no drive was erased"},
		"another code":           {-1, "erase-disk-size", sata, "the installer refused the erase: erase-disk-size; no drive was erased"},
		"a record that does not validate": {-1, httpsboot.EraseCodeUnplanned, &httpsboot.UnplannedDisk{Device: "/dev/sda"},
			"the installer refused the erase: erase-disk-unplanned; no drive was erased"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			r.eraser.failAt, r.eraser.code, r.eraser.unplanned = test.failAt, test.code, test.unplanned
			r.requireHeld(t, r.finish(t), test.says)
		})
	}
}

func TestAReleaseWipeAuthorizesNoInstallerThatFoundOtherDrives(t *testing.T) {
	for name, change := range map[string]func([]httpsboot.ErasedDisk) []httpsboot.ErasedDisk{
		"one missing": func(disks []httpsboot.ErasedDisk) []httpsboot.ErasedDisk { return disks[:3] },
		"one extra": func(disks []httpsboot.ErasedDisk) []httpsboot.ErasedDisk {
			return append(disks, httpsboot.ErasedDisk{Serial: "EXAMPLE-NVME-Z", SizeBytes: releaseDriveBytes})
		},
		"another serial": func(disks []httpsboot.ErasedDisk) []httpsboot.ErasedDisk {
			disks[2].Serial = "EXAMPLE-NVME-Z"
			return disks
		},
		"another size": func(disks []httpsboot.ErasedDisk) []httpsboot.ErasedDisk { disks[0].SizeBytes++; return disks },
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			r.eraser.disks = change(r.eraser.disks)
			r.requireHeld(t, r.finish(t), "other drives than the wipe plans")
			if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
				t.Fatalf("authorized %v, wrote %v", r.authorizations(), r.eraser.wrote())
			}
		})
	}
}

func TestAReleaseWipeRechecksTheServerBeforeAnyDriveIsWritten(t *testing.T) {
	onReady := func(r *releaseTest, change func()) {
		var once sync.Once
		r.endpoint.onRead = func(int) {
			r.endpoint.mu.Lock()
			status := r.endpoint.windows[r.bmc.key]
			ready := status != nil && status.Erase.State == httpsboot.EraseReady
			r.endpoint.mu.Unlock()
			if ready {
				once.Do(change)
			}
		}
	}
	for name, test := range map[string]struct {
		change func(*releaseTest)
		says   string
	}{
		"another serial number": {func(r *releaseTest) {
			r.bmc.lab.mu.Lock()
			r.bmc.lab.serial = "SN-ANOTHER"
			r.bmc.lab.mu.Unlock()
		}, "another serial number or system UUID"},
		"another boot window": {func(r *releaseTest) { r.endpoint.replace() }, "window"},
		"another start of the installer with other drives": {func(r *releaseTest) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) {
				s.Erase.Disks = s.Erase.Disks[:2]
			})
		}, "other drives than the wipe plans"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			onReady(r, func() { test.change(r) })
			r.requireHeld(t, r.finish(t), test.says)
			if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
				t.Fatalf("authorized %v, wrote %v", r.authorizations(), r.eraser.wrote())
			}
		})
	}
	t.Run("a newer operation", func(t *testing.T) {
		r := newReleaseTest(t)
		onReady(r, func() {
			if err := r.runner.Store.Raise(device, 2); err != nil {
				t.Error(err)
			}
		})
		result := r.finish(t)
		r.requireHeld(t, result, "newer")
		if result.Reason != site.ReasonSuperseded || len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
			t.Fatalf("result %+v, authorized %v, wrote %v", result, r.authorizations(), r.eraser.wrote())
		}
	})
}

// TestAReleaseWipeStopsWhenAnotherOperationTakesTheServer moves custody on
// after two drives. The worker closes its own window, which stops the
// installer, and sends the server nothing more.
func TestAReleaseWipeStopsWhenAnotherOperationTakesTheServer(t *testing.T) {
	r := newReleaseTest(t)
	var resets int
	r.eraser.between = func(index int) {
		if index != 2 {
			return
		}
		_, sent := r.bmc.counts()
		resets = len(sent)
		if err := r.runner.Store.Raise(device, 2); err != nil {
			t.Error(err)
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if status, _ := r.endpoint.window(r.bmc.key); status.Closed {
				return
			}
		}
		t.Error("the window stayed open")
	}
	result := r.finish(t)
	r.requireHeld(t, result, "newer")
	if _, sent := r.bmc.counts(); len(sent) != resets || len(r.eraser.wrote()) != 2 || r.bmc.power() != "On" || result.Reason != site.ReasonSuperseded {
		t.Fatalf("result %+v, resets %v after %d, wrote %v, power %s", result, sent, resets, r.eraser.wrote(), r.bmc.power())
	}
}

func (r *releaseTest) stopAt(t *testing.T, reached func(*httpsboot.EraseStatus) bool) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	// The worker must not get a status that says reached before it is stopped.
	r.endpoint.mu.Lock()
	r.endpoint.onAnswer = func(status httpsboot.WindowStatus) {
		if status.Erase != nil && reached(status.Erase) {
			stop()
		}
	}
	r.endpoint.mu.Unlock()
	if result, err := r.start(ctx); err == nil {
		t.Fatalf("the stopped site process stored %+v", result)
	}
	r.endpoint.mu.Lock()
	r.endpoint.onAnswer = nil
	r.endpoint.mu.Unlock()
	r.restart()
}

func (r *releaseTest) eraseIs(reached func(*httpsboot.EraseStatus) bool) bool {
	r.endpoint.mu.Lock()
	defer r.endpoint.mu.Unlock()
	status := r.endpoint.windows[r.bmc.key]
	return status != nil && status.Erase != nil && reached(status.Erase)
}

func (r *releaseTest) stopDuring(t *testing.T, index int) (goOn func()) {
	t.Helper()
	reached, resume := make(chan struct{}), make(chan struct{})
	r.eraser.between = func(at int) {
		if at == index {
			close(reached)
			<-resume
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { <-reached; stop() }()
	if result, err := r.start(ctx); err == nil {
		t.Fatalf("the stopped site process stored %+v", result)
	}
	if status, _ := r.endpoint.window(r.bmc.key); status.Closed || r.bmc.power() != "On" {
		t.Fatal("the stopped site process ended the erase")
	}
	r.restart()
	return func() { close(resume) }
}

func TestAReleaseWipeSurvivesASiteRestart(t *testing.T) {
	t.Run("stopped before the erase was authorized", func(t *testing.T) {
		r := newReleaseTest(t)
		r.stopAt(t, func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseReady })
		r.requireHeld(t, r.finish(t), "no drive was erased")
		if len(r.eraser.wrote()) != 0 || len(r.authorizations()) != 0 {
			t.Fatalf("wrote %v", r.eraser.wrote())
		}
	})
	t.Run("lost before the erase was authorized", func(t *testing.T) {
		r := newReleaseTest(t)
		reached, release := make(chan struct{}), make(chan struct{})
		var blocked atomic.Bool
		r.endpoint.onRead = func(int) {
			if r.eraseIs(func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseReady }) && blocked.CompareAndSwap(false, true) {
				close(reached)
				<-release
			}
		}
		ctx, stop := context.WithCancel(context.Background())
		lost, gone := *r, make(chan struct{})
		lost.runner.Kinds["DeviceWipe"] = lost.worker
		go func() { defer close(gone); _, _ = lost.runner.Run(ctx, lost.work) }()
		<-reached
		r.restart()
		result := r.finish(t)
		r.requireProven(t, result)
		if grants := r.authorizations(); len(grants) != 1 || len(r.eraser.wrote()) != 4 {
			t.Fatalf("authorized %v, wrote %v", grants, r.eraser.wrote())
		}
		stop()
		close(release)
		<-gone
	})
	t.Run("while a drive is written", func(t *testing.T) {
		r := newReleaseTest(t)
		r.stopDuring(t, 2)()
		r.requireProven(t, r.finish(t))
		if _, resets := r.bmc.counts(); len(r.eraser.wrote()) != 4 || len(r.authorizations()) != 1 || slices.Index(resets, "On") != len(resets)-1 {
			t.Fatalf("wrote %v, authorized %d times, resets %v", r.eraser.wrote(), len(r.authorizations()), resets)
		}
	})
	t.Run("after the last drive", func(t *testing.T) {
		r := newReleaseTest(t)
		r.stopAt(t, func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseDone })
		r.requireProven(t, r.finish(t))
	})
	t.Run("and a drive failed meanwhile", func(t *testing.T) {
		r := newReleaseTest(t)
		r.eraser.failAt, r.eraser.code = 2, "erase-readback-mismatch"
		r.stopDuring(t, 1)()
		r.requireHeld(t, r.finish(t), "2 of 4 drives")
	})
	t.Run("and the window is gone", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		r.endpoint.forget()
		goOn()
		if result := r.finish(t); result.Phase != ops.PhaseFailed || r.proven(result) == nil || len(r.eraser.wrote()) != 2 {
			t.Fatalf("result %+v, wrote %v", result, r.eraser.wrote())
		}
	})
	t.Run("and its deadline passed", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		r.work.AdmittedAt, r.work.Deadline = time.Now().Add(-time.Hour), time.Now().Add(-time.Second)
		r.requireHeld(t, r.finish(t), "deadline passed")
		goOn()
		if r.bmc.power() != "Off" {
			t.Fatal("the server was left running")
		}
	})
	t.Run("and the BMC does not answer for a while", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		var asked atomic.Int64
		r.bmc.unrendered = func() bool { return asked.Add(1) <= 6 }
		goOn()
		r.requireProven(t, r.finish(t))
		if asked.Load() <= 6 {
			t.Fatal("the BMC was not asked again")
		}
	})
	t.Run("and the site's setting was turned off", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		r.worker.Off = true
		r.requireHeld(t, r.finish(t), "closed the erase window")
		goOn()
		if len(r.eraser.wrote()) != 2 {
			t.Fatalf("wrote %v", r.eraser.wrote())
		}
	})
	t.Run("and the endpoint shows the site no window", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		defer goOn()
		r.worker.Off = true
		r.endpoint.forget()
		r.requireHeld(t, r.finish(t), "the erase window could not be shown closed, so an erase may still run")
	})
	t.Run("and the window's status cannot be read", func(t *testing.T) {
		r := newReleaseTest(t)
		r.worker.WindowLookup = 20 * time.Millisecond
		goOn := r.stopDuring(t, 2)
		defer goOn()
		r.worker.Off = true
		r.endpoint.mu.Lock()
		r.endpoint.windowErr = errors.New("the endpoint answered with an unknown field")
		r.endpoint.mu.Unlock()
		r.requireHeld(t, r.finish(t), "the erase window could not be shown closed, so an erase may still run")
		r.endpoint.mu.Lock()
		r.endpoint.windowErr = nil
		r.endpoint.mu.Unlock()
		if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
			t.Fatal("no close was sent, so the erase window is still open")
		}
	})
	t.Run("and the BMC presents another key", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		defer goOn()
		r.work.Snapshot.BMCPublicKeySHA256 = strings.Repeat("0", 64)
		r.requireHeld(t, r.finish(t), "closed the erase window")
	})
}

// TestAReleaseWipeKeepsTheInstallersLastPostAcrossASiteRestart restarts the
// site while the installer is silent. Every boot file was fetched before the
// restart, and the first erase step the next process reports carries the time
// of the installer's last post: not none, and not the restart's.
func TestAReleaseWipeKeepsTheInstallersLastPostAcrossASiteRestart(t *testing.T) {
	resumed := func(t *testing.T, r *releaseTest) {
		t.Helper()
		r.worker.Silence = 100 * time.Millisecond
		post := time.Now().Add(-30 * time.Minute).UTC()
		r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Erase.LastStatusAt = &post })
		steps := r.recordSteps()
		r.requireHeld(t, r.finish(t), "the installer reported nothing")
		_, reports := steps()
		first := slices.IndexFunc(reports, func(report site.Activity) bool { return report.Step == ops.StepErasing })
		if first < 0 {
			t.Fatalf("the resumed run reported no erase step: %+v", reports)
		}
		for _, report := range reports[first:] {
			if report.LastReportAt == nil || !report.LastReportAt.Equal(post) {
				t.Fatalf("step %s reports the installer's last post at %v, want %s", report.Step, report.LastReportAt, post)
			}
		}
	}
	t.Run("while a drive is written", func(t *testing.T) {
		r := newReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		defer goOn()
		resumed(t, r)
	})
	t.Run("before the erase was authorized", func(t *testing.T) {
		r := newReleaseTest(t)
		r.eraser.silent = true
		reached, release := make(chan struct{}), make(chan struct{})
		var blocked atomic.Bool
		r.endpoint.onRead = func(int) {
			if r.eraseIs(func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseReady }) && blocked.CompareAndSwap(false, true) {
				close(reached)
				<-release
			}
		}
		ctx, stop := context.WithCancel(context.Background())
		lost, gone := *r, make(chan struct{})
		lost.runner.Kinds["DeviceWipe"] = lost.worker
		go func() { defer close(gone); _, _ = lost.runner.Run(ctx, lost.work) }()
		defer func() { stop(); close(release); <-gone }()
		<-reached
		r.restart()
		resumed(t, r)
		if len(r.authorizations()) != 1 {
			t.Fatalf("authorized %v, want once, by the resumed run", r.authorizations())
		}
	})
}

// TestAReleaseWipeIsLeftToTheNextSiteProcess asks the site process to stop
// during the erase, as a rollout does.
func TestAReleaseWipeIsLeftToTheNextSiteProcess(t *testing.T) {
	r := newReleaseTest(t)
	resume := make(chan struct{})
	r.eraser.between = func(index int) {
		if index == 1 {
			r.runner.Leave()
			<-resume
		}
	}
	if result, err := r.start(context.Background()); !errors.Is(err, site.ErrLeft) {
		t.Fatalf("the leaving site process returned %+v, %v", result, err)
	}
	if status, _ := r.endpoint.window(r.bmc.key); status.Closed || r.bmc.power() != "On" {
		t.Fatal("the leaving site process ended the erase")
	}
	r.restart()
	close(resume)
	r.requireProven(t, r.finish(t))
}

func TestAReleaseWipeThatLosesItsInstallerHoldsTheServer(t *testing.T) {
	r := newReleaseTest(t)
	r.worker.Silence = 100 * time.Millisecond
	r.eraser.between = func(index int) { r.eraser.silent = index == 2 }
	r.requireHeld(t, r.finish(t), "the installer reported nothing for 100ms; 2 of 4 drives were erased and read back")
	if r.bmc.power() != "Off" {
		t.Fatal("the server was left running")
	}
}

func TestAReleaseWipeSaysItsConfigWasHandedOutWhenItsFetchWindowEnds(t *testing.T) {
	r := newReleaseTest(t)
	r.worker.Boot.Now = fastClock()
	r.bmc.installer = func(l *installLab) {
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.ConfigTaken = ptr.To(true) })
	}
	r.requireHeld(t, r.finish(t), "its config was handed out, and the boot endpoint has no record that all of it arrived; no drive was erased")
}

func TestAReleaseWipeOutlastsAnEndpointThatIsAwayForAWhile(t *testing.T) {
	r := newReleaseTest(t)
	r.eraser.between = func(index int) {
		if index == 1 {
			r.endpoint.mu.Lock()
			r.endpoint.unavailable = 20
			r.endpoint.mu.Unlock()
		}
	}
	r.requireProven(t, r.finish(t))
}

// TestAReleaseWipeReadsTheServerAsOftenForAnySize counts the reads of the
// ComputerSystem page. While the drives are erased the worker follows the
// endpoint only, so a wipe of hours costs what a wipe of seconds does.
func TestAReleaseWipeReadsTheServerAsOftenForAnySize(t *testing.T) {
	r := newReleaseTest(t)
	var before, after int64
	r.eraser.between = func(index int) {
		switch index {
		case 1:
			before = r.bmc.systemReads.Load()
			time.Sleep(300 * time.Millisecond)
		case 2:
			after = r.bmc.systemReads.Load()
		}
	}
	r.requireProven(t, r.finish(t))
	if total := r.bmc.systemReads.Load(); before != after || total > 60 {
		t.Fatalf("%d reads of the System page, %d of them during the erase", total, after-before)
	}
	t.Logf("%d reads of the System page", r.bmc.systemReads.Load())
}

func TestAReleaseWipeRefusesAPlanItCannotProve(t *testing.T) {
	for name, test := range map[string]struct {
		spec   func(*ops.DeviceWipeSpec)
		extra  func(*site.Assignment)
		reason string
	}{
		"a drive without a serial":         {spec: func(s *ops.DeviceWipeSpec) { s.Drives[1].SerialNumber = "" }, reason: custody.ReasonTargetDisks},
		"two drives with one serial":       {spec: func(s *ops.DeviceWipeSpec) { s.Drives[1].SerialNumber = s.Drives[0].SerialNumber }, reason: custody.ReasonTargetDisks},
		"a drive without a size":           {spec: func(s *ops.DeviceWipeSpec) { s.Drives[1].CapacityBytes = 0 }, reason: custody.ReasonTargetDisks},
		"a SATA drive":                     {spec: func(s *ops.DeviceWipeSpec) { s.Drives[1].Protocol = ops.ProtocolSATA }, reason: custody.ReasonTargetDisks},
		"no drive":                         {spec: func(s *ops.DeviceWipeSpec) { s.Drives = nil }, reason: custody.ReasonTargetDisks},
		"a sampled verification":           {spec: func(s *ops.DeviceWipeSpec) { s.Drives[1].Verify = &ops.VerifySpec{Mode: "Sampled"} }, reason: custody.ReasonTargetDisks},
		"no allocation":                    {spec: func(s *ops.DeviceWipeSpec) { s.Authority.AllocationRef = nil }, reason: ReasonUnsupportedTarget},
		"a wipe request and an allocation": {spec: func(s *ops.DeviceWipeSpec) { s.WipeRequest = &ops.LocalReference{Name: "wipe-free-a"} }, reason: ReasonUnsupportedTarget},
		"a service request with no wipe request": {spec: func(s *ops.DeviceWipeSpec) {
			s.Authority = ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic"}}
		}, reason: ReasonUnsupportedTarget},
		"a service request that names no wipe request": {spec: func(s *ops.DeviceWipeSpec) {
			s.Authority, s.WipeRequest = ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic"}}, &ops.LocalReference{}
		}, reason: ReasonUnsupportedTarget},
		"a wipe request with both authorities": {spec: func(s *ops.DeviceWipeSpec) {
			s.Authority.ServiceRequest, s.WipeRequest = &ops.ServiceRequest{Reason: "synthetic"}, &ops.LocalReference{Name: "wipe-free-a"}
		}, reason: ReasonUnsupportedTarget},
		"a wipe request and no authority": {spec: func(s *ops.DeviceWipeSpec) {
			s.Authority, s.WipeRequest = ops.Authority{}, &ops.LocalReference{Name: "wipe-free-a"}
		}, reason: ReasonUnsupportedTarget},
		"a manager from before evidence": {extra: func(a *site.Assignment) { delete(a.Snapshot.Extra, custody.SnapshotWipeDrives) }, reason: ReasonUnsupportedTarget},
		"a block erase alone, which the manager does not take": {
			spec:   func(s *ops.DeviceWipeSpec) { s.Drives[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase} },
			extra:  func(a *site.Assignment) { delete(a.Snapshot.Extra, custody.SnapshotWipeBlockErase) },
			reason: custody.ReasonTargetDisks},
		"a Canary check, which the manager does not take": {spec: func(s *ops.DeviceWipeSpec) {
			s.Drives[1].Methods, s.Drives[1].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
		}, extra: func(a *site.Assignment) { delete(a.Snapshot.Extra, custody.SnapshotWipeCanary) }, reason: custody.ReasonTargetDisks},
		"a Canary check of a block erase the manager does not take": {spec: func(s *ops.DeviceWipeSpec) {
			s.Drives[1].Methods, s.Drives[1].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
		}, extra: func(a *site.Assignment) { delete(a.Snapshot.Extra, custody.SnapshotWipeBlockErase) }, reason: custody.ReasonTargetDisks},
		"a Canary check of too few samples": {spec: func(s *ops.DeviceWipeSpec) {
			s.Drives[1].Methods, s.Drives[1].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 8}
		}, reason: custody.ReasonTargetDisks},
		"a method this site does not run": {spec: func(s *ops.DeviceWipeSpec) { s.Drives[1].Methods = []ops.CleaningMethod{ops.MethodCryptographicErase} }, reason: custody.ReasonTargetDisks},
		"no boot NIC":                     {extra: func(a *site.Assignment) { a.Snapshot.BootMACAddress = "" }, reason: ReasonUnsupportedTarget},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			spec := releaseSpec()
			if test.spec != nil {
				test.spec(&spec)
			}
			r.assign(spec)
			if test.extra != nil {
				test.extra(&r.work)
			}
			result := r.finish(t)
			if _, resets := r.bmc.counts(); result.Phase != ops.PhaseFailed || result.Reason != test.reason || r.endpoint.opens != 0 || len(resets) != 0 {
				t.Fatalf("result %+v, opens %d, resets %v", result, r.endpoint.opens, resets)
			}
		})
	}
}

func (r *releaseTest) journaled(step string) bool {
	entries, _ := r.runner.Store.Journal(device)
	return slices.ContainsFunc(entries, func(entry site.Entry) bool { return entry.Step == step && entry.State == site.StepDone })
}

func (r *releaseTest) reportsSystem(change func(page []byte) []byte) { reportsSystem(r.bmc, change) }

func reportsSystem(bmc *installLab, change func(page []byte) []byte) {
	config := bmc.lab.server.Config
	server := config.Handler
	config.Handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || strings.TrimSuffix(request.URL.Path, "/") != systemPath {
			server.ServeHTTP(w, request)
			return
		}
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		for name, values := range recorder.Header() {
			w.Header()[name] = values
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(change(recorder.Body.Bytes()))
	})
}

func TestAReleaseWipePowersOffAServerThatStaysOnAfterTheErase(t *testing.T) {
	r := newReleaseTest(t)
	r.eraser.stays = true
	r.requireProven(t, r.finish(t))
	if _, resets := r.bmc.counts(); !slices.Equal(resets, []string{"On", "ForceOff"}) {
		t.Fatalf("resets %v", resets)
	}

	r = newReleaseTest(t)
	r.eraser.stays = true
	r.bmc.resetStatus = map[string]int{"ForceOff": http.StatusInternalServerError}
	r.requireHeld(t, r.finish(t), "every drive was erased, but the server could not be shown powered off")
}

func TestAReleaseWipeRechecksTheServerAfterTheErase(t *testing.T) {
	for name, change := range map[string]func(page []byte) []byte{
		"another serial number": func(page []byte) []byte {
			return bytes.ReplaceAll(page, []byte(`"SERIAL-001"`), []byte(`"SN-ANOTHER","SKU":"SKU-ANOTHER"`))
		},
		"another system UUID": func(page []byte) []byte {
			return bytes.ReplaceAll(page, []byte(uuid), []byte("00000000-0000-4000-8000-0000000000ff"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			var reads atomic.Int64
			r.reportsSystem(func(page []byte) []byte {
				if !r.journaled(stepReleaseFinalOff) || reads.Add(1) > 1 {
					return page
				}
				return change(page)
			})
			r.requireHeld(t, r.finish(t), "another serial number or system UUID after the erase")
		})
	}
}

func TestAReleaseWipeReadsTheServersIdentityAgainAfterTheErase(t *testing.T) {
	r := newReleaseTest(t)
	var asked atomic.Int64
	withResetClock(r.bmc)
	r.bmc.unrendered = func() bool { return r.journaled(stepReleaseFinalOff) && asked.Add(1) <= 3 }
	r.requireProven(t, r.finish(t))
	if asked.Load() <= 3 {
		t.Fatalf("the BMC was asked %d times after the erase", asked.Load())
	}
}

func TestAReleaseWipeProvesAnArmTheBMCOnlyAcknowledged(t *testing.T) {
	r := newReleaseTest(t)
	var down atomic.Bool
	r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
		if enabled == "Once" {
			down.Store(true)
		}
	}
	r.bmc.unrendered = down.Load
	r.worker.Boot.Now = stepClock(time.Second)
	r.bmc.installer = func(l *installLab) {
		for !r.journaled(releaseFlow.powerOn) {
			time.Sleep(time.Millisecond)
		}
		down.Store(false)
		r.eraser.boot(l)
	}
	result := r.finish(t)
	r.requireProven(t, result)
	if !r.journaled(releaseFlow.arm+armAcknowledged) || !strings.Contains(string(result.Evidence), `"`+releaseFlow.arm+`"`) {
		t.Fatalf("the evidence does not say the boot was armed: %s", result.Evidence)
	}
}

func TestAReleaseWipeAcceptsASerialNumberTheBMCReportsAsTheSKU(t *testing.T) {
	r := newReleaseTest(t)
	r.reportsSystem(func(page []byte) []byte {
		return bytes.ReplaceAll(page, []byte(`"SerialNumber":"SERIAL-001"`), []byte(`"SerialNumber":"BOARD-9","SKU":"serial-001"`))
	})
	r.requireProven(t, r.finish(t))
}

func TestAReleaseWipeReadsAnEmptySKUAgainAfterTheErase(t *testing.T) {
	for name, blanks := range map[string]int64{"filled in later": 2, "never filled in": math.MaxInt64} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			var blanked atomic.Int64
			r.reportsSystem(func(page []byte) []byte {
				sku := "serial-001"
				if r.journaled(stepReleaseFinalOff) && bytes.Contains(page, []byte(`"SERIAL-001"`)) && blanked.Add(1) <= blanks {
					sku = ""
				}
				return bytes.ReplaceAll(page, []byte(`"SerialNumber":"SERIAL-001"`), []byte(`"SerialNumber":"BOARD-9","SKU":"`+sku+`"`))
			})
			if blanks == math.MaxInt64 {
				afterFinalOff := fastClock()
				r.worker.Boot.Now = func() time.Time {
					if r.journaled(stepReleaseFinalOff) {
						return afterFinalOff()
					}
					return time.Now()
				}
				r.requireHeld(t, r.finish(t), "another serial number or system UUID after the erase")
			} else {
				r.requireProven(t, r.finish(t))
			}
			if blanked.Load() < 2 {
				t.Fatalf("%d reads had no SKU, so nothing is tested", blanked.Load())
			}
		})
	}
}

func TestAReleaseWipeReadsAnIncompleteIdentityAgainAfterTheErase(t *testing.T) {
	for name, change := range map[string][2]string{
		"no system UUID":   {`"` + uuid + `"`, `""`},
		"no serial number": {`"SERIAL-001"`, `""`},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			var reads, blanked atomic.Int64
			r.reportsSystem(func(page []byte) []byte {
				if !r.journaled(stepReleaseFinalOff) || reads.Add(1) > 2 {
					return page
				}
				if blank := bytes.ReplaceAll(page, []byte(change[0]), []byte(change[1])); !bytes.Equal(blank, page) {
					blanked.Add(1)
					return blank
				}
				return page
			})
			r.requireProven(t, r.finish(t))
			if blanked.Load() != 2 {
				t.Fatalf("%d reads had %s", blanked.Load(), name)
			}
		})
	}
}

// TestAReleaseWipeIsOnOnlyWithBootSettingsAndNotTurnedOff is what the site
// reports to the hub: a worker turned off, or one without HTTPS boot
// settings it can use, runs no release wipe.
func TestAReleaseWipeIsOnOnlyWithBootSettingsAndNotTurnedOff(t *testing.T) {
	r := newReleaseTest(t)
	if !r.worker.Enabled() {
		t.Fatal("a worker with its boot settings is off")
	}
	off := r.worker
	off.Off = true
	unbooted := r.worker
	unbooted.Boot = nil
	unrooted := r.worker
	boot := *r.worker.Boot
	boot.RootSHA256 = strings.Repeat("0", 64)
	unrooted.Boot = &boot
	for name, worker := range map[string]HTTPSDeviceWipe{"turned off": off, "no boot settings": unbooted, "a boot root of another fingerprint": unrooted} {
		if worker.Enabled() {
			t.Errorf("%s: on", name)
		}
	}
}
