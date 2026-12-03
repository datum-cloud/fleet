package acceptancevm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.datum.net/fleet/internal/guestbootstrap"
)

func fixture(t *testing.T) Config {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(2147483647, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, public, private)
	if err != nil {
		t.Fatal(err)
	}
	document := guestbootstrap.Document{Origin: "https://example.invalid:8443", OperationKey: strings.Repeat("a", 16), Token: strings.Repeat("b", 64), CAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	frame, err := guestbootstrap.Encode(document)
	if err != nil {
		t.Fatal(err)
	}
	config := Config{OperationKey: document.OperationKey, ProofNonce: "synthetic-fresh-nonce", OutputDirectory: filepath.Join(directory, "output"), DiskBytes: 8 << 30, DiskSerial: "disposable-test", TimeoutSeconds: 60, Topology: "usernet-smoke", Artifacts: map[string]Artifact{}}
	for _, name := range artifactNames {
		raw := []byte("synthetic-" + name)
		if name == "privateOptical" {
			raw = frame
		}
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		config.Artifacts[name] = Artifact{Path: path, SHA256: hex.EncodeToString(digest[:])}
	}
	return config
}

func TestPlanIsReadOnlyAndRedacted(t *testing.T) {
	config := fixture(t)
	plan, err := BuildPlan(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config.OutputDirectory); !os.IsNotExist(err) {
		t.Fatal("planning created output")
	}
	if plan.ExecutionAvailable || len(plan.Phases) != 2 || plan.Phases[1].PXEEnabled || plan.Phases[1].PrivateOpticalAttached {
		t.Fatal("unsafe phase plan")
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{strings.Repeat("b", 64), "BEGIN CERTIFICATE", "caPEM", `"token"`, "https://example.invalid"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("private document leaked into plan")
		}
	}
}

func TestPlanRejectsUnsafeInputs(t *testing.T) {
	cases := map[string]func(*Config){
		"existing output": func(config *Config) {
			if err := os.Mkdir(config.OutputDirectory, 0700); err != nil {
				t.Fatal(err)
			}
		},
		"relative output": func(config *Config) { config.OutputDirectory = "relative" },
		"digest": func(config *Config) {
			artifact := config.Artifacts["rootfs"]
			artifact.SHA256 = strings.Repeat("0", 64)
			config.Artifacts["rootfs"] = artifact
		},
		"missing role": func(config *Config) { delete(config.Artifacts, "kernel") },
		"unknown role": func(config *Config) { config.Artifacts["extra"] = config.Artifacts["kernel"] },
		"device path": func(config *Config) {
			config.Artifacts["rootfs"] = Artifact{Path: "/dev/null", SHA256: strings.Repeat("0", 64)}
		},
		"named pipe": func(config *Config) {
			path := filepath.Join(filepath.Dir(config.OutputDirectory), "pipe")
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
			config.Artifacts["rootfs"] = Artifact{Path: path, SHA256: strings.Repeat("0", 64)}
		},
		"shared frame": func(config *Config) {
			if err := os.Chmod(config.Artifacts["privateOptical"].Path, 0644); err != nil {
				t.Fatal(err)
			}
		},
		"operation": func(config *Config) { config.OperationKey = strings.Repeat("c", 16) },
		"disk size": func(config *Config) { config.DiskBytes = 1 },
		"deadline":  func(config *Config) { config.TimeoutSeconds = 0 },
		"nonce":     func(config *Config) { config.ProofNonce = "" },
		"topology":  func(config *Config) { config.Topology = "dfw3-lacp" },
		"symlink": func(config *Config) {
			artifact := config.Artifacts["kernel"]
			link := artifact.Path + "-link"
			if err := os.Symlink(artifact.Path, link); err != nil {
				t.Fatal(err)
			}
			artifact.Path = link
			config.Artifacts["kernel"] = artifact
		},
		"malformed frame with correct digest": func(config *Config) {
			artifact := config.Artifacts["privateOptical"]
			raw := make([]byte, guestbootstrap.Size)
			if err := os.WriteFile(artifact.Path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(raw)
			artifact.SHA256 = hex.EncodeToString(digest[:])
			config.Artifacts["privateOptical"] = artifact
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			config := fixture(t)
			mutate(&config)
			if _, err := BuildPlan(config); err == nil {
				t.Fatal("unsafe input accepted")
			}
		})
	}
}

type fakeProcess struct {
	observation Observation
	observeErr  error
	stopErr     error
	stopped     bool
	wait        bool
}

func (process *fakeProcess) Observe(ctx context.Context) (Observation, error) {
	if process.wait {
		<-ctx.Done()
		return Observation{}, ctx.Err()
	}
	return process.observation, process.observeErr
}

func (process *fakeProcess) Stop(ctx context.Context) error {
	process.stopped = true
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("unbounded cleanup")
	}
	return process.stopErr
}

type fakeBackend struct {
	processes []*fakeProcess
	starts    int
	startErr  error
}

