package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A completed download whose download directory matches no rule stays in its
// save location. Organizing it explicitly from the file manager must not be
// rejected by the missing automatic rule: the manual plan takes over the
// download's destination and reservation so the same source is not imported
// twice, and the download record reflects the actual target.
func TestManualOrganizeAdoptsCompletedDownloadWithoutDirectoryRule(t *testing.T) {
	a, source, target := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	path := filepath.Join(source, "no-rule", "Downloaded.2024.mkv")
	importWrite(t, path, []byte("completed download without a matched rule"))
	intent := Intent{ID: "dl-no-rule", Media: identity, State: "downloaded", DownloadPath: source, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 0, 0, intent.ID); err != nil {
		t.Fatal(err)
	}
	out, err := a.manualOrganize(ctx, manualOrganizeRequest{
		Paths: []string{path}, TargetPath: target, Mode: "hardlink",
		MediaType: "movie", TMDBID: identity.ID, Scraping: importFlag(false),
	})
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
		t.Fatalf("manual organize of a completed no-rule download = %+v, %v", out, err)
	}
	plan, job := historyUpsertAttempt(t, a, out.Items[0].JobID)
	if plan.IntentID != intent.ID {
		t.Fatalf("manual plan did not adopt the completed download owner: %+v", plan)
	}
	reorgRunJob(t, a, job)
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "imported" || current.RootID != plan.RootID || current.ImportPlanID != plan.ID || current.Error != "" {
		t.Fatalf("completed download was not bound to the manual target: %+v", current)
	}
	var status int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT status FROM transferhistory WHERE src=?`, path).Scan(&status); err != nil || status != 1 {
		t.Fatalf("manual history status=%d err=%v", status, err)
	}
	var reservations int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM reservations WHERE intent_id=?`, intent.ID).Scan(&reservations); err != nil || reservations != 0 {
		t.Fatalf("adopted reservation was not released: count=%d err=%v", reservations, err)
	}
	if _, err := os.Stat(plan.Files[0].Target); err != nil {
		t.Fatalf("manual target was not published: %v", err)
	}
}

// A download that already selected a rule root may be manually organized to
// that same root. Its plan must still bind the download, otherwise a partial
// multiepisode import leaves the intent planless and open to a second automatic
// plan. The original root and rule stay recorded.
func TestManualOrganizeBindsCompletedDownloadWithMatchingRuleRoot(t *testing.T) {
	a, source, target := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	path := filepath.Join(source, "rule-root", "Downloaded.2024.mkv")
	importWrite(t, path, []byte("completed download with an automatic root"))
	rule := DirectoryRule{ID: "rule-root", Name: "规则根目录", SourcePath: source, RootID: "root", MediaType: "movie", Mode: "hardlink", MonitorType: "monitor", Enabled: true}
	a.config.Directories = []DirectoryRule{rule}
	intent := Intent{ID: "dl-rule-root", Media: identity, State: "downloaded", DownloadPath: source, DirectoryID: rule.ID, RootID: "root", ImportMode: "hardlink", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 0, 0, intent.ID); err != nil {
		t.Fatal(err)
	}
	out, err := a.manualOrganize(ctx, manualOrganizeRequest{
		Paths: []string{path}, TargetPath: target, Mode: "hardlink",
		MediaType: "movie", TMDBID: identity.ID, Scraping: importFlag(false),
	})
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 {
		t.Fatalf("manual organize at the rule root = %+v, %v", out, err)
	}
	plan, _ := historyUpsertAttempt(t, a, out.Items[0].JobID)
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.ImportPlanID != plan.ID || current.RootID != "root" || current.DirectoryID != rule.ID || current.Error != "" {
		t.Fatalf("manual plan at a matching root did not bind the download: %+v", current)
	}
}

