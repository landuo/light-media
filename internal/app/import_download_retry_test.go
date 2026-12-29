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

// A manual retry publishes a fresh history record from the source file. It
// does not depend on, supersede or rebind the old download preparation plan.
func assertRetryCompleted(t *testing.T, c *blockedDownloadRetryCase, newPlan string) {
	t.Helper()
	ctx := t.Context()
	var completed Intent
	if err := c.f.app.Store.Get(ctx, "intent", c.f.intent.ID, &completed); err != nil {
		t.Fatal(err)
	}
	if completed.State != "downloaded" || completed.ImportPlanID != c.old.ID {
		t.Fatalf("manual retry rewrote the download ownership: %+v", completed)
	}
	var current ImportPlan
	if err := c.f.app.Store.Get(ctx, "import_plan", newPlan, &current); err != nil {
		t.Fatal(err)
	}
	if current.ID == c.old.ID || current.IntentID != "" || current.Files[0].Status != "imported" {
		t.Fatalf("retry did not publish a fresh standalone plan: %+v", current)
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
