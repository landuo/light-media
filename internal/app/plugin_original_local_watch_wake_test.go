package app

import (
	"context"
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
