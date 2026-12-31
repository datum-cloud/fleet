package httpsboot

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func unplannedSATA() *UnplannedDisk {
	return &UnplannedDisk{Device: "sda", SizeBytes: 240057409536, Serial: "SYNTH0001", Model: "Example SSD", Vendor: "ATA", Transport: TransportSATA}
}

func refusedErase(disk *UnplannedDisk) ErasePost {
	post := erasePost(InstallerFailed)
	post.Code, post.UnplannedDisk = EraseCodeUnplanned, disk
	return post
}

func TestOnlyAnUnplannedRefusalNamesItsDisk(t *testing.T) {
	if err := refusedErase(unplannedSATA()).Validate(); err != nil {
		t.Fatalf("the refusal: %v", err)
	}
	for name, post := range map[string]ErasePost{
		"another code":  {Run: eraseRun, State: InstallerFailed, Code: "erase-disk-size", UnplannedDisk: unplannedSATA()},
		"a ready erase": {Run: eraseRun, State: EraseReady, Disks: erasePost(EraseReady).Disks, UnplannedDisk: unplannedSATA()},
	} {
		if err := post.Validate(); err == nil {
			t.Errorf("%s names an unplanned disk", name)
		}
	}
}

func TestAnUnplannedDiskIsBounded(t *testing.T) {
	long := strings.Repeat("S", MaxUnplannedText+1)
	for name, test := range map[string]struct {
		change func(*UnplannedDisk)
		valid  bool
	}{
		"the whole record":         {func(*UnplannedDisk) {}, true},
		"only a device":            {func(d *UnplannedDisk) { *d = UnplannedDisk{Device: "nvme7"} }, true},
		"no device":                {func(d *UnplannedDisk) { d.Device = "" }, false},
		"a path for a device":      {func(d *UnplannedDisk) { d.Device = "/dev/sda" }, false},
		"a long device":            {func(d *UnplannedDisk) { d.Device = strings.Repeat("s", 33) }, false},
		"a negative size":          {func(d *UnplannedDisk) { d.SizeBytes = -1 }, false},
		"a long serial":            {func(d *UnplannedDisk) { d.Serial = long }, false},
		"a serial with a quote":    {func(d *UnplannedDisk) { d.Serial = `SYNTH"1` }, false},
		"a model with a control":   {func(d *UnplannedDisk) { d.Model = "Example\nSSD" }, false},
		"a vendor with a non-word": {func(d *UnplannedDisk) { d.Vendor = "Ex\u00e4mple" }, false},
		"another transport":        {func(d *UnplannedDisk) { d.Transport = "scsi" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			disk := unplannedSATA()
			test.change(disk)
			if err := disk.Validate(); (err == nil) != test.valid {
				t.Fatalf("validate %+v: %v", disk, err)
			}
			if err := refusedErase(disk).Validate(); (err == nil) != test.valid {
				t.Fatalf("validate the post: %v", err)
			}
		})
	}
}

func TestUnplannedTextKeepsOnlyWhatTheRecordTakes(t *testing.T) {
	for value, want := range map[string]string{
		"  Example   SSD \n":                   "Example SSD",
		"":                                     "",
		"Example\x00SSD":                       "",
		"Ex\u00e4mple":                         "",
		strings.Repeat("A", 70):                strings.Repeat("A", MaxUnplannedText),
		strings.Repeat("A", 63) + " B" + "CDE": strings.Repeat("A", 63),
	} {
		if got := UnplannedText(value); got != want {
			t.Errorf("UnplannedText(%q) = %q; want %q", value, got, want)
		}
	}
}

func TestAnUnplannedDiskDescribesItself(t *testing.T) {
	for want, disk := range map[string]UnplannedDisk{
		`sda, sata, 240057409536 bytes, serial "SYNTH0001", model "ATA Example SSD"`: *unplannedSATA(),
		`nvme7, nvme, serial "SYNTH0007"`:                                            {Device: "nvme7", Serial: "SYNTH0007", Transport: TransportNVMe},
		`sdb`:                                                                        {Device: "sdb"},
	} {
		if got := disk.Describe(); got != want {
			t.Errorf("described %q; want %q", got, want)
		}
	}
}

// A failed erase that names its unplanned disk keeps it in the window, tells
// it only to a read that asks, and logs it with its erase-status event.
func TestTheEndpointKeepsAndLogsTheUnplannedDisk(t *testing.T) {
	w := openErase(t)
	if code := w.post(refusedErase(unplannedSATA())); code != http.StatusNoContent {
		t.Fatalf("refused: %d", code)
	}
	for name, fields := range map[string][]string{"a site from before the header": nil, "a site from before the unplanned disk": {WindowFieldConfigTaken, WindowFieldBootEntries, WindowFieldInstallerLastStatus}} {
		if body := w.read(fields...); strings.Contains(body, "unplannedDisk") {
			t.Errorf("%s reads %s", name, body)
		}
	}
	status, err := DecodeWindowStatus(strings.NewReader(w.read(WindowFieldUnplannedDisk)))
	if err != nil || status.Erase.State != InstallerFailed || status.Erase.Code != EraseCodeUnplanned || status.UnplannedDisk == nil || *status.UnplannedDisk != *unplannedSATA() {
		t.Fatalf("a site that asks reads %+v, %v", status, err)
	}
	var event map[string]string
	for line := range strings.SplitSeq(strings.TrimSpace(w.events.String()), "\n") {
		if strings.Contains(line, `"erase-status"`) {
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := map[string]string{"event": "erase-status", "window": WindowKey(eraseOp), "state": InstallerFailed, "code": EraseCodeUnplanned,
		"disk": "sda", "diskSizeBytes": "240057409536", "diskSerial": "SYNTH0001", "diskModel": "Example SSD", "diskVendor": "ATA", "diskTransport": "sata"}
	for key, value := range want {
		if event[key] != value {
			t.Errorf("the event has %s=%q; want %q (%v)", key, event[key], value, event)
		}
	}
	if request := w.eraseRequest(); strings.Contains(w.open(request).body, "unplannedDisk") {
		t.Fatal("the answer to a repeated open names the unplanned disk")
	}
}

func TestARepeatedRefusalMayLoseItsUnplannedDisk(t *testing.T) {
	other := &UnplannedDisk{Device: "sdb"}
	for name, test := range map[string]struct {
		first, again *UnplannedDisk
		code         int
		kept         *UnplannedDisk
	}{
		"the same post":           {unplannedSATA(), unplannedSATA(), http.StatusNoContent, unplannedSATA()},
		"without it after with":   {unplannedSATA(), nil, http.StatusNoContent, unplannedSATA()},
		"with it after without":   {nil, unplannedSATA(), http.StatusNoContent, nil},
		"with another disk after": {unplannedSATA(), other, http.StatusConflict, unplannedSATA()},
	} {
		t.Run(name, func(t *testing.T) {
			w := openErase(t)
			if code := w.post(refusedErase(test.first)); code != http.StatusNoContent {
				t.Fatalf("first: %d", code)
			}
			if code := w.post(refusedErase(test.again)); code != test.code {
				t.Fatalf("again: %d, want %d", code, test.code)
			}
			status, err := DecodeWindowStatus(strings.NewReader(w.read(WindowFieldUnplannedDisk)))
			if err != nil || (status.UnplannedDisk == nil) != (test.kept == nil) || (test.kept != nil && *status.UnplannedDisk != *test.kept) {
				t.Fatalf("the window keeps %+v, %v", status.UnplannedDisk, err)
			}
		})
	}
}
