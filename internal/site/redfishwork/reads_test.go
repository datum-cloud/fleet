package redfishwork

import (
	"bytes"
	"context"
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
	"go.datum.net/fleet/internal/site/systemreads"
)

const (
	installReads      = 78
	firstInstallReads = 105
	unappliedReads    = 50
	unreadableReads   = 50
	wipeReads         = 78
	burnInReads       = 117
	releaseWipeReads  = 48
	unidentifiedReads = 78
)

const (
	bootTakes     = 4 * time.Minute
	imageTakes    = 11 * time.Minute
	burnInTakes   = 30 * time.Minute
	diskBootTakes = 5 * time.Minute
	shutdownTakes = 20 * time.Second
	eraseTakes    = 94 * time.Hour
)

type timedOperation struct {
	lab    *installLab
	runner *site.Runner
	work   *site.Assignment
}

func (o timedOperation) run(t *testing.T) (custody.SiteResult, int) {
	t.Helper()
	o.lab.lab.mu.Lock()
	o.lab.lab.power = "On"
	o.lab.lab.mu.Unlock()
	memory := systemreads.Serve(t, o.lab.lab.server, systemPath)
	access := o.runner.Access.(site.RedfishAccess)
	access.Dial = memory.Dial
	o.runner.Access, o.runner.Poll = access, 0
	result, err := o.runner.Run(context.Background(), *o.work)
	if err != nil {
		t.Fatal(err)
	}
	return result, memory.Reads()
}

func productionIntervals(k *HTTPSInstall) {
	k.Poll, k.PowerPoll, k.Settle, k.OffGrace, k.ShutdownWait, k.FirmwareApply, k.Now = 0, 0, 0, 0, 0, 0, nil
}

func timedInstall(t *testing.T) timedOperation { return timedInstallOf(newInstallRun(t)) }

func timedInstallOf(r *installRun) timedOperation {
	productionIntervals(&r.worker)
	r.bmc.installer = timedImage(httpsboot.InstallerStatus{State: httpsboot.InstallerWritten})
	r.bmc.disk = func(l *installLab) {
		time.Sleep(diskBootTakes)
		report := goodReport()
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			if s.Installer.State == httpsboot.InstallerWritten {
				s.Report = &report
			}
		})
	}
	r.runner.Kinds["DeviceInstallation"] = r.worker
	return timedOperation{r.bmc, r.runner, &r.work}
}

func timedFirstInstall(t *testing.T) timedOperation { return timedFirmware(t, appliesSetting) }

func timedUnapplied(t *testing.T) timedOperation {
	return timedFirmware(t, func(*diagBMC, *fakeFirmware) {})
}

func timedFirmware(t *testing.T, selfTest func(*diagBMC, *fakeFirmware)) timedOperation {
	r, firmware := newFirmwareRun(t)
	r.clock = time.Now
	r.restartSite()
	firmware.silent = true
	firmware.onPost = sync.OnceFunc(func() { go selfTest(r.bmc.diagBMC, firmware) })
	return timedInstallOf(r)
}

func timedUnreadable(page string) func(*testing.T) timedOperation {
	return func(t *testing.T) timedOperation {
		var unreadable atomic.Bool
		operation := timedFirmware(t, func(d *diagBMC, firmware *fakeFirmware) {
			go appliesSetting(d, firmware)
			time.Sleep(30 * time.Second)
			unreadable.Store(true)
		})
		config := operation.lab.lab.server.Config
		server := config.Handler
		config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if unreadable.Load() && r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == page {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			server.ServeHTTP(w, r)
		})
		return operation
	}
}

func timedWipe(t *testing.T) timedOperation {
	r := newWipeTest(t)
	productionIntervals(r.worker.Boot)
	r.bmc.installer = timedImage(httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: wipedReport()})
	r.runner.Kinds["DeviceDiskWipe"] = r.worker
	return timedOperation{r.bmc, r.runner, &r.work}
}

func timedReleaseWipe(t *testing.T) timedOperation {
	r := timedReleaseTest(t)
	return timedOperation{r.bmc, r.runner, &r.work}
}

