package osinstall

import (
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"go.datum.net/fleet/internal/httpsboot"
)

// vpdSerial is a Unit Serial Number VPD page (80h) holding serial.
func vpdSerial(serial string) []byte {
	return append([]byte{0x00, 0x80, byte(len(serial) >> 8), byte(len(serial))}, serial...)
}

// addBlockDisk adds a disk of another kind than NVMe under bus, as sysfs links
// it: sys/block/<name> leads to the device's directory.
func addBlockDisk(sys fstest.MapFS, name, bus, sectors string, files map[string]string) {
	dir := "devices/" + bus + "/block/" + name
	sys["sys/block/"+name] = &fstest.MapFile{Data: []byte("../" + dir), Mode: fs.ModeSymlink}
	sys["sys/"+dir+"/size"] = &fstest.MapFile{Data: []byte(sectors + "\n")}
	sys["sys/"+dir+"/device"] = &fstest.MapFile{Data: []byte("../.."), Mode: fs.ModeSymlink}
	for file, data := range files {
		sys["sys/devices/"+bus+"/"+file] = &fstest.MapFile{Data: []byte(data)}
	}
}

func TestAnUnplannedDiskIsNamedWithTheRefusal(t *testing.T) {
	first := httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes}
	for name, test := range map[string]struct {
		setup func(*eraseLab)
		want  httpsboot.UnplannedDisk
	}{
		"an NVMe namespace": {func(l *eraseLab) {
			l.plan(first)
			l.sys["sys/block/nvme1n1/device/model"] = &fstest.MapFile{Data: []byte("Example NVMe SSD        \n")}
		}, httpsboot.UnplannedDisk{Device: "nvme1n1", SizeBytes: eraseDiskBytes, Serial: otherSerial, Model: "Example NVMe SSD", Transport: httpsboot.TransportNVMe}},
		"an NVMe namespace with no serial": {func(l *eraseLab) {
			nvme(l.sys, "nvme2n1", "", eraseDiskBytes/512, 512)
		}, httpsboot.UnplannedDisk{Device: "nvme2n1", SizeBytes: eraseDiskBytes, Transport: httpsboot.TransportNVMe}},
		"an NVMe controller with no namespace": {func(l *eraseLab) {
			l.sys["sys/class/nvme/nvme7/serial"] = &fstest.MapFile{Data: []byte("SYNTH0007\n")}
			l.sys["sys/class/nvme/nvme7/model"] = &fstest.MapFile{Data: []byte("Example M.2 SSD\n")}
		}, httpsboot.UnplannedDisk{Device: "nvme7", Serial: "SYNTH0007", Model: "Example M.2 SSD", Transport: httpsboot.TransportNVMe}},
		"a SATA disk": {func(l *eraseLab) {
			addBlockDisk(l.sys, "sda", sataPath, "468862128", map[string]string{"model": "Example SSD     \n", "vendor": "ATA     \n", "vpd_pg80": string(vpdSerial("    SYNTH0001"))})
		}, httpsboot.UnplannedDisk{Device: "sda", SizeBytes: 468862128 * 512, Serial: "SYNTH0001", Model: "Example SSD", Vendor: "ATA", Transport: httpsboot.TransportSATA}},
		"a USB stick": {func(l *eraseLab) {
			addBlockDisk(l.sys, "sdb", usbPath, "60437492", map[string]string{"model": "Example Stick\n", "vendor": "Example\n"})
		}, httpsboot.UnplannedDisk{Device: "sdb", SizeBytes: 60437492 * 512, Model: "Example Stick", Vendor: "Example", Transport: httpsboot.TransportUSB}},
		"a virtio disk": {func(l *eraseLab) {
			l.sys["sys/block/vda/size"] = &fstest.MapFile{Data: []byte("8192\n")}
			l.sys["sys/block/vda/serial"] = &fstest.MapFile{Data: []byte("SYNTH0002\n")}
		}, httpsboot.UnplannedDisk{Device: "vda", SizeBytes: 8192 * 512, Serial: "SYNTH0002"}},
		"a disk whose model the record does not take": {func(l *eraseLab) {
			addBlockDisk(l.sys, "sda", sataPath, "8192", map[string]string{"model": "Example\x01SSD\n", "serial": strings.Repeat("S", 80) + "\n"})
		}, httpsboot.UnplannedDisk{Device: "sda", SizeBytes: 8192 * 512, Serial: strings.Repeat("S", httpsboot.MaxUnplannedText), Transport: httpsboot.TransportSATA}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			test.setup(l)
			err := l.install()
			if RefusalCode(err) != CodeEraseUnplanned {
				t.Fatalf("refused %v; want %s", err, CodeEraseUnplanned)
			}
			if !strings.Contains(err.Error(), test.want.Device) {
				t.Errorf("the error %q does not name %s", err, test.want.Device)
			}
			if len(l.posts) != 1 || l.posts[0].UnplannedDisk == nil || *l.posts[0].UnplannedDisk != test.want {
				t.Fatalf("posted %+v; want %+v", l.posts, test.want)
			}
			if !l.untouched(l.first) || !l.untouched(l.second) {
				t.Fatal("a refused erase wrote to a disk")
			}
		})
	}
}

