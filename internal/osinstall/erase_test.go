package osinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

type eraseLab struct {
	*fixture
	first, second *memTarget
	// mu guards clock, which the disks' erases read and the tests' hooks
	// move at once.
	mu       sync.Mutex
	clock    time.Time
	posts    []httpsboot.ErasePost
	readyFor int
	answer   func(post httpsboot.ErasePost) int
}

func (l *eraseLab) now() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.clock
}

// advance moves the clock on by d and returns the time before.
func (l *eraseLab) advance(d time.Duration) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	before := l.clock
	l.clock = l.clock.Add(d)
	return before
}

const eraseDiskBytes = 10<<20 + 4096

func newEraseLab(t *testing.T) *eraseLab {
	t.Helper()
	return newEraseLabOf(t, eraseDiskBytes)
}

// newEraseLabOf is newEraseLab with two disks of this size.
func newEraseLabOf(t *testing.T, size int64) *eraseLab {
	t.Helper()
	f := newFixture(t)
	lab := &eraseLab{fixture: f, clock: time.Now(), readyFor: 2}
	lab.first = &memTarget{data: bytes.Repeat([]byte("customer"), int(size/8)), dev: "259:nvme0n1"}
	lab.second = &memTarget{data: bytes.Repeat([]byte("customer"), int(size/8)), dev: "259:nvme1n1"}
	nvme(f.sys, "nvme0n1", targetSerial, size/512, 512)
	nvme(f.sys, "nvme1n1", otherSerial, size/512, 512)
	f.host.targets = map[string]*memTarget{"/dev/nvme0n1": lab.first, "/dev/nvme1n1": lab.second}
	lab.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: size}, httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: size})
	f.erase = lab.serve
	return lab
}

func (l *eraseLab) plan(disks ...httpsboot.EraseDisk) {
	l.rawConfig, _ = json.Marshal(httpsboot.EraseConfig{Version: httpsboot.EraseConfigVersion, Operation: operation, SystemUUID: testUUID, Disks: disks,
		LimitSeconds: int64(time.Hour / time.Second), Status: l.config.Status, TrustPEM: l.config.TrustPEM})
}

