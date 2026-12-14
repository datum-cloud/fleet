package osinstall

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf16"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	talosESPGUID  = "1f2e3d4c-5b6a-4978-8695-a4b3c2d1e0f9"
	talosBootGUID = "2a3b4c5d-6e7f-4081-9293-a4b5c6d7e8f9"
	talosMetaGUID = "3b4c5d6e-7f80-4192-a3b4-c5d6e7f8091a"
	talosDiskGUID = "4c5d6e7f-8091-42a3-b4c5-d6e7f8091a2b"
	talosBootUUID = "5d6e7f80-91a2-43b4-85d6-e7f8091a2b3c"
	talosBootPart = 3
)

type talosPart struct {
	number      int
	name, kind  string
	unique      string
	first, last uint64
}

func buildTalosImage(t *testing.T, parts []talosPart) []byte {
	t.Helper()
	const sectors = 16384
	image := make([]byte, sectors*sectorBytes)
	for i := 34 * sectorBytes; i < len(image); i++ {
		image[i] = byte(0x5a ^ i/sectorBytes)
	}
	image[510], image[511] = 0x55, 0xaa
	entries := make([]byte, 128*128)
	for _, p := range parts {
		e := entries[(p.number-1)*128 : p.number*128]
		copy(e[0:16], guidBytes(t, p.kind))
		copy(e[16:32], guidBytes(t, p.unique))
		binary.LittleEndian.PutUint64(e[32:40], p.first)
		binary.LittleEndian.PutUint64(e[40:48], p.last)
		for i, u := range utf16.Encode([]rune(p.name)) {
			binary.LittleEndian.PutUint16(e[56+2*i:], u)
		}
	}
	copy(image[2*sectorBytes:], entries)
	header := image[sectorBytes : 2*sectorBytes]
	clear(header)
	copy(header[0:8], "EFI PART")
	binary.LittleEndian.PutUint32(header[8:12], 0x00010000)
	binary.LittleEndian.PutUint32(header[12:16], 92)
	binary.LittleEndian.PutUint64(header[24:32], 1)
	binary.LittleEndian.PutUint64(header[32:40], sectors-1)
	binary.LittleEndian.PutUint64(header[40:48], 34)
	binary.LittleEndian.PutUint64(header[48:56], sectors-34)
	copy(header[56:72], guidBytes(t, talosDiskGUID))
	binary.LittleEndian.PutUint64(header[72:80], 2)
	binary.LittleEndian.PutUint32(header[80:84], 128)
	binary.LittleEndian.PutUint32(header[84:88], 128)
	binary.LittleEndian.PutUint32(header[88:92], crc32.ChecksumIEEE(entries))
	binary.LittleEndian.PutUint32(header[16:20], crc32.ChecksumIEEE(header[:92]))
	esp := image[2048*sectorBytes:]
	copy(esp[0x52:0x5a], "FAT32   ")
	binary.LittleEndian.PutUint32(esp[0x43:0x47], 0x1a2b3c4d)
	esp[510], esp[511] = 0x55, 0xaa
	boot := image[4098*sectorBytes:]
	copy(boot[0:4], "XFSB")
	uuid, _ := hex.DecodeString(strings.ReplaceAll(talosBootUUID, "-", ""))
	copy(boot[32:48], uuid)
	return image
}

func talosParts() []talosPart {
	return []talosPart{
		{1, "EFI", typeESP, talosESPGUID, 2048, 4095},
		{2, "BIOS", "21686148-6449-6e6f-744e-656564454649", "6e7f8091-a2b3-44c5-96e7-f8091a2b3c4d", 4096, 4097},
		{talosBootPart, "BOOT", typeLinuxData, talosBootGUID, 4098, 8191},
		{4, "META", typeLinuxData, talosMetaGUID, 8192, 8199},
	}
}

func TestReadLayoutOfTalosImage(t *testing.T) {
	image := buildTalosImage(t, talosParts())
	layout, err := readLayout(bytes.NewReader(image), int64(len(image)))
	if err != nil {
		t.Fatal(err)
	}
	if layout.Family != familyTalos || layout.ESP.Number != 1 || layout.Root.Number != talosBootPart || layout.RootUUID != talosBootUUID ||
		layout.ESPSerial != "1A2B-3C4D" || layout.Table.DiskGUID != talosDiskGUID {
		t.Fatalf("layout %+v", layout)
	}
}

func TestReadLayoutRefusesImagesThatAreNotTalos(t *testing.T) {
	cases := map[string]func([]talosPart) []talosPart{
		"no META": func(p []talosPart) []talosPart { return p[:3] },
		"BOOT renamed": func(p []talosPart) []talosPart {
			p[2].name = "ROOT"
			return p
		},
		"ESP renamed": func(p []talosPart) []talosPart {
			p[0].name = "ESP"
			return p
		},
		"two BOOT": func(p []talosPart) []talosPart {
			return append(p, talosPart{5, "BOOT", typeLinuxData, "7f8091a2-b3c4-45d6-a7f8-091a2b3c4d5e", 8200, 8300})
		},
	}
	for name, edit := range cases {
		image := buildTalosImage(t, edit(talosParts()))
		if _, err := readLayout(bytes.NewReader(image), int64(len(image))); err == nil {
			t.Errorf("%s: read as a layout", name)
		}
	}
	image := buildTalosImage(t, talosParts())
	copy(image[4098*sectorBytes:], "XXXX")
	if _, err := readLayout(bytes.NewReader(image), int64(len(image))); err == nil || !strings.Contains(err.Error(), "not XFS") {
		t.Fatalf("read a BOOT partition that is not XFS: %v", err)
	}
}

func newTalosFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.image = buildTalosImage(t, talosParts())
	f.config.Image.Digest = digestOf(f.image)
	f.sys["sys/block/nvme0n1/nvme0n1p3"] = &fstest.MapFile{Mode: 0o755 | fs.ModeDir}
	f.sys["dev/nvme0n1p3"] = &fstest.MapFile{}
	if err := os.RemoveAll(filepath.Join(f.esp, "EFI")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{f.target, f.esp} {
		mustWrite(t, filepath.Join(dir, "EFI/boot/BOOTX64.efi"))
		mustWrite(t, filepath.Join(dir, "EFI/Linux/Talos-v1.14.6.efi"))
	}
	f.runner.efiEntry = fmt.Sprintf("Boot0004* %s\tHD(1,GPT,%s,0x800,0x1000)/File(\\EFI\\boot\\BOOTX64.efi)\n", TalosBootLabel, talosESPGUID)
	if err := os.RemoveAll(filepath.Join(f.target, "etc")); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestInstallTalosPutsTheReportConfigOnTheESP(t *testing.T) {
	f := newTalosFixture(t)
	if err := f.run(); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	want := []httpsboot.InstallerStatus{{State: httpsboot.InstallerStarted}, {State: httpsboot.InstallerWritten}}
	if fmt.Sprint(f.statuses) != fmt.Sprint(want) {
		t.Fatalf("statuses %v; want %v", f.statuses, want)
	}
	data, err := os.ReadFile(filepath.Join(f.target, talosReportPath))
	if err != nil {
		t.Fatal(err)
	}
	var report ReportConfig
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Token != f.config.Report.Token || report.URL != f.config.Report.URL || report.ImageDigest != f.config.Image.Digest || report.CA != f.config.TrustPEM {
		t.Fatalf("report config %+v", report)
	}
	for _, name := range []string{"etc", "var/lib/cloud"} {
		if _, err := os.Stat(filepath.Join(f.target, name)); !os.IsNotExist(err) {
			t.Errorf("%s was written on the Talos ESP: %v", name, err)
		}
	}
	var mounts []string
	for _, call := range f.runner.calls {
		if call[0] == "mount" && call[2] != "tmpfs" {
			mounts = append(mounts, strings.Join(call, " "))
		}
	}
	wantMounts := []string{
		"mount -t vfat -o umask=0077 /dev/nvme0n1p1 " + f.target,
		"mount -t vfat -o ro /dev/nvme0n1p1 " + f.esp,
	}
	if fmt.Sprint(mounts) != fmt.Sprint(wantMounts) {
		t.Fatalf("mounts %q; want %q", mounts, wantMounts)
	}
	wantCreate := fmt.Sprintf(`--create --disk /dev/nvme0n1 --part 1 --label %s --loader \EFI\boot\BOOTX64.efi`, TalosBootLabel)
	if f.runner.efiCreate != wantCreate {
		t.Fatalf("efibootmgr %q; want %q", f.runner.efiCreate, wantCreate)
	}
}

func TestInstallTalosRefusesBootstrapData(t *testing.T) {
	f := newTalosFixture(t)
	f.config.Bootstrap = sealBootstrap(t, encodePayload(t, bootstrapPayload{UserData: "#cloud-config\n{}\n"}))
	err := f.run()
	if RefusalCode(err) != CodeBootstrapNoCloudInit {
		t.Fatalf("install returned %v; want %s", err, CodeBootstrapNoCloudInit)
	}
	f.assertNoWrite()
	if _, err := os.Stat(filepath.Join(f.target, talosReportPath)); !os.IsNotExist(err) {
		t.Fatalf("the report config is on the ESP: %v", err)
	}
}

func TestInstallTalosRefusesAnESPWithNoLoader(t *testing.T) {
	f := newTalosFixture(t)
	if err := os.RemoveAll(filepath.Join(f.target, "EFI")); err != nil {
		t.Fatal(err)
	}
	if err := f.run(); RefusalCode(err) != CodeSeed {
		t.Fatalf("install returned %v; want %s", err, CodeSeed)
	}
	if _, err := os.Stat(filepath.Join(f.target, talosReportPath)); !os.IsNotExist(err) {
		t.Fatalf("the report config is on the ESP: %v", err)
	}
}

func TestInstallTalosDisarmRemovesTheReportConfig(t *testing.T) {
	f := newTalosFixture(t)
	f.runner.fail = func(call []string) bool {
		return call[0] == "efibootmgr" && len(call) > 1 && call[1] == "--create"
	}
	if err := f.run(); RefusalCode(err) != CodeBootEntry {
		t.Fatalf("install returned %v; want %s", err, CodeBootEntry)
	}
	if _, err := os.Stat(filepath.Join(f.target, talosReportPath)); !os.IsNotExist(err) {
		t.Fatalf("the report config survived the disarm: %v", err)
	}
	if !strings.Contains(f.log.String(), "removed the report token") {
		t.Fatalf("log does not record the disarm:\n%s", f.log.String())
	}
}
