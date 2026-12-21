package mediaserverrefresh

import (
	"context"
	"testing"
	"time"

	sdk "light-media/builtinplugins/internal/sdk"
)

// An invalid delay must not enqueue the item: otherwise repeated failing
// transfer events accumulate unbounded pending refreshes that a later valid
// event flushes with the wrong batch.
func TestDebounceInvalidDelayDoesNotRetainItem(t *testing.T) {
	p := NewPlugin()
	ctx := context.Background()
	stale, freshTitle := "stale", "fresh"
	bad := sdk.MediaRefreshItem{Title: &stale}
	if items, err := p.debounce(ctx, "not-a-delay", bad); err == nil || items != nil {
		t.Fatalf("invalid delay = items %v err %v, want error", items, err)
	}
	if len(p.pending) != 0 || p.inDelay {
		t.Fatalf("invalid delay retained pending=%d inDelay=%v", len(p.pending), p.inDelay)
	}
	fresh := sdk.MediaRefreshItem{Title: &freshTitle}
	items, err := p.debounce(ctx, "0", fresh)
	if err != nil || len(items) != 1 || items[0].Title == nil || *items[0].Title != freshTitle {
		t.Fatalf("next valid event = %+v, %v; want only fresh item", items, err)
	}
}

// Canceling the event that owns the delay drops its pending batch instead of
// retaining stale items for a later transfer event to flush.
func TestDebounceCanceledWaitDropsPendingBatch(t *testing.T) {
	p := NewPlugin()
	ctx, cancel := context.WithCancel(context.Background())
	title := "canceled"
	done := make(chan error, 1)
	go func() {
		_, err := p.debounce(ctx, "10", sdk.MediaRefreshItem{Title: &title})
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		waiting := p.inDelay && len(p.pending) == 1
		p.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("debounce did not enter its wait")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("canceled debounce error = %v", err)
	}
	if len(p.pending) != 0 || p.inDelay || p.deadline != 0 {
		t.Fatalf("canceled wait retained pending=%d inDelay=%v deadline=%v", len(p.pending), p.inDelay, p.deadline)
	}
	freshTitle := "fresh"
	items, err := p.debounce(context.Background(), "0", sdk.MediaRefreshItem{Title: &freshTitle})
	if err != nil || len(items) != 1 || items[0].Title == nil || *items[0].Title != freshTitle {
		t.Fatalf("next event after cancel = %+v, %v", items, err)
	}
}