// timedReleaseTest is a release wipe at its production intervals.
func timedReleaseTest(t *testing.T) *releaseTest {
	r := newReleaseTest(t)
	productionIntervals(r.worker.Boot)
	r.worker.OffObserve, r.worker.WindowLookup, r.worker.Follow, r.worker.Silence, r.worker.OffRetry = 0, 0, 0, 0, 0
	spec := releaseSpec()
	for index := range spec.Drives {
		spec.Drives[index].CapacityBytes = 4 << 40
		r.eraser.disks[index].SizeBytes = 4 << 40
	}
	r.assign(spec)
	r.bmc.installer = func(l *installLab) {
		time.Sleep(bootTakes)
		r.eraser.boot(l)
	}
	r.eraser.between = func(index int) {
		beats := int(eraseTakes / 4 / httpsboot.EraseHeartbeat)
		for range beats {
			time.Sleep(httpsboot.EraseHeartbeat)
			r.bmc.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) {
				now := time.Now()
				s.Erase.LastStatusAt = &now
			})
		}
	}
	r.runner.Kinds["DeviceWipe"] = r.worker
	return r
}

func timedUnidentifiedReleaseWipe(t *testing.T) timedOperation {
	operation := timedReleaseWipe(t)
	withResetClock(operation.lab)
	operation.lab.unrendered = func() bool {
		entries, _ := operation.runner.Store.Journal(device)
		return slices.ContainsFunc(entries, func(entry site.Entry) bool { return entry.Step == stepReleaseFinalOff && entry.State == site.StepDone })
	}
	return operation
}

func timedBurnIn(t *testing.T) timedOperation {
	r := newBurnInTest(t)
	productionIntervals(r.worker.Boot)
	r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.BurnIn.Duration.Duration = burnInTakes }))
	r.bmc.installer = timedBurnInImage
	r.runner.Kinds["DeviceCommissioning"] = r.worker
	return timedOperation{r.bmc, r.runner, &r.work}
}

func timedImage(done httpsboot.InstallerStatus) func(*installLab) {
	return func(l *installLab) {
		time.Sleep(bootTakes)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
			s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
		})
		time.Sleep(imageTakes)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Installer = done })
		time.Sleep(shutdownTakes)
		l.powerOff()
	}
}

func burnInRuns(s *httpsboot.WindowStatus) {
	now := time.Now().UTC()
	s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
	s.BurnIn.State, s.BurnIn.LastStatusAt = httpsboot.BurnInRunning, &now
	if s.BurnIn.RunStartedAt == nil {
		s.BurnIn.RunStartedAt = &now
	}
}

func timedBurnInImage(l *installLab) {
	time.Sleep(bootTakes)
	for end := time.Now().Add(burnInTakes + time.Minute); time.Now().Before(end); time.Sleep(httpsboot.BurnInHeartbeatInterval) {
		l.endpoint.change(l.key, burnInRuns)
	}
	l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
		now, verdict := time.Now().UTC(), *passedReport()
		s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = &verdict, &now, s.Source
	})
	time.Sleep(shutdownTakes)
	l.powerOff()
}

func appliesSetting(d *diagBMC, firmware *fakeFirmware) {
	time.Sleep(bootTakes)
	d.mu.Lock()
	defer d.mu.Unlock()
	firmware.current, firmware.option = clone(firmware.pending), true
	firmware.biosETag++
}

func TestSystemReadsOfAWholeOperation(t *testing.T) {
	for name, tc := range map[string]struct {
		budget int
		start  func(*testing.T) timedOperation
		phase  ops.Phase
	}{
		"install":       {installReads, timedInstall, ops.PhaseSucceeded},
		"first install": {firstInstallReads, timedFirstInstall, ops.PhaseSucceeded},
		"first install whose setting never applies":         {unappliedReads, timedUnapplied, ops.PhaseFailed},
		"first install whose BIOS page always fails":        {unreadableReads, timedUnreadable(systemPath + "/Bios"), ops.PhaseFailed},
		"first install whose certificate page always fails": {unreadableReads, timedUnreadable(systemPath + "/Boot/Certificates"), ops.PhaseFailed},
		"first install whose System page always fails":      {unreadableReads, timedUnreadable(systemPath), ops.PhaseFailed},
		"wipe":                   {wipeReads, timedWipe, ops.PhaseSucceeded},
		"release wipe of 16 TiB": {releaseWipeReads, timedReleaseWipe, ops.PhaseSucceeded},
		"release wipe whose System page fails after the erase": {unidentifiedReads, timedUnidentifiedReleaseWipe, ops.PhaseFailed},
		"burn-in": {burnInReads, timedBurnIn, ops.PhaseSucceeded},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				result, reads := tc.start(t).run(t)
				if result.Phase != tc.phase {
					t.Fatalf("after %s: %s", time.Since(began), result.Message)
				}
				systemreads.Within(t, name+" of "+time.Since(began).String(), reads, tc.budget)
			})
		})
	}
}

