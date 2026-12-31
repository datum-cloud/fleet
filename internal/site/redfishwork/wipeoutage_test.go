package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// resetClock has the lab's BMC report a LastResetTime. A power on moves it,
// and so does a reset of each type in moves.
type resetClock struct {
	mu     sync.Mutex
	at     time.Time
	moves  []string
	hidden bool
}

func (c *resetClock) move() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(time.Minute)
}

func withResetClock(bmc *installLab) *resetClock {
	c := &resetClock{at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), moves: []string{"On", "ForceRestart"}}
	config := bmc.lab.server.Config
	server := config.Handler
	config.Handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		path := strings.TrimSuffix(request.URL.Path, "/")
		if request.Method == http.MethodPost && strings.HasSuffix(path, "/Actions/ComputerSystem.Reset") {
			body, _ := io.ReadAll(request.Body)
			request.Body = io.NopCloser(bytes.NewReader(body))
			var reset struct{ ResetType string }
			_ = json.Unmarshal(body, &reset)
			if slices.Contains(c.moves, reset.ResetType) {
				c.move()
			}
		}
		if request.Method != http.MethodGet || path != systemPath {
			server.ServeHTTP(w, request)
			return
		}
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		body := recorder.Body.Bytes()
		var doc map[string]any
		c.mu.Lock()
		if recorder.Code == http.StatusOK && !c.hidden && json.Unmarshal(body, &doc) == nil {
			doc["LastResetTime"] = c.at.Format(time.RFC3339)
			body, _ = json.Marshal(doc)
		}
		c.mu.Unlock()
		for name, values := range recorder.Header() {
			w.Header()[name] = values
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(body)
	})
	return c
}

// wipeOutageRun is a wipe of either kind whose BMC stops answering once the
// result is in.
type wipeOutageRun struct {
	bmc    *installLab
	clock  *resetClock
	outage *bmcOutage
	work   *site.Assignment
	runner *site.Runner
	boot   *HTTPSInstall
	// result and finalOff are the steps before and at the final power off.
	result, finalOff string
	// shownOff is true for a kind that saw the server off before result.
	shownOff bool
	run      func(*testing.T) custody.SiteResult
}

func (r *wipeOutageRun) doneAt(step string) (time.Time, bool) {
	entries, _ := r.runner.Store.Journal(device)
	for _, entry := range entries {
		if entry.Step == step && entry.State == site.StepDone {
			return entry.At, true
		}
	}
	return time.Time{}, false
}

func (r *wipeOutageRun) turn(state string) {
	r.bmc.lab.mu.Lock()
	defer r.bmc.lab.mu.Unlock()
	r.bmc.lab.power = state
}

const wipeOutageLasts = 200 * time.Millisecond

func outageEnds(began time.Time) bool { return time.Since(began) > wipeOutageLasts }

func outageNeverEnds(time.Time) bool { return false }

// newOutage starts at the first request after step, and runs begin then.
func (r *wipeOutageRun) newOutage(step string, begin func()) {
	r.outage = &bmcOutage{over: outageEnds, status: http.StatusServiceUnavailable, starts: func() bool {
		if _, done := r.doneAt(step); !done {
			return false
		}
		if begin != nil {
			begin()
		}
		return true
	}}
	r.bmc.extra = r.outage.serve
}

func diskWipeOutage(t *testing.T) *wipeOutageRun {
	r := newWipeTest(t)
	r.worker.OffObserve, r.worker.OffRetry, r.worker.BriefGap, r.worker.Boot.PowerPoll = 200*time.Millisecond, 40*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond
	return &wipeOutageRun{bmc: r.bmc, clock: withResetClock(r.bmc), work: &r.work, runner: r.runner, boot: r.worker.Boot, result: stepWipeWritten, finalOff: stepWipeFinalOff, shownOff: true,
		run: func(t *testing.T) custody.SiteResult {
			result, evidence := r.run(t)
			if result.Phase == ops.PhaseSucceeded && (evidence.PowerAfter != "Off" || len(evidence.Disks) != 1 || evidence.Disks[0].Serial != wipeDisk) {
				t.Fatalf("evidence %+v", evidence)
			}
			return result
		}}
}

