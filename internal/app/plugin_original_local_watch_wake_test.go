package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// A parked disabled watcher must ignore stale ticker ticks; enabling the
// setting wakes it immediately through the settings-change notification.
func TestOriginalLocalRepositoryWaitDisabledIgnoresTicks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake := make(chan struct{}, 1)
	tick := make(chan time.Time, 1)
	tick <- time.Now()
	done := make(chan bool, 1)
	go func() { done <- originalLocalRepositoryWait(ctx, false, wake, tick) }()
	select {
	case <-done:
		t.Fatal("disabled watcher consumed a ticker tick")
	case <-time.After(30 * time.Millisecond):
	}
	// No settings-change wake was sent, so the waiter is still parked.
	select {
	case <-done:
		t.Fatal("disabled watcher returned without a wake or cancellation")
	default:
	}
	cancel()
	select {
	case scan := <-done:
		if scan {
			t.Fatal("canceled watcher requested a scan")
		}
	case <-time.After(time.Second):
		t.Fatal("disabled watcher did not exit on cancellation")
	}
}

func TestOriginalLocalRepositoryWaitWakesAndTicks(t *testing.T) {
	ctx := context.Background()
	tick := make(chan time.Time, 1)
	tick <- time.Now()
	if !originalLocalRepositoryWait(ctx, true, nil, tick) {
		t.Fatal("enabled watcher did not return on a ticker tick")
	}
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	if !originalLocalRepositoryWait(ctx, true, wake, nil) {
		t.Fatal("enabled watcher did not return on a settings wake")
	}
	wake <- struct{}{}
	if !originalLocalRepositoryWait(ctx, false, wake, nil) {
		t.Fatal("disabled watcher did not return on a settings wake")
	}
}

func TestOriginalLocalRepositoryWakeReachesWatcher(t *testing.T) {
	a := &App{}
	wake := a.originalLocalWatchWake()
	a.wakeOriginalLocalRepositoryWatcher()
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("settings change did not wake the local repository watcher")
	}
	// A full buffer coalesces repeated settings notifications.
	a.wakeOriginalLocalRepositoryWatcher()
	a.wakeOriginalLocalRepositoryWatcher()
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("coalesced settings wake was lost")
	}
}

type loopCounts struct {
	scans, created, stopped atomic.Int32
}

// The ticker is created only after enabling and stopped when disabled; a wake
// starts an immediate scan and re-arms the ticker when enabled.
func TestOriginalLocalRepositoryLoopStopsTickerWhileDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var enabled atomic.Bool
	counts := &loopCounts{}
	tickCh := make(chan time.Time)
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		runOriginalLocalRepositoryLoop(ctx, wake, enabled.Load,
			func() { counts.scans.Add(1) },
			func() (<-chan time.Time, func()) {
				counts.created.Add(1)
				return tickCh, func() { counts.stopped.Add(1) }
			})
		close(done)
	}()
	waitFor := func(what string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !condition() {
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for %s", what)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitFor("initial scan", func() bool { return counts.scans.Load() >= 1 })
	if counts.created.Load() != 0 {
		t.Fatal("disabled watcher created a ticker")
	}
	enabled.Store(true)
	wake <- struct{}{}
	waitFor("enabled scan and ticker", func() bool { return counts.scans.Load() >= 2 && counts.created.Load() == 1 })
	tickCh <- time.Now()
	waitFor("ticker scan", func() bool { return counts.scans.Load() >= 3 })
	enabled.Store(false)
	wake <- struct{}{}
	waitFor("disabled ticker stop", func() bool { return counts.scans.Load() >= 4 && counts.stopped.Load() == 1 })
	if counts.created.Load() != 1 {
		t.Fatalf("ticker recreated while toggling disabled: %d", counts.created.Load())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher loop did not stop")
	}
}
