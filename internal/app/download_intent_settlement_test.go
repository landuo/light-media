package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"light-media/internal/catalog"
)

func settlementIntent(t *testing.T, a *App, id string) Intent {
	t.Helper()
	return Intent{ID: id, Media: catalog.Media{ID: 206484, MediaType: "tv", Title: "诛仙"}, Season: 4, Episodes: []int{14}, State: "planned", SubscriptionID: "missing-subscription", CreatedAt: now(), UpdatedAt: now()}
}

func settlementReserve(t *testing.T, a *App, in Intent) {
	t.Helper()
	if _, err := a.Store.DB.ExecContext(context.Background(), `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`,
		mediaKey(in.Media), in.Season, in.Episodes[0], in.ID); err != nil {
		t.Fatal(err)
	}
}

func settlementCounts(t *testing.T, a *App, intentID string) (intentState string, reservations int) {
	t.Helper()
	if err := a.Store.DB.QueryRow(`SELECT state FROM downloadhistory WHERE uid=?`, intentID).Scan(&intentState); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM reservations WHERE intent_id=?`, intentID).Scan(&reservations); err != nil {
		t.Fatal(err)
	}
	return intentState, reservations
}

// Production E14: the subscription's MWeb intent failed in prepareDownloadContext
// (RESOURCE_METADATA_FAILED) before Add. Its job is terminal but the intent stayed
// planned and kept the season/episode reservation, so the later downloaded ADWeb
// file could neither be auto-imported nor manually organized.
func TestFailedUnsubmittedDownloadReleasesReservation(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	in := settlementIntent(t, a, "dl_stale_e14")
	if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
		t.Fatal(err)
	}
	settlementReserve(t, a, in)

	job, err := a.enqueue(ctx, "download", map[string]string{"id": in.ID}, "wf_stale")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := a.claimJob(ctx, generalJobs)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("claim = %+v, %v; want %s", claimed, err, job.ID)
	}
	a.runClaimedJob(ctx, claimed)

	var state, code string
	if err = a.Store.DB.QueryRow(`SELECT state,error_code FROM jobs WHERE id=?`, job.ID).Scan(&state, &code); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Fatalf("download job state = %s; expected terminal failure", state)
	}
	intentState, reservations := settlementCounts(t, a, in.ID)
	if intentState != "failed" || reservations != 0 {
		t.Fatalf("stale planned intent was not settled: state=%s reservations=%d", intentState, reservations)
	}
	var current Intent
	if err = a.Store.Get(ctx, "intent", in.ID, &current); err != nil || current.Error == "" {
		t.Fatalf("settled intent lost its failure reason: %+v %v", current, err)
	}
}

func TestFailedMetadataDownloadSettlesIntentWithReason(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	in := settlementIntent(t, a, "dl_metadata_e14")
	if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
		t.Fatal(err)
	}
	settlementReserve(t, a, in)
	job, err := a.enqueue(ctx, "download", map[string]string{"id": in.ID}, "wf_metadata")
	if err != nil {
		t.Fatal(err)
	}
	const reason = "下载资源元数据解析失败，请检查资源识别配置"
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='failed',error_code='RESOURCE_METADATA_FAILED',error_message=? WHERE id=?`, reason, job.ID); err != nil {
		t.Fatal(err)
	}
	settled, err := a.settleFailedDownloadIntent(ctx, job, "")
	if err != nil || !settled {
		t.Fatalf("settle = %v, %v", settled, err)
	}
	intentState, reservations := settlementCounts(t, a, in.ID)
	if intentState != "failed" || reservations != 0 {
		t.Fatalf("state=%s reservations=%d", intentState, reservations)
	}
	var current Intent
	if err = a.Store.Get(ctx, "intent", in.ID, &current); err != nil || current.Error != reason {
		t.Fatalf("error = %q, want %q (%v)", current.Error, reason, err)
	}
}

func TestFailedDownloadWithActiveJobKeepsReservation(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	in := settlementIntent(t, a, "dl_active_e14")
	if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
		t.Fatal(err)
	}
	settlementReserve(t, a, in)
	if _, err := a.enqueue(ctx, "download", map[string]string{"id": in.ID}, "wf_active"); err != nil {
		t.Fatal(err)
	}
	settled, err := a.settleUnsubmittedDownloadIntent(ctx, in.ID, "")
	if err != nil || settled {
		t.Fatalf("active job was settled: %v, %v", settled, err)
	}
	intentState, reservations := settlementCounts(t, a, in.ID)
	if intentState != "planned" || reservations != 1 {
		t.Fatalf("active download lost ownership: state=%s reservations=%d", intentState, reservations)
	}
}

func TestKnownRejectedDownloadKeepsHistoricalPlannedShape(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	in := settlementIntent(t, a, "dl_rejected_e14")
	if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
		t.Fatal(err)
	}
	settlementReserve(t, a, in)
	job, err := a.enqueue(ctx, "download", map[string]string{"id": in.ID}, "wf_rejected")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='failed',error_code='REVIEW_DOWNLOAD_REJECTED',error_message='refused' WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	settled, err := a.settleUnsubmittedDownloadIntent(ctx, in.ID, "")
	if err != nil || settled {
		t.Fatalf("known no-effect refusal was settled: %v, %v", settled, err)
	}
	intentState, reservations := settlementCounts(t, a, in.ID)
	if intentState != "planned" || reservations != 1 {
		t.Fatalf("historical planned shape changed: state=%s reservations=%d", intentState, reservations)
	}
}