func releaseWipeOutage(t *testing.T) *wipeOutageRun {
	r := newReleaseTest(t)
	r.worker.OffRetry, r.worker.BriefGap, r.worker.Boot.PowerPoll = 40*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond
	return &wipeOutageRun{bmc: r.bmc, clock: withResetClock(r.bmc), work: &r.work, runner: r.runner, boot: r.worker.Boot, result: stepReleaseErased, finalOff: stepReleaseFinalOff,
		run: func(t *testing.T) custody.SiteResult {
			result := r.finish(t)
			if result.Phase == ops.PhaseSucceeded {
				r.requireProven(t, result)
			} else if r.proven(result) == nil {
				t.Fatal("a failed wipe's evidence proves the drives")
			}
			return result
		}}
}

var wipeOutages = map[string]func(*testing.T) *wipeOutageRun{"disk wipe": diskWipeOutage, "release wipe": releaseWipeOutage}

// A BMC that stops answering once every disk is wiped costs the wipe its
// result unless it answers again soon and its LastResetTime shows that the
// server was not started meanwhile. The power is left as it is otherwise.
func TestAWipesResultOutlivesABMCOutage(t *testing.T) {
	for kind, start := range wipeOutages {
		for _, when := range []string{"at the final power off", "at the identity read"} {
			type outcome struct {
				message string
				resets  []string
				power   string
			}
			for name, tc := range map[string]struct {
				prepare func(t *testing.T, r *wipeOutageRun, step string)
				want    func(r *wipeOutageRun) outcome
			}{
				"ends, server off": {func(_ *testing.T, r *wipeOutageRun, step string) { r.newOutage(step, func() { r.turn("Off") }) },
					func(*wipeOutageRun) outcome { return outcome{"", []string{"On"}, "Off"} }},
				"ends, server never went off": {func(_ *testing.T, r *wipeOutageRun, step string) { r.newOutage(step, func() { r.turn("On") }) },
					func(r *wipeOutageRun) outcome {
						// A server that was seen off was started again.
						if r.shownOff || when == "at the identity read" {
							return outcome{"no longer read off after it was shown off", []string{"On"}, "On"}
						}
						return outcome{"", []string{"On", "ForceOff"}, "Off"}
					}},
				"ends, server restarted": {func(_ *testing.T, r *wipeOutageRun, step string) {
					r.newOutage(step, func() { r.turn("On"); r.clock.move() })
				}, func(r *wipeOutageRun) outcome {
					if r.shownOff || when == "at the identity read" {
						return outcome{"no longer read off after it was shown off", []string{"On"}, "On"}
					}
					return outcome{"last reset time changed meanwhile", []string{"On"}, "On"}
				}},
				"ends, server restarted and off again": {func(_ *testing.T, r *wipeOutageRun, step string) {
					r.newOutage(step, func() { r.turn("Off"); r.clock.move() })
				}, func(*wipeOutageRun) outcome {
					return outcome{"last reset time changed meanwhile", []string{"On"}, "Off"}
				}},
				"no last reset time": {func(_ *testing.T, r *wipeOutageRun, step string) {
					r.clock.hidden = true
					r.newOutage(step, func() { r.turn("On") })
				}, func(*wipeOutageRun) outcome { return outcome{"reports no last reset time", []string{"On"}, "On"} }},
				"last reset time gone": {func(_ *testing.T, r *wipeOutageRun, step string) {
					r.newOutage(step, func() {
						r.turn("Off")
						r.clock.mu.Lock()
						r.clock.hidden = true
						r.clock.mu.Unlock()
					})
				}, func(*wipeOutageRun) outcome {
					return outcome{"reports no last reset time", []string{"On"}, "Off"}
				}},
				"another system answers": {func(_ *testing.T, r *wipeOutageRun, step string) {
					var back atomic.Bool
					r.newOutage(step, nil)
					r.outage.after = func(http.ResponseWriter, *http.Request) bool { back.Store(true); return false }
					reportsSystem(r.bmc, func(page []byte) []byte {
						if !back.Load() {
							return page
						}
						return bytes.ReplaceAll(page, []byte(uuid), []byte("00000000-0000-4000-8000-000000000002"))
					})
				}, func(*wipeOutageRun) outcome { return outcome{"could not be shown powered off", []string{"On"}, "Off"} }},
				"another serial number answers": {func(_ *testing.T, r *wipeOutageRun, step string) {
					var back atomic.Bool
					r.newOutage(step, nil)
					r.outage.after = func(http.ResponseWriter, *http.Request) bool { back.Store(true); return false }
					reportsSystem(r.bmc, func(page []byte) []byte {
						if !back.Load() {
							return page
						}
						return bytes.ReplaceAll(page, []byte(`"SERIAL-001"`), []byte(`"SN-ANOTHER","SKU":"SKU-ANOTHER"`))
					})
				}, func(*wipeOutageRun) outcome {
					return outcome{"the BMC reports another serial number or system UUID after the", []string{"On"}, "Off"}
				}},
				"superseded": {func(t *testing.T, r *wipeOutageRun, step string) {
					r.newOutage(step, func() { r.turn("On") })
					var once sync.Once
					r.outage.after = func(http.ResponseWriter, *http.Request) bool {
						once.Do(func() {
							if err := r.runner.Store.Raise(device, r.work.Fence+1); err != nil {
								t.Error(err)
							}
						})
						return false
					}
				}, func(*wipeOutageRun) outcome { return outcome{"newer operation", []string{"On"}, "On"} }},
				"outlasts the deadline": {func(_ *testing.T, r *wipeOutageRun, step string) {
					r.newOutage(step, func() { r.turn("On") })
					r.outage.over = outageNeverEnds
					// Once the step is journaled, the worker's clock stands
					// shortly before the retries end.
					deadline := r.work.Deadline
					r.boot.Now = func() time.Time {
						if at, done := r.doneAt(step); done {
							return deadline.Add(-burnInCleanupAllowance - wipeOutageLasts + time.Since(at))
						}
						return time.Now()
					}
				}, func(*wipeOutageRun) outcome {
					return outcome{"the BMC stopped answering and did not answer again in time", []string{"On"}, "On"}
				}},
			} {
				t.Run(kind+"/"+when+"/"+name, func(t *testing.T) {
					r := start(t)
					step := r.result
					if when == "at the identity read" {
						step = r.finalOff
					}
					tc.prepare(t, r, step)
					want, got := tc.want(r), r.run(t)
					if (got.Phase == ops.PhaseSucceeded) != (want.message == "") || !strings.Contains(got.Message, want.message) {
						t.Fatalf("%+v, want %q", got, want.message)
					}
					if _, sent := r.bmc.counts(); !slices.Equal(sent, want.resets) || r.bmc.power() != want.power {
						t.Fatalf("resets %v, want %v; power %s, want %s", sent, want.resets, r.bmc.power(), want.power)
					}
					if reads, sends := r.outage.counts(); reads == 0 || reads > 16 || sends != 0 {
						t.Fatalf("the unreachable BMC was read %d times and sent %d commands", reads, sends)
					}
				})
			}
		}
	}
}

