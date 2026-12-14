package osinstall

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"go.datum.net/fleet/internal/httpsboot"
)

const realBytes = 8 << 20

type realImage struct {
	name string
	kind string
	uuid string
	data []byte
}

func loadReal(t *testing.T, name string) realImage {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "stale", name+".img.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != realBytes {
		t.Fatalf("%s is %d bytes; want %d", name, len(data), realBytes)
	}
	image := realImage{name: name, data: data}
	md, err := parseMD(int64(len(data)), readerOf(data))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if md != nil {
		image.kind, image.uuid = typeMD, md.uuid
		return image
	}
	pv, err := parseLVM(data[:8192], readerOf(data))
	if err != nil || pv == nil {
		t.Fatalf("%s holds no md superblock or LVM label: %v", name, err)
	}
	image.kind, image.uuid = typeLVM, dashedPV(pv.id)
	return image
}

func (f *fixture) realPartitions(images ...realImage) []string {
	var names []string
	for i, image := range images {
		names = append(names, f.partitionAt(3+i, staleStart+i*(realBytes/sectorBytes), image.kind, image.uuid, image.data))
	}
	f.seedTarget(names...)
	return names
}

func (f *fixture) assertNoMemberLeft(names ...string) {
	f.t.Helper()
	for _, name := range names {
		start, err := readInt(f.sys, "sys/block/nvme0n1/"+name+"/start")
		if err != nil {
			f.t.Fatal(err)
		}
		region := f.host.target.data[start*sectorBytes : start*sectorBytes+realBytes]
		if md, err := parseMD(int64(len(region)), readerOf(region)); err != nil || md != nil {
			f.t.Errorf("%s still reads as an md member: %+v, %v", name, md, err)
		}
		if pv, err := parseLVM(region[:8192], readerOf(region)); err != nil || pv != nil {
			f.t.Errorf("%s still reads as an LVM physical volume: %+v, %v", name, pv, err)
		}
	}
}

func realLoad(t *testing.T, names ...string) []realImage {
	var images []realImage
	for _, name := range names {
		images = append(images, loadReal(t, name))
	}
	return images
}

func TestRealToolLayoutsWhollyOnTheTargetAreOverwritten(t *testing.T) {
	cases := []struct {
		name   string
		images []string
		volume string
	}{
		{"a volume group over two physical volumes with two metadata copies each", []string{"lvm-vg-a", "lvm-vg-b"}, "vg0"},
		{"a volume group with a metadataignore physical volume", []string{"lvm-ignored-a", "lvm-ignored-b"}, "vg1"},
		{"an md 0.90 mirror", []string{"md-090-a", "md-090-b"}, ""},
		{"an md 1.0 mirror", []string{"md-10-a", "md-10-b"}, ""},
		{"an md 1.1 mirror", []string{"md-11-a", "md-11-b"}, ""},
		{"an md 1.2 mirror", []string{"md-12-a", "md-12-b"}, ""},
		{"a volume group on an md 1.2 mirror", []string{"md-lvm-a", "md-lvm-b"}, ""},
		{"a rebuilt mirror's current members", []string{"md-generation-a", "md-generation-c"}, ""},
		{"a rebuilt mirror with its removed member", []string{"md-generation-a", "md-generation-b", "md-generation-c"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			images := realLoad(t, c.images...)
			names := f.realPartitions(images...)
			if err := f.run(); err != nil {
				t.Fatalf("install: %v\n%s", err, f.log.String())
			}
			var want []httpsboot.OverwrittenMember
			for i, image := range images {
				want = append(want, httpsboot.OverwrittenMember{Device: names[i], Type: image.kind, UUID: image.uuid, Volume: c.volume})
			}
			f.assertWrittenWith(want)
			f.assertNoMemberLeft(names...)
		})
	}
}

