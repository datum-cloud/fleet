package httpsboot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"k8s.io/utils/ptr"
)

const wipeOp = "default/server-wipe/DeviceDiskWipe/wipe-1/5"

func (f *installFixture) wipeRequest() OpenRequest {
	key := WindowKey(wipeOp)
	now := f.clock.Now()
	return OpenRequest{Device: "default/server-wipe", Operation: wipeOp, Fence: 5, MACs: []string{"02:00:00:00:00:0b"}, Kind: WindowKindWipe, LoaderDigest: loaderDigest,
		InstallerDigest: f.digest, FetchExpires: now.Add(InstallFetchWindow), ReportExpires: now.Add(time.Hour),
		Wipe: &WipeConfig{Version: WipeConfigVersion, Operation: key, SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021", InstallTarget: "S5XXNA0R123456",
			Disks: []string{"S5XXNA0R999999"}, TrustPEM: f.root}}
}

func wipedStatus() InstallerStatus {
	return InstallerStatus{State: InstallerWritten, Wiped: []WipedDisk{{Serial: "S5XXNA0R999999", SizeBytes: 1 << 40, Device: "259:4", Found: []string{"gpt", "PMBR", "btrfs"}, Removed: []string{"gpt", "PMBR", "btrfs"}}}}
}

func TestWipeWindowServesTheWipeConfigAndKeepsWhatWasWiped(t *testing.T) {
	f := newInstallFixture(t)
	request := f.wipeRequest()
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, request.MACs[0])
	got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	if got.code != http.StatusOK {
		t.Fatalf("config: %d", got.code)
	}
	config, err := DecodeWipeConfig(strings.NewReader(got.body))
	if err != nil || config.Disks[0] != "S5XXNA0R999999" || config.InstallTarget != "S5XXNA0R123456" || config.Status == nil {
		t.Fatalf("served %+v: %v", config, err)
	}
	if version, err := ConfigVersion([]byte(got.body)); err != nil || version != WipeConfigVersion {
		t.Fatalf("version %q: %v", version, err)
	}
	post := func(status InstallerStatus) int {
		data, _ := json.Marshal(status)
		return call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, data, false).code
	}
	if code := post(InstallerStatus{State: InstallerWritten}); code != http.StatusBadRequest {
		t.Fatalf("a written wipe status without its disks: %d", code)
	}
	if code := post(InstallerStatus{State: InstallerStarted}); code != http.StatusNoContent {
		t.Fatalf("started: %d", code)
	}
	if code := post(wipedStatus()); code != http.StatusNoContent {
		t.Fatalf("written: %d", code)
	}
	if code := post(wipedStatus()); code != http.StatusNoContent {
		t.Fatalf("a repeated written: %d", code)
	}
	changed := wipedStatus()
	changed.Wiped[0].Removed = []string{"gpt"}
	if code := post(changed); code != http.StatusConflict {
		t.Fatalf("another written: %d", code)
	}
	status, _ := f.status(WindowKey(wipeOp))
	if status.Kind != WindowKindWipe || !status.Installer.Equal(wipedStatus()) {
		t.Fatalf("status %+v", status)
	}
	report := installReport(wipeOp)
	report.Token = ""
	if got := f.report(WindowKey(wipeOp), installSource, report); got.code == http.StatusOK {
		t.Fatal("a wipe window took a first-boot report")
	}
}

