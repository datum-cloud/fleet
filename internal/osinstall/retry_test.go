package osinstall

import (
	"context"
	"testing"
	"time"
)

func withWrittenRetry(t *testing.T, policy retryPolicy) {
	t.Helper()
	saved := writtenRetry
	writtenRetry = policy
	t.Cleanup(func() { writtenRetry = saved })
}

func TestWrittenRetryBoundIsFiveMinutes(t *testing.T) {
	if writtenRetry.total != 5*time.Minute || writtenRetry.perAttempt < 15*time.Second || writtenRetry.perAttempt > 20*time.Second {
		t.Fatalf("written posts get %v each and %v in all; want 15 to 20s each and 5 minutes in all", writtenRetry.perAttempt, writtenRetry.total)
	}
	if shortRetry.perAttempt > 20*time.Second || shortRetry.total == 0 {
		t.Fatalf("started and failed posts get %v each and %v in all", shortRetry.perAttempt, shortRetry.total)
	}
}

func TestWrittenToAHangingEndpointStopsAtTheTotalBound(t *testing.T) {
	// The bound is seconds, not milliseconds, so a slow runner under the race
	// detector still fits two to four posts inside it.
	withWrittenRetry(t, retryPolicy{attempts: 14, pause: func(int) time.Duration { return time.Second }, perAttempt: 500 * time.Millisecond, total: 4 * time.Second})
	f := newFixture(t)
	f.hangWritten = true
	in := f.installer()
	in.Sleep = nil
	start := time.Now()
	err := in.Install(context.Background(), f.cmdline())
	elapsed := time.Since(start)
	if RefusalCode(err) != CodeWrittenUnreachable {
		t.Fatalf("install returned %v", err)
	}
	if posts := f.hungPosts.Load(); posts < 2 || posts > 4 {
		t.Fatalf("posted written %d times in %v; want 2 to 4 within the 4s bound", posts, elapsed)
	}
	if f.reportPresent() || f.host.poweroff != 0 {
		t.Fatalf("report present %v, powered off %d times", f.reportPresent(), f.host.poweroff)
	}
}

func TestEachWrittenPostToAHangingEndpointStopsAtItsBound(t *testing.T) {
	withWrittenRetry(t, retryPolicy{attempts: 3, pause: func(int) time.Duration { return 0 }, perAttempt: 500 * time.Millisecond, total: time.Hour})
	f := newFixture(t)
	f.hangWritten = true
	start := time.Now()
	err := f.run()
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("three hanging posts took %v; want about 1.5s", elapsed)
	}
	if RefusalCode(err) != CodeWrittenUnreachable || f.hungPosts.Load() != 3 {
		t.Fatalf("install returned %v after %d posts; want written-unreachable after 3", err, f.hungPosts.Load())
	}
}
