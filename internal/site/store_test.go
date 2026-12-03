package site

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetainedMemberNeverSeedsOrRelabelsState(t *testing.T) {
	store := newSharedStore(t)
	binding := MemberBinding{Device: "project/device", UID: "lifetime", Cell: "one", Project: "provider"}
	if _, err := OpenRetainedStore(store.root, binding); err == nil {
		t.Fatal("accepted empty volume")
	}
	dir := store.deviceDir(binding.Device)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(dir, "state.json", deviceState{Device: binding.Device, Fence: 11, Stopped: 10, Binding: &binding}); err != nil {
		t.Fatal(err)
	}
	member, err := OpenRetainedStore(store.root, binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := member.Raise(binding.Device, 9); !errors.Is(err, ErrStaleFence) {
		t.Fatal(err)
	}
	previous := binding
	previous.UID = "another"
	if _, err := OpenRetainedStore(store.root, previous); err == nil {
		t.Fatal("relabelled another incarnation")
	}
	if err := os.Remove(filepath.Join(dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := member.Raise(binding.Device, 12); err == nil {
		t.Fatal("recreated lost state")
	}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(nil)
}

// newSharedStore opens the physical cell's directory store.
func newSharedStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// eachStore runs a test on the store in memory and on the cell's directory
// store, which must refuse and accept the same things.
func eachStore(t *testing.T, test func(*testing.T, *Store)) {
	t.Run("memory", func(t *testing.T) { test(t, newStore(t)) })
	t.Run("directory", func(t *testing.T) { test(t, newSharedStore(t)) })
}

func TestStoreRefusesOlderFences(t *testing.T) {
	eachStore(t, func(t *testing.T, store *Store) {
		device := "default/server-example-001"
		if err := store.Raise(device, 5); err != nil {
			t.Fatal(err)
		}
		if err := store.Raise(device, 5); err != nil {
			t.Fatalf("a replayed delivery at the stored fence: %v", err)
		}
		if err := store.Raise(device, 4); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("an older fence: %v", err)
		}
		if _, err := store.Intend(device, 5, "op-a", "power-off"); err != nil {
			t.Fatal(err)
		}
		if err := store.Raise(device, 6); err != nil {
			t.Fatal(err)
		}
		// The older worker can neither journal nor finish a step.
		if _, err := store.Intend(device, 5, "op-a", "boot"); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("a stale step: %v", err)
		}
		if err := store.Done(device, 5, "op-a", "power-off"); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("a stale completion: %v", err)
		}
		journal, err := store.Journal(device)
		if err != nil || len(journal) != 1 || journal[0].Step != "power-off" || journal[0].State != StepIntended {
			t.Fatalf("a refused step changed the journal: %+v %v", journal, err)
		}
		if fence, stopped, err := store.Current(device); err != nil || fence != 6 || stopped != 0 {
			t.Fatalf("fences = %d, %d, %v", fence, stopped, err)
		}
	})
}

// TestStoreInMemoryKeepsWhatAWorkerWasHandedApart shows a caller cannot
// change the stored journal through what the store returned, and that a
// change the store refuses leaves no trace.
func TestStoreInMemoryKeepsWhatAWorkerWasHandedApart(t *testing.T) {
	store := newStore(t)
	device := "default/server-example-006"
	if err := store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Intend(device, 1, "op", "reset"); err != nil {
		t.Fatal(err)
	}
	journal, _ := store.Journal(device)
	journal[0].State = StepDone
	refused := errors.New("refused")
	err := store.locked(device, func(state *deviceState) (bool, error) {
		state.Fence, state.Journal[0].State = 9, StepDone
		return true, refused
	})
	if !errors.Is(err, refused) {
		t.Fatal(err)
	}
	journal, _ = store.Journal(device)
	if fence, _, _ := store.Current(device); fence != 1 || journal[0].State != StepIntended {
		t.Fatalf("fence %d, journal %+v", fence, journal)
	}
}

