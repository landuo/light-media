package brushflowlanduo

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestBrushSlotActive(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state DownloadState
		want  bool
	}{
		{"qb downloading", DownloadState{Kind: "qbittorrent", Raw: Row{"state": "downloading"}}, true},
		{"qb stalledDL", DownloadState{Kind: "qbittorrent", Raw: Row{"state": "stalledDL"}}, true},
		{"qb queuedDL", DownloadState{Kind: "qbittorrent", Raw: Row{"state": "queuedDL"}}, true},
		{"qb stoppedDL", DownloadState{Kind: "qbittorrent", Raw: Row{"state": "stoppedDL"}}, false},
		{"qb pausedDL", DownloadState{Kind: "qbittorrent", Raw: Row{"state": "pausedDL"}}, false},
		{"qb missing state", DownloadState{Kind: "qbittorrent", Raw: Row{}}, false},
		{"transmission download", DownloadState{Kind: "transmission", Raw: Row{"status": float64(3)}}, true},
		{"transmission stopped", DownloadState{Kind: "transmission", Raw: Row{"status": float64(0)}}, false},
	} {
		if got := brushSlotActive(tc.state); got != tc.want {
			t.Fatalf("%s: brushSlotActive = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func freeWithoutDeadlineRecord(t Task, hash string, now time.Time) Row {
	record := promotionRecord(t, hash, now, .5)
	record["freedate"], record["freedate_diff"] = nil, nil
	record["promotion_free_without_deadline"] = true
	return record
}

func TestPromotionSafeAcceptsVerifiedFreeWithoutDeadline(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	record := freeWithoutDeadlineRecord(task, hash, now)
	core, _, _ := newPromotionCore(t, Rows{hash: record}, nil)
	if !core.promotionSafe(task, record) {
		t.Fatal("a freshly verified free torrent must stay authorized without a deadline")
	}
	stale := clone(record)
	stale["promotion_verified_at"] = float64(now.Unix()) - 3*promotionProbe
	if core.promotionSafe(task, stale) {
		t.Fatal("a stale verification must not authorize the download")
	}
}

func TestCheckMarksReconfirmedFreeForResume(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	record := freeWithoutDeadlineRecord(task, hash, now)
	record["promotion_paused_at"] = float64(now.Unix()) - 3600
	record["promotion_pause_reason"] = promotionPauseVerify
	core, host, _ := newPromotionCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.Check(context.Background(), task.ID(), true); err != nil {
		t.Fatal(err)
	}
	if len(host.pauses) != 0 {
		t.Fatalf("re-confirmed free must not be paused again: %v", host.pauses)
	}
	if len(host.starts) != 0 {
		t.Fatalf("the check phase must not start torrents: %v", host.starts)
	}
	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil || !truth(ts.Values[hash]["promotion_resume_pending"]) {
		t.Fatalf("re-confirmed free torrent was not handed to the brush phase: %v %v", ts.Values[hash], err)
	}
}

func TestResumeVerifiedPausedStartsTorrents(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "cccccccccccccccccccccccccccccccccccccccc"
	record := freeWithoutDeadlineRecord(task, hash, now)
	record["promotion_paused_at"] = float64(now.Unix()) - 3600
	record["promotion_pause_reason"] = promotionPauseVerify
	record["promotion_resume_pending"] = true
	core, host, task := newPromotionCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	started, err := core.resumeVerifiedPaused(context.Background(), task, ts, brushDownloadBudget{taskLimit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(started) != 1 || started[0] != hash {
		t.Fatalf("resume returned %v, want [%s]", started, hash)
	}
	if len(host.starts) != 1 || !slices.Equal(host.starts[0], []string{hash}) {
		t.Fatalf("resume did not start the confirmed torrent: %v", host.starts)
	}
	r := ts.Values[hash]
	if truth(r["promotion_resume_pending"]) || truth(r["promotion_paused_at"]) || text(r["promotion_pause_reason"]) != "" {
		t.Fatalf("pause markers were not cleared after resume: %v", r)
	}
}

func TestDownloadBudgetCountsResumedTorrents(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "dddddddddddddddddddddddddddddddddddddddd"
	record := freeWithoutDeadlineRecord(task, hash, now)
	// The daemon still reports the torrent as stopped right after Start; the
	// budget must count it anyway, or the same round would add past the limit.
	torrent := promotionTorrent(task, hash, now, .5)
	torrent.Raw["state"] = "stoppedDL"
	core, _, task := newPromotionCore(t, Rows{hash: record}, []DownloadState{torrent})
	task.Row["maxdlcount"] = float64(1)
	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	budget, err := core.downloadBudget(context.Background(), task, ts, []string{hash})
	if err != nil {
		t.Fatal(err)
	}
	if budget.taskCount != 1 || budget.blockReason() != "同时下载任务数达到上限 1" {
		t.Fatalf("resumed torrent did not take its slot: count=%d reason=%q", budget.taskCount, budget.blockReason())
	}
}

func TestResumeVerifiedPausedRespectsRemainingSlots(t *testing.T) {
	now := promotionNow()
	hash := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	task := promotionTask()
	record := freeWithoutDeadlineRecord(task, hash, now)
	record["promotion_paused_at"] = float64(now.Unix()) - 3600
	record["promotion_pause_reason"] = promotionPauseVerify
	record["promotion_resume_pending"] = true
	core, host, _ := newPromotionCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})
	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	started, err := core.resumeVerifiedPaused(context.Background(), task, ts, brushDownloadBudget{taskLimit: 5, taskCount: 5})
	if err != nil || len(started) != 0 || len(host.starts) != 0 {
		t.Fatalf("resume ignored the slot limit: started=%v host=%v err=%v", started, host.starts, err)
	}
	if !truth(ts.Values[hash]["promotion_resume_pending"]) {
		t.Fatalf("a torrent that did not fit lost its resume marker: %v", ts.Values[hash])
	}
}
