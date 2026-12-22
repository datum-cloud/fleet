package httpsboot

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// canaryDisk is a 1 TiB and 4 KiB disk block erased and checked at 64
// samples: 63 whole ranges and the last range of 4 KiB.
func canaryDisk() EraseDisk {
	return EraseDisk{Serial: "S5XXNA0R333333", SizeBytes: 1<<40 + 4096, Method: EraseBlockErase, Verify: EraseVerifyCanary, Samples: 64}
}

func TestCanarySampleBytesCountWholeRangesAndTheLastOne(t *testing.T) {
	for name, test := range map[string]struct {
		size    int64
		samples int32
		want    int64
	}{
		"a disk of whole ranges":             {1 << 40, 64, 64 << 20},
		"a disk whose last range is shorter": {1<<40 + 4096, 64, 63<<20 + 4096},
		"a disk of exactly as many ranges":   {16 << 20, 16, 16 << 20},
		"a disk with too few ranges":         {15<<20 + 4096, 17, 0},
		"no samples":                         {1 << 40, 0, 0},
	} {
		if got := CanarySampleBytes(test.size, test.samples); got != test.want {
			t.Errorf("%s: %d; want %d", name, got, test.want)
		}
	}
}

func TestEraseDisksNameTheirCheck(t *testing.T) {
	canary := canaryDisk()
	if err := ValidateEraseDisks([]EraseDisk{canary}); err != nil {
		t.Fatalf("a Canary block erase was refused: %v", err)
	}
	for name, change := range map[string]func(*EraseDisk){
		"a Canary overwrite":          func(d *EraseDisk) { d.Method = EraseOverwrite },
		"too few samples":             func(d *EraseDisk) { d.Samples = MinCanarySamples - 1 },
		"too many samples":            func(d *EraseDisk) { d.Samples = MaxCanarySamples + 1 },
		"a disk too small to sample":  func(d *EraseDisk) { d.SizeBytes = int64(d.Samples-1) * CanaryRangeBytes },
		"samples for a full check":    func(d *EraseDisk) { d.Verify = EraseVerifyFull },
		"a check the contract lacks":  func(d *EraseDisk) { d.Verify = "Sampled" },
		"the Full name spelled out":   func(d *EraseDisk) { d.Verify, d.Samples = "Full", 0 },
		"a Canary check of 0 samples": func(d *EraseDisk) { d.Samples = 0 },
	} {
		disk := canaryDisk()
		change(&disk)
		if err := ValidateEraseDisks([]EraseDisk{disk}); err == nil {
			t.Errorf("%s: accepted %+v", name, disk)
		}
	}
}

// TestACanaryDiskIsCompleteWhenItsSamplesAreRead counts a Canary disk
// complete once it is erased and its samples are read back, not when every
// byte is.
func TestACanaryDiskIsCompleteWhenItsSamplesAreRead(t *testing.T) {
	planned := canaryDisk()
	disk := ErasedDisk{Serial: planned.Serial, SizeBytes: planned.SizeBytes, Method: planned.Method, Verify: planned.Verify, Samples: planned.Samples}
	samples := CanarySampleBytes(disk.SizeBytes, disk.Samples)
	for name, test := range map[string]struct {
		written, verified int64
		complete          bool
	}{
		"erased and every sample read":     {disk.SizeBytes, samples, true},
		"erased and a sample left unread":  {disk.SizeBytes, samples - 1, false},
		"not erased to the end":            {disk.SizeBytes - 1, 0, false},
		"read back as if every byte were":  {disk.SizeBytes, disk.SizeBytes, false},
		"erased and nothing read back yet": {disk.SizeBytes, 0, false},
	} {
		disk.WrittenBytes, disk.VerifiedBytes = test.written, test.verified
		if disk.Complete() != test.complete {
			t.Errorf("%s: complete is %v", name, disk.Complete())
		}
	}
	full := ErasedDisk{Serial: planned.Serial, SizeBytes: planned.SizeBytes, Method: EraseBlockErase, WrittenBytes: planned.SizeBytes, VerifiedBytes: samples}
	if full.Complete() {
		t.Fatal("a fully checked disk is complete when only its samples were read")
	}

	post := ErasePost{Run: eraseRun, State: EraseDone, Disks: []ErasedDisk{disk}}
	post.Disks[0].WrittenBytes, post.Disks[0].VerifiedBytes = disk.SizeBytes, samples
	if err := post.Validate(); err != nil {
		t.Fatalf("a finished Canary erase: %v", err)
	}
	post.Disks[0].VerifiedBytes = disk.SizeBytes
	if err := post.Validate(); err == nil {
		t.Fatal("a Canary disk verified more than its check reads")
	}
	post.Disks[0].VerifiedBytes, post.Disks[0].Samples = samples, 32
	if err := post.Validate(); err == nil {
		t.Fatal("a finished erase whose samples are not the ones its bytes count")
	}
}

