package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func jobPlanID(t *testing.T, a *App, jobID string) string {
	t.Helper()
	var raw []byte
	if err := a.Store.DB.QueryRow(`SELECT payload FROM jobs WHERE id=?`, jobID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ID == "" {
		t.Fatalf("job has no plan id: %v %s", err, raw)
	}
	return payload.ID
}

type blockedDownloadRetryCase struct {
	f       *completedPreparationFixture
	old     ImportPlan
	source  string
	request manualOrganizeRequest
}

// newBlockedDownloadRetryCase records a completed download whose preparation
// failed before any file received a target: both source files are blocked with
// empty targets, the intent keeps that failed plan ID, and the E02 slot is
// still reserved by the intent. The media cache is restored afterwards so a
// manual retry can identify the file.
func newBlockedDownloadRetryCase(t *testing.T) *blockedDownloadRetryCase {
	t.Helper()
	f := completedPreparationTestFixture(t, "tv")
	ctx := t.Context()
	f.intent.Episodes = []int{2}
	if err := f.app.Store.Put(ctx, "intent", f.intent.ID, f.intent); err != nil {
		t.Fatal(err)
	}
	broken := f.intent.Media
	broken.Title = ""
	importCache(t, f.app, "media:tv:123", broken)
	if err := f.app.planCompletedDownload(ctx, f.client, f.downloader, &f.intent, f.task); err == nil {
		t.Fatal("expected a completed download preparation failure")
	}
	importCache(t, f.app, "media:tv:123", f.intent.Media)
	var old ImportPlan
	if err := f.app.Store.Get(ctx, "import_plan", f.intent.ImportPlanID, &old); err != nil {
		t.Fatal(err)
	}
	if old.State != "failed" || len(old.Files) != 2 || old.Files[1].Status != "blocked" || old.Files[1].Target != "" || old.Files[1].Source != filepath.Join(f.source, f.files[1].Path) {
		t.Fatalf("unexpected failed preparation plan: %+v", old)
	}
	source := filepath.Join(f.source, f.files[1].Path)
	if _, err := f.app.Store.DB.Exec(`INSERT INTO reservations(media_key,season,episode,intent_id) VALUES('tv:123',1,2,?)`, f.intent.ID); err != nil {
		t.Fatal(err)
	}
	one := 1
	return &blockedDownloadRetryCase{
		f: f, old: old, source: source,
		request: manualOrganizeRequest{
			Paths: []string{source}, TargetPath: f.target, Mode: "copy",
			MediaType: "tv", TMDBID: f.intent.Media.ID, Season: &one,
			Scraping: importFlag(false), Preview: true,
		},
	}
}

func assertRetryCompleted(t *testing.T, c *blockedDownloadRetryCase, newPlan string) {
	t.Helper()
	ctx := t.Context()
	var completed Intent
	if err := c.f.app.Store.Get(ctx, "intent", c.f.intent.ID, &completed); err != nil {
		t.Fatal(err)
	}
	if completed.State != "imported" || completed.ImportPlanID != newPlan {
		t.Fatalf("intent was not rebound to the successful retry: %+v", completed)
	}
	var current ImportPlan
	if err := c.f.app.Store.Get(ctx, "import_plan", newPlan, &current); err != nil {
		t.Fatal(err)
	}
	if current.ID == c.old.ID || current.IntentID != c.f.intent.ID || current.Files[0].Status != "imported" {
		t.Fatalf("retry did not publish a fresh plan bound to the intent: %+v", current)
	}
	var superseded ImportPlan
	if err := c.f.app.Store.Get(ctx, "import_plan", c.old.ID, &superseded); err != nil {
		t.Fatal(err)
	}
	if superseded.State != "superseded" {
		t.Fatalf("failed preparation plan was not superseded: %+v", superseded)
	}
	if _, err := os.Stat(current.Files[0].Target); err != nil {
		t.Fatalf("manual retry did not publish target %s: %v", current.Files[0].Target, err)
	}
}

func claimQueuedJob(t *testing.T, a *App, jobID, kind string) Job {
	t.Helper()
	ctx := t.Context()
	if _, err := a.Store.DB.Exec(`UPDATE jobs SET state='running',generation=generation+1 WHERE id=? AND state='queued'`, jobID); err != nil {
		t.Fatal(err)
	}
	a.syncIndexFromRow(ctx, jobID)
	job, err := scanJob(a.Store.DB.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, jobID))
	if err != nil {
		t.Fatal(err)
	}
	if job.Kind != kind || job.State != "running" {
		t.Fatalf("expected running %s job, got %+v", kind, job)
	}
	return job
}