func TestAFirmwareWaitRecoversFromABMCRestartThatMovesItsLinks(t *testing.T) {
	const restartsAfter, recoversWithin = 2*time.Minute + time.Second, 40 * time.Second
	for name, away := range map[string]time.Duration{"away for three minutes": 3 * time.Minute, "back before the next read": 0} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var down, moved atomic.Bool
				var ready, poweredOff time.Time
				operation := timedFirmware(t, func(d *diagBMC, firmware *fakeFirmware) {
					go appliesSetting(d, firmware)
					time.Sleep(restartsAfter)
					moved.Store(true)
					down.Store(true)
					time.Sleep(away)
					down.Store(false)
					time.Sleep(max(0, bootTakes-restartsAfter-away))
					ready = time.Now()
				})
				config := operation.lab.lab.server.Config
				config.Handler = restarts(config.Handler, &down, &moved, func() {
					if !ready.IsZero() && poweredOff.IsZero() {
						poweredOff = time.Now()
					}
				})
				result, reads := operation.run(t)
				if result.Phase != ops.PhaseSucceeded {
					t.Fatalf("%s: %s", result.Phase, result.Message)
				}
				if took := poweredOff.Sub(ready); poweredOff.IsZero() || took > recoversWithin {
					t.Fatalf("the wait ended %s after the firmware was ready, want within %s", took, recoversWithin)
				}
				systemreads.Within(t, "first install with a BMC restart", reads, firstInstallReads)
			})
		})
	}
}

func restarts(server http.Handler, down, moved *atomic.Bool, onForceOff func()) http.Handler {
	pages := []string{systemPath + "/Bios", systemPath + "/BootOptions", systemPath + "/Boot/Certificates"}
	const suffix = "Moved"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/Actions/ComputerSystem.Reset") {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte("ForceOff")) {
				onForceOff()
			}
		}
		if !moved.Load() {
			server.ServeHTTP(w, r)
			return
		}
		r = r.Clone(r.Context())
		for _, page := range pages {
			if path := strings.Replace(r.URL.Path, page+suffix, page, 1); path != r.URL.Path {
				r.URL.Path = path
			} else if strings.HasPrefix(path, page) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, r)
		body := recorder.Body.Bytes()
		for _, page := range pages {
			body = bytes.ReplaceAll(body, []byte(page), []byte(page+suffix))
		}
		for name, values := range recorder.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(body)
	})
}

func TestAnImageWaitNoticesTheServerWithinAStatedTime(t *testing.T) {
	const offWithin, swapWithin = 65 * time.Second, 30 * time.Second
	for name, start := range map[string]func(*testing.T) timedOperation{"install": timedInstall, "wipe": timedWipe, "burn-in": timedBurnIn} {
		for _, swap := range []bool{false, true} {
			change, within, want := "powers off", offWithin, "the server powered off"
			if swap {
				change, within, want = "changes identity", swapWithin, "the BMC reports another system"
			}
			t.Run(name+" "+change, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					operation := start(t)
					var swapped atomic.Bool
					var changed time.Time
					operation.lab.installer = func(l *installLab) {
						time.Sleep(bootTakes)
						l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
							if s.BurnIn != nil {
								burnInRuns(s)
								return
							}
							s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
							s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
						})
						time.Sleep(2*time.Minute + time.Second)
						changed = time.Now()
						if swap {
							swapped.Store(true)
							return
						}
						l.powerOff()
					}
					config := operation.lab.lab.server.Config
					config.Handler = swaps(config.Handler, &swapped)
					var noticed time.Duration
					ended := operation.lab.endpoint.onClose
					operation.lab.endpoint.onClose = func() {
						if noticed == 0 {
							noticed = time.Since(changed)
						}
						if ended != nil {
							ended()
						}
					}
					result, _ := operation.run(t)
					if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, want) {
						t.Fatalf("%s: %s", result.Phase, result.Message)
					}
					if noticed == 0 || noticed > within {
						t.Fatalf("noticed after %s, want within %s", noticed, within)
					}
				})
			})
		}
	}
}

func swaps(server http.Handler, swapped *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !swapped.Load() {
			server.ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, r)
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(bytes.ReplaceAll(recorder.Body.Bytes(), []byte(uuid), []byte("00000000-0000-4000-8000-00000000ffff")))
	})
}