// Failed reads while the restored boot settings settle are a gap like any
// other.
func TestAWipeAccountsForAGapWhileItsBootSettingsSettle(t *testing.T) {
	for name, tc := range map[string]struct {
		start         func(*testing.T) *wipeOutageRun
		restore       string
		moves, hidden bool
		message       string
	}{
		"disk wipe":                     {diskWipeOutage, wipeFlow.restore, false, false, ""},
		"disk wipe, reset meanwhile":    {diskWipeOutage, wipeFlow.restore, true, false, "last reset time changed meanwhile"},
		"disk wipe, no reset time":      {diskWipeOutage, wipeFlow.restore, false, true, "reports no last reset time"},
		"release wipe":                  {releaseWipeOutage, releaseFlow.restore, false, false, ""},
		"release wipe, reset meanwhile": {releaseWipeOutage, releaseFlow.restore, true, false, "the server was reset while the installer waited for the erase"},
	} {
		t.Run(name, func(t *testing.T) {
			r := tc.start(t)
			r.clock.hidden = tc.hidden
			r.newOutage(tc.restore, func() {
				if tc.moves {
					r.clock.move()
				}
			})
			got := r.run(t)
			if (got.Phase == ops.PhaseSucceeded) != (tc.message == "") || !strings.Contains(got.Message, tc.message) {
				t.Fatalf("%+v, want %q", got, tc.message)
			}
			if reads, sends := r.outage.counts(); reads == 0 || sends != 0 {
				t.Fatalf("the BMC was read %d times and sent %d commands in the outage", reads, sends)
			}
		})
	}
}

