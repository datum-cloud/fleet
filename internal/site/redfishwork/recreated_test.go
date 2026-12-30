package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// cellCopy is a cell API that holds the copy of one assignment's handoff.
type cellCopy struct {
	t      *testing.T
	client ctrlclient.Client
	work   site.Assignment
}

// newCellCopy admits the work 10 minutes ago and delivers it then.
func newCellCopy(t *testing.T, work *site.Assignment) *cellCopy {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := coordination.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	work.AdmittedAt = time.Now().Add(-10 * time.Minute)
	c := &cellCopy{t: t, work: *work, client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&coordination.MachineAllocationHandoff{}).Build()}
	c.create(work.AdmittedAt)
	return c
}

func (c *cellCopy) create(at time.Time) {
	c.t.Helper()
	data, err := json.Marshal(c.work)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.client.Create(context.Background(), &coordination.MachineAllocationHandoff{
		ObjectMeta: metav1.ObjectMeta{Namespace: "fleet-coordination", Name: coordination.AssignmentName(c.work), CreationTimestamp: metav1.NewTime(at),
			Labels: map[string]string{coordination.CellLabel: "site-example-a", coordination.RoleLabel: coordination.RoleAssignment}},
		Spec: coordination.Spec{Cell: "site-example-a", Device: c.work.Device, AssignmentJSON: string(data)}}); err != nil {
		c.t.Fatal(err)
	}
}

// recreate deletes the copy and creates it again now.
func (c *cellCopy) recreate() {
	c.t.Helper()
	if err := c.client.Delete(context.Background(), &coordination.MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet-coordination", Name: coordination.AssignmentName(c.work)}}); err != nil {
		c.t.Fatal(err)
	}
	c.create(time.Now())
}

// process makes the runner a new site process that keeps its records on the
// cell's copy.
func (c *cellCopy) process(runner *site.Runner) {
	c.t.Helper()
	writer, err := coordination.NewWriter()
	if err != nil {
		c.t.Fatal(err)
	}
	runner.Begun = &coordination.SiteReconciler{Client: c.client, Reader: c.client, Namespace: "fleet-coordination", Cell: "site-example-a", Runner: runner, Writer: writer}
}

func requireNothingClaimed(t *testing.T, result custody.SiteResult, says string) {
	t.Helper()
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep || !strings.Contains(result.Message, "the outcome is unknown") || !strings.Contains(result.Message, says) || len(result.Evidence) != 0 ||
		!custody.MayHaveRun(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, Admission: &ops.OperationAdmission{Fence: 1}}) {
		t.Fatalf("result = %+v", result)
	}
}

// TestAnInstallWhoseRecordWasLostTouchesNothing: the server runs what an
// earlier process installed, and the endpoint has forgotten the window.
func TestAnInstallWhoseRecordWasLostTouchesNothing(t *testing.T) {
	r := newInstallRun(t)
	copied := newCellCopy(t, &r.work)
	copied.process(r.runner)
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("the first process's result = %+v", result)
	}
	patches, resets := r.bootRequests()
	opens, _ := r.endpoint.counts()
	r.endpoint.forget()
	copied.recreate()
	r.restartSite()
	copied.process(r.runner)
	result, _ := r.run(t)
	requireNothingClaimed(t, result, "shows this site no window")
	againPatches, againResets := r.bootRequests()
	if againOpens, _ := r.endpoint.counts(); len(againPatches) != len(patches) || !slices.Equal(againResets, resets) || againOpens != opens {
		t.Fatalf("it sent %d patches and resets %v, and opened %d windows", len(againPatches)-len(patches), againResets[len(resets):], againOpens-opens)
	}
}

// lostMidErase stops a wipe in the middle of its erase, creates the cell's
// copy of its handoff again and makes the runner the next site process. The
// first installer still runs until the test ends.
func (r *releaseTest) lostMidErase(t *testing.T) {
	t.Helper()
	copied := newCellCopy(t, &r.work)
	copied.process(r.runner)
	reached, resume := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	r.eraser.between = func(at int) {
		if at == 2 && blocked.CompareAndSwap(false, true) {
			close(reached)
			<-resume
		}
	}
	t.Cleanup(func() { close(resume) })
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { <-reached; stop() }()
	if result, err := r.start(ctx); err == nil {
		t.Fatalf("the stopped site process stored %+v", result)
	}
	if status, found := r.endpoint.window(r.bmc.key); !found || status.Closed || r.bmc.power() != "On" {
		t.Fatal("the stopped site process ended the erase")
	}
	copied.recreate()
	r.restart()
	copied.process(r.runner)
}