// Cancelling a queued manual organize must return the completed download to
// its pre-adoption state and keep its reservation. Otherwise the download is
// permanently stuck on a cancelled plan and can never be imported again.
func TestCancelledAdoptedDownloadRestoresOwnershipForRetry(t *testing.T) {
	a, source, target := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	path := filepath.Join(source, "cancel-retry", "Downloaded.2024.mkv")
	importWrite(t, path, []byte("completed download waiting for a cancelled manual organize"))
	intent := Intent{ID: "dl-cancel-retry", Media: identity, State: "downloaded", DownloadPath: source, ImportMode: "hardlink", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 0, 0, intent.ID); err != nil {
		t.Fatal(err)
	}
	request := manualOrganizeRequest{
		Paths: []string{path}, TargetPath: target, Mode: "hardlink",
		MediaType: "movie", TMDBID: identity.ID, Scraping: importFlag(false),
	}
	out, err := a.manualOrganize(ctx, request)
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 {
		t.Fatalf("initial manual organize = %+v, %v", out, err)
	}
	plan, job := historyUpsertAttempt(t, a, out.Items[0].JobID)
	if plan.IntentID != intent.ID {
		t.Fatalf("queued plan did not adopt the download: %+v", plan)
	}
	if _, err := a.cancelOrganizeQueueFile(ctx, plan.Files[0].ID); err != nil {
		t.Fatalf("cancel queued import: %v", err)
	}
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "downloaded" || current.RootID != "" || current.ImportMode != "hardlink" || current.ImportPlanID != "" || current.Error != "" {
		t.Fatalf("cancelled plan left the download bound: %+v", current)
	}
	var reservations int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM reservations WHERE intent_id=?`, intent.ID).Scan(&reservations); err != nil || reservations != 1 {
		t.Fatalf("cancel dropped the download reservation: count=%d err=%v", reservations, err)
	}
	out, err = a.manualOrganize(ctx, request)
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 {
		t.Fatalf("manual organize after cancel = %+v, %v", out, err)
	}
	plan, job = historyUpsertAttempt(t, a, out.Items[0].JobID)
	reorgRunJob(t, a, job)
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "imported" || current.RootID != plan.RootID || current.ImportPlanID != plan.ID || current.Error != "" {
		t.Fatalf("retry did not complete the download: %+v", current)
	}
	var assets int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_asset`).Scan(&assets); err != nil || assets != 1 {
		t.Fatalf("retry published %d assets, err=%v", assets, err)
	}
}