// Some BMCs may move LastResetTime at a ForceOff. That is no gap, so the
// wipe is recorded, unless the BMC stops answering before it reads off.
func TestAWipeOnABMCWhoseResetTimeMovesAtForceOff(t *testing.T) {
	for _, silent := range []bool{false, true} {
		r := newReleaseTest(t)
		r.eraser.stays, r.worker.OffRetry, r.worker.BriefGap = true, 40*time.Millisecond, 20*time.Millisecond
		clock := withResetClock(r.bmc)
		clock.moves = append(clock.moves, "ForceOff")
		if silent {
			outage := &bmcOutage{over: outageEnds, status: http.StatusServiceUnavailable, starts: func() bool {
				_, sent := r.bmc.counts()
				return slices.Contains(sent, "ForceOff")
			}}
			r.bmc.extra = outage.serve
			r.requireHeld(t, r.finish(t), "last reset time changed meanwhile")
		} else {
			r.requireProven(t, r.finish(t))
		}
		if _, sent := r.bmc.counts(); !slices.Equal(sent, []string{"On", "ForceOff"}) || r.bmc.power() != "Off" {
			t.Fatalf("resets %v", sent)
		}
	}
}

// A disk wipe also waits for its server to turn itself off, and a BMC that
// is silent then is a gap like any other.
func TestADiskWipeAccountsForAGapWhileItsServerTurnsOff(t *testing.T) {
	for name, want := range map[string]string{"not started again": "", "started again": "last reset time changed meanwhile"} {
		t.Run(name, func(t *testing.T) {
			r := diskWipeOutage(t)
			r.newOutage("", nil)
			var written atomic.Bool
			r.outage.starts = func() bool {
				if written.Load() && want != "" {
					r.clock.move()
				}
				return written.Load()
			}
			// The gap follows a reading of the running server: once the worker
			// asks for the third page since the installer started, it has
			// taken one of them.
			var running atomic.Bool
			var pages atomic.Int64
			reportsSystem(r.bmc, func(page []byte) []byte {
				if running.Load() {
					pages.Add(1)
				}
				return page
			})
			r.bmc.installer = func(l *installLab) {
				running.Store(true)
				for end := time.Now().Add(10 * time.Second); pages.Load() < 3 && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				written.Store(true)
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
					s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: wipedReport()}
				})
				l.powerOff()
			}
			if got := r.run(t); (got.Phase == ops.PhaseSucceeded) != (want == "") || !strings.Contains(got.Message, want) {
				t.Fatalf("%+v", got)
			}
			if reads, _ := r.outage.counts(); reads == 0 {
				t.Fatal("the BMC was not read in the outage")
			}
		})
	}
}

// While the identity stays incomplete or is refused, the power is read after
// each repeat, so a server that is started meanwhile fails the wipe.
func TestAWipeReadsThePowerWhileItRepeatsTheIdentity(t *testing.T) {
	for kind, start := range wipeOutages {
		for _, refused := range []bool{false, true} {
			for _, started := range []bool{false, true} {
				name := kind + "/incomplete"
				if refused {
					name = kind + "/refused"
				}
				if started {
					name += ", started again"
				}
				t.Run(name, func(t *testing.T) {
					r := start(t)
					var asked atomic.Int64
					if refused {
						// Only the identity reads the System's processors.
						r.bmc.extra = func(w http.ResponseWriter, request *http.Request) bool {
							if _, done := r.doneAt(r.finalOff); !done || !strings.HasSuffix(request.URL.Path, "/Processors") || asked.Add(1) > 2 {
								return false
							}
							if started {
								r.turn("On")
							}
							w.WriteHeader(http.StatusForbidden)
							return true
						}
					} else {
						reportsSystem(r.bmc, func(page []byte) []byte {
							if _, done := r.doneAt(r.finalOff); !done || asked.Add(1) > 3 {
								return page
							}
							if started {
								r.turn("On")
							}
							return bytes.ReplaceAll(page, []byte(`"SERIAL-001"`), []byte(`""`))
						})
					}
					got := r.run(t)
					_, sent := r.bmc.counts()
					if asked.Load() < 1 || !slices.Equal(sent, []string{"On"}) {
						t.Fatalf("asked %d times, resets %v", asked.Load(), sent)
					}
					if started && (got.Phase != ops.PhaseFailed || !strings.Contains(got.Message, "no longer read off") || r.bmc.power() != "On") {
						t.Fatalf("%+v, power %s", got, r.bmc.power())
					}
					if !started && got.Phase != ops.PhaseSucceeded {
						t.Fatalf("%+v", got)
					}
				})
			}
		}
	}
}

