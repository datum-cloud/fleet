package osinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

type eraseLab struct {
	*fixture
	first, second *memTarget
	clock         time.Time
	posts         []httpsboot.ErasePost
	readyFor      int
	answer        func(post httpsboot.ErasePost) int
}

const eraseDiskBytes = 10<<20 + 4096

func newEraseLab(t *testing.T) *eraseLab {
	t.Helper()
	f := newFixture(t)
	lab := &eraseLab{fixture: f, clock: time.Now(), readyFor: 2}
	lab.first = &memTarget{data: bytes.Repeat([]byte("customer"), eraseDiskBytes/8), dev: "259:nvme0n1"}
	lab.second = &memTarget{data: bytes.Repeat([]byte("customer"), eraseDiskBytes/8), dev: "259:nvme1n1"}
	nvme(f.sys, "nvme0n1", targetSerial, eraseDiskBytes/512, 512)
	nvme(f.sys, "nvme1n1", otherSerial, eraseDiskBytes/512, 512)
	f.host.targets = map[string]*memTarget{"/dev/nvme0n1": lab.first, "/dev/nvme1n1": lab.second}
	lab.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes}, httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: eraseDiskBytes})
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
	in.Now = func() time.Time { return l.clock }
	in.Sleep = func(_ context.Context, d time.Duration) error { l.clock = l.clock.Add(d); return nil }
	return in.Install(context.Background(), l.cmdline())
}

func (l *eraseLab) untouched(target *memTarget) bool {
	return target.writes == 0 && bytes.Equal(target.data, bytes.Repeat([]byte("customer"), eraseDiskBytes/8))
}

func (l *eraseLab) last() httpsboot.ErasePost { return l.posts[len(l.posts)-1] }

func TestEraseOverwritesAndReadsBackEveryPlannedDisk(t *testing.T) {
	l := newEraseLab(t)
	for _, target := range []*memTarget{l.first, l.second} {
		target.onWrite = func(int64) { l.clock = l.clock.Add(20 * time.Second) }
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
			last := l.last()
			if last.State != httpsboot.InstallerFailed || last.Code != test.code || !last.Disks[0].Complete() || last.Disks[1].Complete() {
				t.Fatalf("last post %+v", last)
			}
			if l.host.poweroff != 0 {
				t.Fatal("a failed erase powered the server off")
			}
		})
	}
}

func TestEraseStopsWhenTheEndpointRefusesIt(t *testing.T) {
	for _, code := range []int{http.StatusConflict, http.StatusNotFound} {
		l := newEraseLab(t)
		l.first.onWrite = func(int64) { l.clock = l.clock.Add(30 * time.Second) }
		l.answer = func(post httpsboot.ErasePost) int {
			if post.State == httpsboot.EraseRunning && post.Disks[0].WrittenBytes > 0 {
				return code
			}
			return 0
		}
		if err := l.install(); RefusalCode(err) != CodeEraseRevoked {
			t.Fatalf("%d: %v", code, err)
		}
		if !l.untouched(l.second) || l.first.writes > 3 || l.last().State != httpsboot.EraseRunning {
			t.Fatalf("%d: the erase went on after the refusal: %d writes, last post %+v", code, l.first.writes, l.last())
		}
	}
}

func TestErasePausesWhileTheEndpointIsSilentAndGoesOnAfter(t *testing.T) {
	l := newEraseLab(t)
	var silentFrom, accepted time.Time
	late := 0
	l.first.onWrite = func(int64) {
		if l.clock.Sub(accepted) >= httpsboot.EraseLease {
			late++
		}
		l.clock = l.clock.Add(3 * time.Minute)
	}
	l.answer = func(post httpsboot.ErasePost) int {
		if post.State == httpsboot.EraseRunning && post.Disks[0].WrittenBytes > 0 && silentFrom.IsZero() {
			silentFrom = l.clock
		}
		if !silentFrom.IsZero() && l.clock.Sub(silentFrom) < 20*time.Minute {
			return http.StatusServiceUnavailable
		}
		accepted = l.clock
		return 0
	}
	if err := l.install(); err != nil {
		t.Fatalf("erase after a lost connection: %v\n%s", err, l.log.String())
	}
	if silentFrom.IsZero() || late != 0 {
		t.Fatalf("the erase wrote %d times after its lease ran out", late)
	}
	if l.clock.Sub(silentFrom) < 20*time.Minute || !l.last().Disks[1].Complete() {
		t.Fatalf("the erase did not wait for the endpoint: %+v", l.last())
	}
}

func TestEraseGivesUpOnASilentEndpointAndAtItsTimeLimit(t *testing.T) {
	l := newEraseLab(t)
	l.first.onWrite = func(int64) { l.clock = l.clock.Add(61 * time.Second) }
	l.answer = func(post httpsboot.ErasePost) int {
		if post.State == httpsboot.EraseRunning && post.Disks[0].WrittenBytes > 0 || post.State == httpsboot.InstallerFailed {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := l.install(); RefusalCode(err) != CodeEraseSilent {
		t.Fatalf("a silent endpoint: %v", err)
	}
	if !l.untouched(l.second) {
		t.Fatal("the second disk was written after the endpoint went silent")
	}

	l = newEraseLab(t)
	l.first.onWrite = func(int64) { l.clock = l.clock.Add(25 * time.Minute) }
	if err := l.install(); RefusalCode(err) != CodeEraseLimit {
		t.Fatalf("past the time limit: %v", err)
	}
	if !l.untouched(l.second) || l.last().Code != CodeEraseLimit {
		t.Fatalf("the erase went on past its time limit: %+v", l.last())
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
	l.onConfig = func() { asked, l.clock = l.clock, l.clock.Add(answerTakes) }
	l.first.onWrite = func(int64) { wrote, l.clock = l.clock, l.clock.Add(writeTakes) }
	l.second.onWrite = l.first.onWrite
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

func TestEraseStopsWhenTheServersDisksChange(t *testing.T) {
	l := newEraseLab(t)
	l.first.onWrite = func(offset int64) {
		if offset > 0 {
			nvme(l.sys, "nvme2n1", "S5XXNA0R777777", eraseDiskBytes/512, 512)
		}
	}
	if err := l.install(); RefusalCode(err) != CodeEraseUnplanned {
		t.Fatalf("a disk that appeared: %v", err)
	}
	if !l.untouched(l.second) || l.last().State != httpsboot.InstallerFailed {
		t.Fatalf("the erase went on to the next disk: %+v", l.last())
	}
}

func TestEraseReportsNothingErasedWhenADiskAppearsDuringTheLastOne(t *testing.T) {
	l := newEraseLab(t)
	l.second.onWrite = func(offset int64) {
		if offset > 0 {
			nvme(l.sys, "nvme2n1", "S5XXNA0R777777", eraseDiskBytes/512, 512)
		}
	}
	if err := l.install(); RefusalCode(err) != CodeEraseUnplanned {
		t.Fatalf("a disk that appeared: %v", err)
	}
	if last := l.last(); last.State != httpsboot.InstallerFailed || !last.Disks[1].Complete() {
		t.Fatalf("last post %+v", last)
	}
}