func TestWipeWindowRequests(t *testing.T) {
	f := newInstallFixture(t)
	for name, change := range map[string]func(*OpenRequest){
		"the install target":   func(r *OpenRequest) { r.Wipe.Disks = []string{r.Wipe.InstallTarget} },
		"a disk twice":         func(r *OpenRequest) { r.Wipe.Disks = []string{"A1", "A1"} },
		"no disk":              func(r *OpenRequest) { r.Wipe.Disks = nil },
		"nine disks":           func(r *OpenRequest) { r.Wipe.Disks = strings.Split("A1 A2 A3 A4 A5 A6 A7 A8 A9", " ") },
		"a kernel name":        func(r *OpenRequest) { r.Wipe.Disks = []string{"/dev/nvme1n1"} },
		"an install config":    func(r *OpenRequest) { r.Config = f.defaultRequest().Config },
		"no installer":         func(r *OpenRequest) { r.InstallerDigest = "" },
		"a disk boot":          func(r *OpenRequest) { r.RequireDiskBoot = true },
		"another kind":         func(r *OpenRequest) { r.Kind = WindowKindInstall },
		"another operation":    func(r *OpenRequest) { r.Wipe.Operation = WindowKey("default/other/DeviceDiskWipe/x/1") },
		"a status URL already": func(r *OpenRequest) { r.Wipe.Status = &StatusConfig{URL: "https://192.0.2.1/boot/v1/w/x/status"} },
	} {
		request := f.wipeRequest()
		change(&request)
		if err := request.Validate(WindowKey(wipeOp)); err == nil {
			t.Errorf("%s: the request validates", name)
		}
	}
	if err := f.wipeRequest().Validate(WindowKey(wipeOp)); err != nil {
		t.Fatal(err)
	}
}

func TestWipeStatusContract(t *testing.T) {
	for name, change := range map[string]func(*InstallerStatus){
		"on a started status":          func(s *InstallerStatus) { s.State = InstallerStarted },
		"on a refusal before any wipe": func(s *InstallerStatus) { s.State, s.Code = InstallerFailed, "wipe-disk-in-use" },
		"a size of zero":               func(s *InstallerStatus) { s.Wiped[0].SizeBytes = 0 },
		"a kernel name":                func(s *InstallerStatus) { s.Wiped[0].Device = "nvme1n1" },
		"a signature with ;":           func(s *InstallerStatus) { s.Wiped[0].Found = []string{"a;b"} },
		"a disk twice":                 func(s *InstallerStatus) { s.Wiped = append(s.Wiped, s.Wiped[0]) },
		"a negative dropped count":     func(s *InstallerStatus) { s.Wiped[0].RemovedDropped = ptr.To[int32](-1) },
		"a lowercase boot entry":       func(s *InstallerStatus) { s.Wiped[0].BootEntry = "000a" },
		"two disks with a boot entry": func(s *InstallerStatus) {
			s.Wiped[0].BootEntry = "0003"
			s.Wiped = append(s.Wiped, WipedDisk{Serial: "S5XXNA0R888888", SizeBytes: 1 << 40, Device: "259:8", BootEntry: "0004"})
		},
		"a bad serial": func(s *InstallerStatus) { s.Wiped[0].Serial = "/dev/nvme0n1" },
		"too many signatures": func(s *InstallerStatus) {
			s.Wiped[0].Found = strings.Split(strings.Repeat("x ", MaxWipeSignatures+1), " ")[:MaxWipeSignatures+1]
		},
		"beside a disk member": func(s *InstallerStatus) {
			s.State, s.Code, s.Conflict = InstallerFailed, "target-disk-member", DiskConflict{Target: "a", Device: "b", UUID: "c"}
		},
	} {
		status := wipedStatus()
		change(&status)
		data, _ := json.Marshal(status)
		if _, err := DecodeWipeStatus(strings.NewReader(string(data))); err == nil {
			t.Errorf("%s: the status decodes", name)
		}
	}
	data, _ := json.Marshal(wipedStatus())
	if _, err := DecodeInstallerStatus(strings.NewReader(string(data))); err == nil {
		t.Error("an install window's status lists wiped disks")
	}
	if err := ValidateBurnInStatus(InstallerStatus{State: InstallerFailed, Code: "x", Wiped: wipedStatus().Wiped}); err == nil {
		t.Error("a burn-in status lists wiped disks")
	}
	if _, err := DecodeWipeStatus(strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
}

func TestAStatusWithoutADroppedCountDiffersFromOneThatDroppedNothing(t *testing.T) {
	uncounted, none, four := wipedStatus(), wipedStatus(), wipedStatus()
	none.Wiped[0].FoundDropped, four.Wiped[0].FoundDropped = ptr.To[int32](0), ptr.To[int32](4)
	if uncounted.Equal(none) || none.Equal(four) {
		t.Fatal("statuses with different dropped counts are equal")
	}
	for want, status := range map[string]InstallerStatus{"": uncounted, `"foundDropped":0`: none, `"foundDropped":4`: four} {
		data, _ := json.Marshal(status)
		got, err := DecodeWipeStatus(bytes.NewReader(data))
		if err != nil || !got.Equal(status) || !strings.Contains(string(data), want) || (want == "" && strings.Contains(string(data), "Dropped")) {
			t.Fatalf("%s decodes to %+v (%v)", data, got, err)
		}
	}
}

func TestAFailedWipeKeepsTheDisksItWiped(t *testing.T) {
	for _, code := range []string{WipeCodeRefusedAfterWipe, WipeCodeFailed, WipeCodeSignaturesRemain} {
		status := wipedStatus()
		status.State, status.Code = InstallerFailed, code
		data, _ := json.Marshal(status)
		if _, err := DecodeWipeStatus(strings.NewReader(string(data))); err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if _, err := DecodeInstallerStatus(strings.NewReader(string(data))); err == nil {
			t.Fatalf("%s: an install window took wiped disks", code)
		}
	}
	f := newInstallFixture(t)
	request := f.wipeRequest()
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, request.MACs[0])
	call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	failed := wipedStatus()
	failed.State, failed.Code = InstallerFailed, WipeCodeRefusedAfterWipe
	data, _ := json.Marshal(failed)
	if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, data, false); got.code != http.StatusNoContent {
		t.Fatalf("failed: %d %s", got.code, got.body)
	}
	status, _ := f.status(WindowKey(wipeOp))
	if !status.Installer.Equal(failed) {
		t.Fatalf("window kept %+v", status.Installer)
	}
}