func (backend *fakeBackend) Start(ctx context.Context, plan Plan, phase Phase) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if backend.starts >= len(backend.processes) {
		return nil, errors.New("unexpected start")
	}
	process := backend.processes[backend.starts]
	backend.starts++
	return process, backend.startErr
}

func successBackend(config Config) *fakeBackend {
	install := Observation{OperationKey: config.OperationKey, DiskSerial: config.DiskSerial, RootfsSHA256: config.Artifacts["rootfs"].SHA256, BootstrapAccepted: true, InstallerReportedCompletion: true, EnrollmentRecorded: true, GuestPoweroff: true}
	runtime := Observation{OperationKey: config.OperationKey, DiskSerial: config.DiskSerial, RootfsSHA256: config.Artifacts["rootfs"].SHA256, ProofNonce: config.ProofNonce, RuntimeProofVerified: true, InstalledDiskBootVerified: true, ManagementAccessVerified: true}
	return &fakeBackend{processes: []*fakeProcess{{observation: install}, {observation: runtime}}}
}

func TestLifecycleEvidenceBoundaries(t *testing.T) {
	cases := map[string]func(*fakeBackend){
		"bootstrap missing":  func(backend *fakeBackend) { backend.processes[0].observation.BootstrapAccepted = false },
		"completion missing": func(backend *fakeBackend) { backend.processes[0].observation.InstallerReportedCompletion = false },
		"enrollment missing": func(backend *fakeBackend) { backend.processes[0].observation.EnrollmentRecorded = false },
		"exit not shutdown": func(backend *fakeBackend) {
			backend.processes[0].observation.GuestPoweroff = false
			backend.processes[0].observation.ProcessExit = true
		},
		"reset not poweroff":  func(backend *fakeBackend) { backend.processes[0].observation.GuestReset = true },
		"foreign receipt":     func(backend *fakeBackend) { backend.processes[0].observation.OperationKey = "foreign" },
		"cleanup failure":     func(backend *fakeBackend) { backend.processes[0].stopErr = errors.New("cleanup unknown") },
		"partial start":       func(backend *fakeBackend) { backend.startErr = errors.New("partial start") },
		"observation failure": func(backend *fakeBackend) { backend.processes[0].observeErr = errors.New("receipt unavailable") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			config := fixture(t)
			backend := successBackend(config)
			mutate(backend)
			evidence, err := Run(context.Background(), config, backend)
			if err == nil || backend.starts != 1 || !backend.processes[0].stopped || evidence.DiskBootVerified || evidence.Outcome != "unknown" {
				t.Fatalf("crossed failed boundary: %+v, %v", evidence, err)
			}
		})
	}
}

func TestRuntimeProofBoundaries(t *testing.T) {
	for _, missing := range []string{"nonce", "disk", "proof", "image", "operation", "cleanup"} {
		t.Run(missing, func(t *testing.T) {
			config := fixture(t)
			backend := successBackend(config)
			runtime := &backend.processes[1].observation
			switch missing {
			case "nonce":
				runtime.ProofNonce = "stale"
			case "disk":
				runtime.InstalledDiskBootVerified = false
			case "proof":
				runtime.RuntimeProofVerified = false
			case "image":
				runtime.RootfsSHA256 = "wrong"
			case "operation":
				runtime.OperationKey = "foreign"
			case "cleanup":
				backend.processes[1].stopErr = errors.New("cleanup unknown")
			}
			evidence, err := Run(context.Background(), config, backend)
			if err == nil || evidence.DiskBootVerified || evidence.NetworkQualified || !evidence.DiskBootStarted || !backend.processes[1].stopped {
				t.Fatalf("proof accepted: %+v, %v", evidence, err)
			}
		})
	}
}

func TestLifecycleSuccessIsNotNetworkQualification(t *testing.T) {
	config := fixture(t)
	backend := successBackend(config)
	evidence, err := Run(context.Background(), config, backend)
	if err != nil || !evidence.DiskBootVerified || !evidence.RuntimeProofVerified || !evidence.ManagementAccessVerified || evidence.Schema != "fleet-acceptance-evidence/v3" || !evidence.CleanupComplete || evidence.NetworkQualified || backend.starts != 2 {
		t.Fatalf("unexpected evidence: %+v, %v", evidence, err)
	}
	if _, err := os.Stat(config.OutputDirectory); !os.IsNotExist(err) {
		t.Fatal("fake lifecycle allocated disk")
	}
}

func TestProofAloneDoesNotVerifyManagement(t *testing.T) {
	config := fixture(t)
	backend := successBackend(config)
	backend.processes[1].observation.ManagementAccessVerified = false
	evidence, err := Run(context.Background(), config, backend)
	if err == nil || !evidence.RuntimeProofVerified || evidence.ManagementAccessVerified || evidence.NetworkQualified || evidence.Outcome != "unknown" {
		t.Fatalf("proof conflated with management: %+v %v", evidence, err)
	}
}