// A refusal of another code names no unplanned disk.
func TestOnlyAnUnplannedDiskIsNamed(t *testing.T) {
	l := newEraseLab(t)
	l.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes}, httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: eraseDiskBytes},
		httpsboot.EraseDisk{Serial: "SYNTH0003", SizeBytes: eraseDiskBytes})
	if err := l.install(); RefusalCode(err) != CodeWipeDiskAbsent {
		t.Fatalf("refused %v", err)
	}
	if len(l.posts) != 1 || l.posts[0].UnplannedDisk != nil {
		t.Fatalf("posted %+v", l.posts)
	}
}

// An endpoint process from before the unplanned disk answers the post that
// names it 400. The failure is then posted without it, so it still counts.
func TestAnUnplannedDiskIsLeftOutForAnOlderEndpoint(t *testing.T) {
	l := newEraseLab(t)
	l.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes})
	l.answer = func(post httpsboot.ErasePost) int {
		if post.UnplannedDisk != nil {
			return http.StatusBadRequest
		}
		return 0
	}
	if err := l.install(); RefusalCode(err) != CodeEraseUnplanned {
		t.Fatalf("refused %v", err)
	}
	if len(l.posts) != 2 || l.posts[0].UnplannedDisk == nil || l.posts[1].UnplannedDisk != nil ||
		l.posts[1].State != httpsboot.InstallerFailed || l.posts[1].Code != CodeEraseUnplanned {
		t.Fatalf("posted %+v", l.posts)
	}
	if !strings.Contains(l.log.String(), "the endpoint does not take the unplanned disk") {
		t.Fatalf("log:\n%s", l.log.String())
	}
}

func TestUnitSerialReadsOnlyAWholePage(t *testing.T) {
	for name, test := range map[string]struct {
		page []byte
		want string
	}{
		"a page":            {vpdSerial("  SYNTH0004  "), "SYNTH0004"},
		"another page":      {[]byte{0x00, 0x83, 0x00, 0x04, 'A', 'B', 'C', 'D'}, ""},
		"a cut page":        {[]byte{0x00, 0x80, 0x00, 0x09, 'A', 'B'}, ""},
		"a header only":     {[]byte{0x00, 0x80}, ""},
		"a padded page":     {vpdSerial("SYNTH0005\x00\x00"), "SYNTH0005"},
		"an unusable value": {vpdSerial("SYNTH\x01"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			sys := fstest.MapFS{"page": &fstest.MapFile{Data: test.page}}
			if got := unitSerial(sys, "page"); got != test.want {
				t.Fatalf("read %q; want %q", got, test.want)
			}
		})
	}
}
