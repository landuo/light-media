package brushflowlanduo

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestDownloadingSlot(t *testing.T) {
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
		if got := downloadingSlot(tc.state); got != tc.want {
			t.Fatalf("%s: downloadingSlot = %v, want %v", tc.name, got, tc.want)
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

func TestDownloadBudgetMatchesOriginalCounting(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	active := "1111111111111111111111111111111111111111"
	paused := "2222222222222222222222222222222222222222"
	complete := "3333333333333333333333333333333333333333"
	records := Rows{
		active:   promotionRecord(task, active, now, .5),
		paused:   promotionRecord(task, paused, now, .5),
		complete: promotionRecord(task, complete, now, 1),
	}
	downloading := promotionTorrent(task, active, now, .5)
	stopped := promotionTorrent(task, paused, now, .5)
	stopped.Raw["state"] = "stoppedDL"
	done := promotionTorrent(task, complete, now, 1)
	done.Raw["state"] = "stalledUP"
	core, _, task := newPromotionCore(t, records, []DownloadState{downloading, stopped, done})
	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	budget, err := core.downloadBudget(context.Background(), task, ts)
	if err != nil {
		t.Fatal(err)
	}
	// Only the normalized "downloading" torrent occupies a slot, as in the
	// original taskDownloadingCount.
	if budget.taskCount != 1 || budget.globalCount != 1 {
		t.Fatalf("slot counting diverged from the original: task=%d global=%d", budget.taskCount, budget.globalCount)
	}
}
