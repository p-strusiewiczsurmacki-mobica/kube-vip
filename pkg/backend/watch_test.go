package backend

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// watchInterval is the smallest interval Watch supports (whole seconds).
const watchInterval = 1

func TestWatch_ImmediateRunsFirstTickWithoutWaiting(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ticks := make(chan struct{}, 4)
	done := make(chan error, 1)
	go func() {
		done <- Watch(ctx, watchInterval, func() error {
			ticks <- struct{}{}
			return nil
		}, true)
	}()

	select {
	case <-ticks:
	case <-time.After(watchInterval * time.Second / 2):
		t.Fatal("the first tick did not run before the first interval elapsed")
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch() = %v, want %v", err, context.Canceled)
	}
}

func TestWatch_NotImmediateWaitsForInterval(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ticks := make(chan struct{}, 4)
	done := make(chan error, 1)
	go func() {
		done <- Watch(ctx, watchInterval, func() error {
			ticks <- struct{}{}
			return nil
		}, false)
	}()

	select {
	case <-ticks:
		t.Fatal("the first tick ran before the first interval elapsed")
	case <-time.After(watchInterval * time.Second / 2):
	}

	select {
	case <-ticks:
	case <-time.After((watchInterval + 2) * time.Second):
		t.Fatal("the first tick did not run after the interval")
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch() = %v, want %v", err, context.Canceled)
	}
}

func TestWatch_ImmediateSkipsTickWhenContextAlreadyCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var ticks atomic.Int32
	err := Watch(ctx, watchInterval, func() error {
		ticks.Add(1)
		return nil
	}, true)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch() = %v, want %v", err, context.Canceled)
	}
	if n := ticks.Load(); n != 0 {
		t.Fatalf("tick ran %d time(s) with a cancelled context, want 0", n)
	}
}

func TestWatch_TickErrorStopsWatch(t *testing.T) {
	t.Parallel()

	errTick := errors.New("tick failed")

	for _, tc := range []struct {
		name      string
		immediate bool
	}{
		{"immediate tick", true},
		{"interval tick", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var ticks atomic.Int32
			err := Watch(t.Context(), watchInterval, func() error {
				ticks.Add(1)
				return errTick
			}, tc.immediate)

			if !errors.Is(err, errTick) {
				t.Fatalf("Watch() = %v, want %v", err, errTick)
			}
			if n := ticks.Load(); n != 1 {
				t.Fatalf("tick ran %d time(s), want 1: Watch must stop on the first error", n)
			}
		})
	}
}
