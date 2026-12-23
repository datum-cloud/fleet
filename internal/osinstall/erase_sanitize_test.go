package osinstall

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
)

// blockEraseLab plans an overwrite of the first disk and a block erase of
// the second, and returns the second disk's drive.
func blockEraseLab(t *testing.T) (*eraseLab, *fakeDrive) {
	t.Helper()
	l := newEraseLab(t)
	l.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes}, httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: eraseDiskBytes, Method: httpsboot.EraseBlockErase})
	drive := l.host.drive(controllerDev("nvme1n1"))
	drive.target = l.second
	return l, drive
}

func TestBlockEraseHasTheDriveEraseItselfAndReadsItBack(t *testing.T) {
	for name, test := range map[string]struct {
		dlfeat byte
		value  byte
	}{
		"a drive whose erased blocks read as zeros": {1, 0x00},
		"a drive whose erased blocks read as ones":  {2, 0xFF},
	} {
		t.Run(name, func(t *testing.T) {
			l, drive := blockEraseLab(t)
			drive.dlfeat = test.dlfeat
			if err := l.install(); err != nil {
				t.Fatalf("erase: %v\n%s", err, l.log.String())
			}
			if !bytes.Equal(l.second.data, bytes.Repeat([]byte{test.value}, len(l.second.data))) {
				t.Fatal("the block erased disk does not hold the erased value")
			}
			if l.second.writes != 0 {
				t.Fatalf("the installer wrote %d times to the block erased disk", l.second.writes)
			}
			if want := []string{controllerDev("nvme1n1") + "/sanitize/2"}; !slices.Equal(l.host.admin, want) {
				t.Fatalf("sanitize commands %v; want %v", l.host.admin, want)
			}
			if bytes.Contains(l.first.data, []byte("customer")) || l.first.writes == 0 {
				t.Fatal("the overwritten disk still holds the customer's data")
			}
			done := l.last()
			if done.State != httpsboot.EraseDone || !done.Disks[0].Complete() || !done.Disks[1].Complete() {
				t.Fatalf("final post %+v", done)
			}
			for _, post := range l.posts {
				if len(post.Disks) != 2 || post.Disks[0].Method != httpsboot.EraseOverwrite || post.Disks[1].Method != httpsboot.EraseBlockErase {
					t.Fatalf("a post does not say how each disk is erased: %+v", post)
				}
			}
			if l.host.poweroff != 1 {
				t.Fatalf("powered off %d times", l.host.poweroff)
			}
		})
	}
}

func TestBlockEraseRefusesADriveItCannotProveBeforeAnythingIsSent(t *testing.T) {
	for name, test := range map[string]struct {
		drive func(*fakeDrive)
		code  string
	}{
		"a controller without block erase":                   {func(d *fakeDrive) { d.noBlockErase = true }, CodeSanitizeUnsupported},
		"a namespace that does not say what erased reads as": {func(d *fakeDrive) { d.dlfeat = 0 }, CodeSanitizeUnverifiable},
		"a namespace whose erased reads are unspecified":     {func(d *fakeDrive) { d.dlfeat = 3 }, CodeSanitizeUnverifiable},
	} {
		t.Run(name, func(t *testing.T) {
			l, drive := blockEraseLab(t)
			test.drive(drive)
			if err := l.install(); RefusalCode(err) != test.code {
				t.Fatalf("refused %v; want %s", err, test.code)
			}
			if !l.untouched(l.first) || !l.untouched(l.second) || len(l.host.admin) != 0 {
				t.Fatalf("a refused erase changed something: sanitize commands %v", l.host.admin)
			}
			if len(l.posts) != 1 || l.posts[0].State != httpsboot.InstallerFailed || l.posts[0].Code != test.code || MayHaveWritten(test.code) {
				t.Fatalf("posts %+v", l.posts)
			}
		})
	}
}

