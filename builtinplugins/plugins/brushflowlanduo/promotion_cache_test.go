package brushflowlanduo

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"
)

// promotionCacheHost reuses the promotionHost fixtures while adding the host
// surfaces the task API calls (save/delete/queue) and an inactive downloader
// switch for the early downloader_unavailable failure path.
type promotionCacheHost struct {
	*promotionHost
	inactive bool
	saved    []Row
}

func (h *promotionCacheHost) Downloader(ctx context.Context, name string) (*Downloader, error) {
	if h.inactive {
		return &Downloader{Name: name, Kind: "qbittorrent", Active: false}, nil
	}
	return h.promotionHost.Downloader(ctx, name)
}

func (h *promotionCacheHost) SaveConfig(_ context.Context, cfg Row) error {
	h.saved = append(h.saved, cfg)
	return nil
}

func (*promotionCacheHost) RefreshSchedules(context.Context, []Service) error { return nil }

func (h *promotionCacheHost) Del(_ context.Context, key string) error {
	delete(h.data, key)
	return nil
}

func (*promotionCacheHost) Queue(context.Context, Task, string) error { return nil }

func newPromotionCacheCore(t *testing.T, records Rows, torrents []DownloadState) (*Core, *promotionCacheHost, Task) {
	t.Helper()
	now := promotionNow()
	task := promotionTask()
	host := &promotionCacheHost{promotionHost: &promotionHost{now: now, data: map[string]json.RawMessage{}, torrents: torrents}}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	host.data[taskKey(task.ID(), "torrents")] = raw
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})
	return core, host, task
}

func promotionCacheAt(t *testing.T, core *Core, id string) float64 {
	t.Helper()
	value, ok := core.Runtime(id)["promotion_next_at"]
	if !ok || value == nil {
		t.Fatalf("promotion_next_at was not cached: %v", core.Runtime(id))
	}
	return number(value)
}

func requirePromotionCacheNear(t *testing.T, core *Core, id string, want time.Time) {
	t.Helper()
	got := promotionCacheAt(t, core, id)
	expect := float64(want.UnixNano()) / 1e9
	if math.Abs(got-expect) > 1e-6 {
		t.Fatalf("promotion_next_at = %.9f, want %.9f", got, expect)
	}
}

func requireNoPromotionCache(t *testing.T, core *Core, id string) {
	t.Helper()
	if value, ok := core.Runtime(id)["promotion_next_at"]; ok && value != nil {
		t.Fatalf("promotion_next_at was not cleared: %v", value)
	}
}

func TestPromotionClockThrottlesUntilNextCheck(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1212121212121212121212121212121212121212"
	record := promotionRecord(task, hash, now, .5)
	// Keep the clock ahead of the deadline margin while retaining a fractional
	// second: the next check is probe_at + 15 minutes = now + 840.5s.
	record["freedate"] = iso(now.Add(2 * time.Hour))
	record["promotion_probe_at"] = float64(now.Unix()) - 60 + .5
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || host.torrentReads != 0 || len(host.deletes) != 0 || len(host.pauses) != 0 {
		t.Fatalf("first tick reads records=%d torrents=%d deletes=%v pauses=%v", host.recordReads, host.torrentReads, host.deletes, host.pauses)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second+500*time.Millisecond))

	// A second tick while the cached clock is still ahead must not touch the
	// host records or run Check at all.
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || host.torrentReads != 0 {
		t.Fatalf("throttled tick read records=%d torrents=%d", host.recordReads, host.torrentReads)
	}

	host.now = now.Add(839 * time.Second)
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || host.torrentReads != 0 {
		t.Fatalf("tick before the fractional boundary read records=%d torrents=%d", host.recordReads, host.torrentReads)
	}

	host.now = now.Add(840*time.Second + 500*time.Millisecond)
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads < 2 || host.torrentReads == 0 {
		t.Fatalf("due tick did not run Check: records=%d torrents=%d", host.recordReads, host.torrentReads)
	}
	// Check ran and refreshed the clock beyond the check time, so an immediate
	// following tick is throttled again.
	next := promotionCacheAt(t, core, task.ID())
	if next <= float64(host.now.UnixNano())/1e9 {
		t.Fatalf("Check left a due clock behind: %.9f <= %.9f", next, float64(host.now.UnixNano())/1e9)
	}
	reads := host.recordReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads {
		t.Fatalf("tick after Check reloaded records: %d -> %d", reads, host.recordReads)
	}
}