// A server that is started once it was shown off, while its identity is read,
// fails the wipe and is left on, also when the BMC answers every request.
func TestAWipeLeavesAServerStartedAfterItWasShownOff(t *testing.T) {
	for kind, start := range wipeOutages {
		for name, another := range map[string]bool{"the recorded server": false, "another server": true} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				r := start(t)
				var once sync.Once
				reportsSystem(r.bmc, func(page []byte) []byte {
					if _, done := r.doneAt(r.finalOff); !done {
						return page
					}
					once.Do(func() { r.turn("On") })
					if another {
						return bytes.ReplaceAll(page, []byte(`"SERIAL-001"`), []byte(`"SN-ANOTHER","SKU":"SKU-ANOTHER"`))
					}
					return page
				})
				got, want := r.run(t), "no longer read off"
				if another {
					want = "another serial number"
				}
				if got.Phase != ops.PhaseFailed || !strings.Contains(got.Message, want) || !strings.Contains(got.Message, "its power was left as it is") {
					t.Fatalf("%+v, want %q and the power left", got, want)
				}
				if _, sent := r.bmc.counts(); !slices.Equal(sent, []string{"On"}) || r.bmc.power() != "On" {
					t.Fatalf("resets %v, power %s", sent, r.bmc.power())
				}
			})
		}
	}
}

// outageRelease is a release wipe with drives the BMC erases, whose BMC is
// silent after the erase until back is set.
func outageRelease(t *testing.T) (r *releaseTest, raid *raidLab, silent chan struct{}, back *atomic.Bool) {
	r, raid = newBMCReleaseTest(t)
	r.worker.OffRetry, r.worker.BriefGap = 40*time.Millisecond, 20*time.Millisecond
	withResetClock(r.bmc)
	silent, back = make(chan struct{}), &atomic.Bool{}
	var once sync.Once
	outage := &bmcOutage{status: http.StatusServiceUnavailable, starts: func() bool { return r.journaled(stepReleaseErased) }, over: func(time.Time) bool { return back.Load() }}
	r.bmc.extra = func(w http.ResponseWriter, request *http.Request) bool {
		if outage.serve(w, request) {
			once.Do(func() { close(silent) })
			return true
		}
		return raid.serve(w, request)
	}
	return r, raid, silent, back
}

// The next site process has no record of the BMC erases and would send them
// again, so a site process asked to stop ends the wait itself.
func TestAReleaseWipeWaitingForItsBMCIsNotLeftToTheNextSiteProcess(t *testing.T) {
	r, raid, silent, back := outageRelease(t)
	go func() {
		<-silent
		r.runner.Leave()
		time.Sleep(50 * time.Millisecond)
		back.Store(true)
	}()
	r.requireProven(t, r.finish(t))
	if posts, _ := raid.sent(); !slices.Equal(posts, raid.paths) {
		t.Fatalf("SecureErase sent to %v", posts)
	}
}

// A site process killed in the wait leaves a closed window, which tells the
// next one that readings were missed. It sends no erase and no power
// command, and records nothing.
func TestAReleaseWipeKilledWhileItsBMCIsSilentIsNotRecorded(t *testing.T) {
	r, raid, silent, back := outageRelease(t)
	// The window is closed while the gap is still brief.
	r.worker.BriefGap, r.worker.OffObserve = 0, time.Minute
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		defer stop()
		<-silent
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if status, _ := r.endpoint.window(r.bmc.key); status.Closed {
				return
			}
		}
		t.Error("the erase window stayed open")
	}()
	if result, err := r.start(ctx); err == nil {
		t.Fatalf("the killed site process stored %+v", result)
	}
	r.bmc.lab.mu.Lock()
	r.bmc.lab.power = "On"
	r.bmc.lab.mu.Unlock()
	back.Store(true)
	r.restart()
	result := r.finish(t)
	r.requireHeld(t, result, "what the server did since is unknown")
	posts, _ := raid.sent()
	if _, sent := r.bmc.counts(); !slices.Equal(posts, raid.paths) || !slices.Equal(sent, []string{"On"}) || r.bmc.power() != "On" {
		t.Fatalf("SecureErase sent to %v, resets %v, power %s", posts, sent, r.bmc.power())
	}
}

