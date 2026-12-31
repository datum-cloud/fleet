package osinstall

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	debianEntry = "Fleet Debian 12\tHD(15,GPT," + espGUID + ",0x800,0x800)/File(\\EFI\\debian\\shimx64.efi)"
	talosEntry  = "Fleet Talos\tPciRoot(0x0)/Pci(0x1,0x1)/NVMe(0x1,00-00-00-00-00-00-00-00)/HD(1,GPT," + espGUID + ",0x800,0x800)/File(\\EFI\\BOOT\\BOOTX64.EFI)"
)

// foreignEntries are entries no wipe or install may delete, though some
// look like Fleet's.
func foreignEntries() map[string]string {
	return map[string]string{
		"0010": "ubuntu\tHD(1,GPT," + espGUID + ",0x800,0x800)/File(\\EFI\\ubuntu\\shimx64.efi)",
		"0011": "Fleet Debian 12 rescue\tHD(1,GPT," + espGUID + ",0x800,0x800)/File(\\EFI\\rescue\\shimx64.efi)",
		"0012": "fleet talos\tHD(1,GPT," + espGUID + ",0x800,0x800)/File(\\EFI\\BOOT\\BOOTX64.EFI)",
		"0013": "Fleet Talos\tPciRoot(0x0)/Pci(0x1,0x0)/MAC(aabbccddee01,1)/IPv4(0.0.0.0,0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()",
		"0014": "Fleet Talos\tPciRoot(0x0)/MAC(020000000001,1)/Uri(http://boot.example/HD(1))",
	}
}

func entries(old map[string]string) map[string]string {
	all := foreignEntries()
	maps.Copy(all, old)
	return all
}

// nvram is what the erase changed in the firmware's boot variables.
func (l *eraseLab) nvram() []string {
	return slices.DeleteFunc(l.runner.wrote(), func(call string) bool { return !strings.HasPrefix(call, "efibootmgr") })
}

func TestAnEraseDeletesOnlyTheEntriesFleetsInstallsLeft(t *testing.T) {
	debian, talos := httpsboot.BootEntry{Number: "0004", Label: "Fleet Debian 12"}, httpsboot.BootEntry{Number: "000A", Label: "Fleet Talos"}
	for name, test := range map[string]struct {
		old  map[string]string
		next string
		keep string
		fail string
		want httpsboot.BootEntries
		runs []string
	}{
		"none": {want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean}},
		"both families, one of them next": {old: map[string]string{"0004": debianEntry, "000A": talosEntry}, next: "000A",
			want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean, Deleted: []httpsboot.BootEntry{debian, talos}, BootNext: httpsboot.BootNextCleared},
			runs: []string{"efibootmgr --bootnum 0004 --delete-bootnum", "efibootmgr --bootnum 000A --delete-bootnum", "efibootmgr --delete-bootnext"}},
		"a boot setting that names another entry": {old: map[string]string{"0004": debianEntry}, next: "0010",
			want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean, Deleted: []httpsboot.BootEntry{debian}}, runs: []string{"efibootmgr --bootnum 0004 --delete-bootnum"}},
		"one the firmware keeps, which is next": {old: map[string]string{"0004": debianEntry, "000A": talosEntry}, next: "000A", keep: "000A",
			want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesIncomplete, Deleted: []httpsboot.BootEntry{debian}, Left: []httpsboot.BootEntry{talos}},
			runs: []string{"efibootmgr --bootnum 0004 --delete-bootnum", "efibootmgr --bootnum 000A --delete-bootnum"}},
		"one whose deletion fails": {old: map[string]string{"0004": debianEntry, "000A": talosEntry}, fail: "efibootmgr --bootnum 0004",
			want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesIncomplete, Deleted: []httpsboot.BootEntry{talos}, Left: []httpsboot.BootEntry{debian}},
			runs: []string{"efibootmgr --bootnum 0004 --delete-bootnum", "efibootmgr --bootnum 000A --delete-bootnum"}},
		"a boot setting that stays": {old: map[string]string{"0004": debianEntry}, next: "0004", fail: "efibootmgr --delete-bootnext",
			want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesIncomplete, Deleted: []httpsboot.BootEntry{debian}, BootNext: httpsboot.BootNextLeft},
			runs: []string{"efibootmgr --bootnum 0004 --delete-bootnum", "efibootmgr --delete-bootnext"}},
		"unreadable": {old: map[string]string{"0004": debianEntry}, fail: "efibootmgr -v", want: httpsboot.BootEntries{Outcome: httpsboot.BootEntriesUnknown}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			l.runner.efiOld, l.runner.efiOldNext, l.runner.efiKeep = entries(test.old), test.next, map[string]bool{test.keep: true}
			l.runner.fail = func(call []string) bool {
				return test.fail != "" && strings.HasPrefix(strings.Join(call, " "), test.fail)
			}
			if err := l.install(); err != nil {
				t.Fatalf("the verified erase failed: %v\n%s", err, l.log.String())
			}
			done := l.last()
			if done.State != httpsboot.EraseDone || done.BootEntries == nil || !done.BootEntries.Equal(test.want) {
				t.Fatalf("posted %+v, want %+v\n%s", done.BootEntries, test.want, l.log.String())
			}
			if runs := l.nvram(); !slices.Equal(runs, test.runs) {
				t.Fatalf("ran %q, want %q", runs, test.runs)
			}
			for number := range foreignEntries() {
				if _, there := l.runner.efiOld[number]; !there {
					t.Errorf("the entry Boot%s, which is not Fleet's, was deleted", number)
				}
			}
			if l.host.poweroff != 1 {
				t.Fatalf("powered off %d times", l.host.poweroff)
			}
		})
	}
}