// oldEraseDisk is an EraseDisk as an installer from before Canary checks
// decodes it.
type oldEraseDisk struct {
	Serial    string `json:"serial"`
	SizeBytes int64  `json:"sizeBytes"`
	Method    string `json:"method,omitempty"`
}

type oldEraseConfig struct {
	Version      string         `json:"version"`
	Operation    string         `json:"operation"`
	SystemUUID   string         `json:"systemUUID"`
	Disks        []oldEraseDisk `json:"disks"`
	LimitSeconds int64          `json:"limitSeconds"`
	Status       *StatusConfig  `json:"status,omitempty"`
	TrustPEM     string         `json:"trustPEM"`
}

// TestAnOlderInstallerRefusesACanaryDisk decodes a Canary config the way an
// installer from before Canary checks did, strictly, and finds it refused,
// while a config of full checks decodes as it always did.
func TestAnOlderInstallerRefusesACanaryDisk(t *testing.T) {
	f := newInstallFixture(t)
	request := f.eraseRequest()
	full, err := json.Marshal(request.Erase)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(full), `"verify"`) || strings.Contains(string(full), `"samples"`) {
		t.Fatalf("a config of full checks names a check an older installer does not know: %s", full)
	}
	var old oldEraseConfig
	if err := decodeStrict(bytes.NewReader(full), MaxEraseConfigBytes, &old); err != nil {
		t.Fatalf("an older installer refuses a config of full checks: %v", err)
	}
	request.Erase.Disks[1] = EraseDisk{Serial: request.Erase.Disks[1].Serial, SizeBytes: request.Erase.Disks[1].SizeBytes, Method: EraseBlockErase, Verify: EraseVerifyCanary, Samples: 64}
	canary, err := json.Marshal(request.Erase)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(canary), `"verify":"Canary","samples":64`) {
		t.Fatalf("a Canary config does not name its check: %s", canary)
	}
	if err := decodeStrict(bytes.NewReader(canary), MaxEraseConfigBytes, &old); err == nil {
		t.Fatal("an older installer decoded a Canary config")
	}
}

// TestEraseWindowKeepsEachDisksCheck serves a Canary disk's check in the
// config and refuses posts that drop it or change its samples.
func TestEraseWindowKeepsEachDisksCheck(t *testing.T) {
	f := newInstallFixture(t)
	request := f.eraseRequest()
	request.Erase.Disks[1] = EraseDisk{Serial: "S5XXNA0R222222", SizeBytes: 1 << 42, Method: EraseBlockErase, Verify: EraseVerifyCanary, Samples: 64}
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, request.MACs[0])
	got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	config, err := DecodeEraseConfig(strings.NewReader(got.body))
	if got.code != http.StatusOK || err != nil || config.Disks[1] != request.Erase.Disks[1] {
		t.Fatalf("config: %d %+v %v", got.code, config, err)
	}
	w := eraseWindow{f, t, capability}
	canary := func(state string, done ...int64) ErasePost {
		post := erasePost(state, done...)
		post.Disks[1].Method, post.Disks[1].Verify, post.Disks[1].Samples = EraseBlockErase, EraseVerifyCanary, 64
		if len(done) > 1 && done[1] == 1<<42 {
			post.Disks[1].VerifiedBytes = CanarySampleBytes(1<<42, 64)
		}
		return post
	}
	if code := w.post(canary(EraseReady)); code != http.StatusAccepted {
		t.Fatalf("ready: %d", code)
	}
	w.grant(nil)
	if code := w.post(canary(EraseRunning, 1<<42, 4096)); code != http.StatusNoContent {
		t.Fatalf("erasing: %d", code)
	}
	dropped := canary(EraseRunning, 1<<42, 1<<42)
	dropped.Disks[1].Verify, dropped.Disks[1].Samples = EraseVerifyFull, 0
	dropped.Disks[1].VerifiedBytes = 0
	if code := w.post(dropped); code != http.StatusConflict {
		t.Fatalf("a post that drops the check: %d", code)
	}
	fewer := canary(EraseRunning, 1<<42, 1<<42)
	fewer.Disks[1].Samples = 16
	fewer.Disks[1].VerifiedBytes = 0
	if code := w.post(fewer); code != http.StatusConflict {
		t.Fatalf("a post that changes the samples: %d", code)
	}
	if code := w.post(canary(EraseDone, 1<<42, 1<<42)); code != http.StatusNoContent {
		t.Fatalf("erased: %d", code)
	}
	if status, _ := w.status(WindowKey(eraseOp)); !status.Erase.Disks[1].Complete() || status.Erase.Disks[1].Verify != EraseVerifyCanary {
		t.Fatalf("status %+v", status.Erase.Disks)
	}
}
