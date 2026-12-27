package redfishwork

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/systemreads"
)

// takenOver is a release wipe, at its production intervals, whose site process
// was lost once the erase reached a state, and whose BMC does not answer the
// next one for away, or never when away is 0. With the installer ready, the
// lost process was following a BMC erase.
type takenOver struct {
	*releaseTest
	raid   *raidLab
	began  time.Time
	outage *bmcOutage
	resets []string
}

func takeOver(t *testing.T, state string, away time.Duration, hidden, systemOnly bool) *takenOver {
	t.Helper()
	o := &takenOver{releaseTest: timedReleaseTest(t)}
	if hidden {
		spec := o.spec
		spec.Drives = append(slices.Clone(spec.Drives), bmcSpec().Drives[4:]...)
		o.assign(spec)
		o.work.Snapshot.Extra[custody.SnapshotWipeBMCErase] = custody.WipeBMCEraseAccepted
		o.raid = newRaidLab(o.releaseTest)
	}
	memory := systemreads.Serve(t, o.bmc.lab.server, systemPath)
	access := o.runner.Access.(site.RedfishAccess)
	access.Dial = memory.Dial
	o.runner.Access, o.runner.Poll = access, 0
	if state == httpsboot.EraseReady {
		// The BMC erases a drive while the installer waits.
		o.eraser.poll = time.Second
		o.stopInTask(t, o.raid)
		o.restart()
	} else {
		o.stopAt(t, func(s *httpsboot.EraseStatus) bool { return s.State == state })
	}
	o.runner.ResumeRetry = 0
	if status, _ := o.endpoint.window(o.bmc.key); status.Closed {
		t.Fatal("the lost site process closed the erase window")
	}
	if state == httpsboot.EraseDone {
		// The server turns itself off after its last report.
		time.Sleep(time.Second)
	}
	_, o.resets = o.bmc.counts()
	o.began = time.Now()
	o.outage = &bmcOutage{starts: func() bool { return true }, over: func(began time.Time) bool { return away > 0 && time.Since(began) >= away }}
	if systemOnly {
		o.outage.status = http.StatusInternalServerError
	}
	extra := o.bmc.extra
	o.bmc.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if (!systemOnly || strings.HasPrefix(r.URL.Path, systemPath)) && o.outage.serve(w, r) {
			return true
		}
		return extra != nil && extra(w, r)
	}
	return o
}

// end lets the installer that still runs stop, for the bubble to end.
func (o *takenOver) end() {
	o.bmc.powerOff()
	time.Sleep(eraseTakes)
}

// takesOver runs the next site process to its result.
func (o *takenOver) takesOver(t *testing.T) custody.SiteResult {
	t.Helper()
	result, err := o.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A wipe taken over from a lost site process gives up on a BMC that does not
// answer, days before its deadline. It sends the server nothing, closes the
// erase window, proves nothing, and says that staff can reset the BMC.
func TestATakenOverReleaseWipeGivesUpOnASilentBMC(t *testing.T) {
	for name, tc := range map[string]struct {
		state              string
		hidden, systemOnly bool
		says               string
	}{
		"installer erases":          {httpsboot.EraseRunning, false, false, "the server's BMC does not answer this one"},
		"installer finished":        {httpsboot.EraseDone, false, false, "the server's BMC does not answer this one"},
		"only its System is silent": {httpsboot.EraseRunning, false, true, "the server's BMC answers this one, but not for its System"},
		"the BMC erases":            {httpsboot.EraseReady, true, false, "it may still be erasing a drive, which a reset can cut off"},
		"after the BMC erases":      {httpsboot.EraseRunning, true, true, "it may still be erasing a drive, which a reset can cut off"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := takeOver(t, tc.state, 0, tc.hidden, tc.systemOnly)
				defer o.end()
				power := o.bmc.power()
				var posts []string
				if tc.hidden {
					posts, _ = o.raid.sent()
				}
				result := o.takesOver(t)
				held, left := time.Since(o.began), time.Until(o.work.Deadline)
				if held < custody.DefaultDiscoveryMaxAge || held > takeoverBMCWait+5*time.Minute || left <= 0 || tc.state != httpsboot.EraseDone && left < 24*time.Hour {
					t.Fatalf("it ended after %s, %s before its deadline: %s", held, left, result.Message)
				}
				o.requireHeld(t, result, tc.says)
				if result.Reason != site.ReasonStep || !strings.Contains(result.Message, "staff can reset the BMC now") || !strings.Contains(result.Message, "closed the erase window") ||
					strings.Contains(result.Message, "erasing a drive") != tc.hidden {
					t.Fatalf("result %+v", result)
				}
				if status, _ := o.endpoint.window(o.bmc.key); !status.Closed {
					t.Fatal("the erase window is still open")
				}
				_, resets := o.bmc.counts()
				if _, sends := o.outage.counts(); sends != 0 || !slices.Equal(resets, o.resets) || o.bmc.power() != power {
					t.Fatalf("%d commands, resets %v after %v, power %s after %s", sends, resets, o.resets, o.bmc.power(), power)
				}
				if tc.hidden {
					if again, _ := o.raid.sent(); !slices.Equal(again, posts) {
						t.Fatalf("SecureErase sent to %v after %v", again, posts)
					}
				}
			})
		})
	}
}

// An outage that ends in time costs a taken-over wipe nothing.
func TestATakenOverReleaseWipeOutlastsABMCOutage(t *testing.T) {
	for name, state := range map[string]string{"installer erases": httpsboot.EraseRunning, "installer finished": httpsboot.EraseDone} {
		for _, away := range []time.Duration{25 * time.Minute, custody.DefaultDiscoveryMaxAge - time.Minute} {
			t.Run(name+", away for "+away.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					o := takeOver(t, state, away, false, false)
					defer o.end()
					o.requireProven(t, o.takesOver(t))
				})
			})
		}
	}
}

// The release's next wipe is admitted only on a recent discovery read. By the
// time a taken-over wipe gives up, every read from before is older than that.
func TestATakenOverReleaseWipeOutwaitsDiscovery(t *testing.T) {
	var kind site.Resumer = HTTPSDeviceWipe{}
	if kind.ResumeWithin() <= custody.DefaultDiscoveryMaxAge {
		t.Fatalf("it gives up after %s", kind.ResumeWithin())
	}
}