// next assigns the wipe a release makes after one that failed, admitted since
// the site process started.
func (r *releaseTest) next() {
	extra := r.work.Snapshot.Extra
	spec := r.spec
	spec.Step++
	r.spec = spec
	r.work = assignment(r.bmc.lab, "DeviceWipe", "wipe-2", 2, spec)
	r.work.Snapshot.Extra = extra
	r.work.Deadline = time.Now().Add(custody.DeviceWipeKind().DeadlineFor(r.operation()))
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
	r.runner.Begun = &site.ProcessBeginnings{}
}

// TestAWipeWhoseRecordWasLostLetsTheNextOneRun: an earlier process stopped in
// the middle of the erase, so the server is on and its window is open. The
// next process sends the server nothing and closes only that window. The
// release's next wipe can then open its own, and proves the drives itself.
func TestAWipeWhoseRecordWasLostLetsTheNextOneRun(t *testing.T) {
	r := newReleaseTest(t)
	r.lostMidErase(t)
	patches, resets := r.bmc.counts()
	first := r.finish(t)
	requireNothingClaimed(t, first, "window at the boot endpoint was closed")
	if again, sent := r.bmc.counts(); again != patches || !slices.Equal(sent, resets) || r.bmc.power() != "On" {
		t.Fatalf("it sent %d patches and resets %v, and left the power %s", again-patches, sent[len(resets):], r.bmc.power())
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the erase window is still open")
	}
	if r.proven(first) == nil {
		t.Fatal("the refused wipe proves the drives")
	}
	r.next()
	r.requireProven(t, r.finish(t))
}

// TestAWindowThatDoesNotClose: the result says so, and the next wipe sends no
// BMC erase and nothing else while the window stays open. Once the endpoint
// closes it, the wipe after that runs.
func TestAWindowThatDoesNotClose(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	r.worker.WindowLookup, r.worker.Boot.RecoverLookup = 20*time.Millisecond, 20*time.Millisecond
	r.lostMidErase(t)
	posts, _ := raid.sent()
	_, resets := r.bmc.counts()
	r.endpoint.mu.Lock()
	r.endpoint.closeFailures = math.MaxInt
	r.endpoint.mu.Unlock()
	requireNothingClaimed(t, r.finish(t), "could not be shown closed")
	r.next()
	if result := r.finish(t); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "an earlier installer may still run; nothing was sent") {
		t.Fatalf("result = %+v", result)
	}
	if again, _ := raid.sent(); len(again) != len(posts) {
		t.Fatalf("the BMC was sent the erases %v while the window was open", again[len(posts):])
	}
	if _, again := r.bmc.counts(); !slices.Equal(again, resets) {
		t.Fatalf("the server was sent %v", again[len(resets):])
	}
	r.endpoint.mu.Lock()
	r.endpoint.closeFailures = 0
	r.endpoint.mu.Unlock()
	r.work.Operation.Name += "-3"
	r.work.Fence++
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
	r.requireProven(t, r.finish(t))
}

// TestAReleaseAfterAnInstallWhoseRecordWasLost: the install stopped with its
// window open. The next process closes it, so the release's wipe runs.
func TestAReleaseAfterAnInstallWhoseRecordWasLost(t *testing.T) {
	install := newInstallRun(t)
	copied := newCellCopy(t, &install.work)
	copied.process(install.runner)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	install.bmc.installer = func(*installLab) { stop() }
	if result, err := install.runWith(ctx); err == nil {
		t.Fatalf("the stopped site process stored %+v", result)
	}
	if status, found := install.endpoint.window(install.bmc.key); !found || status.Closed {
		t.Fatal("the stopped site process left no open window")
	}
	_, resets := install.bootRequests()
	copied.recreate()
	install.restartSite()
	copied.process(install.runner)
	result, _ := install.run(t)
	requireNothingClaimed(t, result, "window at the boot endpoint was closed")
	if _, again := install.bootRequests(); !slices.Equal(again, resets) {
		t.Fatalf("the server was sent %v", again[len(resets):])
	}
	r := releaseOn(t, install.bmc, install.runner)
	r.work.Fence = 2
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
	r.runner.Begun = &site.ProcessBeginnings{}
	r.requireProven(t, r.finish(t))
}

// doubting is a site's records when every one may have been lost.
type doubting struct{ site.ProcessBeginnings }

