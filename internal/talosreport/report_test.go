package talosreport

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"hash/crc32"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf16"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	testUUID   = "f4ae43d8-9887-01df-d311-debf4ad6466b"
	testSerial = "S5XXNA0R123456"
	testBootID = "0b9f2a4c-7d1e-4c3b-9a8f-6e5d4c3b2a19"
	testDigest = "sha256:" + "ab0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"
	testToken  = "abababababababababababababababababababababababababababababababab"
)

type fakeMounter struct {
	mounted   []string
	unmounted int
	synced    int
	refuse    map[string]bool
}

func (m *fakeMounter) Mount(device, dir string) error {
	m.mounted = append(m.mounted, device+" "+dir)
	if m.refuse[device] {
		return errors.New("wrong fs type")
	}
	return nil
}
func (m *fakeMounter) Unmount(string) error { m.unmounted++; return nil }
func (m *fakeMounter) Sync()                { m.synced++ }

func talosSys() fstest.MapFS {
	return fstest.MapFS{
		"sys/class/dmi/id/product_uuid":               {Data: []byte(strings.ToUpper(testUUID) + "\n")},
		"sys/firmware/efi/efivars":                    {Mode: 0o755 | fs.ModeDir},
		"proc/sys/kernel/random/boot_id":              {Data: []byte(testBootID + "\n")},
		"sys/class/block/nvme0n1/uevent":              {Data: []byte("MAJOR=259\nMINOR=0\nDEVNAME=nvme0n1\nDEVTYPE=disk\n")},
		"sys/class/block/nvme0n1/device/serial":       {Data: []byte(testSerial + "        \n")},
		"sys/class/block/nvme0n1/nvme0n1p1/dev":       {Data: []byte("259:1\n")},
		"sys/class/block/nvme0n1/nvme0n1p1/partition": {Data: []byte("1\n")},
		"sys/class/block/nvme0n1p1/uevent":            {Data: []byte("MAJOR=259\nMINOR=1\nDEVNAME=nvme0n1p1\nDEVTYPE=partition\nPARTN=1\nPARTNAME=EFI\n")},
		"sys/class/block/nvme0n1p4/uevent":            {Data: []byte("MAJOR=259\nMINOR=4\nDEVNAME=nvme0n1p4\nDEVTYPE=partition\nPARTN=4\nPARTNAME=META\n")},
		"sys/class/block/nvme1n1/uevent":              {Data: []byte("MAJOR=259\nMINOR=2\nDEVNAME=nvme1n1\nDEVTYPE=disk\n")},
		"sys/class/block/nvme1n1/device/serial":       {Data: []byte("OTHER\n")},
		"sys/class/block/nvme0n1/nvme0n1p4/dev":       {Data: []byte("259:4\n")},
		"sys/class/block/nvme0n1/nvme0n1p4/partition": {Data: []byte("4\n")},
		"sys/class/block/nvme1n1/queue/rotational":    {Data: []byte("0\n")},
	}
}

type endpoint struct {
	mu      sync.Mutex
	server  *httptest.Server
	answers []int
	reports []httpsboot.InstallReport
}

func newEndpoint(t *testing.T, answers ...int) *endpoint {
	t.Helper()
	e := &endpoint{answers: answers}
	e.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		report, err := httpsboot.DecodeInstallReport(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.reports = append(e.reports, report)
		code := http.StatusOK
		if len(e.answers) > 0 {
			code, e.answers = e.answers[0], e.answers[1:]
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(e.server.Close)
	return e
}

func (e *endpoint) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.server.Certificate().Raw}))
}

func writeConfig(t *testing.T, dir string, config Config) {
	t.Helper()
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "fleet"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ConfigPath), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newReporter(t *testing.T, sys fstest.MapFS, e *endpoint) (*Reporter, *fakeMounter, *strings.Builder) {
	t.Helper()
	mounter := &fakeMounter{}
	log := &strings.Builder{}
	r := &Reporter{
		Sys:      sys,
		Mount:    mounter,
		Dir:      t.TempDir(),
		Interval: 15 * time.Second,
		Limit:    time.Minute,
		Sleep:    func(context.Context, time.Duration) error { return nil },
		Log:      log,
	}
	if e != nil {
		r.Client = func(caPEM string) (*http.Client, error) {
			if caPEM != e.caPEM() {
				t.Errorf("client built for CA %q", caPEM)
			}
			return e.server.Client(), nil
		}
		writeConfig(t, r.Dir, Config{URL: e.server.URL + "/boot/v1/report/key", Token: testToken, CA: e.caPEM(), ImageDigest: testDigest})
	}
	return r, mounter, log
}