// The visible failed record from the old behavior must also be repairable from
// its own "reorganize" action: the failed plan carries no intent ID, while the
// completed download still owns its reservation. The retry must adopt that
// ownership and replace the failure with a successful record.
func TestFailedHistoryRetryAdoptsCompletedDownloadWithoutDirectoryRule(t *testing.T) {
	a, source, target := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	path := filepath.Join(source, "Failed.History.2024.mkv")
	importWrite(t, path, []byte("completed download awaiting a history retry"))
	intent := Intent{ID: "dl-failed-history", Media: identity, State: "downloaded", DownloadPath: source, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 0, 0, intent.ID); err != nil {
		t.Fatal(err)
	}
	failed := ImportPlan{
		ID: "plan_failed_no_rule", WorkflowID: "wf_failed_no_rule", Media: identity,
		RootID: "root", Mode: "hardlink", State: "failed", CreatedAt: now(),
		Files: []PlanFile{{ID: "file_failed_no_rule", Source: path, Target: filepath.Join(target, "failed.mkv"), Status: "blocked", Reason: "下载已完成；此下载目录未配置启用的整理规则"}},
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := txPut(ctx, tx, "import_plan", failed.ID, failed); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := writeTransferHistoryMPTx(ctx, tx, transferHistoryMPInput{Plan: failed, File: failed.Files[0], Job: Job{ID: "job_failed_no_rule"}, Success: false, Message: failed.Files[0].Reason}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var historyID string
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT id FROM transferhistory WHERE src=?`, path).Scan(&historyID); err != nil {
		t.Fatal(err)
	}
	out, err := a.manualOrganize(ctx, manualOrganizeRequest{
		HistoryIDs: []string{historyID}, TargetPath: target, Mode: "hardlink",
		MediaType: "movie", TMDBID: identity.ID, Scraping: importFlag(false),
	})
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
		t.Fatalf("history retry of a completed no-rule download = %+v, %v", out, err)
	}
	plan, job := historyUpsertAttempt(t, a, out.Items[0].JobID)
	if plan.IntentID != intent.ID {
		t.Fatalf("history retry did not adopt the completed download: %+v", plan)
	}
	reorgRunJob(t, a, job)
	var status int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT status FROM transferhistory WHERE src=?`, path).Scan(&status); err != nil || status != 1 {
		t.Fatalf("history retry did not replace the failure: status=%d err=%v", status, err)
	}
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "imported" || current.ImportPlanID != plan.ID || current.Error != "" {
		t.Fatalf("history retry did not complete the download: %+v", current)
	}
}

// An enabled directory rule covering the finished file may claim it even when
// the download itself selected no matching rule. The rule's own authorization
// replaces the empty download rule, and the download hands over its slot.
func TestDirectoryMonitorClaimsCompletedDownloadWithoutDownloadRule(t *testing.T) {
	a, source, _ := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	rule := DirectoryRule{ID: "watch-no-rule", Name: "测试目录", SourcePath: source, RootID: "root", MediaType: "movie", Mode: "hardlink", MonitorType: "monitor", Enabled: true, IncludeExisting: true}
	a.config.Directories = []DirectoryRule{rule}
	intent := Intent{ID: "dl-watch-no-rule", Media: identity, State: "downloaded", DownloadPath: source, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 0, 0, intent.ID); err != nil {
		t.Fatal(err)
	}
	p := directoryMovieFile(t, source)
	directoryPoll(t, a, rule)
	directoryAge(t, a, rule, p)
	directoryPoll(t, a, rule)
	f := directoryRecognize(t, a, rule, p)
	job, err := a.claimImportJob(t.Context())
	if err != nil || job.ID != f.JobID {
		t.Fatalf("job=%+v err=%v", job, err)
	}
	a.runClaimedJob(t.Context(), job)
	directoryPoll(t, a, rule)
	if got := directoryObservation(t, a, rule, p); got.State != "imported" {
		t.Fatalf("monitor claim not recorded: %+v", got)
	}
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "imported" || current.RootID != "root" || current.ImportPlanID == "" || current.Error != "" {
		t.Fatalf("directory rule did not take over the completed download: %+v", current)
	}
	var status int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT status FROM transferhistory WHERE src=?`, p).Scan(&status); err != nil || status != 1 {
		t.Fatalf("monitor organize history status=%d err=%v", status, err)
	}
}

// The directory monitor may see a completed file through the downloader before
// the poll advances the download intent. It must wait for that state change
// instead of reporting an ownership conflict or poisoning the observation.
func TestDirectoryMonitorWaitsForDownloadingIntent(t *testing.T) {
	a, source, _ := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	rule := DirectoryRule{ID: "watch-downloading", Name: "测试目录", SourcePath: source, RootID: "root", MediaType: "movie", Mode: "hardlink", MonitorType: "monitor", Enabled: true, IncludeExisting: true}
	a.config.Directories = []DirectoryRule{rule}
	intent := Intent{ID: "dl-watch-downloading", Media: identity, State: "downloading", DownloadPath: source, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(identity), 0, 0, intent.ID); err != nil {
		t.Fatal(err)
	}
	p := directoryMovieFile(t, source)
	directoryPoll(t, a, rule)
	directoryAge(t, a, rule, p)
	directoryPoll(t, a, rule)
	f := directoryObservation(t, a, rule, p)
	if f.JobID == "" {
		t.Fatal("file was not queued")
	}
	runJob := func() {
		t.Helper()
		if _, err := a.Store.DB.Exec(`UPDATE jobs SET state='running',generation=generation+1,run_at=0 WHERE id=?`, f.JobID); err != nil {
			t.Fatal(err)
		}
		job, err := scanJob(a.Store.DB.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, f.JobID))
		if err != nil {
			t.Fatal(err)
		}
		a.runClaimedJob(ctx, job)
	}
	runJob()
	var state, code string
	if err := a.Store.DB.QueryRow(`SELECT state,COALESCE(error_code,'') FROM jobs WHERE id=?`, f.JobID).Scan(&state, &code); err != nil {
		t.Fatal(err)
	}
	if state != "queued" || code != "DIRECTORY_DOWNLOAD_PENDING" {
		t.Fatalf("pending download was not deferred: state=%s code=%s", state, code)
	}
	if got := directoryObservation(t, a, rule, p); got.State != "queued" {
		t.Fatalf("pending download poisoned the observation: %+v", got)
	}
	var histories int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM transferhistory`).Scan(&histories); err != nil || histories != 0 {
		t.Fatalf("pending download wrote history: count=%d err=%v", histories, err)
	}
	if err := a.Store.Get(ctx, "intent", intent.ID, &intent); err != nil {
		t.Fatal(err)
	}
	intent.State = "downloaded"
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	runJob()
	var kind string
	if err := a.Store.DB.QueryRow(`SELECT kind,state FROM jobs WHERE id=?`, f.JobID).Scan(&kind, &state); err != nil || kind != "import" || state != "queued" {
		t.Fatalf("retry did not prepare the import: kind=%s state=%s err=%v", kind, state, err)
	}
	job, err := a.claimImportJob(t.Context())
	if err != nil || job.ID != f.JobID {
		t.Fatalf("claim import: job=%+v err=%v", job, err)
	}
	a.runClaimedJob(t.Context(), job)
	directoryPoll(t, a, rule)
	if got := directoryObservation(t, a, rule, p); got.State != "imported" {
		t.Fatalf("waiting download was not imported: %+v", got)
	}
	if err := a.Store.Get(ctx, "intent", intent.ID, &intent); err != nil {
		t.Fatal(err)
	}
	if intent.State != "imported" {
		t.Fatalf("download intent was not completed: %+v", intent)
	}
}

