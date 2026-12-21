package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"light-media/internal/notice"
)

func closedNoticePeriods(t *testing.T) []notice.Period {
	t.Helper()
	periods, err := notice.ParseSchedule([]any{map[string]any{"start": "25:00", "end": "25:00"}})
	if err != nil {
		t.Fatal(err)
	}
	return periods
}

// An idle notice queue must not ask for periods or deep-copy them.
func TestOriginalNoticeTickSkipsPeriodsWhenIdle(t *testing.T) {
	queue, err := notice.NewQueue(closedNoticePeriods(t), time.Now, func() bool { return false }, func(context.Context, notice.Call) error {
		t.Fatal("idle queue ran a sender")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	originalNoticeTick(context.Background(), queue, func(context.Context) error {
		reads++
		return nil
	}, nil)
	if reads != 0 {
		t.Fatalf("idle notice tick read periods %d times", reads)
	}
}

// A queued call applies the latest window (hot reload can open it) on the next
// tick; a period read error leaves the call queued without attempting delivery.
func TestOriginalNoticeTickAppliesPeriodsForPendingCall(t *testing.T) {
	closed := closedNoticePeriods(t)
	var sent []string
	queue, err := notice.NewQueue(closed, time.Now, func() bool { return false }, func(_ context.Context, call notice.Call) error {
		sent = append(sent, call.Kwargs["title"].(string))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempt, err := queue.Send(context.Background(), notice.Call{Args: []any{"post_message"}, Kwargs: notice.Object{"title": "queued"}}); err != nil || attempt.Queued != true {
		t.Fatalf("closed-window send = %+v, %v", attempt, err)
	}
	reads := 0
	readErr := errors.New("period read failed")
	originalNoticeTick(context.Background(), queue, func(context.Context) error {
		reads++
		return readErr
	}, nil)
	if reads != 1 || queue.PendingCount() != 1 || len(sent) != 0 {
		t.Fatalf("failed period read: reads=%d pending=%d sent=%v", reads, len(queue.Pending()), sent)
	}
	originalNoticeTick(context.Background(), queue, func(context.Context) error {
		reads++
		return queue.SetPeriods([]notice.Period{})
	}, func() { t.Fatal("notice send reported a callback error") })
	if reads != 2 || queue.PendingCount() != 0 || len(sent) != 1 || sent[0] != "queued" {
		t.Fatalf("open-window tick: reads=%d pending=%d sent=%v", reads, len(queue.Pending()), sent)
	}
}

// An idle queue's ticker must not read the cached period snapshot or deep-copy
// it via SetPeriods; compare the original per-tick work with the fast path.
func BenchmarkOriginalNoticeIdleTick(b *testing.B) {
	periods, err := notice.ParseSchedule([]any{
		map[string]any{"start": "25:00", "end": "25:00"},
		map[string]any{"start": "26:00", "end": "26:00"},
		map[string]any{"start": "27:00", "end": "27:00"},
	})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now
	stopped := func() bool { return false }
	newQueue := func() *notice.Queue {
		queue, err := notice.NewQueue(periods, now, stopped, nil)
		if err != nil {
			b.Fatal(err)
		}
		return queue
	}
	b.Run("fast-path", func(b *testing.B) {
		queue := newQueue()
		for b.Loop() {
			originalNoticeTick(context.Background(), queue, func(context.Context) error { return nil }, nil)
		}
	})
	b.Run("legacy-idle", func(b *testing.B) {
		queue := newQueue()
		for b.Loop() {
			if err := queue.SetPeriods(periods); err != nil {
				b.Fatal(err)
			}
			queue.Tick(context.Background())
		}
	})
	// A backlog waiting for its allowed window used to make the idle guard
	// deep-copy every queued call through Pending(); PendingCount avoids that.
	newBacklog := func(b *testing.B) *notice.Queue {
		b.Helper()
		queue := newQueue()
		for i := 0; i < 20; i++ {
			if _, err := queue.Send(context.Background(), notice.Call{Args: []any{"post_message"}, Kwargs: notice.Object{"title": "queued"}}); err != nil {
				b.Fatal(err)
			}
		}
		if queue.PendingCount() != 20 {
			b.Fatalf("backlog = %d, want 20", queue.PendingCount())
		}
		return queue
	}
	b.Run("pending-backlog-fast", func(b *testing.B) {
		queue := newBacklog(b)
		for b.Loop() {
			originalNoticeTick(context.Background(), queue, func(context.Context) error { return nil }, nil)
		}
	})
	b.Run("pending-backlog-legacy-pending-copy", func(b *testing.B) {
		queue := newBacklog(b)
		for b.Loop() {
			if len(queue.Pending()) == 0 {
				b.Fatal("backlog unexpectedly empty")
			}
			if err := queue.SetPeriods(periods); err != nil {
				b.Fatal(err)
			}
			queue.Tick(context.Background())
		}
	})
}

func TestOriginalNoticePeriodsEqual(t *testing.T) {
	parse := func(value any) []notice.Period {
		t.Helper()
		periods, err := notice.ParseSchedule(value)
		if err != nil {
			t.Fatal(err)
		}
		return periods
	}
	left := parse([]any{map[string]any{"start": "08:00", "end": "09:30"}})
	if !originalNoticePeriodsEqual(left, parse([]any{map[string]any{"start": "8:00", "end": "9:30"}})) {
		t.Fatal("numerically equal periods compared unequal")
	}
	if originalNoticePeriodsEqual(left, parse([]any{map[string]any{"start": "08:00", "end": "09:31"}})) {
		t.Fatal("changed period compared equal")
	}
	if originalNoticePeriodsEqual(left, nil) {
		t.Fatal("non-empty periods compared equal to empty")
	}
}
