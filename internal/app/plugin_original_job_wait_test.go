package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestOriginalJobRetryDelayBacksOffAndCaps(t *testing.T) {
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, time.Second, time.Second}
	for attempt, expected := range want {
		if got := originalJobRetryDelay(attempt); got != expected {
			t.Fatalf("attempt %d delay = %v, want %v", attempt, got, expected)
		}
	}
}

func TestOriginalJobWaitPollsUntilTerminalAndHonorsContext(t *testing.T) {
	var attempts atomic.Int32
	state, err := originalJobWait(t.Context(), func(context.Context) (string, bool, error) {
		if attempts.Add(1) < 3 {
			return "running", false, nil
		}
		return "succeeded", true, nil
	}, func(int) time.Duration { return time.Millisecond })
	if err != nil || state != "succeeded" || attempts.Load() != 3 {
		t.Fatalf("wait = state %q attempts %d err %v, want succeeded after 3 polls", state, attempts.Load(), err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	attempts.Store(0)
	go func() {
		for attempts.Load() < 2 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	_, err = originalJobWait(ctx, func(context.Context) (string, bool, error) {
		attempts.Add(1)
		return "running", false, nil
	}, func(int) time.Duration { return 10 * time.Millisecond })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait error = %v, want context.Canceled", err)
	}

	boom := errors.New("read failed")
	_, err = originalJobWait(t.Context(), func(context.Context) (string, bool, error) {
		return "", false, boom
	}, func(int) time.Duration { return time.Millisecond })
	if !errors.Is(err, boom) {
		t.Fatalf("read error = %v, want %v", err, boom)
	}
}
