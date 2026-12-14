package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWaitReportsItsReplicas(t *testing.T) {
	start := func(name string) *replica {
		r := &replica{t: t, name: name, health: filepath.Join(t.TempDir(), "health"), out: &lockedBuffer{}, done: make(chan struct{})}
		r.out.Write([]byte("the output of " + name))
		return r
	}
	never := func() bool { return false }
	for name, scenario := range map[string]struct {
		limit      time.Duration
		exit, stop bool
		want       []string
	}{
		"a replica that exited": {limit: time.Hour, exit: true,
			want: []string{"a replica exited while the test waited for a synthetic state", "the replica old still runs", "the output of old", "the replica next exited with synthetic exit", "the output of next"}},
		"a timeout": {limit: 50 * time.Millisecond,
			want: []string{"timed out waiting for a synthetic state", "the replica old still runs", "the output of old", "the replica next still runs", "the output of next"}},
		"a replica the test stopped": {limit: 50 * time.Millisecond, exit: true, stop: true,
			want: []string{"timed out waiting for a synthetic state", "the replica next exited with synthetic exit"}},
	} {
		t.Run(name, func(t *testing.T) {
			old, next := start("old"), start("next")
			if next.stopped = scenario.stop; scenario.exit {
				next.err = errors.New("synthetic exit")
				close(next.done)
			}
			answer := make(chan error, 1)
			go func() { answer <- waitFor(scenario.limit, "a synthetic state", never, old, next) }()
			select {
			case err := <-answer:
				for _, want := range scenario.want {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("the wait ended with %v, want %q", err, want)
					}
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the wait did not end when a replica exited")
			}
		})
	}
	if err := waitFor(time.Hour, "a synthetic state", func() bool { return true }, start("old")); err != nil {
		t.Fatal(err)
	}
}
