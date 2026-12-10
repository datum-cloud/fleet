package apistore

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/util/flowcontrol"
)

// A caller is answered only by a read that started after it arrived: one
// that arrives while a read is running waits for the next read, and the
// callers that wait together share it.
func TestAFreshReadNeverAnswersACallerThatArrivedAfterItStarted(t *testing.T) {
	ctx := context.Background()
	var loads atomic.Int32
	started, release := make(chan struct{}, 8), make(chan struct{})
	f := &fresh{limiter: flowcontrol.NewTokenBucketRateLimiter(1000, 1000), load: func(context.Context) error {
		loads.Add(1)
		started <- struct{}{}
		<-release
		return nil
	}}
	ask := func() chan error {
		done := make(chan error, 1)
		arrived := time.Now()
		go func() { done <- f.since(ctx, arrived, forWindow) }()
		return done
	}
	first := ask()
	<-started
	// These arrive while the first read is running.
	time.Sleep(time.Millisecond)
	late := []chan error{ask(), ask(), ask()}
	waiting := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.waiting != nil
	}
	for deadline := time.Now().Add(10 * time.Second); !waiting(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the callers that arrived during a read do not wait for the next one")
		}
	}
	release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the callers that arrived during a read were not given a read of their own")
	}
	for _, done := range late {
		select {
		case err := <-done:
			t.Fatalf("a caller that arrived during a read was answered by it: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	release <- struct{}{}
	for _, done := range late {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if made := loads.Load(); made != 2 {
		t.Fatalf("one caller and three that arrived during its read made %d reads, want 2", made)
	}
	// A caller that arrived before the last read started takes its answer.
	before := time.Now().Add(-time.Hour)
	if err := f.since(ctx, before, forWindow); err != nil || loads.Load() != 2 {
		t.Fatalf("a caller the last read already answers made another: %d reads, %v", loads.Load(), err)
	}
}

// A read past the bound fails every caller waiting for it, and a read that
// failed answers nobody after it.
func TestAFreshReadPastTheBoundFails(t *testing.T) {
	ctx := context.Background()
	failure := errors.New("synthetic: no answer")
	var loads atomic.Int32
	f := &fresh{limiter: flowcontrol.NewTokenBucketRateLimiter(0.001, 2), load: func(context.Context) error {
		if loads.Add(1) == 1 {
			return failure
		}
		return nil
	}}
	arrived := time.Now()
	if err := f.since(ctx, arrived, forWindow); !errors.Is(err, failure) {
		t.Fatalf("a read that failed: %v", err)
	}
	if err := f.since(ctx, arrived, forWindow); err != nil || loads.Load() != 2 {
		t.Fatalf("the read after one that failed: %d reads, %v", loads.Load(), err)
	}
	for range 3 {
		if err := f.since(ctx, time.Now(), forWindow); !errors.Is(err, errLimited) {
			t.Fatalf("a read past the bound: %v", err)
		}
	}
	if made := loads.Load(); made != 2 {
		t.Fatalf("%d reads were made past a bound of 2", made)
	}
}