// TestANewStoreRemembersNothing states the limit: a site that restarts
// starts from an empty store.
func TestANewStoreRemembersNothing(t *testing.T) {
	device := "default/server-example-007"
	store := newStore(t)
	if err := store.Raise(device, 7); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRecord(device, 7, "boot", "op", map[string]string{"mode": "install"}); err != nil {
		t.Fatal(err)
	}
	restarted := newStore(t)
	if fence, stopped, err := restarted.Current(device); err != nil || fence != 0 || stopped != 0 {
		t.Fatalf("fences after a restart = %d, %d, %v", fence, stopped, err)
	}
	if found, err := restarted.GetRecord(device, "boot", "op", new(map[string]string)); err != nil || found {
		t.Fatalf("a record after a restart: %t %v", found, err)
	}
	if err := restarted.Raise(device, 1); err != nil {
		t.Fatalf("a restarted site refused a fence it never saw: %v", err)
	}
}

func TestStoreReplaysAJournaledStepAsAnObservation(t *testing.T) {
	eachStore(t, testStoreReplaysAJournaledStepAsAnObservation)
}

func testStoreReplaysAJournaledStepAsAnObservation(t *testing.T, store *Store) {
	device := "default/server-example-002"
	if err := store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Intend(device, 1, "op", "reset"); err != nil {
		t.Fatal(err)
	}
	// The worker stopped after journaling and before recording the step.
	if _, err := store.Intend(device, 1, "op", "reset"); !errors.Is(err, ErrStepReplayed) {
		t.Fatalf("a replayed step: %v", err)
	}
	if err := store.Done(device, 1, "op", "reset"); err != nil {
		t.Fatal(err)
	}
	if state, err := store.Intend(device, 1, "op", "reset"); err != nil || state != StepDone {
		t.Fatalf("a done step = %s %v", state, err)
	}
	if err := store.Done(device, 1, "op", "never-journaled"); err == nil {
		t.Fatal("a step was done without being journaled")
	}
}

// TestTwoWorkersOnOneDevice races a stream of steps from an older worker
// against a newer admission. Once the newer fence is stored, no older step is
// journaled.
func TestTwoWorkersOnOneDevice(t *testing.T) {
	eachStore(t, testTwoWorkersOnOneDevice)
}

func testTwoWorkersOnOneDevice(t *testing.T, store *Store) {
	device := "default/server-example-003"
	if err := store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	var raised atomic.Bool
	var lateSteps atomic.Int32
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		for index := range 200 {
			wasRaised := raised.Load()
			_, err := store.Intend(device, 1, "op-old", fmt.Sprintf("step-%d", index))
			if err == nil && wasRaised {
				lateSteps.Add(1)
			}
			if errors.Is(err, ErrStaleFence) {
				return
			}
		}
	}()
	go func() {
		defer group.Done()
		time.Sleep(2 * time.Millisecond)
		if err := store.Raise(device, 2); err != nil {
			t.Error(err)
		}
		raised.Store(true)
	}()
	group.Wait()
	if lateSteps.Load() != 0 {
		t.Fatalf("%d older steps journaled after the newer fence", lateSteps.Load())
	}
	journal, err := store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range journal {
		if entry.Fence != 1 || entry.Operation != "op-old" {
			t.Fatalf("entry = %+v", entry)
		}
	}
}

func TestTwoDevicesInParallel(t *testing.T) {
	eachStore(t, testTwoDevicesInParallel)
}

func testTwoDevicesInParallel(t *testing.T, store *Store) {
	first, second := "default/server-example-004", "default/server-example-005"
	for _, device := range []string{first, second} {
		if err := store.Raise(device, 1); err != nil {
			t.Fatal(err)
		}
	}
	// A worker holding one Device's run lock does not block the other.
	held, err := store.tryRunLock(first)
	if err != nil || held == nil {
		t.Fatalf("first run lock: %v", err)
	}
	defer held.release()
	other, err := store.tryRunLock(second)
	if err != nil || other == nil {
		t.Fatalf("second Device blocked: %v", err)
	}
	other.release()
	if again, err := store.tryRunLock(first); err != nil || again != nil {
		t.Fatal("two workers held one Device's run lock")
	}
	var group sync.WaitGroup
	for _, device := range []string{first, second} {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range 50 {
				if _, err := store.Intend(device, 1, "op", fmt.Sprintf("step-%d", index)); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	group.Wait()
	for _, device := range []string{first, second} {
		if journal, _ := store.Journal(device); len(journal) != 50 {
			t.Fatalf("%s journaled %d steps", device, len(journal))
		}
	}
}

func TestStoreRootMustBeOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(dir, nil); err == nil {
		t.Fatal("a shared store root was accepted")
	}
}