func (*doubting) Began(context.Context, site.Assignment) (bool, error) {
	return false, site.ErrRecordInDoubt
}

// TestEveryKindWithAWindowClosesItsOwn: each kind closes the window under its
// own key and fence, and leaves one of another fence open.
func TestEveryKindWithAWindowClosesItsOwn(t *testing.T) {
	install := newInstallRun(t)
	boot := &install.worker
	boot.RecoverLookup = time.Millisecond
	for kind, worker := range map[string]site.Kind{
		"DeviceInstallation":  *boot,
		"DeviceCommissioning": HTTPSBurnIn{Boot: boot, WindowLookup: time.Millisecond},
		"DeviceDiskWipe":      HTTPSWipe{Boot: boot, WindowLookup: time.Millisecond},
		"DeviceWipe":          HTTPSDeviceWipe{Boot: boot, WindowLookup: time.Millisecond, Off: true},
	} {
		for name, fence := range map[string]int64{"its own": 1, "another fence's": 2} {
			t.Run(kind+" "+name, func(t *testing.T) {
				work := assignment(install.bmc.lab, kind, "left", 1, struct{}{})
				key := httpsboot.WindowKey(work.Key())
				install.endpoint.forget()
				install.endpoint.windows[key] = &httpsboot.WindowStatus{Operation: work.Key(), Fence: fence, BootSecretSHA256: "a", ReportPhase: httpsboot.ReportPhasePending}
				install.restartSite()
				install.runner.Kinds[kind], install.runner.Begun = worker, &doubting{}
				_, resets := install.bootRequests()
				result, err := install.runner.Run(context.Background(), work)
				if err != nil {
					t.Fatal(err)
				}
				says := "window at the boot endpoint was closed"
				if fence != 1 {
					says = "could not be shown closed"
				}
				requireNothingClaimed(t, result, says)
				if status, _ := install.endpoint.window(key); status.Closed != (fence == 1) {
					t.Fatalf("closed = %v", status.Closed)
				}
				if _, again := install.bootRequests(); !slices.Equal(again, resets) {
					t.Fatalf("the server was sent %v", again)
				}
			})
		}
	}
}

// TestAWindowWhoseStatusCannotBeReadIsStillClosed: an earlier process stopped
// in the middle of the erase and its record may be lost. The endpoint's answer
// for the window cannot be read, so the result does not say that it is closed,
// and the close is sent all the same.
func TestAWindowWhoseStatusCannotBeReadIsStillClosed(t *testing.T) {
	r := newReleaseTest(t)
	r.worker.WindowLookup, r.worker.Boot.RecoverLookup = 20*time.Millisecond, 20*time.Millisecond
	r.lostMidErase(t)
	unreadable := func(err error) {
		r.endpoint.mu.Lock()
		defer r.endpoint.mu.Unlock()
		r.endpoint.windowErr = err
	}
	unreadable(errors.New("the endpoint answered with an unknown field"))
	first := r.finish(t)
	unreadable(nil)
	requireNothingClaimed(t, first, "could not be shown closed")
	if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
		t.Fatal("no close was sent, so the erase window is still open")
	}
	r.next()
	r.requireProven(t, r.finish(t))
}

// TestASiteWithoutBootSettingsStillEndsAnOperationInDoubt: a site whose boot
// root or evidence token cannot be read has no endpoint to ask. It ends the
// operation and says so, and goes on running.
func TestASiteWithoutBootSettingsStillEndsAnOperationInDoubt(t *testing.T) {
	install := newInstallRun(t)
	unread := &HTTPSInstall{Refuse: "the evidence token is unreadable"}
	for kind, workers := range map[string][]site.Kind{
		"DeviceInstallation":  {*unread},
		"DeviceCommissioning": {HTTPSBurnIn{}, HTTPSBurnIn{Boot: unread}},
		"DeviceDiskWipe":      {HTTPSWipe{}, HTTPSWipe{Boot: unread}},
		"DeviceWipe":          {HTTPSDeviceWipe{}, HTTPSDeviceWipe{Boot: unread}},
	} {
		for _, worker := range workers {
			t.Run(kind, func(t *testing.T) {
				install.restartSite()
				install.runner.Kinds[kind], install.runner.Begun = worker, &doubting{}
				result, err := install.runner.Run(context.Background(), assignment(install.bmc.lab, kind, "left", 1, struct{}{}))
				if err != nil {
					t.Fatal(err)
				}
				requireNothingClaimed(t, result, noBootEndpoint)
			})
		}
	}
}