// A completed download can fail before any file receives a target: the source
// is frozen as a blocked plan and the intent keeps that failed plan ID. A
// manual retry of that exact source must supersede the failed attempt instead
// of being rejected as "replaced by a newer manual plan".
func TestManualRetrySupersedesBlockedDownloadPreparationPlan(t *testing.T) {
	c := newBlockedDownloadRetryCase(t)
	ctx := t.Context()
	preview, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || preview.Failed != 0 || len(preview.Items) != 1 || preview.Items[0].Status != "ready" {
		t.Fatalf("preview blocked: %+v %v", preview, err)
	}
	c.request.Preview = false
	out, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
		t.Fatalf("manual retry was rejected: %+v %v", out, err)
	}
	newPlan := jobPlanID(t, c.f.app, out.Items[0].JobID)
	job := reorgJob(t, c.f.app, "import", newPlan)
	reorgRunJob(t, c.f.app, job)
	assertRetryCompleted(t, c, newPlan)
}

// Cancelling an already-queued manual retry restores the intent's previous
// failed plan and keeps its reservation. The same source can then be retried
// and published once, without losing the download's ownership.
func TestCancelledDownloadRetryRestoresPriorIntentPlan(t *testing.T) {
	c := newBlockedDownloadRetryCase(t)
	ctx := t.Context()
	preview, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || preview.Failed != 0 || len(preview.Items) != 1 || preview.Items[0].Status != "ready" {
		t.Fatalf("preview blocked: %+v %v", preview, err)
	}
	c.request.Preview = false
	out, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
		t.Fatalf("manual retry was rejected: %+v %v", out, err)
	}
	cancelledPlanID := jobPlanID(t, c.f.app, out.Items[0].JobID)
	var queued ImportPlan
	if err := c.f.app.Store.Get(ctx, "import_plan", cancelledPlanID, &queued); err != nil {
		t.Fatal(err)
	}
	if _, err := c.f.app.cancelOrganizeQueueFile(ctx, queued.Files[0].ID); err != nil {
		t.Fatalf("cancel queued download retry: %v", err)
	}
	var current Intent
	if err := c.f.app.Store.Get(ctx, "intent", c.f.intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "downloaded" || current.ImportPlanID != c.old.ID || current.RootID != c.old.RootID {
		t.Fatalf("cancelled retry did not restore the prior download plan: %+v", current)
	}
	var reservations int
	if err := c.f.app.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM reservations WHERE intent_id=?`, c.f.intent.ID).Scan(&reservations); err != nil || reservations == 0 {
		t.Fatalf("cancelled retry lost the download reservation: count=%d err=%v", reservations, err)
	}
	again, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || again.Failed != 0 || again.Submitted != 1 || len(again.Items) != 1 || again.Items[0].JobID == "" {
		t.Fatalf("manual retry after cancel was rejected: %+v %v", again, err)
	}
	newPlan := jobPlanID(t, c.f.app, again.Items[0].JobID)
	if newPlan == cancelledPlanID {
		t.Fatal("retry reused the cancelled plan")
	}
	job := reorgJob(t, c.f.app, "import", newPlan)
	reorgRunJob(t, c.f.app, job)
	assertRetryCompleted(t, c, newPlan)
}

// The interactive immediate-organize path promotes the same durable job from
// recognition to import. The retry proof and intent rebinding must survive
// that handoff as well.
func TestInteractiveRetryCompletesBlockedDownloadIntent(t *testing.T) {
	c := newBlockedDownloadRetryCase(t)
	ctx := t.Context()
	preview, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || preview.Failed != 0 || preview.Items[0].Status != "ready" {
		t.Fatalf("preview blocked: %+v %v", preview, err)
	}
	in := c.request
	in.Interactive, in.Preview = true, false
	admitted, err := c.f.app.queueSelectedManualFiles(ctx, in)
	if err != nil || admitted.Failed != 0 || admitted.Submitted != 1 || len(admitted.Items) != 1 || admitted.Items[0].Status != "queued" || admitted.Items[0].JobID == "" {
		t.Fatalf("interactive retry was not admitted: %+v %v", admitted, err)
	}
	jobID := admitted.Items[0].JobID
	if _, err := c.f.app.deliverOrganizeInbox(ctx); err != nil {
		t.Fatal(err)
	}
	c.f.app.runClaimedJob(ctx, claimQueuedJob(t, c.f.app, jobID, "organize_file"))
	c.f.app.runClaimedJob(ctx, claimQueuedJob(t, c.f.app, jobID, "import"))
	newPlan := jobPlanID(t, c.f.app, jobID)
	assertRetryCompleted(t, c, newPlan)
}

// A failed preparation plan is evidence for every source it froze. After one
// episode is retried and the intent is rebound to that new plan, a retry of a
// sibling episode must still find the older failed preparation plan through the
// fallback lookup and supersede the intent's current plan.
func TestBlockedDownloadFallbackPlanRebindsAfterEarlierEpisodeRetry(t *testing.T) {
	f := completedPreparationTestFixture(t, "tv")
	ctx := t.Context()
	f.intent.Episodes = []int{1, 2}
	if err := f.app.Store.Put(ctx, "intent", f.intent.ID, f.intent); err != nil {
		t.Fatal(err)
	}
	broken := f.intent.Media
	broken.Title = ""
	importCache(t, f.app, "media:tv:123", broken)
	if err := f.app.planCompletedDownload(ctx, f.client, f.downloader, &f.intent, f.task); err == nil {
		t.Fatal("expected a completed download preparation failure")
	}
	importCache(t, f.app, "media:tv:123", f.intent.Media)
	var old ImportPlan
	if err := f.app.Store.Get(ctx, "import_plan", f.intent.ImportPlanID, &old); err != nil {
		t.Fatal(err)
	}
	if old.State != "failed" || len(old.Files) != 2 || old.Files[0].Status != "blocked" || old.Files[1].Status != "blocked" {
		t.Fatalf("unexpected failed preparation plan: %+v", old)
	}
	for _, episode := range []int{1, 2} {
		if _, err := f.app.Store.DB.Exec(`INSERT INTO reservations(media_key,season,episode,intent_id) VALUES('tv:123',1,?,?)`, episode, f.intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	one := 1
	base := manualOrganizeRequest{TargetPath: f.target, Mode: "copy", MediaType: "tv", TMDBID: f.intent.Media.ID, Season: &one, Scraping: importFlag(false)}
	submit := func(path string) string {
		t.Helper()
		request := base
		request.Paths = []string{path}
		out, err := f.app.manualOrganize(ctx, request)
		if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
			t.Fatalf("manual retry for %s was rejected: %+v %v", path, out, err)
		}
		planID := jobPlanID(t, f.app, out.Items[0].JobID)
		reorgRunJob(t, f.app, reorgJob(t, f.app, "import", planID))
		return planID
	}
	firstPlan := submit(filepath.Join(f.source, f.files[0].Path))
	var afterFirst Intent
	if err := f.app.Store.Get(ctx, "intent", f.intent.ID, &afterFirst); err != nil {
		t.Fatal(err)
	}
	if afterFirst.State != "downloaded" || afterFirst.ImportPlanID != firstPlan {
		t.Fatalf("first episode retry did not rebind the intent: %+v", afterFirst)
	}
	secondPlan := submit(filepath.Join(f.source, f.files[1].Path))
	if secondPlan == firstPlan || secondPlan == old.ID {
		t.Fatalf("second episode retry reused a plan: first=%s second=%s old=%s", firstPlan, secondPlan, old.ID)
	}
	var completed Intent
	if err := f.app.Store.Get(ctx, "intent", f.intent.ID, &completed); err != nil {
		t.Fatal(err)
	}
	if completed.State != "imported" || completed.ImportPlanID != secondPlan {
		t.Fatalf("intent was not completed by the second episode retry: %+v", completed)
	}
	var previous, current ImportPlan
	if err := f.app.Store.Get(ctx, "import_plan", firstPlan, &previous); err != nil {
		t.Fatal(err)
	}
	if previous.State != "superseded" {
		t.Fatalf("previous intent plan was not superseded on rebinding: %+v", previous)
	}
	if err := f.app.Store.Get(ctx, "import_plan", secondPlan, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "complete" || current.Files[0].Status != "imported" {
		t.Fatalf("second episode was not published: %+v", current)
	}
	for _, target := range []string{previous.Files[0].Target, current.Files[0].Target} {
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("episode target %s missing: %v", target, err)
		}
		var asset Asset
		if err := f.app.assetAtPath(ctx, target, &asset); err != nil || asset.ID == "" {
			t.Fatalf("published episode lost its asset at %s: %+v %v", target, asset, err)
		}
	}
}

// A blocked preparation plan is only abandoned while its failed job remains
// terminal and no receipt for that plan exists. Reviving the old job or leaving
// any receipt must keep download ownership protected from a manual retry.
func TestBlockedDownloadRetryRequiresAbandonedUnpublishedPlan(t *testing.T) {
	c := newBlockedDownloadRetryCase(t)
	ctx := t.Context()
	var oldJob string
	if err := c.f.app.Store.DB.QueryRow(`SELECT id FROM jobs WHERE kind='import' AND json_extract(payload,'$.id')=? AND EXISTS(SELECT 1 FROM json_each(payload,'$.file_ids') f WHERE f.value=?) LIMIT 1`, c.old.ID, c.old.Files[1].ID).Scan(&oldJob); err != nil {
		t.Fatal(err)
	}
	if _, err := c.f.app.Store.DB.Exec(`UPDATE jobs SET state='running' WHERE id=?`, oldJob); err != nil {
		t.Fatal(err)
	}
	c.f.app.syncIndexFromRow(ctx, oldJob)
	c.request.Preview = false
	active, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || active.Failed != 1 || active.Submitted != 0 || active.Items[0].ErrorCode != "REVIEW_IMPORT_REPLACED" {
		t.Fatalf("active old job did not protect the plan: %+v %v", active, err)
	}
	if _, err := c.f.app.Store.DB.Exec(`UPDATE jobs SET state='failed' WHERE id=?`, oldJob); err != nil {
		t.Fatal(err)
	}
	c.f.app.syncIndexFromRow(ctx, oldJob)
	if entries, err := os.ReadDir(c.f.target); err != nil || len(entries) != 0 {
		t.Fatalf("rejected active retry wrote target files: %v %v", entries, err)
	}
	// A failed job for a sibling file does not prove this blocked file was
	// abandoned: keep only the sibling failure and cancel this file's job.
	var siblingJob string
	if err := c.f.app.Store.DB.QueryRow(`SELECT id FROM jobs WHERE kind='import' AND json_extract(payload,'$.id')=? AND EXISTS(SELECT 1 FROM json_each(payload,'$.file_ids') f WHERE f.value=?)`, c.old.ID, c.old.Files[0].ID).Scan(&siblingJob); err != nil {
		t.Fatal(err)
	}
	if siblingJob == oldJob {
		t.Fatalf("expected separate failed jobs for the two blocked files, got %s", oldJob)
	}
	if _, err := c.f.app.Store.DB.Exec(`UPDATE jobs SET state='cancelled' WHERE id=?`, oldJob); err != nil {
		t.Fatal(err)
	}
	c.f.app.syncIndexFromRow(ctx, oldJob)
	siblingOnly, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || siblingOnly.Failed != 1 || siblingOnly.Submitted != 0 || siblingOnly.Items[0].ErrorCode != "REVIEW_IMPORT_REPLACED" {
		t.Fatalf("sibling failed job did not protect the plan: %+v %v", siblingOnly, err)
	}
	if _, err := c.f.app.Store.DB.Exec(`UPDATE jobs SET state='failed' WHERE id=?`, oldJob); err != nil {
		t.Fatal(err)
	}
	c.f.app.syncIndexFromRow(ctx, oldJob)

	receiptID := c.old.ID + "/" + c.old.Files[1].ID
	if err := c.f.app.Store.Put(ctx, "import_receipt", receiptID, importReceipt{ID: receiptID, Target: "/media/planned/target.mkv", State: "planned"}); err != nil {
		t.Fatal(err)
	}
	c.request.Preview = false
	published, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || published.Failed != 1 || published.Submitted != 0 || published.Items[0].ErrorCode != "REVIEW_IMPORT_REPLACED" {
		t.Fatalf("receipt did not protect the plan: %+v %v", published, err)
	}
	if err := c.f.app.Store.DB.QueryRow(`SELECT 1 FROM import_plan WHERE id=? AND state='failed'`, c.old.ID).Scan(new(int)); err != nil {
		t.Fatalf("rejected retry changed the old plan: %v", err)
	}
	if entries, err := os.ReadDir(c.f.target); err != nil || len(entries) != 0 {
		t.Fatalf("rejected receipt retry wrote target files: %v %v", entries, err)
	}
	if _, err := c.f.app.Store.DB.Exec(`DELETE FROM import_receipt WHERE id=?`, receiptID); err != nil {
		t.Fatal(err)
	}
	// The plan must freeze this source; a blocked record for another path cannot
	// prove ownership of this retry.
	foreign := c.old
	foreign.Files = append([]PlanFile{}, c.old.Files...)
	foreign.Files[1].Source = filepath.Join(c.f.source, "Unrelated.S01E02.mkv")
	if err := c.f.app.Store.Put(ctx, "import_plan", foreign.ID, foreign); err != nil {
		t.Fatal(err)
	}
	unrelated, err := c.f.app.manualOrganize(ctx, c.request)
	if err != nil || unrelated.Failed != 1 || unrelated.Submitted != 0 || unrelated.Items[0].ErrorCode != "REVIEW_IMPORT_REPLACED" {
		t.Fatalf("unrelated old source was accepted: %+v %v", unrelated, err)
	}
	if entries, err := os.ReadDir(c.f.target); err != nil || len(entries) != 0 {
		t.Fatalf("rejected unrelated retry wrote target files: %v %v", entries, err)
	}
}

// A blocked submission can still carry a planned target. Such a failure is
// replaceable only while the target was never written or owned, no receipt or
// overwrite operation exists, and the source snapshot is unchanged.
func TestBlockedTargetRetryProofRequiresUnpublishedTarget(t *testing.T) {
	a, source, _ := importTestApp(t)
	ctx := t.Context()
	movie := importFixture(t, a, "movie")
	path := filepath.Join(source, "Blocked.Target.2026.mkv")
	importWrite(t, path, []byte("blocked target source"))
	noScrape := false
	plan, err := a.previewImport(ctx, ImportRequest{MediaType: "movie", TMDBID: movie.ID, RootID: "root", Mode: "copy", Scraping: &noScrape, Manual: true, Files: []ImportFileRequest{{Path: path}}})
	if err != nil || len(plan.Files) != 1 || plan.Files[0].Status != "ready" || plan.Files[0].Target == "" {
		t.Fatalf("preview did not plan a target: %+v %v", plan, err)
	}
	old := plan
	old.State, old.Files[0].Status, old.Files[0].Reason = "failed", "blocked", "submission rejected before execution"
	if err := a.Store.Put(ctx, "import_plan", old.ID, old); err != nil {
		t.Fatal(err)
	}
	job, err := a.enqueue(ctx, "import", map[string]any{"id": old.ID, "file_ids": []string{old.Files[0].ID}}, "wf-blocked-target")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.Exec(`UPDATE jobs SET state='failed',attempt=1,error_code='REVIEW_IMPORT_FILE' WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	file := old.Files[0]
	allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, false)
	if err != nil || !allowed {
		t.Fatalf("unpublished blocked target was not retryable: %v %v", allowed, err)
	}
	// An unrelated existing target must never be overwritten by a retry.
	importWrite(t, file.Target, []byte("unrelated existing target"))
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, false); err != nil || allowed {
		t.Fatalf("unrelated target was reusable: %v %v", allowed, err)
	}
	if err := os.Remove(file.Target); err != nil {
		t.Fatal(err)
	}
	// The exact source inode at the planned target is reusable only when the
	// caller allows the download hardlink path.
	if err := os.Link(path, file.Target); err != nil {
		t.Fatal(err)
	}
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, false); err != nil || allowed {
		t.Fatalf("hardlink target was reused without the download allowance: %v %v", allowed, err)
	}
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, true); err != nil || !allowed {
		t.Fatalf("unchanged source hardlink was not reusable: %v %v", allowed, err)
	}
	if err := os.Remove(file.Target); err != nil {
		t.Fatal(err)
	}
	receipt := originalTransferPlannedReceipt(old, file)
	receipt.State = "staged"
	if err := a.Store.Put(ctx, "import_receipt", receipt.ID, receipt); err != nil {
		t.Fatal(err)
	}
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, true); err != nil || allowed {
		t.Fatalf("receipt did not protect the target: %v %v", allowed, err)
	}
	if _, err := a.Store.DB.Exec(`DELETE FROM import_receipt WHERE id=?`, receipt.ID); err != nil {
		t.Fatal(err)
	}
	overwriteID := receipt.ID + "/overwrite"
	if err := a.Store.Put(ctx, "directory_overwrite", overwriteID, map[string]any{"directory_id": "fixture"}); err != nil {
		t.Fatal(err)
	}
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, true); err != nil || allowed {
		t.Fatalf("directory overwrite did not protect the target: %v %v", allowed, err)
	}
	if _, err := a.Store.DB.Exec(`DELETE FROM directory_overwrite WHERE id=?`, overwriteID); err != nil {
		t.Fatal(err)
	}
	managedID := tokenHash(file.Target)
	if err := a.Store.Put(ctx, "managed_file", managedID, managedFile{Path: file.Target, Kind: "video"}); err != nil {
		t.Fatal(err)
	}
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, true); err != nil || allowed {
		t.Fatalf("managed file did not protect the target: %v %v", allowed, err)
	}
	if _, err := a.Store.DB.Exec(`DELETE FROM managed_file WHERE id=?`, managedID); err != nil {
		t.Fatal(err)
	}
	// A changed source inode/size invalidates the frozen proof.
	importWrite(t, path, []byte("blocked target source changed after planning"))
	if allowed, err := failedImportSourceUnpublished(ctx, a.Store.DB, old, file, file.Season, 0, true); err != nil || allowed {
		t.Fatalf("changed source snapshot was reused: %v %v", allowed, err)
	}
	if _, err := os.Stat(file.Target); !os.IsNotExist(err) {
		t.Fatalf("retry proof inspection created the planned target: %v", err)
	}
}