// MoviePilot never reports a completed download as failed just because no
// directory rule covers its save path: the file stays in the download folder
// and can be organized later. An earlier poll message for that condition must
// also disappear rather than resurrect on every poll.
func TestPollLeavesCompletedDownloadWithoutDirectoryRuleInPlace(t *testing.T) {
	a, source, _ := importTestApp(t)
	identity := importFixture(t, a, "movie")
	ctx := context.Background()
	hash := strings.Repeat("a", 40)
	_, server := startPollTagPeer(t, hash, 1, "light-media")
	d := pollTestDownloader("poll-no-rule-download", server.URL)
	d.Mappings = []PathMapping{{From: "/downloads", To: source}}
	pollSetDownloaders(t, a, d)
	importWrite(t, filepath.Join(source, "Owned.2024.mkv"), []byte("completed download outside every rule"))
	intent := Intent{
		ID: "dl-poll-no-rule", WorkflowID: "wf_poll_no_rule", Media: identity, Hash: hash, DownloaderID: d.ID,
		DownloaderSnapshot: downloaderSnapshot(d), DownloadPath: "/downloads",
		State: "accepted", Error: "下载已完成；此下载目录未配置启用的整理规则",
		CreatedAt: now(), UpdatedAt: now(),
	}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if err := a.pollDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "downloaded" || current.Error != "" || current.ImportPlanID != "" {
		t.Fatalf("download without a rule was treated as failed: %+v", current)
	}
	var plans, histories, originals int
	err := a.Store.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM import_plan),(SELECT COUNT(*) FROM transferhistory),(SELECT COUNT(*) FROM import_meta)`).Scan(&plans, &histories, &originals)
	if err != nil || plans != 0 || histories != 0 || originals != 0 {
		t.Fatalf("download without a rule created organize artifacts: plans=%d histories=%d meta=%d err=%v", plans, histories, originals, err)
	}
	// The next poll is the steady state: no new failure, no duplicate plan.
	if err := a.pollDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "downloaded" || current.Error != "" || current.ImportPlanID != "" {
		t.Fatalf("second poll changed the preserved download: %+v", current)
	}
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM import_plan),(SELECT COUNT(*) FROM transferhistory)`).Scan(&plans, &histories); err != nil || plans != 0 || histories != 0 {
		t.Fatalf("second poll created organize artifacts: plans=%d histories=%d err=%v", plans, histories, err)
	}
}