func TestCancellationAndMissingBackend(t *testing.T) {
	config := fixture(t)
	if _, err := Run(context.Background(), config, nil); err == nil {
		t.Fatal("missing backend accepted")
	}
	backend := successBackend(config)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, config, backend); err == nil || backend.starts != 0 {
		t.Fatal("started after cancellation")
	}
	backend.processes[0].wait = true
	ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := Run(ctx, config, backend); !errors.Is(err, context.DeadlineExceeded) || !backend.processes[0].stopped || backend.starts != 1 {
		t.Fatalf("timeout did not clean up: %v", err)
	}
}

func TestPowerEvents(t *testing.T) {
	cases := []struct {
		raw     string
		want    PowerEvent
		invalid bool
	}{
		{`{"event":"SHUTDOWN","data":{"guest":true,"reason":"guest-shutdown"},"timestamp":{"seconds":1,"microseconds":0}}`, PowerGuestShutdown, false},
		{`{"event":"SHUTDOWN","data":{"guest":false,"reason":"host-signal"}}`, PowerHostShutdown, false},
		{`{"event":"SHUTDOWN","data":{"guest":false,"reason":"host-qmp-quit"}}`, PowerHostShutdown, false},
		{`{"event":"SHUTDOWN","data":{"guest":true,"reason":"guest-reset"}}`, PowerGuestReset, false},
		{`{"event":"RESET","data":{"guest":true,"reason":"guest-reset"}}`, PowerGuestReset, false},
		{`{"event":"SHUTDOWN","data":{"guest":true,"reason":"guest-panic"}}`, PowerUnknown, false},
		{`{"event":"SHUTDOWN","data":{"guest":false,"reason":"guest-shutdown"}}`, PowerUnknown, false},
		{`{"event":"POWERDOWN"}`, PowerUnknown, false},
		{`{"event":"STOP"}`, PowerUnknown, false},
		{`{"event":"SHUTDOWN","data":{"reason":"guest-shutdown"}}`, PowerUnknown, true},
		{`{"event":"SHUTDOWN","data":{"guest":true,"guest":false,"reason":"guest-shutdown"}}`, PowerUnknown, true},
		{`{"event":"SHUTDOWN","data":{"guest":true,"reason":"guest-shutdown"}} {}`, PowerUnknown, true},
		{strings.Repeat("x", (64<<10)+1), PowerUnknown, true},
	}
	for _, test := range cases {
		got, err := ParsePowerEvent([]byte(test.raw))
		if got != test.want || (err != nil) != test.invalid {
			t.Fatalf("power event got %s, %v; want %s, invalid=%v", got, err, test.want, test.invalid)
		}
	}
}

func TestPrepareOutputIsPrivateAndExclusive(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(parent, "output")
	disk, err := PrepareOutput(directory, 4096)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(disk)
	if err != nil || info.Size() != 4096 || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected disk: %v, %v", info, err)
	}
	info, err = os.Stat(directory)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("unexpected directory: %v, %v", info, err)
	}
	if err := os.WriteFile(disk, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareOutput(directory, 4096); err == nil {
		t.Fatal("existing output reused")
	}
	raw, err := os.ReadFile(disk)
	if err != nil || string(raw) != "preserve" {
		t.Fatal("existing output changed")
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(directory, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{link, filepath.Join(link, "nested"), "relative", "/"} {
		if _, err := PrepareOutput(target, 4096); err == nil {
			t.Fatal("unsafe output accepted")
		}
	}
	for _, size := range []int64{-1, 0, (64 << 30) + 1} {
		if _, err := PrepareOutput(filepath.Join(parent, "invalid"), size); err == nil {
			t.Fatal("unbounded size accepted")
		}
	}
	if err := os.Chmod(parent, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareOutput(filepath.Join(parent, "shared"), 4096); err == nil {
		t.Fatal("shared parent accepted")
	}
}

func TestAdapterErrorsAreRedacted(t *testing.T) {
	for _, phase := range []int{0, 1} {
		config := fixture(t)
		backend := successBackend(config)
		backend.processes[phase].observeErr = errors.Join(errors.New("sensitive-value"), context.DeadlineExceeded)
		backend.processes[phase].stopErr = errors.New("sensitive-value")
		evidence, err := Run(context.Background(), config, backend)
		if err == nil || strings.Contains(err.Error(), "sensitive-value") || !errors.Is(err, context.DeadlineExceeded) || evidence.CleanupComplete {
			t.Fatalf("error disclosure or cleanup success: %+v, %v", evidence, err)
		}
	}
}

func TestMissingProcessLeavesCleanupUnknown(t *testing.T) {
	config := fixture(t)
	evidence, err := Run(context.Background(), config, &fakeBackend{})
	if err == nil || evidence.CleanupComplete || evidence.DiskBootStarted || evidence.Outcome != "unknown" {
		t.Fatalf("missing process accepted: %+v, %v", evidence, err)
	}
}

func TestConcurrentOutputCreationHasOneOwner(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(parent, "output")
	results := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			_, err := PrepareOutput(directory, 4096)
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		if <-results == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("got %d owners, want one", successes)
	}
}
