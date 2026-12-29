package osinstall

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// TestARunningInstallPostsStartedEveryBeat slows the image write and the
// first-boot data, and checks that the installer posts started again while
// it writes the image, started with the boot-data code once it writes the
// first-boot data, and nothing after its final written.
func TestARunningInstallPostsStartedEveryBeat(t *testing.T) {
	f := newFixture(t)
	slowed := false
	f.host.beforeOpen = func(string) {
		if !slowed {
			slowed = true
			time.Sleep(150 * time.Millisecond)
		}
	}
	seeded := false
	f.runner.fail = func(call []string) bool {
		// The root's mount, which seeds the first-boot data.
		if !seeded && len(call) > 0 && call[0] == "mount" && slices.Contains(call, f.target) {
			seeded = true
			time.Sleep(150 * time.Millisecond)
		}
		return false
	}
	installer := f.installer()
	installer.StartedEvery = 20 * time.Millisecond
	if err := installer.Install(context.Background(), f.cmdline()); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	f.mu.Lock()
	statuses := append([]httpsboot.InstallerStatus(nil), f.statuses...)
	f.mu.Unlock()
	var plain, bootData int
	for index, status := range statuses {
		switch {
		case index == len(statuses)-1:
			if status.State != httpsboot.InstallerWritten {
				t.Fatalf("the last status is %+v, want written", status)
			}
		case status.State == httpsboot.InstallerStarted && status.Code == "":
			if bootData > 0 {
				t.Fatalf("a plain started followed the boot-data code: %+v", statuses)
			}
			plain++
		case status.State == httpsboot.InstallerStarted && status.Code == httpsboot.InstallerCodeBootData:
			bootData++
		default:
			t.Fatalf("status %d = %+v", index, status)
		}
	}
	if plain < 2 || bootData < 1 {
		t.Fatalf("statuses = %+v, want started repeated while the image is written and the boot-data code after", statuses)
	}
}