func TestTheLargestWipeStatusFitsItsCap(t *testing.T) {
	largest := func(perList int) []byte {
		status := InstallerStatus{State: InstallerFailed, Code: WipeCodeRefusedAfterWipe}
		for disk := range MaxWipeDisks {
			wiped := WipedDisk{Serial: fmt.Sprintf("%056d", disk), SizeBytes: math.MaxInt64, Device: fmt.Sprintf("9999:%07d", disk)}
			for kind := range perList {
				wiped.Found = append(wiped.Found, fmt.Sprintf("f%031d", kind))
				wiped.Removed = append(wiped.Removed, fmt.Sprintf("r%031d", kind))
			}
			status.Wiped = append(status.Wiped, wiped)
		}
		status.Wiped[0].BootEntry = "FFFF"
		for disk := range status.Wiped {
			status.Wiped[disk].FoundDropped, status.Wiped[disk].RemovedDropped = ptr.To[int32](math.MaxInt32), ptr.To[int32](math.MaxInt32)
		}
		data, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if data := largest(MaxWipeSignatures); len(data) <= MaxWipeStatusBytes {
		t.Fatalf("eight disks at %d signatures each encode to %d bytes, which no longer shows the cap is needed", MaxWipeSignatures, len(data))
	}
	data := largest(WipeSignatureLimit(MaxWipeDisks))
	if len(data) > MaxWipeStatusBytes {
		t.Fatalf("the largest capped wipe status is %d bytes, over %d", len(data), MaxWipeStatusBytes)
	}
	if _, err := DecodeWipeStatus(bytes.NewReader(data)); err != nil {
		t.Fatalf("the largest capped wipe status does not decode: %v", err)
	}
	for disks := 1; disks <= MaxWipeDisks; disks++ {
		if limit := WipeSignatureLimit(disks); limit < 1 || limit > MaxWipeSignatures || 2*disks*limit > MaxWipeStatusSignatures {
			t.Errorf("%d disks get %d signatures a list", disks, limit)
		}
	}
}