func TestAReleaseWipeReportsHowLongItWaitsForItsBMC(t *testing.T) {
	r := newReleaseTest(t)
	r.worker.OffRetry, r.worker.BriefGap = 40*time.Millisecond, 20*time.Millisecond
	withResetClock(r.bmc)
	outage := &bmcOutage{over: outageEnds, status: http.StatusServiceUnavailable, starts: func() bool { return r.journaled(stepReleaseErased) }}
	r.bmc.extra = outage.serve
	var mu sync.Mutex
	var waits []time.Duration
	r.runner.Progressed = func(assignment site.Assignment) {
		if activity, ok := r.runner.Results.Activity(assignment.Device, assignment.Operation, assignment.Fence); ok && activity.Step == ops.StepPoweringOff && activity.StepDeadline != nil {
			mu.Lock()
			defer mu.Unlock()
			waits = append(waits, activity.StepDeadline.Sub(activity.StepStartedAt).Round(time.Minute))
		}
	}
	r.requireProven(t, r.finish(t))
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(waits, []time.Duration{wipeBMCWait}) {
		t.Fatalf("waits %v", waits)
	}
}

// silentWipeReads is the System reads of a wipe whose BMC goes silent once
// every disk is wiped.
const silentWipeReads = 96

// At the real intervals, a wipe whose BMC is away for minutes is recorded,
// and one whose BMC stays away ends 30 minutes after its first unanswered
// request, however long its deadline still is, and never past it.
func TestAWipeWaitsForItsBMCAtTheRealIntervals(t *testing.T) {
	for name, tc := range map[string]struct {
		start func(*testing.T) timedOperation
		step  string
		away  time.Duration
		phase ops.Phase
	}{
		"disk wipe, away for 5 minutes":    {timedWipe, stepWipeWritten, 5 * time.Minute, ops.PhaseSucceeded},
		"disk wipe, never back":            {timedWipe, stepWipeWritten, 0, ops.PhaseFailed},
		"release wipe, away for 5 minutes": {timedReleaseWipe, stepReleaseErased, 5 * time.Minute, ops.PhaseSucceeded},
		"release wipe, never back":         {timedReleaseWipe, stepReleaseErased, 0, ops.PhaseFailed},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				operation := tc.start(t)
				withResetClock(operation.lab)
				var began time.Time
				operation.lab.unrendered = func() bool {
					if began.IsZero() {
						entries, _ := operation.runner.Store.Journal(device)
						if !slices.ContainsFunc(entries, func(entry site.Entry) bool { return entry.Step == tc.step && entry.State == site.StepDone }) {
							return false
						}
						began = time.Now()
					}
					return tc.away == 0 || time.Since(began) < tc.away
				}
				result, reads := operation.run(t)
				if result.Phase != tc.phase || began.IsZero() {
					t.Fatalf("%s: %s", result.Phase, result.Message)
				}
				held, left := time.Since(began), time.Until(operation.work.Deadline)
				if held > wipeBMCWait+burnInCleanupAllowance || left <= 0 {
					t.Fatalf("the wipe ended %s after the BMC went silent and %s before its deadline", held, left)
				}
				if reads > silentWipeReads {
					t.Fatalf("the System was read %d times, want at most %d", reads, silentWipeReads)
				}
				t.Logf("%d reads, ended after %s", reads, held)
			})
		})
	}
}