func TestStartupSettlesStalePlannedDownloadIntent(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	live := settlementIntent(t, a, "dl_stale_startup")
	live.SubscriptionID = "sub-startup"
	if err := a.Store.Put(ctx, "intent", live.ID, live); err != nil {
		t.Fatal(err)
	}
	settlementReserve(t, a, live)
	job, err := a.enqueue(ctx, "download", map[string]string{"id": live.ID}, "wf_startup")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='failed',error_code='RESOURCE_METADATA_FAILED',error_message=? WHERE id=?`, "下载资源元数据解析失败", job.ID); err != nil {
		t.Fatal(err)
	}
	// An active acquisition for another episode is not near this intent.
	other := settlementIntent(t, a, "dl_active_startup")
	other.Episodes = []int{15}
	if err := a.Store.Put(ctx, "intent", other.ID, other); err != nil {
		t.Fatal(err)
	}
	settlementReserve(t, a, other)
	if _, err = a.enqueue(ctx, "download", map[string]string{"id": other.ID}, "wf_other"); err != nil {
		t.Fatal(err)
	}
	settled, err := a.settleStaleDownloadIntents(ctx)
	if err != nil || settled != 1 {
		t.Fatalf("settleStaleDownloadIntents = %d, %v; want 1", settled, err)
	}
	intentState, reservations := settlementCounts(t, a, live.ID)
	if intentState != "failed" || reservations != 0 {
		t.Fatalf("stale intent state=%s reservations=%d", intentState, reservations)
	}
	otherState, otherReservations := settlementCounts(t, a, other.ID)
	if otherState != "planned" || otherReservations != 1 {
		t.Fatalf("active intent changed: state=%s reservations=%d", otherState, otherReservations)
	}
	if settled, err = a.settleStaleDownloadIntents(ctx); err != nil || settled != 0 {
		t.Fatalf("second pass = %d, %v", settled, err)
	}
}

func TestSettlementSkipsChatAndAcquisitionIntents(t *testing.T) {
	for _, shape := range []string{"chat", "acquisition"} {
		t.Run(shape, func(t *testing.T) {
			a := newTestApp(t)
			ctx := context.Background()
			in := settlementIntent(t, a, "dl_"+shape)
			if shape == "chat" {
				in.ChatDownload = true
			} else {
				in.SubscriptionAcquisition = "acq-root"
			}
			if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
				t.Fatal(err)
			}
			settlementReserve(t, a, in)
			job, err := a.enqueue(ctx, "download", map[string]string{"id": in.ID}, "wf_"+shape)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='failed',error_code='RESOURCE_METADATA_FAILED',error_message='failed' WHERE id=?`, job.ID); err != nil {
				t.Fatal(err)
			}
			settled, err := a.settleUnsubmittedDownloadIntent(ctx, in.ID, "")
			if err != nil || settled {
				t.Fatalf("%s intent was settled: %v, %v", shape, settled, err)
			}
			intentState, reservations := settlementCounts(t, a, in.ID)
			if intentState != "planned" || reservations != 1 {
				t.Fatalf("%s intent lost its own recovery path: state=%s reservations=%d", shape, intentState, reservations)
			}
		})
	}
}

// The production E14 symptom: after the failed subscription download, a manual
// organize of the already downloaded file failed with IMPORT_CONFLICT
// "影片或季集被其他任务占用". Once the stale intent is settled, the same manual
// organize must prepare and publish the episode.
func TestSettledStaleIntentAllowsManualOrganize(t *testing.T) {
	a, source, library := importTestApp(t)
	identity := importFixture(t, a, "tv")
	importCache(t, a, "season:123:1", catalog.Season{SeriesID: 123, SeasonNumber: 1, Episodes: []catalog.Episode{{SeasonNumber: 1, EpisodeNumber: 14}}})
	path := filepath.Join(source, "Test.Series.S01E14.mkv")
	importWrite(t, path, []byte("synthetic episode fourteen"))
	targetDir := filepath.Join(library, "测试剧集 (2024)", "Season 1")
	if err := os.MkdirAll(targetDir, 0750); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	one := 1
	stale := Intent{ID: "dl_stale_manual", Media: identity, Season: 1, Episodes: []int{14}, State: "planned", SubscriptionID: "missing-subscription", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", stale.ID, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 1, 14, stale.ID); err != nil {
		t.Fatal(err)
	}
	job, err := a.enqueue(ctx, "download", map[string]string{"id": stale.ID}, "wf_stale_manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='failed',error_code='RESOURCE_METADATA_FAILED',error_message=? WHERE id=?`, "下载资源元数据解析失败", job.ID); err != nil {
		t.Fatal(err)
	}
	if settled, err := a.settleStaleDownloadIntents(ctx); err != nil || settled != 1 {
		t.Fatalf("settleStaleDownloadIntents = %d, %v", settled, err)
	}
	request := manualOrganizeRequest{Paths: []string{path}, TargetPath: targetDir, Mode: "hardlink", MediaType: "tv", TMDBID: identity.ID, Season: &one, Scraping: importFlag(false)}
	out, err := a.manualOrganize(ctx, request)
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
		t.Fatalf("manual organize after settlement = %+v, %v", out, err)
	}
	plan, run := historyUpsertAttempt(t, a, out.Items[0].JobID)
	if len(plan.Files) != 1 || plan.Files[0].Season != 1 || len(plan.Files[0].Episodes) != 1 || plan.Files[0].Episodes[0] != 14 {
		t.Fatalf("wrong plan selection: %+v", plan.Files)
	}
	reorgRunJob(t, a, run)
	entries, err := os.ReadDir(filepath.Dir(plan.Files[0].Target))
	if err != nil || len(entries) == 0 {
		t.Fatalf("episode was not published: %v %v", entries, err)
	}
	var historyID string
	if err := a.Store.DB.QueryRow(`SELECT id FROM transferhistory WHERE dest=?`, plan.Files[0].Target).Scan(&historyID); err != nil {
		t.Fatalf("successful history missing: %v", err)
	}
}
