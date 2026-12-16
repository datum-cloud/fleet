package redfishwork

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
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
	wipeReads         = 78
	burnInReads       = 117
)

const (
	bootTakes     = 4 * time.Minute
	imageTakes    = 11 * time.Minute
	burnInTakes   = 30 * time.Minute
	diskBootTakes = 5 * time.Minute
	shutdownTakes = 20 * time.Second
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

func timedWipe(t *testing.T) timedOperation {
	r := newWipeTest(t)
	productionIntervals(r.worker.Boot)
	r.bmc.installer = timedImage(httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: wipedReport()})
	r.runner.Kinds["DeviceDiskWipe"] = r.worker
	return timedOperation{r.bmc, r.runner, &r.work}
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
		"first install whose setting never applies": {unappliedReads, timedUnapplied, ops.PhaseFailed},
		"wipe":    {wipeReads, timedWipe, ops.PhaseSucceeded},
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