// A brief gap counts for nothing, so a BMC that reports no LastResetTime
// loses no wipe to one, at any read. A longer gap loses it. A read of the
// System page fails at the BMC, is refused, or times out, at the real
// intervals.
func TestAWipeToleratesABriefGapWithoutALastResetTime(t *testing.T) {
	const once = time.Nanosecond
	after := func(o timedOperation, step string) func() bool {
		return func() bool {
			entries, _ := o.runner.Store.Journal(device)
			return slices.ContainsFunc(entries, func(entry site.Entry) bool { return entry.Step == step && entry.State == site.StepDone })
		}
	}
	forcedOff := func(o timedOperation) func() bool {
		return func() bool { _, sent := o.lab.counts(); return slices.Contains(sent, "ForceOff") }
	}
	for name, tc := range map[string]struct {
		start func(*testing.T) (timedOperation, func() bool)
		// kept is the longest gap here that keeps the wipe.
		kept time.Duration
	}{
		"disk wipe, while the server turns off": {func(t *testing.T) (timedOperation, func() bool) {
			o := timedWipe(t)
			return o, func() bool {
				status, _ := o.lab.endpoint.window(o.lab.key)
				return status.Installer.State == httpsboot.InstallerWritten
			}
		}, 45 * time.Second},
		"disk wipe, final power off": {func(t *testing.T) (timedOperation, func() bool) {
			o := timedWipe(t)
			return o, after(o, stepWipeWritten)
		}, 28 * time.Second},
		"disk wipe, identity": {func(t *testing.T) (timedOperation, func() bool) {
			o := timedWipe(t)
			return o, after(o, stepWipeFinalOff)
		}, 28 * time.Second},
		"release wipe, final power off": {func(t *testing.T) (timedOperation, func() bool) {
			o := timedReleaseWipe(t)
			return o, after(o, stepReleaseErased)
		}, 45 * time.Second},
		"release wipe, after ForceOff": {func(t *testing.T) (timedOperation, func() bool) {
			o := timedReleaseWipe(t)
			installer := o.lab.installer
			o.lab.installer = func(l *installLab) {
				installer(l)
				// The server never turns itself off.
				l.lab.mu.Lock()
				defer l.lab.mu.Unlock()
				l.lab.power = "On"
			}
			return o, forcedOff(o)
		}, 28 * time.Second},
		"release wipe, identity": {func(t *testing.T) (timedOperation, func() bool) {
			o := timedReleaseWipe(t)
			return o, after(o, stepReleaseFinalOff)
		}, 45 * time.Second},
	} {
		for _, code := range []int{http.StatusServiceUnavailable, http.StatusForbidden, http.StatusGatewayTimeout} {
			for _, gap := range []time.Duration{once, 28 * time.Second, 45 * time.Second, 2 * time.Minute} {
				// A read that times out is one missed request; the others of
				// the gap would each take as long.
				if code == http.StatusGatewayTimeout && gap != once {
					continue
				}
				t.Run(name+"/"+http.StatusText(code)+"/"+gap.String(), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						operation, starts := tc.start(t)
						var began time.Time
						operation.lab.extra = func(w http.ResponseWriter, request *http.Request) bool {
							if request.Method != http.MethodGet || strings.TrimSuffix(request.URL.Path, "/") != systemPath {
								return false
							}
							if began.IsZero() && starts() {
								began = time.Now()
							}
							if began.IsZero() || time.Since(began) >= gap {
								return false
							}
							if code == http.StatusGatewayTimeout {
								time.Sleep(site.BMCRequestTimeout)
							}
							w.WriteHeader(code)
							return true
						}
						result, _ := operation.run(t)
						if began.IsZero() {
							t.Fatal("no request fell in the gap")
						}
						if kept := result.Phase == ops.PhaseSucceeded; kept != (gap <= tc.kept) {
							t.Fatalf("kept %t: %s", kept, result.Message)
						}
					})
				})
			}
		}
	}
}

// A site process can be lost after the erase and before it closed the
// window. The next one cannot tell whether a server that is on was started
// again, nor prove the BMC erases it has no record of, so it sends neither a
// ForceOff nor a second SecureErase and records nothing.
func TestAReleaseWipeFoundFinishedIsSentNothing(t *testing.T) {
	done := func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseDone }
	t.Run("server on", func(t *testing.T) {
		r := newReleaseTest(t)
		r.eraser.stays = true
		r.stopAt(t, done)
		r.requireHeld(t, r.finish(t), "may have been started again")
		if _, sent := r.bmc.counts(); !slices.Equal(sent, []string{"On"}) || r.bmc.power() != "On" {
			t.Fatalf("resets %v, power %s", sent, r.bmc.power())
		}
	})
	t.Run("drives the BMC erased", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.eraser.stays = true
		r.stopAt(t, done)
		r.requireHeld(t, r.finish(t), "the proof of those erases")
		posts, _ := raid.sent()
		if _, sent := r.bmc.counts(); !slices.Equal(posts, raid.paths) || !slices.Equal(sent, []string{"On"}) {
			t.Fatalf("SecureErase sent to %v, resets %v", posts, sent)
		}
	})
}

