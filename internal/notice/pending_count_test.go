package notice

import (
	"context"
	"testing"
	"time"
)

// PendingCount is the idle fast path: it must count queued calls without
// cloning their payloads, and match Pending before and after a drain.
func TestPendingCountTracksQueueWithoutPending(t *testing.T) {
	closed, err := ParseSchedule([]any{map[string]any{"start": "25:00", "end": "25:00"}})
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	queue, err := NewQueue(closed, time.Now, func() bool { return false }, func(context.Context, Call) error {
		sent++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := queue.PendingCount(); got != 0 {
		t.Fatalf("empty pending count = %d", got)
	}
	call := Call{Args: []any{"post_message"}, Kwargs: Object{"title": "queued"}}
	if attempt, err := queue.Send(context.Background(), call); err != nil || !attempt.Queued {
		t.Fatalf("closed-window send = %+v, %v", attempt, err)
	}
	if attempt, err := queue.Send(context.Background(), call); err != nil || !attempt.Queued {
		t.Fatalf("second closed-window send = %+v, %v", attempt, err)
	}
	if got := queue.PendingCount(); got != 2 || len(queue.Pending()) != 2 {
		t.Fatalf("pending count = %d, Pending len = %d, want 2", got, len(queue.Pending()))
	}
	// The count reflects the same FIFO that Tick drains.
	if attempts := queue.Tick(context.Background()); len(attempts) != 0 || queue.PendingCount() != 2 || sent != 0 {
		t.Fatalf("closed-window tick attempts=%d pending=%d sent=%d", len(attempts), queue.PendingCount(), sent)
	}
	if err := queue.SetPeriods([]Period{}); err != nil {
		t.Fatal(err)
	}
	if attempts := queue.Tick(context.Background()); len(attempts) != 2 || queue.PendingCount() != 0 || sent != 2 {
		t.Fatalf("open-window tick attempts=%d pending=%d sent=%d", len(attempts), queue.PendingCount(), sent)
	}
}