func (l *eraseLab) serve(w http.ResponseWriter, body []byte) {
	post, err := httpsboot.DecodeErasePost(bytes.NewReader(body))
	if err != nil {
		l.t.Errorf("post %s: %v", body, err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	l.posts = append(l.posts, post)
	code := http.StatusNoContent
	if post.State == httpsboot.EraseReady && l.readyFor > 0 {
		l.readyFor--
		code = http.StatusAccepted
	}
	if l.answer != nil {
		if answer := l.answer(post); answer != 0 {
			code = answer
		}
	}
	if code == http.StatusNoContent || code == http.StatusAccepted {
		w.WriteHeader(code)
		return
	}
	http.Error(w, "refused", code)
}

func (l *eraseLab) install() error {
	in := l.installer()
	in.Now = l.now
	in.Sleep = func(_ context.Context, d time.Duration) error { l.advance(d); return nil }
	return in.Install(context.Background(), l.cmdline())
}

func (l *eraseLab) untouched(target *memTarget) bool {
	return target.writes == 0 && bytes.Equal(target.data, bytes.Repeat([]byte("customer"), eraseDiskBytes/8))
}

func (l *eraseLab) last() httpsboot.ErasePost { return l.posts[len(l.posts)-1] }

func TestEraseOverwritesAndReadsBackEveryPlannedDisk(t *testing.T) {
	l := newEraseLab(t)
	for _, target := range []*memTarget{l.first, l.second} {
		target.onWrite = func(int64) { l.advance(20 * time.Second) }
	}
	if err := l.install(); err != nil {
		t.Fatalf("erase: %v\n%s", err, l.log.String())
	}
	if l.posts[0].State != httpsboot.EraseReady || l.posts[2].State != httpsboot.EraseReady || l.posts[3].State != httpsboot.EraseRunning {
		t.Fatalf("posts %+v", l.posts)
	}
	done := l.last()
	if done.State != httpsboot.EraseDone || len(done.Disks) != 2 || !done.Disks[0].Complete() || !done.Disks[1].Complete() ||
		done.Disks[0].Serial != targetSerial || done.Disks[1].Serial != otherSerial || done.Disks[0].SizeBytes != eraseDiskBytes {
		t.Fatalf("final post %+v", done)
	}
	for name, target := range map[string]*memTarget{"first": l.first, "second": l.second} {
		if bytes.Contains(target.data, []byte("customer")) {
			t.Errorf("the %s disk still holds the customer's data", name)
		}
		if !target.synced || !target.flushed || !target.closed {
			t.Errorf("the %s disk was not synced, flushed and closed", name)
		}
	}
	if bytes.Equal(l.first.data, l.second.data) {
		t.Error("both disks hold the same pattern")
	}
	if l.host.poweroff != 1 {
		t.Fatalf("powered off %d times", l.host.poweroff)
	}
}

func TestEraseWritesNothingUntilAuthorized(t *testing.T) {
	l := newEraseLab(t)
	l.readyFor = 1 << 20
	if err := l.install(); RefusalCode(err) != CodeEraseUnauthorized {
		t.Fatalf("erase with no authorization: %v", err)
	}
	if !l.untouched(l.first) || !l.untouched(l.second) || l.last().State != httpsboot.InstallerFailed {
		t.Fatalf("an erase that was never authorized wrote; last post %+v", l.last())
	}
	for _, opened := range l.posts {
		if opened.State == httpsboot.EraseRunning {
			t.Fatal("an erase that was never authorized reported itself running")
		}
	}
}

func TestEraseRefusesBeforeItWrites(t *testing.T) {
	first, second := httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes}, httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: eraseDiskBytes}
	for name, test := range map[string]struct {
		setup func(*eraseLab)
		code  string
	}{
		"a planned disk that is missing": {func(l *eraseLab) {
			l.plan(first, second, httpsboot.EraseDisk{Serial: "S5XXNA0R777777", SizeBytes: eraseDiskBytes})
		}, CodeWipeDiskAbsent},
		"an NVMe disk the plan does not name": {func(l *eraseLab) { l.plan(first) }, CodeEraseUnplanned},
		"a disk of another kind": {func(l *eraseLab) {
			l.sys["sys/block/sda/size"] = &fstest.MapFile{Data: []byte("8192\n")}
		}, CodeEraseUnplanned},
		"an NVMe controller with no namespace": {func(l *eraseLab) {
			l.sys["sys/class/nvme/nvme7/serial"] = &fstest.MapFile{Data: []byte("S5XXNA0R777777\n")}
		}, CodeEraseUnplanned},
		"two disks with one serial": {func(l *eraseLab) {
			nvme(l.sys, "nvme2n1", otherSerial, eraseDiskBytes/512, 512)
		}, CodeWipeDiskAmbiguous},
		"a disk with no serial": {func(l *eraseLab) {
			nvme(l.sys, "nvme2n1", "", eraseDiskBytes/512, 512)
		}, CodeEraseUnplanned},
		"a disk of another size": {func(l *eraseLab) {
			nvme(l.sys, "nvme1n1", otherSerial, eraseDiskBytes/512-8, 512)
			l.second.size = eraseDiskBytes - 4096
		}, CodeEraseDiskSize},
		"a read-only disk": {func(l *eraseLab) {
			l.sys["sys/block/nvme1n1/ro"] = &fstest.MapFile{Data: []byte("1\n")}
		}, CodeWipeDiskReadOnly},
		"a held disk": {func(l *eraseLab) {
			l.sys["sys/block/nvme1n1/holders/dm-0"] = &fstest.MapFile{Mode: 0o755 | fs.ModeDir}
		}, CodeWipeDiskInUse},
		"another server": {func(l *eraseLab) {
			l.sys["sys/class/dmi/id/product_uuid"] = &fstest.MapFile{Data: []byte("11111111-2222-4333-8444-555555555555\n")}
		}, CodeWrongServer},
		"another boot root": {func(l *eraseLab) {
			l.config.TrustPEM = string(l.mirror.rootPEM)
			l.plan(first, second)
		}, CodeTrustMismatch},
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
			if len(l.posts) != 1 || l.posts[0].State != httpsboot.InstallerFailed || l.posts[0].Code != test.code || MayHaveWritten(test.code) {
				t.Fatalf("posts %+v", l.posts)
			}
			if l.host.poweroff != 0 {
				t.Fatal("a refused erase powered the server off")
			}
		})
	}
}