func TestBlockEraseRefusesADiskSomethingElseHoldsBeforeTheDriveIsSentAnything(t *testing.T) {
	l, _ := blockEraseLab(t)
	// The installer opens and closes each disk when it plans the erase and
	// again once authorized, before every disk's erase begins, so the third
	// open of the block erased disk is the block erase's own. Something
	// takes the disk just before it.
	opens := 0
	l.host.beforeOpen = func(opened string) {
		if opened != "/dev/nvme1n1" {
			return
		}
		opens++
		l.host.openErr = nil
		if opens == 3 {
			l.host.openErr = errors.New("device or resource busy")
		}
	}
	if err := l.install(); RefusalCode(err) != CodeDiskInUse {
		t.Fatalf("refused %v; want %s", err, CodeDiskInUse)
	}
	if len(l.host.admin) != 0 || !l.untouched(l.second) {
		t.Fatalf("a held disk was sent sanitize commands %v", l.host.admin)
	}
	if MayHaveWritten(CodeDiskInUse) {
		t.Fatalf("%s says a disk may have been written", CodeDiskInUse)
	}
}

func TestBlockEraseThatDoesNotFinishLeavesTheDiskUnproven(t *testing.T) {
	for name, test := range map[string]struct {
		drive func(*fakeDrive)
		code  string
	}{
		"a sanitize the drive fails":                  {func(d *fakeDrive) { d.failSanitize = true }, CodeSanitizeFailed},
		"a sanitize the drive refuses":                {func(d *fakeDrive) { d.sanitizeErr = &NVMeStatusError{Status: 0x2} }, CodeSanitizeFailed},
		"a sanitize that cannot be started":           {func(d *fakeDrive) { d.sanitizeErr = errors.New("input/output error") }, CodeSanitizeFailed},
		"a drive that reports done and kept the data": {func(d *fakeDrive) { d.keepData = true }, CodeEraseReadback},
	} {
		t.Run(name, func(t *testing.T) {
			l, drive := blockEraseLab(t)
			test.drive(drive)
			if err := l.install(); RefusalCode(err) != test.code || !MayHaveWritten(test.code) {
				t.Fatalf("erase: %v; want %s", err, test.code)
			}
			// The overwrite of the other disk runs at the same time and
			// stops with the failure, wherever it had come to.
			last := l.last()
			if last.State != httpsboot.InstallerFailed || last.Code != test.code || last.Disks[1].Complete() {
				t.Fatalf("last post %+v", last)
			}
			if l.host.poweroff != 0 {
				t.Fatal("a failed erase powered the server off")
			}
		})
	}
}

// TestBlockEraseWaitsOutASanitizeThatStillRuns finds a sanitize an earlier
// start left running, waits for it to end, and then runs its own, so the
// proof never rests on a sanitize this erase did not start.
func TestBlockEraseWaitsOutASanitizeThatStillRuns(t *testing.T) {
	l, drive := blockEraseLab(t)
	drive.log, drive.runFor = sanitizeStatus{State: sanitizeRunning, Action: sanitizeBlockErase}, 4
	if err := l.install(); err != nil {
		t.Fatalf("erase after an earlier sanitize: %v\n%s", err, l.log.String())
	}
	if drive.sanitized != 1 || len(l.host.admin) != 1 || !l.last().Disks[1].Complete() {
		t.Fatalf("sent %d sanitize commands; final post %+v", drive.sanitized, l.last())
	}
}

func TestEraseDisksRefuseAnUnknownMethod(t *testing.T) {
	disks := []httpsboot.EraseDisk{{Serial: targetSerial, SizeBytes: eraseDiskBytes, Method: "CryptographicErase"}}
	if err := httpsboot.ValidateEraseDisks(disks); err == nil {
		t.Fatal("an erase plan with an unknown method was accepted")
	}
	disks[0].Method = httpsboot.EraseBlockErase
	if err := httpsboot.ValidateEraseDisks(disks); err != nil {
		t.Fatalf("a block erase plan was refused: %v", err)
	}
}