func TestPromotionNextKeepsPausedExpiryMargin(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "2020202020202020202020202020202020202020"
	record := promotionRecord(task, hash, now, .5)
	record["promotion_paused_at"] = float64(now.Unix()) - 3600
	record["promotion_pause_reason"] = promotionPauseNotFree
	record["freedate"] = iso(now.Add(30 * time.Minute))
	core, _, task := newPromotionCacheCore(t, Rows{hash: record}, nil)

	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.nextPromotionFrom(context.Background(), task, ts)
	if err != nil || next == nil || !next.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("next = %v (err=%v), want the expiry margin at %v", next, err, now.Add(10*time.Minute))
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(10*time.Minute))
}

func TestPromotionClockChecksWhenEnteringStopMargin(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1313131313131313131313131313131313131313"
	record := promotionRecord(task, hash, now, .5)
	// The deadline margin starts at now+10m, before the probe cadence at now+14m.
	record["freedate"] = iso(now.Add(30 * time.Minute))
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || host.torrentReads != 0 || len(host.deletes) != 0 {
		t.Fatalf("first tick reads records=%d torrents=%d deletes=%v", host.recordReads, host.torrentReads, host.deletes)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(10*time.Minute))

	host.now = now.Add(9 * time.Minute)
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || len(host.deletes) != 0 {
		t.Fatalf("tick before the margin read records=%d deletes=%v", host.recordReads, host.deletes)
	}

	host.now = now.Add(10 * time.Minute)
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if len(host.deletes) != 1 || len(host.deletes[0]) != 1 || host.deletes[0][0] != hash {
		t.Fatalf("tick inside the stop margin did not delete %s: %v", hash, host.deletes)
	}
	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil || !truth(ts.Values[hash]["deleted"]) {
		t.Fatalf("margin delete was not recorded: %v %v", ts.Values[hash], err)
	}
}

func TestPromotionClockKeepsConfirmedUndatedFreeOnProbeCadence(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1414141414141414141414141414141414141414"
	record := freeWithoutDeadlineRecord(task, hash, now)
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || host.torrentReads != 0 {
		t.Fatalf("confirmed undated free record triggered an immediate Check: records=%d torrents=%d", host.recordReads, host.torrentReads)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))

	host.now = now.Add(839 * time.Second)
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != 1 || host.torrentReads != 0 {
		t.Fatalf("undated free record re-read before its probe cadence: records=%d torrents=%d", host.recordReads, host.torrentReads)
	}

	host.now = now.Add(840 * time.Second)
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads < 2 || host.torrentReads == 0 {
		t.Fatalf("undated free record was not probed on time: records=%d torrents=%d", host.recordReads, host.torrentReads)
	}
}