// The entries are deleted only once every disk is erased, read back and found
// unchanged.
func TestAnEraseThatIsNotVerifiedKeepsTheBootEntries(t *testing.T) {
	for name, setup := range map[string]func(*eraseLab){
		"a disk that does not read back": func(l *eraseLab) { l.second.tamperAt = eraseDiskBytes / 2 },
		"disks that changed": func(l *eraseLab) {
			l.second.onReread = func() { nvme(l.sys, "nvme2n1", "S5XXNA0R777777", eraseDiskBytes/512, 512) }
		},
		"an erase that was never authorized": func(l *eraseLab) { l.readyFor = 1 << 20 },
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			l.runner.efiOld = entries(map[string]string{"0004": debianEntry})
			setup(l)
			if err := l.install(); err == nil {
				t.Fatal("the erase succeeded")
			}
			if runs := l.nvram(); len(runs) != 0 || l.last().BootEntries != nil {
				t.Fatalf("ran %q and posted %+v", runs, l.last().BootEntries)
			}
		})
	}
}

func complete(post httpsboot.ErasePost) bool {
	return len(post.Disks) != 0 && !slices.ContainsFunc(post.Disks, func(d httpsboot.ErasedDisk) bool { return !d.Complete() })
}

func TestTheEndpointSaysTheEraseHoldsTheServerBeforeAnEntryIsDeleted(t *testing.T) {
	for name, test := range map[string]struct {
		refused int
		code    int
		deletes bool
		fails   bool
	}{
		"it answers":                 {0, 0, true, false},
		"it answers the last try":    {bootEntriesPosts - 1, http.StatusServiceUnavailable, true, false},
		"it does not answer":         {bootEntriesPosts, http.StatusServiceUnavailable, false, false},
		"another operation holds it": {1 << 20, http.StatusConflict, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			l.runner.efiOld = entries(map[string]string{"0004": debianEntry})
			refused := 0
			l.answer = func(post httpsboot.ErasePost) int {
				if complete(post) && refused < test.refused {
					if refused++; len(l.nvram()) != 0 {
						t.Error("an entry was deleted before the endpoint answered")
					}
					return test.code
				}
				return 0
			}
			err := l.install()
			if (err != nil) != test.fails || (len(l.nvram()) != 0) != test.deletes {
				t.Fatalf("the erase ended %v and ran %q", err, l.nvram())
			}
			want := httpsboot.BootEntriesUnknown
			if test.deletes {
				want = httpsboot.BootEntriesClean
			}
			if !test.fails && l.last().BootEntries.Outcome != want {
				t.Fatalf("posted %+v", l.last().BootEntries)
			}
		})
	}
}

// An endpoint process from before the boot entries answers the post that
// names them 400. The erase is then posted without them, so it still counts.
func TestAnEraseIsPostedWithoutItsBootEntriesToAnOlderEndpoint(t *testing.T) {
	l := newEraseLab(t)
	l.runner.efiOld = entries(map[string]string{"0004": debianEntry})
	l.answer = func(post httpsboot.ErasePost) int {
		if post.BootEntries != nil {
			return http.StatusBadRequest
		}
		return 0
	}
	if err := l.install(); err != nil {
		t.Fatalf("the verified erase failed: %v\n%s", err, l.log.String())
	}
	posts := l.posts[len(l.posts)-2:]
	if posts[0].BootEntries == nil || posts[1].BootEntries != nil || posts[0].State != httpsboot.EraseDone || posts[1].State != httpsboot.EraseDone || !complete(posts[1]) {
		t.Fatalf("posted %+v", posts)
	}
	if l.host.poweroff != 1 {
		t.Fatal("the server was left on")
	}
}

// A firmware that never answers must not keep a verified erase from being
// reported.
func TestAnEraseDoesNotWaitForAFirmwareThatHangs(t *testing.T) {
	l := newEraseLab(t)
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	l.runner.fail = func(call []string) bool {
		if call[0] == "efibootmgr" {
			<-hang
		}
		return false
	}
	in := l.installer()
	in.Now, in.BootEntriesWithin = l.now, 20*time.Millisecond
	ended := make(chan error, 1)
	go func() { ended <- in.Install(t.Context(), l.cmdline()) }()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("the verified erase failed: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the erase waits for the firmware")
	}
	if done := l.last(); done.State != httpsboot.EraseDone || done.BootEntries == nil || done.BootEntries.Outcome != httpsboot.BootEntriesUnknown {
		t.Fatalf("posted %+v", done)
	}
}

// A server lists more entries than the record holds: all are deleted, and the
// rest are counted.
func TestAnEraseCountsTheEntriesPastItsList(t *testing.T) {
	l := newEraseLab(t)
	old := map[string]string{}
	for n := range httpsboot.MaxBootEntries + 3 {
		old["0A"+string("0123456789ABCDEF"[n/16])+string("0123456789ABCDEF"[n%16])] = debianEntry
	}
	l.runner.efiOld = entries(old)
	if err := l.install(); err != nil {
		t.Fatal(err)
	}
	if got := l.last().BootEntries; got.Outcome != httpsboot.BootEntriesClean || len(got.Deleted) != httpsboot.MaxBootEntries || got.DeletedMore != 3 || len(l.runner.efiOld) != len(foreignEntries()) {
		t.Fatalf("posted %+v, and %d entries are left", got, len(l.runner.efiOld))
	}
}

// The staff disk wipe leaves the install target alone, so its entry still
// starts the installed OS.
func TestADiskWipeKeepsTheBootEntries(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	f.wipeConfig(otherSerial)
	f.runner.efiOld = entries(map[string]string{"0004": debianEntry})
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.runner.wrote() {
		if strings.HasPrefix(call, "efibootmgr") {
			t.Fatalf("the disk wipe ran %q", call)
		}
	}
}
