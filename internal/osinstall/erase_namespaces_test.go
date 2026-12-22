package osinstall

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"math/big"
	"slices"
	"strconv"
	"testing"
	"testing/fstest"

	"go.datum.net/fleet/internal/httpsboot"
)

// TestEraseRefusesADriveWithCapacityItDoesNotReach refuses, before anything
// is written, a planned drive whose flash the erase cannot reach through its
// one namespace, and a drive whose namespaces cannot be read.
func TestEraseRefusesADriveWithCapacityItDoesNotReach(t *testing.T) {
	second := controllerDev("nvme1n1")
	for name, test := range map[string]struct {
		drive func(*fakeDrive)
		sys   func(fstest.MapFS)
		code  string
	}{
		"capacity a deleted namespace left unallocated":   {drive: func(d *fakeDrive) { d.unallocated = 1 << 30 }, code: CodeEraseUnallocated},
		"one byte unallocated":                            {drive: func(d *fakeDrive) { d.unallocated = 1 }, code: CodeEraseUnallocated},
		"a namespace allocated and detached":              {drive: func(d *fakeDrive) { d.allocated = []uint32{1, 2} }, code: CodeEraseNamespaces},
		"a namespace attached that has no block device":   {drive: func(d *fakeDrive) { d.active, d.allocated = []uint32{1, 2}, []uint32{1, 2} }, code: CodeEraseNamespaces},
		"another namespace attached in place of this one": {drive: func(d *fakeDrive) { d.active, d.allocated = []uint32{2}, []uint32{2} }, code: CodeEraseNamespaces},
		"a namespace attached on a drive without namespace management": {drive: func(d *fakeDrive) {
			d.management, d.active, d.allocated = false, []uint32{1, 2}, nil
		}, code: CodeEraseNamespaces},
		"a drive that manages namespaces and reports no capacity": {drive: func(d *fakeDrive) { d.total = 0 }, code: CodeEraseDriveUnread},
		"a controller that does not answer Identify":              {drive: func(d *fakeDrive) { d.err = errors.New("input/output error") }, code: CodeEraseDriveUnread},
		"a namespace with no readable controller":                 {sys: func(sys fstest.MapFS) { delete(sys, "sys/block/nvme1n1/device/dev") }, code: CodeEraseDriveUnread},
		"a namespace with no readable ID":                         {sys: func(sys fstest.MapFS) { delete(sys, "sys/block/nvme1n1/nsid") }, code: CodeEraseDriveUnread},
		"a namespace ID of zero": {sys: func(sys fstest.MapFS) {
			sys["sys/block/nvme1n1/nsid"] = &fstest.MapFile{Data: []byte("0\n")}
		}, code: CodeEraseDriveUnread},
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			if test.drive != nil {
				drive := healthyDrive()
				test.drive(drive)
				l.host.drives = map[string]*fakeDrive{second: drive}
			}
			if test.sys != nil {
				test.sys(l.sys)
			}
			if err := l.install(); RefusalCode(err) != test.code {
				t.Fatalf("refused %v; want %s", err, test.code)
			}
			if !l.untouched(l.first) || !l.untouched(l.second) {
				t.Fatal("a refused erase wrote to a disk")
			}
			if len(l.posts) != 1 || l.posts[0].State != httpsboot.InstallerFailed || l.posts[0].Code != test.code || MayHaveWritten(test.code) {
				t.Fatalf("posts %+v", l.posts)
			}
			if l.host.poweroff != 0 {
				t.Fatal("a refused erase powered the server off")
			}
		})
	}
}

// TestEraseAcceptsADriveThatIsOneNamespace erases a drive without namespace
// management, whose one namespace is the whole drive, and asks every planned
// drive's own controller.
func TestEraseAcceptsADriveThatIsOneNamespace(t *testing.T) {
	l := newEraseLab(t)
	fixed := healthyDrive()
	fixed.management, fixed.total, fixed.allocated = false, 0, nil
	l.host.drives = map[string]*fakeDrive{controllerDev("nvme1n1"): fixed}
	if err := l.install(); err != nil {
		t.Fatalf("erase: %v\n%s", err, l.log.String())
	}
	if done := l.last(); done.State != httpsboot.EraseDone || !done.Disks[0].Complete() || !done.Disks[1].Complete() {
		t.Fatalf("final post %+v", done)
	}
	for _, want := range []string{controllerDev("nvme0n1") + "/10", controllerDev("nvme1n1") + "/02"} {
		if !slices.Contains(l.host.identified, want) {
			t.Fatalf("identified %v; want %s", l.host.identified, want)
		}
	}
	if slices.Contains(l.host.identified, controllerDev("nvme1n1")+"/10") {
		t.Fatalf("asked a drive without namespace management for its allocated namespaces: %v", l.host.identified)
	}
}