func TestPromotionClockFailureClearsCacheAndRetries(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1515151515151515151515151515151515151515"
	record := promotionRecord(task, hash, now, .5)
	record["freedate"] = iso(now.Add(2 * time.Hour))
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))

	// A normal scheduled Check fails with downloader_unavailable before it
	// reads records. The previously cached future clock must not survive.
	host.inactive = true
	if err := core.Check(context.Background(), task.ID(), true); err != nil {
		t.Fatalf("downloader_unavailable check returned an error: %v", err)
	}
	rt := core.Runtime(task.ID())
	if number(rt["promotion_failures"]) != 1 || number(rt["promotion_retry_at"]) <= float64(now.Unix()) {
		t.Fatalf("failure backoff was not recorded: %v", rt)
	}
	requireNoPromotionCache(t, core, task.ID())

	// Before the 60s retry gate the clock neither reads records nor retries.
	host.now = now.Add(30 * time.Second)
	reads, torrentReads := host.recordReads, host.torrentReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads || host.torrentReads != torrentReads {
		t.Fatalf("retry gate was ignored: records=%d->%d torrents=%d->%d", reads, host.recordReads, torrentReads, host.torrentReads)
	}

	// At retry_at the check must run even though the records are calm and the
	// pre-failure cached clock would still have been in the future.
	host.now = now.Add(60 * time.Second)
	host.inactive = false
	reads, torrentReads = host.recordReads, host.torrentReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads <= reads || host.torrentReads <= torrentReads {
		t.Fatalf("failure retry did not run Check: records=%d->%d torrents=%d->%d", reads, host.recordReads, torrentReads, host.torrentReads)
	}
	rt = core.Runtime(task.ID())
	if number(rt["promotion_failures"]) != 0 || number(rt["promotion_retry_at"]) != 0 {
		t.Fatalf("successful retry kept the failure backoff: %v", rt)
	}
	requirePromotionCacheNear(t, core, task.ID(), host.now.Add(780*time.Second))
	runs, err := core.runs(context.Background(), task.ID())
	if err != nil || len(runs) != 2 {
		t.Fatalf("expected a failed and a successful check run, got %d (%v)", len(runs), err)
	}
	ts, err := core.records(context.Background(), task.ID(), "torrents")
	if err != nil || truth(ts.Values[hash]["deleted"]) {
		t.Fatalf("retry lost the still-downloading record: %v %v", ts.Values[hash], err)
	}
	// The refreshed clock now throttles the next tick again.
	reads = host.recordReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads {
		t.Fatalf("tick after successful retry reloaded records: %d -> %d", reads, host.recordReads)
	}
}

func TestPromotionCacheInvalidatedByTaskEdit(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1616161616161616161616161616161616161616"
	record := promotionRecord(task, hash, now, .5)
	record["freedate"] = iso(now.Add(2 * time.Hour))
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))

	raw := clone(task.Row)
	raw["name"] = "家园改名"
	res, err := core.UpdateTask(context.Background(), task.ID(), raw)
	if err != nil || !res.Success {
		t.Fatalf("UpdateTask failed: %v %v", res, err)
	}
	requireNoPromotionCache(t, core, task.ID())
	if got := core.Config().Tasks[0].Name(); got != "家园改名" {
		t.Fatalf("task edit was not applied: %q", got)
	}

	// The first promotion tick after the edit must recompute from the records
	// instead of skipping on the pre-edit clock.
	reads := host.recordReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads+1 {
		t.Fatalf("tick after task edit did not reload records: %d -> %d", reads, host.recordReads)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))
}

func TestPromotionCacheClearedWhenTaskStateChanges(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1717171717171717171717171717171717171717"
	record := promotionRecord(task, hash, now, .5)
	record["freedate"] = iso(now.Add(2 * time.Hour))
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, []DownloadState{promotionTorrent(task, hash, now, .5)})

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))

	res, err := core.StateTask(context.Background(), task.ID(), false)
	if err != nil || !res.Success {
		t.Fatalf("disabling task failed: %v %v", res, err)
	}
	requireNoPromotionCache(t, core, task.ID())
	reads := host.recordReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads {
		t.Fatalf("disabled task read records on the promotion clock: %d -> %d", reads, host.recordReads)
	}

	res, err = core.StateTask(context.Background(), task.ID(), true)
	if err != nil || !res.Success {
		t.Fatalf("enabling task failed: %v %v", res, err)
	}
	requireNoPromotionCache(t, core, task.ID())
	reads = host.recordReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads+1 {
		t.Fatalf("re-enabled task did not recompute its clock: %d -> %d", reads, host.recordReads)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))
}

