package osinstall

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/protocoltest"
)

// reportRoot is an installed OS's / as the report script reads it: DMI,
// the root mount on nvme0n1p1, the disk's serial, EFI and the boot ID.
func reportRoot(t *testing.T, url string, ca []byte) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"sys/class/dmi/id/product_uuid":                 strings.ToUpper(testUUID) + "\n",
		"proc/self/mountinfo":                           "22 1 259:1 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p1 rw\n25 22 0:5 / /dev rw shared:2 - devtmpfs udev rw\n",
		"proc/sys/kernel/random/boot_id":                "0f6e8a5c-1b2d-4e3f-9a8b-7c6d5e4f3a2b\n",
		"sys/devices/nvme0/nvme0n1/device/serial":       targetSerial + "      \n",
		"sys/devices/nvme0/nvme0n1/nvme0n1p1/partition": "1\n",
		"sys/firmware/efi/efivars/.keep":                "",
	}
	for name, data := range files {
		mustWriteData(t, filepath.Join(root, name), data)
	}
	if err := os.MkdirAll(filepath.Join(root, "sys/dev/block"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../devices/nvme0/nvme0n1/nvme0n1p1", filepath.Join(root, "sys/dev/block/259:1")); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(ReportConfig{URL: url, Token: strings.Repeat("ab", 32), CA: string(ca), ImageDigest: "sha256:" + strings.Repeat("0", 64),
		Expires: "2026-12-05T13:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	mustWriteData(t, filepath.Join(root, reportConfigPath), string(config))
	return root
}

func mustWriteData(t *testing.T, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// reportRequest is the last request the first-boot script sent, as a
// protocol line.
var reportRequest string

func runReportScript(t *testing.T, answers []int) (reports []httpsboot.InstallReport, root string, err error) {
	t.Helper()
	python, lookErr := exec.LookPath("python3")
	if lookErr != nil {
		t.Skip("python3 is not installed")
	}
	certs := newPKI(t, []net.IP{net.ParseIP("127.0.0.1")}, nil)
	var mu sync.Mutex
	server := startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != httpsboot.ReportPath(operation) || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		sent, _ := io.ReadAll(r.Body)
		reportRequest = protocoltest.Request(t, r.Method, r.URL.Path, r.Header.Get("Content-Type"), sent)
		report, decodeErr := httpsboot.DecodeInstallReport(bytes.NewReader(sent))
		if decodeErr != nil {
			http.Error(w, decodeErr.Error(), http.StatusBadRequest)
			return
		}
		reports = append(reports, report)
		code := answers[min(len(reports), len(answers))-1]
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"report":"accepted"}`))
	}), certs.leaf)
	root = reportRoot(t, server.URL+httpsboot.ReportPath(operation), certs.rootPEM)
	script := filepath.Join(t.TempDir(), "fleet-first-boot-report")
	if err := os.WriteFile(script, reportScript, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), python, "-I", script, "--root", root, "--interval", "0.01", "--limit", "0.5").CombinedOutput()
	t.Logf("report script:\n%s", out)
	mu.Lock()
	defer mu.Unlock()
	return reports, root, err
}

func TestFirstBootReportRetriesUntilAccepted(t *testing.T) {
	reports, root, err := runReportScript(t, []int{http.StatusTooEarly, http.StatusForbidden, http.StatusOK})
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	if len(reports) != 3 {
		t.Fatalf("posted %d reports; want 3", len(reports))
	}
	want := httpsboot.InstallReport{
		Token: strings.Repeat("ab", 32), SystemUUID: testUUID, RootDiskSerial: targetSerial,
		ImageDigest: "sha256:" + strings.Repeat("0", 64), BootMode: httpsboot.BootModeUEFI, BootID: "0f6e8a5c-1b2d-4e3f-9a8b-7c6d5e4f3a2b",
	}
	for _, r := range reports {
		if r != want {
			t.Fatalf("report %+v; want %+v", r, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, reportConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("report.json still present: %v", err)
	}
}

func TestFirstBootReportStopsOnConflict(t *testing.T) {
	reports, root, err := runReportScript(t, []int{http.StatusConflict})
	if err == nil {
		t.Fatal("script succeeded on a conflict")
	}
	if len(reports) != 1 {
		t.Fatalf("posted %d reports; want 1", len(reports))
	}
	if _, err := os.Stat(filepath.Join(root, reportConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("report.json still present: %v", err)
	}
}

func TestFirstBootReportGivesUpAtItsLimit(t *testing.T) {
	reports, root, err := runReportScript(t, []int{http.StatusServiceUnavailable})
	if err == nil {
		t.Fatal("script succeeded with no acceptance")
	}
	if len(reports) < 2 {
		t.Fatalf("posted %d reports; want retries", len(reports))
	}
	if _, err := os.Stat(filepath.Join(root, reportConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("report.json still present: %v", err)
	}
}

func TestFirstBootReportTrustsOnlyItsCA(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	certs := newPKI(t, []net.IP{net.ParseIP("127.0.0.1")}, nil)
	var posted atomic.Bool
	server := startTLS(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posted.Store(true) }), certs.leaf)
	root := reportRoot(t, server.URL+httpsboot.ReportPath(operation), newPKI(t, nil, nil).rootPEM)
	script := filepath.Join(t.TempDir(), "fleet-first-boot-report")
	if err := os.WriteFile(script, reportScript, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), python, "-I", script, "--root", root, "--interval", "0.01", "--limit", "0.05").CombinedOutput()
	if err == nil || posted.Load() || !strings.Contains(string(out), "CERTIFICATE_VERIFY_FAILED") {
		t.Fatalf("script err %v, posted %v:\n%s", err, posted.Load(), out)
	}
}

func TestReportUnitRunsTheScriptWithPython3(t *testing.T) {
	unit := string(reportUnit)
	for _, want := range []string{"ExecStart=/usr/bin/python3 -I /" + reportScriptPath + "\n", "ConditionPathExists=/" + reportConfigPath + "\n", "WantedBy=multi-user.target\n", "After=network-online.target\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	if !strings.HasPrefix(string(reportScript), "#!/usr/bin/python3 -I\n") {
		t.Error("script does not start with the python3 shebang")
	}
}