// TestEraseStopsWhenANamespaceAppearsDuringTheErase fails the erase when a
// planned drive gains a namespace after the erase began, which the check
// once every disk's erase ended finds.
func TestEraseStopsWhenANamespaceAppearsDuringTheErase(t *testing.T) {
	l := newEraseLab(t)
	drive := healthyDrive()
	l.host.drives = map[string]*fakeDrive{controllerDev("nvme1n1"): drive}
	l.first.onWrite = func(offset int64) {
		if offset > 0 {
			drive.allocated = []uint32{1, 2}
		}
	}
	if err := l.install(); RefusalCode(err) != CodeEraseNamespaces {
		t.Fatalf("a namespace that appeared: %v", err)
	}
	if last := l.last(); last.State != httpsboot.InstallerFailed || last.Code != CodeEraseNamespaces {
		t.Fatalf("the erase did not fail: %+v", last)
	}
}

func TestParseControllerReadsTheWholeCapacityFields(t *testing.T) {
	page := make([]byte, identifyPageBytes)
	binary.LittleEndian.PutUint16(page[256:], oacsNamespaceManagement|1)
	binary.LittleEndian.PutUint64(page[280:], 7)
	page[295] = 1
	page[311] = 0x80
	capacity, err := parseController(page)
	if err != nil {
		t.Fatal(err)
	}
	total := new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 120), big.NewInt(7))
	unallocated := new(big.Int).Lsh(big.NewInt(1), 127)
	if !capacity.Management || capacity.Total.Cmp(total) != 0 || capacity.Unallocated.Cmp(unallocated) != 0 {
		t.Fatalf("parsed %+v", capacity)
	}
	if _, err := parseController(page[:4095]); err == nil {
		t.Fatal("a short page was parsed")
	}
}

func TestParseNamespaceListStopsAtZeroAndRefusesDisorder(t *testing.T) {
	page := make([]byte, identifyPageBytes)
	for i, id := range []uint32{1, 3, 0, 9} {
		binary.LittleEndian.PutUint32(page[4*i:], id)
	}
	if ids, err := parseNamespaceList(page); err != nil || !slices.Equal(ids, []uint32{1, 3}) {
		t.Fatalf("parsed %v, %v", ids, err)
	}
	full := make([]byte, identifyPageBytes)
	for i := range 1024 {
		binary.LittleEndian.PutUint32(full[4*i:], uint32(i+1))
	}
	if ids, err := parseNamespaceList(full); err != nil || len(ids) != 1024 {
		t.Fatalf("a full list parsed to %d IDs, %v", len(ids), err)
	}
	binary.LittleEndian.PutUint32(page[4:], 1)
	if _, err := parseNamespaceList(page); err == nil {
		t.Fatal("a list out of order was parsed")
	}
}

// multipath makes nvme1n1 a native multipath namespace: its device is the
// subsystem, which has no dev file, and it is reached through one path per
// controller.
func multipath(sys fstest.MapFS, controllers ...string) {
	delete(sys, "sys/block/nvme1n1/device/dev")
	for i, controller := range controllers {
		path := "nvme1c" + strconv.Itoa(i) + "n1"
		sys["sys/block/nvme1n1/multipath/"+path] = &fstest.MapFile{Mode: fs.ModeSymlink}
		sys["sys/block/"+path+"/device/dev"] = &fstest.MapFile{Data: []byte(controller + "\n")}
	}
}

// TestEraseAsksEveryControllerOfAMultipathNamespace erases a namespace
// reached through two controllers only when both show it alone, and
// refuses it when either shows more or cannot be found.
func TestEraseAsksEveryControllerOfAMultipathNamespace(t *testing.T) {
	const first, second = "238:7", "238:8"
	t.Run("both controllers show only the namespace", func(t *testing.T) {
		l := newEraseLab(t)
		multipath(l.sys, first, second)
		if err := l.install(); err != nil {
			t.Fatalf("erase: %v\n%s", err, l.log.String())
		}
		for _, want := range []string{first + "/10", second + "/10"} {
			if !slices.Contains(l.host.identified, want) {
				t.Fatalf("identified %v; want %s", l.host.identified, want)
			}
		}
	})
	for name, test := range map[string]struct {
		setup func(*eraseLab)
		code  string
	}{
		"the second controller has another namespace attached": {func(l *eraseLab) {
			multipath(l.sys, first, second)
			drive := healthyDrive()
			drive.active, drive.allocated = []uint32{1, 2}, []uint32{1, 2}
			l.host.drives = map[string]*fakeDrive{second: drive}
		}, CodeEraseNamespaces},
		"no path names a controller": {func(l *eraseLab) {
			multipath(l.sys)
		}, CodeEraseDriveUnread},
		"a path whose controller cannot be read": {func(l *eraseLab) {
			multipath(l.sys, first)
			delete(l.sys, "sys/block/nvme1c0n1/device/dev")
		}, CodeEraseDriveUnread},
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			test.setup(l)
			if err := l.install(); RefusalCode(err) != test.code {
				t.Fatalf("refused %v; want %s", err, test.code)
			}
			if !l.untouched(l.first) || !l.untouched(l.second) {
				t.Fatal("a refused erase wrote to a disk")
			}
		})
	}
}