func TestPromotionCacheClearedOnClearAndDeleteTask(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	hash := "1818181818181818181818181818181818181818"
	record := promotionRecord(task, hash, now, .5)
	record["freedate"] = iso(now.Add(2 * time.Hour))
	core, host, task := newPromotionCacheCore(t, Rows{hash: record}, nil)

	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))

	res, err := core.ClearTask(context.Background(), task.ID())
	if err != nil || !res.Success {
		t.Fatalf("ClearTask failed: %v %v", res, err)
	}
	requireNoPromotionCache(t, core, task.ID())
	reads, torrentReads := host.recordReads, host.torrentReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads+1 || host.torrentReads != torrentReads {
		t.Fatalf("cleared task read records=%d->%d torrents=%d->%d", reads, host.recordReads, torrentReads, host.torrentReads)
	}
	// With no records left the clock waits one idle interval instead of
	// re-reading every minute.
	requirePromotionCacheNear(t, core, task.ID(), host.now.Add(promotionIdleInterval))
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads+1 {
		t.Fatalf("idle empty task re-read records: %d -> %d", reads+1, host.recordReads)
	}

	res, err = core.DeleteTask(context.Background(), task.ID())
	if err != nil || !res.Success {
		t.Fatalf("DeleteTask failed: %v %v", res, err)
	}
	if len(core.Config().Tasks) != 0 || len(core.Runtime(task.ID())) != 0 {
		t.Fatalf("deleted task kept config=%v runtime=%v", core.Config().Tasks, core.Runtime(task.ID()))
	}
	reads = host.recordReads
	if err := core.CheckPromotion(context.Background(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if host.recordReads != reads {
		t.Fatalf("deleted task was read by the promotion clock: %d -> %d", reads, host.recordReads)
	}
}

func TestPromotionCacheInvalidatedByBrush(t *testing.T) {
	ctx := context.Background()
	host := brushCapacityFixture(nil, nil)
	now := host.Now()
	task := Task{Row{"id": "ubits", "name": "UBits", "site_id": 1, "downloader": "qb", "enabled": true,
		"del_no_free": true, "freeleech": "free", "timezone_offset": 0, "maxdlcount": 5}}
	hash := "1919191919191919191919191919191919191919"
	record := promotionRecord(task, hash, now, .5)
	record["freedate"] = iso(now.Add(2 * time.Hour))
	if err := host.Put(ctx, taskKey(task.ID(), "torrents"), Rows{hash: record}); err != nil {
		t.Fatal(err)
	}
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})

	if err := core.CheckPromotion(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))

	// This brush round does not add a torrent, but it persists the refreshed
	// record set; the cached clock must be dropped so a newly downloaded
	// promotion deadline is seen on the next tick.
	if err := core.Brush(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requireNoPromotionCache(t, core, task.ID())
	if err := core.CheckPromotion(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(840*time.Second))
}

type promotionCacheBrushHost struct {
	*brushCapacityHost
	now time.Time
}

func (h *promotionCacheBrushHost) Now() time.Time { return h.now }

func TestPromotionClockCachesEmptyRecordsUntilBrush(t *testing.T) {
	ctx := context.Background()
	now := promotionNow()
	host := &promotionCacheBrushHost{brushCapacityHost: brushCapacityFixture(nil, nil), now: now}
	task := Task{Row{"id": "ubits", "name": "UBits", "site_id": 1, "downloader": "qb", "enabled": true,
		"del_no_free": true, "freeleech": "free", "timezone_offset": 0, "maxdlcount": 5}}
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})

	if err := core.CheckPromotion(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(promotionIdleInterval))

	// No records: the idle clock is kept as long as nothing changes the data.
	host.now = now.Add(100 * time.Second)
	if err := core.CheckPromotion(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), now.Add(promotionIdleInterval))

	// Brush may add a torrent even when the stored record set is empty, so its
	// persisted run invalidates the idle clock immediately.
	if err := core.Brush(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requireNoPromotionCache(t, core, task.ID())
	if err := core.CheckPromotion(ctx, task.ID()); err != nil {
		t.Fatal(err)
	}
	requirePromotionCacheNear(t, core, task.ID(), host.now.Add(promotionIdleInterval))
}