func TestRealToolLayoutsReachingAnotherDiskAreRefused(t *testing.T) {
	cases := []struct {
		name   string
		target []string
		other  string
		names  []string
	}{
		{"a volume group with a physical volume on the other disk", []string{"lvm-vg-a"}, "lvm-vg-b", []string{"nvme1n1p2", otherSerial, "volume group vg0"}},
		{"a metadataignore physical volume whose volume group's metadata is on the other disk", []string{"lvm-ignored-b"}, "lvm-ignored-a", []string{"nvme1n1p2", otherSerial, "volume group vg1"}},
		{"an md 0.90 mirror", []string{"md-090-a"}, "md-090-b", []string{"nvme1n1p2", otherSerial, "md array"}},
		{"an md 1.0 mirror", []string{"md-10-a"}, "md-10-b", []string{"nvme1n1p2", otherSerial, "md array"}},
		{"an md 1.1 mirror", []string{"md-11-a"}, "md-11-b", []string{"nvme1n1p2", otherSerial, "md array"}},
		{"an md 1.2 mirror", []string{"md-12-a"}, "md-12-b", []string{"nvme1n1p2", otherSerial, "md array"}},
		{"a volume group spanning an md 1.2 mirror and the other disk", []string{"md-lvm-span-a", "md-lvm-span-b"}, "md-lvm-span-other", []string{"nvme1n1p2", otherSerial, "volume group vg3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			names := f.realPartitions(realLoad(t, c.target...)...)
			f.host.target.data = make([]byte, diskBytes)
			f.otherPartition(loadReal(t, c.other).data)
			err := f.run()
			f.assertFailed(err, CodeDiskMember)
			f.assertNoWrite()
			f.assertNoDownload()
			for _, want := range c.names {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%v does not name %q", err, want)
				}
			}
			if conflict := f.statuses[1].Conflict; conflict.Target != names[0] || conflict.Device != "nvme1n1p2" || conflict.Serial != otherSerial {
				t.Errorf("conflict %+v does not name %s and the other disk", conflict, names[0])
			}
		})
	}
}

func TestRealToolLayoutsMissingAMemberAreRefused(t *testing.T) {
	cases := []struct {
		name   string
		target []string
		want   string
	}{
		{"a metadataignore physical volume alone", []string{"lvm-ignored-b"}, "its volume group's metadata is on no other disk"},
		{"one physical volume of two", []string{"lvm-vg-a"}, "volume group vg0, and physical volume"},
		{"one half of an md 1.2 mirror", []string{"md-12-a"}, "1 of its 2 members are on the target"},
		{"a rebuilt mirror's removed member beside its surviving one", []string{"md-generation-a", "md-generation-b"}, "only 1 of its 2 members on the target are from its newest generation"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.realPartitions(realLoad(t, c.target...)...)
			f.host.target.data = make([]byte, diskBytes)
			err := f.run()
			f.assertFailed(err, CodeDiskMember)
			f.assertNoWrite()
			f.assertNoDownload()
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v does not say %q", err, c.want)
			}
		})
	}
}

func TestRealToolFixturesKeepTheirLayouts(t *testing.T) {
	for _, name := range []string{"md-090-a", "md-10-a", "md-11-a", "md-12-a", "md-lvm-a"} {
		image := loadReal(t, name)
		md, _ := parseMD(realBytes, readerOf(image.data))
		want := map[string]int64{"md-090-a": realBytes - 64<<10, "md-10-a": (realBytes - 8192) &^ 4095, "md-11-a": 0, "md-12-a": 4096, "md-lvm-a": 4096}[name]
		if md.offset != want || md.raidDisks != 2 || md.role != 0 {
			t.Errorf("%s: superblock %+v; want a member of 2 with role 0 at %d", name, md, want)
		}
	}
	found, err := traceDevice(fstestDevice("md-lvm-a", loadReal(t, "md-lvm-a").data), "md-lvm-a")
	if err != nil || found.lvm == nil || found.lvm.base != found.md.data || len(found.lvm.vgs) != 1 || found.lvm.vgs[0].name != "vg2" {
		t.Fatalf("md-lvm-a traces as %+v, %v; want a vg2 physical volume inside the array", found.lvm, err)
	}
	ignored := loadReal(t, "lvm-ignored-b")
	pv, err := parseLVM(ignored.data[:8192], readerOf(ignored.data))
	if err != nil || pv.mdas == 0 || len(pv.vgs) != 0 || pv.orphaned != 0 {
		t.Fatalf("lvm-ignored-b parses as %+v, %v; want only ignored metadata areas", pv, err)
	}
	copies := loadReal(t, "lvm-vg-a")
	pv, err = parseLVM(copies.data[:8192], readerOf(copies.data))
	if err != nil || pv.mdas != 2 || len(pv.vgs) != 2 {
		t.Fatalf("lvm-vg-a parses as %+v, %v; want two metadata copies naming its volume group", pv, err)
	}
	a, b := loadReal(t, "md-generation-a"), loadReal(t, "md-generation-b")
	ma, _ := parseMD(realBytes, readerOf(a.data))
	mb, _ := parseMD(realBytes, readerOf(b.data))
	if mb.events >= ma.events || ma.role == mb.role {
		t.Fatalf("md-generation: a %+v, b %+v; want b an older generation in the other role", ma, mb)
	}
	if bytes.Equal(a.data, b.data) {
		t.Fatal("md-generation-a and md-generation-b are identical")
	}
}

func fstestDevice(name string, data []byte) fstest.MapFS {
	return fstest.MapFS{"dev/" + name: {Data: data}}
}