// failingAfterIdentity answers the first identity read after the final power
// off without a serial number, and fails the power read that follows each
// later one. failed runs at each failure.
func failingAfterIdentity(o timedOperation, finalOff string, failed func()) (ended func() time.Time) {
	var identities int
	var fail bool
	var at time.Time
	reportsSystem(o.lab, func(page []byte) []byte {
		if identities == 0 && !at.IsZero() {
			return bytes.ReplaceAll(page, []byte(`"SERIAL-001"`), []byte(`""`))
		}
		return page
	})
	o.lab.extra = func(w http.ResponseWriter, request *http.Request) bool {
		if at.IsZero() {
			if !slices.Contains(stepsDone(o), finalOff) {
				return false
			}
			at = time.Now()
		}
		path := strings.TrimSuffix(request.URL.Path, "/")
		switch {
		case strings.HasSuffix(path, "/Processors"):
			identities++
			fail = identities > 1
		case request.Method == http.MethodGet && path == systemPath && fail:
			fail = false
			failed()
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	return func() time.Time { return at }
}

// An identity that is read, each time followed by a power read that fails
// once, is repeated for a bounded time.
func TestAWipeBoundsItsRepeatedIdentityReads(t *testing.T) {
	for name, tc := range map[string]struct {
		start    func(*testing.T) timedOperation
		finalOff string
	}{"disk wipe": {timedWipe, stepWipeFinalOff}, "release wipe": {timedReleaseWipe, stepReleaseFinalOff}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				operation := tc.start(t)
				began := failingAfterIdentity(operation, tc.finalOff, func() {})
				result, _ := operation.run(t)
				took := time.Since(began())
				if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "kept failing to answer") {
					t.Fatalf("%s: %s", result.Phase, result.Message)
				}
				if left := time.Until(operation.work.Deadline); took > releaseIdentityWait+2*time.Minute || left <= 0 {
					t.Fatalf("the identity was repeated for %s, and %s were left", took, left)
				}
			})
		})
	}
}

// An identity read before a gap says nothing of the server that answers after
// it, however brief the gap.
func TestAWipeReadsTheIdentityAgainAfterABriefGap(t *testing.T) {
	for name, tc := range map[string]struct {
		start    func(*testing.T) timedOperation
		finalOff string
	}{"disk wipe": {timedWipe, stepWipeFinalOff}, "release wipe": {timedReleaseWipe, stepReleaseFinalOff}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				operation := tc.start(t)
				var swapped bool
				failingAfterIdentity(operation, tc.finalOff, func() { swapped = true })
				reportsSystem(operation.lab, func(page []byte) []byte {
					if !swapped {
						return page
					}
					return bytes.ReplaceAll(page, []byte(`"SERIAL-001"`), []byte(`"SN-ANOTHER","SKU":"SKU-ANOTHER"`))
				})
				result, _ := operation.run(t)
				if !swapped || result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "another serial number or system UUID") {
					t.Fatalf("swapped %t, %s: %s", swapped, result.Phase, result.Message)
				}
			})
		})
	}
}

// An identity read that fails gets no credit for the requests before the one
// that failed: the gap counts from the last answer Fleet knows of.
func TestAWipeCountsASlowIdentityReadInItsGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		operation := timedReleaseWipe(t)
		var failed bool
		var began time.Time
		operation.lab.extra = func(w http.ResponseWriter, request *http.Request) bool {
			if failed || !slices.Contains(stepsDone(operation), stepReleaseFinalOff) {
				return false
			}
			if began.IsZero() {
				began = time.Now()
			}
			time.Sleep(site.BMCRequestTimeout - 5*time.Second)
			if time.Since(began) <= wipeBriefGap {
				return false
			}
			failed = true
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		result, _ := operation.run(t)
		if !failed || result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "no last reset time") {
			t.Fatalf("failed %t, %s: %s", failed, result.Phase, result.Message)
		}
	})
}

func stepsDone(o timedOperation) []string {
	entries, _ := o.runner.Store.Journal(device)
	var done []string
	for _, entry := range entries {
		if entry.State == site.StepDone {
			done = append(done, entry.Step)
		}
	}
	return done
}