func TestEraseMatchesDisksBySerialNotByName(t *testing.T) {
	l := newEraseLab(t)
	nvme(l.sys, "nvme0n1", otherSerial, eraseDiskBytes/512, 512)
	nvme(l.sys, "nvme1n1", targetSerial, eraseDiskBytes/512, 512)
	if err := l.install(); err != nil {
		t.Fatal(err)
	}
	if !l.last().Disks[1].Complete() || l.last().Disks[0].Serial != targetSerial {
		t.Fatalf("final post %+v", l.last())
	}
	opened := slices.DeleteFunc(slices.Clone(l.host.opened), func(path string) bool { return path != "/dev/nvme1n1" && path != "/dev/nvme0n1" })
	if opened[0] != "/dev/nvme1n1" {
		t.Fatalf("opened %v; the first planned serial is on nvme1n1", opened)
	}
}

func TestEraseReportsNoDiskThatDoesNotReadBack(t *testing.T) {
	for name, test := range map[string]struct {
		damage func(*eraseLab)
		code   string
	}{
		"a byte that reads back changed": {func(l *eraseLab) { l.second.tamperAt = eraseDiskBytes - 7 }, CodeEraseReadback},
		"a write error":                  {func(l *eraseLab) { l.second.writeErr = io.ErrShortWrite }, CodeEraseFailed},
		"writes the disk drops":          {func(l *eraseLab) { l.second.dropWrites = true }, CodeEraseReadback},
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			test.damage(l)
			if err := l.install(); RefusalCode(err) != test.code || !MayHaveWritten(test.code) {
				t.Fatalf("erase: %v; want %s", err, test.code)
			}
			// The first disk's erase runs at the same time and stops
			// with the failure, wherever it had come to.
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

// TestEraseStopsWhenTheEndpointRefusesIt stops every disk's erase once the
// endpoint refuses a progress post: each disk takes at most the one write it
// had already begun.
func TestEraseStopsWhenTheEndpointRefusesIt(t *testing.T) {
	for _, code := range []int{http.StatusConflict, http.StatusNotFound} {
		l := newEraseLab(t)
		l.first.onWrite = func(int64) { l.advance(30 * time.Second) }
		l.second.onWrite = l.first.onWrite
		refusedAt := []int{-1, -1}
		l.answer = func(post httpsboot.ErasePost) int {
			if post.State == httpsboot.EraseRunning && post.Disks[0].WrittenBytes > 0 {
				if refusedAt[0] < 0 {
					refusedAt = []int{l.first.writeCount(), l.second.writeCount()}
				}
				return code
			}
			return 0
		}
		if err := l.install(); RefusalCode(err) != CodeEraseRevoked {
			t.Fatalf("%d: %v", code, err)
		}
		if refusedAt[0] < 0 || l.first.writes > refusedAt[0]+1 || l.second.writes > refusedAt[1]+1 || l.last().State != httpsboot.EraseRunning {
			t.Fatalf("%d: the erase went on after the refusal: %d and %d writes after %v, last post %+v", code, l.first.writes, l.second.writes, refusedAt, l.last())
		}
		if l.last().Disks[0].Complete() || l.last().Disks[1].Complete() {
			t.Fatalf("%d: a disk finished after the refusal: %+v", code, l.last())
		}
	}
}

func TestErasePausesWhileTheEndpointIsSilentAndGoesOnAfter(t *testing.T) {
	l := newEraseLab(t)
	var (
		mu                   sync.Mutex
		silentFrom, accepted time.Time
		late                 int
	)
	write := func(int64) {
		mu.Lock()
		if l.now().Sub(accepted) >= httpsboot.EraseLease {
			late++
		}
		mu.Unlock()
		l.advance(3 * time.Minute)
	}
	l.first.onWrite, l.second.onWrite = write, write
	l.answer = func(post httpsboot.ErasePost) int {
		mu.Lock()
		defer mu.Unlock()
		if post.State == httpsboot.EraseRunning && post.Disks[0].WrittenBytes > 0 && silentFrom.IsZero() {
			silentFrom = l.now()
		}
		if !silentFrom.IsZero() && l.now().Sub(silentFrom) < 20*time.Minute {
			return http.StatusServiceUnavailable
		}
		accepted = l.now()
		return 0
	}
	if err := l.install(); err != nil {
		t.Fatalf("erase after a lost connection: %v\n%s", err, l.log.String())
	}
	// A write that began within the lease may end after it, so each disk
	// may take the one write it had begun.
	if silentFrom.IsZero() || late > 2 {
		t.Fatalf("the erase wrote %d times after its lease ran out", late)
	}
	if l.now().Sub(silentFrom) < 20*time.Minute || !l.last().Disks[0].Complete() || !l.last().Disks[1].Complete() {
		t.Fatalf("the erase did not wait for the endpoint: %+v", l.last())
	}
}

// TestEraseGivesUpOnASilentEndpointAndAtItsTimeLimit goes silent at the first
// post that reports a write. The disks' erases run at once, so how many writes
// each has taken by then depends on their timing. What must hold is that a disk
// begins none once the lease of the last accepted post ran out.
func TestEraseGivesUpOnASilentEndpointAndAtItsTimeLimit(t *testing.T) {
	// Many short writes, so that a lease only a little too long lets a disk
	// take more than one past it.
	l := newEraseLabOf(t, 40<<20+4096)
	var (
		mu       sync.Mutex
		silent   bool
		accepted time.Time
		late     [2]int
	)
	write := func(disk int) func(int64) {
		return func(int64) {
			mu.Lock()
			if silent && l.now().Sub(accepted) >= httpsboot.EraseLease {
				late[disk]++
			}
			mu.Unlock()
			l.advance(time.Minute)
		}
	}
	l.first.onWrite, l.second.onWrite = write(0), write(1)
	l.answer = func(post httpsboot.ErasePost) int {
		mu.Lock()
		defer mu.Unlock()
		if post.State == httpsboot.EraseRunning && post.Disks[0].WrittenBytes+post.Disks[1].WrittenBytes > 0 {
			silent = true
		}
		if silent {
			return http.StatusBadGateway
		}
		accepted = l.now()
		return 0
	}
	if err := l.install(); RefusalCode(err) != CodeEraseSilent {
		t.Fatalf("a silent endpoint: %v", err)
	}
	// The other disk's write can move the clock past the lease between a
	// disk's check and its write, so each may take the one it had begun.
	if !silent || late[0] > 1 || late[1] > 1 || l.last().Disks[0].Complete() || l.last().Disks[1].Complete() {
		t.Fatalf("the disks were written after the endpoint went silent: %v writes past the lease, last post %+v", late, l.last())
	}

	l = newEraseLab(t)
	l.first.onWrite = func(int64) { l.advance(25 * time.Minute) }
	if err := l.install(); RefusalCode(err) != CodeEraseLimit {
		t.Fatalf("past the time limit: %v", err)
	}
	if last := l.last(); last.Code != CodeEraseLimit || last.Disks[0].Complete() || l.first.writes != 3 {
		t.Fatalf("the erase went on past its time limit: %+v", last)
	}
}

// TestEraseCountsItsTimeFromWhenItAskedForTheConfig gives the installer a clock
// that is years off and an endpoint whose answers take minutes to arrive.
func TestEraseCountsItsTimeFromWhenItAskedForTheConfig(t *testing.T) {
	const answerTakes, writeTakes = 4 * time.Minute, 2 * time.Minute
	l := newEraseLab(t)
	l.clock = time.Date(2003, 1, 1, 0, 0, 0, 0, time.UTC)
	l.refusedConfigs = 1
	var asked, wrote time.Time
	l.onConfig = func() { asked = l.advance(answerTakes) }
	// Only the first disk's writes take time, so the clock shows how long
	// one disk's erase ran.
	l.first.onWrite = func(int64) { wrote = l.advance(writeTakes) }
	l.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes}, httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: eraseDiskBytes})
	var config httpsboot.EraseConfig
	if err := json.Unmarshal(l.rawConfig, &config); err != nil {
		t.Fatal(err)
	}
	config.LimitSeconds = int64(10 * time.Minute / time.Second)
	l.rawConfig, _ = json.Marshal(config)
	if err := l.install(); RefusalCode(err) != CodeEraseLimit {
		t.Fatalf("past the time limit: %v", err)
	}
	if l.configGets != 2 || wrote.IsZero() || !wrote.Before(asked.Add(10*time.Minute)) || l.first.writes != 3 {
		t.Fatalf("%d fetches, %d writes, the last %s after the config was asked for", l.configGets, l.first.writes, wrote.Sub(asked))
	}
}