func TestReportsOnceAndRemovesTheConfig(t *testing.T) {
	e := newEndpoint(t)
	r, mounter, log := newReporter(t, talosSys(), e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	want := httpsboot.InstallReport{Token: testToken, SystemUUID: testUUID, RootDiskSerial: testSerial, ImageDigest: testDigest, BootMode: "UEFI", BootID: testBootID}
	if len(e.reports) != 1 || e.reports[0] != want {
		t.Fatalf("reports %+v; want one %+v", e.reports, want)
	}
	if len(mounter.mounted) != 1 || mounter.mounted[0] != "/dev/nvme0n1p1 "+r.Dir || mounter.unmounted != 1 || mounter.synced != 1 {
		t.Fatalf("mounter %+v", mounter)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("the config survived: %v", err)
	}
}

func TestRetriesUntilTheEndpointTakesTheReport(t *testing.T) {
	e := newEndpoint(t, http.StatusTooEarly, http.StatusServiceUnavailable, http.StatusConflict)
	r, _, log := newReporter(t, talosSys(), e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 3 {
		t.Fatalf("posted %d times; want 3", len(e.reports))
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("the config survived: %v", err)
	}
}

func TestGivesUpAtTheLimitAndRemovesTheConfig(t *testing.T) {
	e := newEndpoint(t, http.StatusTooEarly, http.StatusTooEarly, http.StatusTooEarly, http.StatusTooEarly, http.StatusTooEarly)
	r, _, log := newReporter(t, talosSys(), e)
	clock := time.Unix(0, 0)
	r.Now = func() time.Time { return clock }
	r.Sleep = func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil }
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 5 {
		t.Fatalf("posted %d times in a minute at 15 seconds; want 5", len(e.reports))
	}
	if !strings.Contains(log.String(), "gave up") {
		t.Fatalf("log %s", log)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("the config survived: %v", err)
	}
}

func TestNoConfigPostsNothing(t *testing.T) {
	r, mounter, _ := newReporter(t, talosSys(), nil)
	r.Client = func(string) (*http.Client, error) {
		t.Fatal("built a client with no config")
		return nil, nil
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mounter.unmounted != 1 {
		t.Fatalf("unmounted %d times", mounter.unmounted)
	}
}

func gptImage(t *testing.T, sector int, names map[int]string) []byte {
	t.Helper()
	const count, entrySize = 128, 128
	image := make([]byte, 2*sector+count*entrySize)
	array := image[2*sector : 2*sector+count*entrySize]
	for number, name := range names {
		e := array[(number-1)*entrySize : number*entrySize]
		copy(e[0:16], []byte("partition type!!"))
		for i, u := range utf16.Encode([]rune(name)) {
			binary.LittleEndian.PutUint16(e[56+2*i:], u)
		}
	}
	header := image[sector : sector+92]
	copy(header[0:8], "EFI PART")
	binary.LittleEndian.PutUint32(header[12:16], 92)
	binary.LittleEndian.PutUint64(header[72:80], 2)
	binary.LittleEndian.PutUint32(header[80:84], count)
	binary.LittleEndian.PutUint32(header[84:88], entrySize)
	binary.LittleEndian.PutUint32(header[88:92], crc32.ChecksumIEEE(array))
	binary.LittleEndian.PutUint32(header[16:20], crc32.ChecksumIEEE(header))
	return image
}

func noPartname(sys fstest.MapFS) {
	sys["sys/class/block/nvme0n1p1/uevent"] = &fstest.MapFile{Data: []byte("MAJOR=259\nMINOR=1\nDEVNAME=nvme0n1p1\nDEVTYPE=partition\nPARTN=1\n")}
}

func TestFindsTheESPByItsGPTNameOnA4KDisk(t *testing.T) {
	sys := talosSys()
	noPartname(sys)
	sys["sys/class/block/nvme0n1/queue/logical_block_size"] = &fstest.MapFile{Data: []byte("4096\n")}
	sys["dev/nvme0n1"] = &fstest.MapFile{Data: gptImage(t, 4096, map[int]string{1: "EFI", 4: "META"})}
	e := newEndpoint(t)
	r, mounter, log := newReporter(t, sys, e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 1 || len(mounter.mounted) != 1 {
		t.Fatalf("%d reports, mounts %v", len(e.reports), mounter.mounted)
	}
}

func TestAGPTThatFailsItsCRCIsLoggedAndSysfsIsUsed(t *testing.T) {
	sys := talosSys()
	image := gptImage(t, 512, map[int]string{1: "EFI", 4: "META"})
	image[512+16] ^= 0xff
	sys["dev/nvme0n1"] = &fstest.MapFile{Data: image}
	e := newEndpoint(t)
	r, _, log := newReporter(t, sys, e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 1 || !strings.Contains(log.String(), "read the GPT of /dev/nvme0n1: /dev/nvme0n1 has a GPT header that fails its CRC") {
		t.Fatalf("%d reports; log:\n%s", len(e.reports), log)
	}
}

func TestFindsTheESPByItsGPTNameWhenSysfsOmitsIt(t *testing.T) {
	sys := talosSys()
	noPartname(sys)
	sys["dev/nvme0n1"] = &fstest.MapFile{Data: gptImage(t, 512, map[int]string{1: "EFI", 4: "META"})}
	e := newEndpoint(t)
	r, mounter, log := newReporter(t, sys, e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 1 || len(mounter.mounted) != 1 || mounter.mounted[0] != "/dev/nvme0n1p1 "+r.Dir {
		t.Fatalf("%d reports, mounts %v", len(e.reports), mounter.mounted)
	}
}

func TestSysfsNamesAPartitionTheGPTLeavesUnnamed(t *testing.T) {
	sys := talosSys()
	sys["dev/nvme0n1"] = &fstest.MapFile{Data: gptImage(t, 512, map[int]string{4: "META"})}
	e := newEndpoint(t)
	r, _, log := newReporter(t, sys, e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 1 {
		t.Fatalf("%d reports", len(e.reports))
	}
}

func TestAPartitionTheGPTNamesOtherwiseIsNotTheESP(t *testing.T) {
	sys := talosSys()
	sys["dev/nvme0n1"] = &fstest.MapFile{Data: gptImage(t, 512, map[int]string{1: "BOOT", 4: "META"})}
	r, mounter, _ := newReporter(t, sys, nil)
	fakeClock(r)
	if err := r.Run(context.Background()); !errors.Is(err, ErrNoESP) {
		t.Fatalf("run returned %v; want %v", err, ErrNoESP)
	}
	if len(mounter.mounted) != 0 {
		t.Fatalf("mounted %v", mounter.mounted)
	}
}

func fakeClock(r *Reporter) *int {
	clock := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	looks := 0
	r.Now = func() time.Time { return clock }
	r.Sleep = func(_ context.Context, d time.Duration) error { clock = clock.Add(d); looks++; return nil }
	return &looks
}

func TestNoESPIsNothingToReportOnceTheLimitPasses(t *testing.T) {
	none := talosSys()
	delete(none, "sys/class/block/nvme0n1p1/uevent")
	r, mounter, _ := newReporter(t, none, nil)
	looks := fakeClock(r)
	if err := r.Run(context.Background()); !errors.Is(err, ErrNoESP) {
		t.Fatalf("run returned %v; want %v", err, ErrNoESP)
	}
	if *looks != 4 {
		t.Fatalf("looked again %d times; want 4", *looks)
	}
	if len(mounter.mounted) != 0 {
		t.Fatalf("mounted %v", mounter.mounted)
	}
}

func TestAnESPThatAppearsLateIsReported(t *testing.T) {
	sys := talosSys()
	uevent := sys["sys/class/block/nvme0n1p1/uevent"]
	delete(sys, "sys/class/block/nvme0n1p1/uevent")
	e := newEndpoint(t)
	r, _, log := newReporter(t, sys, e)
	looks := fakeClock(r)
	sleep := r.Sleep
	r.Sleep = func(ctx context.Context, d time.Duration) error {
		sys["sys/class/block/nvme0n1p1/uevent"] = uevent
		return sleep(ctx, d)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 1 || *looks != 1 {
		t.Fatalf("%d reports after %d looks; want 1 after 1", len(e.reports), *looks)
	}
}

func TestAnESPThatNeverMountsFailsTheRun(t *testing.T) {
	e := newEndpoint(t)
	r, mounter, _ := newReporter(t, talosSys(), e)
	mounter.refuse = map[string]bool{"/dev/nvme0n1p1": true}
	looks := fakeClock(r)
	if err := r.Run(context.Background()); !errors.Is(err, errMount) {
		t.Fatalf("run returned %v; want %v", err, errMount)
	}
	if *looks != 4 || len(mounter.mounted) != 5 || len(e.reports) != 0 {
		t.Fatalf("%d looks, %d mounts, %d reports; want 4, 5, 0", *looks, len(mounter.mounted), len(e.reports))
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); err != nil {
		t.Fatalf("the config is gone: %v", err)
	}
}

func TestReportsFromTheESPThatHoldsTheConfig(t *testing.T) {
	two := talosSys()
	two["sys/class/block/nvme1n1p1/uevent"] = &fstest.MapFile{Data: []byte("DEVTYPE=partition\nPARTNAME=EFI\n")}
	two["sys/class/block/nvme1n1/nvme1n1p1/dev"] = &fstest.MapFile{Data: []byte("259:3\n")}
	two["sys/class/block/nvme1n1/nvme1n1p1/partition"] = &fstest.MapFile{Data: []byte("1\n")}
	e := newEndpoint(t)
	r, mounter, log := newReporter(t, two, e)
	mounter.refuse = map[string]bool{"/dev/nvme0n1p1": true}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 1 || e.reports[0].RootDiskSerial != "OTHER" {
		t.Fatalf("reports %+v; want one naming the second disk", e.reports)
	}
	if len(mounter.mounted) != 2 || mounter.unmounted != 1 {
		t.Fatalf("mounter %+v", mounter)
	}
}

func TestCancelKeepsTheConfigForTheNextBoot(t *testing.T) {
	e := newEndpoint(t, http.StatusServiceUnavailable)
	r, _, _ := newReporter(t, talosSys(), e)
	ctx, cancel := context.WithCancel(context.Background())
	r.Sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	if err := r.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run returned %v; want %v", err, context.Canceled)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); err != nil {
		t.Fatalf("the config is gone: %v", err)
	}
}

func TestAMeasureThatFailsIsRetriedThenTheConfigIsRemoved(t *testing.T) {
	sys := talosSys()
	delete(sys, "sys/class/block/nvme0n1/device/serial")
	e := newEndpoint(t)
	r, _, log := newReporter(t, sys, e)
	clock := time.Unix(0, 0)
	r.Now = func() time.Time { return clock }
	r.Sleep = func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil }
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if len(e.reports) != 0 || strings.Count(log.String(), "read the serial") != 5 {
		t.Fatalf("posted %d; log:\n%s", len(e.reports), log)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("the config survived: %v", err)
	}
}

func TestTheReportNamesTheDiskThatHoldsTheESP(t *testing.T) {
	sys := talosSys()
	sys["sys/class/block/nvme0n1/device/serial"] = &fstest.MapFile{Data: []byte("INSTALLED\n")}
	e := newEndpoint(t)
	r, _, log := newReporter(t, sys, e)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if e.reports[0].RootDiskSerial != "INSTALLED" {
		t.Fatalf("reported disk %q", e.reports[0].RootDiskSerial)
	}
}

func TestUndecodableConfigIsRemoved(t *testing.T) {
	r, _, _ := newReporter(t, talosSys(), nil)
	if err := os.MkdirAll(filepath.Join(r.Dir, "fleet"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Dir, ConfigPath), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("the config survived: %v", err)
	}
}
