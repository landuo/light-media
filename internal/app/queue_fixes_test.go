package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPausedQueueStopsClaimsAndBlocksUntilResume(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	general, err := a.enqueue(ctx, "site_refresh", map[string]string{"id": "site"}, "wf_general")
	if err != nil {
		t.Fatal(err)
	}
	subscription, err := a.enqueue(ctx, "subscription", map[string]string{"id": "sub"}, "wf_sub")
	if err != nil {
		t.Fatal(err)
	}
	importJob := Job{ID: "job_pause_import"}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		importJob.ID, "wf_import", "import", "queued", []byte(`{}`), time.Now().Unix(), now(), now()); err != nil {
		t.Fatal(err)
	}
	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, lane := range []jobLane{generalJobs, subscriptionJobs, importJobs} {
		if job, err := a.claimJob(ctx, lane); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("paused lane %d claimed %q: %v", lane, job.ID, err)
		}
	}
	// Explicit asset checks keep their existing paused behavior.
	asset, err := a.enqueue(ctx, "asset_check", map[string]string{"id": "asset"}, "wf_asset")
	if err != nil {
		t.Fatal(err)
	}
	if job, err := a.claimJob(ctx, generalJobs); err != nil || job.ID != asset.ID {
		t.Fatalf("paused asset check claim = %q, %v", job.ID, err)
	}
	for len(a.jobWake) > 0 {
		<-a.jobWake
	}
	for len(a.subscriptionWake) > 0 {
		<-a.subscriptionWake
	}
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.subscriptionWake:
		t.Fatal("a paused subscription lane was woken")
	default:
	}
	if err := a.setControl(ctx, false); err != nil {
		t.Fatal(err)
	}
	for _, wake := range []chan struct{}{a.importWake, a.subscriptionWake} {
		select {
		case <-wake:
		default:
			t.Fatal("resume did not wake every queue lane")
		}
	}
	for lane, want := range map[jobLane]string{generalJobs: general.ID, subscriptionJobs: subscription.ID, importJobs: importJob.ID} {
		job, err := a.claimJob(ctx, lane)
		if err != nil || job.ID != want {
			t.Fatalf("resumed lane %d claim = %q, %v; want %q", lane, job.ID, err, want)
		}
	}
}

func TestSubscriptionWakeIsIndependentFromGeneralWake(t *testing.T) {
	a := newTestApp(t)
	for len(a.subscriptionWake) > 0 {
		<-a.subscriptionWake
	}
	for len(a.jobWake) > 0 {
		<-a.jobWake
	}
	a.wakeQueuedJob("subscription")
	select {
	case <-a.subscriptionWake:
	default:
		t.Fatal("subscription wake was not sent")
	}
	select {
	case <-a.jobWake:
		t.Fatal("subscription work woke the general lane instead")
	default:
	}
}

func TestCancelingRunningJobCancelsItsContext(t *testing.T) {
	a := newTestApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	a.registerRunningJob("job_running", cancel)
	a.cancelRunningJob("job_running")
	if ctx.Err() == nil {
		t.Fatal("running job context was not canceled")
	}
	a.unregisterRunningJob("job_running")
	a.cancelRunningJob("job_running") // no stale cancel after unregister
}

func TestIndexSyncClearsCanceledRunningEntry(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	job, err := a.enqueue(ctx, "site_refresh", map[string]string{"id": "site"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := a.claimFromIndex(ctx, generalJobs); err != nil || claimed.ID != job.ID {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='cancelled',generation=generation+1 WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	a.syncIndexFromRow(ctx, job.ID)
	if depth := a.indexDepth(); depth != 0 {
		t.Fatalf("canceled running job left index depth %d", depth)
	}
}

func TestFutureSubscriptionDownloadDoesNotPreemptOrganizing(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	organize, err := a.enqueue(ctx, "organize_file", map[string]string{"id": "waiting-file"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	intent := Intent{ID: "future-subscription-download", SubscriptionID: "sub"}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	download, err := a.enqueue(ctx, "download", map[string]string{"id": intent.ID}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET run_at=? WHERE id=?`, time.Now().Add(time.Minute).Unix(), download.ID); err != nil {
		t.Fatal(err)
	}
	a.syncIndexFromRow(ctx, download.ID)
	if job, err := a.claimFromIndex(ctx, generalJobs); err != nil || job.ID != organize.ID {
		t.Fatalf("future subscription download preempted organizing: %+v %v", job, err)
	}
}

func TestSiteRefreshUsesDedicatedExternalLane(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	local, err := a.enqueue(ctx, "organize_file", map[string]string{"id": "local-file"}, "wf_local")
	if err != nil {
		t.Fatal(err)
	}
	external, err := a.enqueue(ctx, "site_refresh", map[string]string{"id": "remote-site"}, "wf_external")
	if err != nil {
		t.Fatal(err)
	}
	if job, err := a.claimJob(ctx, localJobs); err != nil || job.ID != local.ID {
		t.Fatalf("local lane = %q, %v; want %q", job.ID, err, local.ID)
	}
	if job, err := a.claimJob(ctx, externalJobs); err != nil || job.ID != external.ID {
		t.Fatalf("external lane = %q, %v; want %q", job.ID, err, external.ID)
	}
}

func TestPausedLocalAndExternalLanesWaitForResume(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	local, err := a.enqueue(ctx, "organize_file", map[string]string{"id": "paused-local"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	external, err := a.enqueue(ctx, "site_refresh", map[string]string{"id": "paused-external"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, lane := range []jobLane{localJobs, externalJobs} {
		if job, err := a.claimJob(ctx, lane); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("paused lane %d claimed %q", lane, job.ID)
		}
	}
	if err := a.setControl(ctx, false); err != nil {
		t.Fatal(err)
	}
	for lane, want := range map[jobLane]string{localJobs: local.ID, externalJobs: external.ID} {
		if job, err := a.claimJob(ctx, lane); err != nil || job.ID != want {
			t.Fatalf("resumed lane %d = %q, %v; want %q", lane, job.ID, err, want)
		}
	}
}

func TestJobAPICancelCancelsOwnerAndRemovesIndex(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	job, err := a.enqueue(ctx, "site_refresh", map[string]string{"id": "cancel-me"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := a.claimFromIndex(ctx, externalJobs); err != nil || claimed.ID != job.ID {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	a.registerRunningJob(job.ID, cancel)
	req := httptest.NewRequest("POST", "/api/jobs/"+job.ID+"/cancel", nil)
	if _, err := a.jobAPI(httptest.NewRecorder(), req, job.ID+"/cancel"); err != nil {
		t.Fatal(err)
	}
	if runCtx.Err() == nil {
		t.Fatal("job API cancel did not cancel the running owner")
	}
	if depth := a.indexDepth(); depth != 0 {
		t.Fatalf("cancel left index depth %d", depth)
	}
}

func TestJobQueueDisplayReturnsSnapshotForLargeRevisionGap(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	summaryJob(t, a, "site_refresh", map[string]string{"id": "first"}, "")
	if _, err := a.jobQueue(ctx); err != nil {
		t.Fatal(err)
	}
	summaryJob(t, a, "site_refresh", map[string]string{"id": "second"}, "")
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE navigation_list_versions SET version=version+200 WHERE name='jobs'`); err != nil {
		t.Fatal(err)
	}
	rows, err := a.jobQueueForDisplay(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("stale display snapshot = %d rows, %v", len(rows), err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cached := a.jobDisplayCache.Load(); cached != nil && len(cached.rows) == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background job queue refresh did not complete")
}