// TestEraseRefusesWhenTheServersDisksChangeDuringTheErase checks the disks
// once every erase ended, whichever disk's erase was running when another
// disk appeared, and fails the erase.
func TestEraseRefusesWhenTheServersDisksChangeDuringTheErase(t *testing.T) {
	for name, during := range map[string]func(*eraseLab) **memTarget{
		"during the first disk":  func(l *eraseLab) **memTarget { return &l.first },
		"during the second disk": func(l *eraseLab) **memTarget { return &l.second },
	} {
		t.Run(name, func(t *testing.T) {
			l := newEraseLab(t)
			(*during(l)).onWrite = func(offset int64) {
				if offset > 0 {
					nvme(l.sys, "nvme2n1", "S5XXNA0R777777", eraseDiskBytes/512, 512)
				}
			}
			if err := l.install(); RefusalCode(err) != CodeEraseUnplanned {
				t.Fatalf("a disk that appeared: %v", err)
			}
			if last := l.last(); last.State != httpsboot.InstallerFailed || last.Code != CodeEraseUnplanned {
				t.Fatalf("last post %+v", last)
			}
			if l.host.poweroff != 0 {
				t.Fatal("an erase whose disks changed powered the server off")
			}
		})
	}
}

// TestEraseRefusesADiskThatChangedBeforeItBegan swaps a planned disk for
// another device with the same serial while the installer waits for the
// authorization, and checks that no disk is written.
func TestEraseRefusesADiskThatChangedBeforeItBegan(t *testing.T) {
	l := newEraseLab(t)
	l.answer = func(post httpsboot.ErasePost) int {
		if post.State == httpsboot.EraseReady && l.readyFor == 0 {
			l.sys["sys/block/nvme1n1/dev"] = &fstest.MapFile{Data: []byte("259:77\n")}
			l.second.dev = "259:77"
		}
		return 0
	}
	if err := l.install(); RefusalCode(err) != CodeWipeDiskChanged {
		t.Fatalf("a disk that changed before the erase: %v", err)
	}
	if !l.untouched(l.first) || !l.untouched(l.second) {
		t.Fatal("an erase whose disks changed before it began wrote to a disk")
	}
}

