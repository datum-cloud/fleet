package site

import (
	"errors"
	"sync"
	"testing"
)

func TestRetainRecordImmutableUnderConcurrentWriters(t *testing.T) {
	store := newStore(t)
	const device = "provider/device"
	if err := store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, value := range []string{"first", "second"} {
		workers.Add(1)
		go func(value string) {
			defer workers.Done()
			results <- store.RetainRecord(device, 1, "admissions", "operation", value, func() error { return nil })
		}(value)
	}
	workers.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("successful conflicting writes: %d", successes)
	}
	var retained string
	if found, err := store.GetRecord(device, "admissions", "operation", &retained); err != nil || !found {
		t.Fatalf("missing retained record: %v", err)
	}
	if err := store.RetainRecord(device, 1, "admissions", "operation", retained, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.RetainRecord(device, 1, "admissions", "operation", retained, func() error { return errors.New("revoked") }); err == nil {
		t.Fatal("revoked retry accepted")
	}
	if err := store.RetainRecord(device, 2, "admissions", "future", retained, func() error { return nil }); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("future fence: %v", err)
	}
	if err := store.Raise(device, 2); err != nil {
		t.Fatal(err)
	}
	if err := store.RetainRecord(device, 1, "admissions", "operation", retained, func() error { return nil }); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale fence: %v", err)
	}
}