// TestEraseRunsEveryDiskAtOnce holds each disk's first write until the other
// disk's erase has begun as well, which only erases that run at once can do.
func TestEraseRunsEveryDiskAtOnce(t *testing.T) {
	l := newEraseLab(t)
	started := map[*memTarget]chan struct{}{l.first: make(chan struct{}), l.second: make(chan struct{})}
	var serial atomic.Bool
	for target, other := range map[*memTarget]*memTarget{l.first: l.second, l.second: l.first} {
		target.onWrite = func(offset int64) {
			if offset != 0 {
				return
			}
			close(started[target])
			select {
			case <-started[other]:
			case <-time.After(10 * time.Second):
				serial.Store(true)
			}
		}
	}
	if err := l.install(); err != nil {
		t.Fatalf("erase: %v\n%s", err, l.log.String())
	}
	if serial.Load() {
		t.Fatal("one disk's erase did not begin until the other's ended")
	}
	if done := l.last(); done.State != httpsboot.EraseDone || !done.Disks[0].Complete() || !done.Disks[1].Complete() {
		t.Fatalf("final post %+v", done)
	}
}

// TestTheFirstFailedDiskStopsTheOthers fails the second disk's first write
// while the first disk's erase runs, and checks that the first disk's erase
// stops and the refusal is the failed disk's.
func TestTheFirstFailedDiskStopsTheOthers(t *testing.T) {
	l := newEraseLab(t)
	began, failed := make(chan struct{}), make(chan struct{})
	l.second.writeErr = io.ErrShortWrite
	l.second.onWrite = func(int64) {
		// Fail only once the first disk's erase has begun, so the failure
		// stops a running erase rather than one that has not started.
		<-began
		close(failed)
	}
	l.first.onWrite = func(offset int64) {
		if offset == 0 {
			close(began)
			<-failed
			// The failure reaches the other erases through the
			// context; give it time to.
			time.Sleep(200 * time.Millisecond)
		}
	}
	if err := l.install(); RefusalCode(err) != CodeEraseFailed {
		t.Fatalf("erase: %v; want %s", err, CodeEraseFailed)
	}
	last := l.last()
	if last.State != httpsboot.InstallerFailed || last.Code != CodeEraseFailed || last.Disks[0].Complete() || last.Disks[1].Complete() {
		t.Fatalf("last post %+v", last)
	}
	if l.first.writes != 1 {
		t.Fatalf("the first disk took %d writes after the second failed", l.first.writes)
	}
	if !strings.Contains(l.log.String(), "write disk "+otherSerial) {
		t.Fatalf("the erase did not report the second disk's failure:\n%s", l.log.String())
	}
}
