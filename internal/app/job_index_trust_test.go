package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openForeignJobWriter opens a second connection to the app database, the way
// another process or an older build would. Its commits are the only thing that
// moves PRAGMA data_version on Store.DB.
func openForeignJobWriter(t *testing.T, a *App) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(a.Dir, "light-media.db")}
	u.RawQuery = "_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func insertQueuedJobRow(t *testing.T, db *sql.DB, id, kind string, runAt time.Time) {
	t.Helper()
	created := now()
	if _, err := db.Exec(`INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		id, "wf_test", kind, "queued", []byte(`{}`), runAt.Unix(), created, created); err != nil {
		t.Fatal(err)
	}
}

func jobState(t *testing.T, a *App, id string) string {
	t.Helper()
	var state string
	if err := a.Store.DB.QueryRow(`SELECT state FROM jobs WHERE id=?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func indexHasEntry(a *App, id string) bool {
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	_, ok := ix.entries[id]
	return ok
}

func indexEntryState(a *App, id string) (Job, bool) {
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	j, ok := ix.entries[id]
	return j, ok
}

func drainWake(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func drainAllWakes(a *App) {
	drainWake(a.jobWake)
	drainWake(a.importWake)
	drainWake(a.subscriptionWake)
}

// A trusted index is authoritative. A queued row written through the same
// writer connection without registering it is invisible to claims: a claim is
// a pure memory lookup confirmed with one update, never a table search.
// In-process producers must go through enqueue/indexEnqueue; only a foreign
// connection's commit invalidates the trust, and that is tested separately.
func TestTrustedJobIndexDoesNotFallBackToTable(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if a.jobIndexTrusted() {
		t.Fatal("a new index must be untrusted until a load succeeds")
	}
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if !a.jobIndexTrusted() {
		t.Fatal("a successful load must trust the index")
	}
	before, err := a.jobIndexDataVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A commit on the writer connection itself must not move data_version.
	insertQueuedJobRow(t, a.Store.DB, "job_own_unindexed", "scrape", time.Now())
	after, err := a.jobIndexDataVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("writer connection data_version changed on its own commit: %d -> %d", before, after)
	}
	if job, err := a.claimJob(ctx, localJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("trusted empty index claimed %q, %v", job.ID, err)
	}
	if state := jobState(t, a, "job_own_unindexed"); state != "queued" {
		t.Fatalf("unindexed scraper state = %q, want queued", state)
	}

	// The import lane follows the same contract: no due import in the trusted
	// index means no admission SQL is issued.
	insertQueuedJobRow(t, a.Store.DB, "job_own_import_unindexed", "import", time.Now())
	if job, err := a.claimJob(ctx, importJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("trusted import index claimed %q, %v", job.ID, err)
	}
	if state := jobState(t, a, "job_own_import_unindexed"); state != "queued" {
		t.Fatalf("unindexed import state = %q, want queued", state)
	}
}

// A commit from another connection is detected on the next idle claim, the
// index is refreshed additively, and the foreign row becomes claimable. The
// import lane uses the same probe before its SQL admission runs.
func TestJobIndexClaimDetectsForeignWriter(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	foreign := openForeignJobWriter(t, a)

	insertQueuedJobRow(t, foreign, "job_foreign_scrape", "scrape", time.Now())
	claimed, err := a.claimJob(ctx, localJobs)
	if err != nil || claimed.ID != "job_foreign_scrape" || claimed.State != "running" {
		t.Fatalf("claim after foreign scrape insert = %+v, %v", claimed, err)
	}
	if state := jobState(t, a, claimed.ID); state != "running" {
		t.Fatalf("claimed foreign scrape state = %q, want running", state)
	}
	drainAllWakes(a)

	insertQueuedJobRow(t, foreign, "job_foreign_import", "import", time.Now())
	claimed, err = a.claimJob(ctx, importJobs)
	if err != nil || claimed.ID != "job_foreign_import" || claimed.State != "running" {
		t.Fatalf("claim after foreign import insert = %+v, %v", claimed, err)
	}
	if state := jobState(t, a, claimed.ID); state != "running" {
		t.Fatalf("claimed foreign import state = %q, want running", state)
	}
	// The claimed import now runs; its index copy must be running so the due
	// heap does not keep waking the import lane for it.
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
		t.Fatal("a running import was still woken as due queued work")
	default:
	}
}

// A failed load keeps the index untrusted and claims fall back to the table.
// Trust is restored only by a later successful load. A canceled/failed probe
// does not clear trust on its own.
func TestJobIndexUntrustedUsesSQLFallback(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := a.loadJobIndex(canceled); err == nil {
		t.Fatal("load with a canceled context must fail")
	}
	if a.jobIndexTrusted() {
		t.Fatal("a failed load must leave the index untrusted")
	}
	insertQueuedJobRow(t, a.Store.DB, "job_untrusted", "scrape", time.Now())
	claimed, err := a.claimJob(ctx, localJobs)
	if err != nil || claimed.ID != "job_untrusted" {
		t.Fatalf("untrusted fallback claim = %+v, %v", claimed, err)
	}

	// A fresh app proves the successful load restores the trusted fast path.
	b := newTestApp(t)
	if err := b.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if !b.jobIndexTrusted() {
		t.Fatal("a successful load must restore trust")
	}
	insertQueuedJobRow(t, b.Store.DB, "job_after_trust", "scrape", time.Now())
	if job, err := b.claimJob(ctx, localJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("trusted index fell back to the table: %q, %v", job.ID, err)
	}

	probeCtx, cancelProbe := context.WithCancel(ctx)
	cancelProbe()
	if b.jobIndexAuthoritative(probeCtx) {
		t.Fatal("a canceled probe unexpectedly verified the index")
	}
	b.verifyJobIndex(probeCtx)
	if !b.jobIndexTrusted() {
		t.Fatal("a failed data_version probe cleared trust")
	}
}

// An untrusted index is reloaded by the poller. The reload must not turn a
// live running row into queued work; only the startup load treats running rows
// as crash leftovers.
func TestVerifyJobIndexReloadKeepsLiveRunningRows(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := a.enqueue(ctx, "scrape", map[string]string{"id": "live"}, "wf_live")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := a.claimJob(ctx, localJobs)
	if err != nil || claimed.ID != job.ID || claimed.State != "running" {
		t.Fatalf("claim live job = %+v, %v", claimed, err)
	}
	a.markJobIndexUntrusted()
	drainAllWakes(a)
	a.verifyJobIndex(ctx)
	if !a.jobIndexTrusted() {
		t.Fatal("verifyJobIndex did not restore trust after a successful reload")
	}
	entry, ok := indexEntryState(a, job.ID)
	if !ok || entry.State != "running" {
		t.Fatalf("reloaded index entry = %+v, present=%v; want running", entry, ok)
	}
	if jobs := a.indexDue(localJobs, time.Now(), 1); len(jobs) != 0 {
		t.Fatalf("a live running job was requeued into the ready heap: %+v", jobs)
	}
	if after, err := a.claimJob(ctx, localJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a live running job was claimed twice: %+v, %v", after, err)
	}
}

// Refresh is additive. An in-process enqueue registers before its transaction
// commits, so a refresh racing with it must not drop the not-yet-visible row.
// The uncommitted entry is still confirmed against the table when considered.
func TestJobIndexRefreshIsAdditive(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	pending := Job{ID: "job_inflight", WorkflowID: "wf", Kind: "scrape", State: "queued",
		Payload: []byte(`{"id":"inflight"}`), RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	a.indexEnqueue(pending)

	foreign := openForeignJobWriter(t, a)
	// Give the visible row a later created_at so the uncommitted entry is
	// considered first, then dropped by the conditional update.
	insertQueuedJobRow(t, foreign, "job_foreign_visible", "scrape", time.Now())
	if !a.jobIndexAuthoritative(ctx) {
		t.Fatal("foreign commit was not detected")
	}
	if !indexHasEntry(a, "job_inflight") {
		t.Fatal("refresh dropped an in-process enqueue that had not committed yet")
	}
	if !indexHasEntry(a, "job_foreign_visible") {
		t.Fatal("refresh did not admit the foreign row")
	}
	claimed, err := a.claimJob(ctx, localJobs)
	if err != nil || claimed.ID != "job_foreign_visible" {
		t.Fatalf("claim after additive refresh = %+v, %v", claimed, err)
	}
	if indexHasEntry(a, "job_inflight") {
		t.Fatal("the uncommitted entry was not dropped after its conditional update failed")
	}
}

// organize_file promotion rewrites the running row into a queued import under
// the same id while the worker still holds the old running organize_file entry.
// The moved-row reconcile must put the queued import in the import heap and
// wake that lane; without it the trusted import claim would skip SQL admission
// and the promoted job would never run.
func TestMovedRowReconcilePromotesRunningOrganizeToQueuedImport(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	job := Job{ID: "job_promote", WorkflowID: "wf_promote", Kind: "organize_file", State: "queued",
		Payload: []byte(`{"id":"promote"}`), RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		job.ID, job.WorkflowID, job.Kind, job.State, job.Payload, job.RunAt, job.CreatedAt, job.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	a.indexEnqueue(job)
	claimed, err := a.claimFromIndex(ctx, localJobs)
	if err != nil || claimed.ID != job.ID || claimed.State != "running" {
		t.Fatalf("claim organize row = %+v, %v", claimed, err)
	}
	// promoteOrganizeFileTx rewrites kind, state and generation in place.
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET kind='import',state='queued',generation=generation+1,attempt=0,updated_at=? WHERE id=?`, now(), job.ID); err != nil {
		t.Fatal(err)
	}
	drainWake(a.importWake)
	a.syncIndexAfterRowMoved(ctx, job.ID)
	entry, ok := indexEntryState(a, job.ID)
	if !ok || entry.Kind != "import" || entry.State != "queued" {
		t.Fatalf("reconciled index entry = %+v, present=%v; want queued import", entry, ok)
	}
	select {
	case <-a.importWake:
	case <-time.After(time.Second):
		t.Fatal("the promoted import did not wake the import lane")
	}
	if jobs := a.indexDue(importJobs, time.Now(), 1); len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("promoted import not in the due heap: %+v", jobs)
	}
	claimedImport, err := a.claimJob(ctx, importJobs)
	if err != nil || claimedImport.ID != job.ID || claimedImport.State != "running" {
		t.Fatalf("claim promoted import = %+v, %v", claimedImport, err)
	}
}

// End to end with a trusted index: an interactive organize_file job promotes
// itself into a queued import. The promoted row is written through Store.DB
// (own connection, so data_version does not move); only the moved-row
// reconcile can put it in the import heap. The import is then claimed through
// the trusted import lane, not through a manual state rewrite.
func TestTrustedIndexOrganizeFilePromotionEndToEnd(t *testing.T) {
	a, src, library := importTestApp(t)
	cookie := setupTestAdmin(t, a)
	movie := importFixture(t, a, "movie")
	path := filepath.Join(src, "Promoted.Film.2024.mkv")
	importWrite(t, path, []byte("promoted organize file media"))
	target := filepath.Join(library, "selected")
	if err := os.Mkdir(target, 0750); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	accepted := manualProviderCall(t, a, cookie, manualOrganizeRequest{
		Interactive: true, Paths: []string{path}, TargetPath: target, TMDBID: movie.ID,
		MediaType: "movie", Mode: "hardlink", Scraping: importFlag(false),
	})
	if accepted.Submitted != 1 || len(accepted.Items) != 1 || accepted.Items[0].JobID == "" {
		t.Fatalf("interactive submission: %+v", accepted)
	}
	jobID := accepted.Items[0].JobID
	if _, err := a.deliverOrganizeInbox(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if entry, ok := indexEntryState(a, jobID); !ok || entry.Kind != "organize_file" || entry.State != "queued" {
		t.Fatalf("pre-run index entry = %+v, present=%v; want queued organize_file", entry, ok)
	}
	// Wait for the queue handoff to settle the job as a queued organize_file.
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='running',generation=generation+1 WHERE id=? AND kind='organize_file' AND state='queued'`, jobID); err != nil {
		t.Fatal(err)
	}
	run, err := scanJob(a.Store.DB.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=?`, jobID))
	if err != nil || run.Kind != "organize_file" || run.State != "running" {
		t.Fatalf("organize_file row = %+v, %v", run, err)
	}
	drainAllWakes(a)
	a.runClaimedJob(ctx, run)
	entry, ok := indexEntryState(a, jobID)
	if !ok || entry.Kind != "import" || entry.State != "queued" {
		t.Fatalf("promoted index entry = %+v, present=%v; want queued import", entry, ok)
	}
	if jobs := a.indexDue(importJobs, time.Now(), 1); len(jobs) != 1 || jobs[0].ID != jobID {
		t.Fatalf("promoted import not in the due heap: %+v", jobs)
	}
	claimed, err := a.claimJob(ctx, importJobs)
	if err != nil || claimed.ID != jobID || claimed.State != "running" {
		t.Fatalf("trusted import claim after promotion = %+v, %v", claimed, err)
	}
	a.runClaimedJob(ctx, claimed)
	var actual string
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT dest FROM transferhistory WHERE src=? AND status=1`, path).Scan(&actual); err != nil || !within(target, actual) {
		t.Fatalf("published path %q target %q error %v", actual, target, err)
	}
	s, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	d, err := os.Stat(actual)
	if err != nil || !os.SameFile(s, d) {
		t.Fatal("source and target are not hardlinks", err)
	}
}

// wakeAllQueues marks the index for one reconciliation because the resume path
// releases rows parked by older builds (waiting_paused/retry_wait) through
// Store.DB; that is this connection's own write, so data_version cannot see it.
func TestWakeAllQueuesReconcilesOwnRequeuedRows(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	// A parked row from an older build is not part of the loaded index.
	insertQueuedJobRow(t, a.Store.DB, "job_legacy_resume", "scrape", time.Now())
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='waiting_paused' WHERE id=?`, "job_legacy_resume"); err != nil {
		t.Fatal(err)
	}
	// The resume path releases it directly, as setControl(false) does.
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='queued',run_at=unixepoch() WHERE state IN ('waiting_paused','retry_wait')`); err != nil {
		t.Fatal(err)
	}
	a.wakeAllQueues()
	claimed, err := a.claimJob(ctx, localJobs)
	if err != nil || claimed.ID != "job_legacy_resume" {
		t.Fatalf("claim after resume reconcile = %+v, %v", claimed, err)
	}
}

// Pause/resume works with a trusted index: paused lanes claim nothing except
// asset_check, resume wakes every lane, and each lane claims its queued work.
func TestPausedQueueResumesAllLanesWithTrustedIndex(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	general, err := a.enqueue(ctx, "scrape", map[string]string{"id": "paused-trusted-local"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	subscription, err := a.enqueue(ctx, "subscription", map[string]string{"id": "paused-trusted-sub"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	importJob := Job{ID: "job_paused_trusted_import", WorkflowID: "wf_import", Kind: "import", State: "queued",
		Payload: []byte(`{}`), RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		importJob.ID, importJob.WorkflowID, importJob.Kind, importJob.State, importJob.Payload, importJob.RunAt, importJob.CreatedAt, importJob.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	a.indexEnqueue(importJob)

	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	drainAllWakes(a)
	for _, lane := range []jobLane{localJobs, subscriptionJobs, importJobs} {
		if job, err := a.claimJob(ctx, lane); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("paused lane %d claimed %q: %v", lane, job.ID, err)
		}
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
		t.Fatal("paused automation woke the import lane")
	default:
	}
	// Explicit asset checks keep their existing paused behavior.
	asset, err := a.enqueue(ctx, "asset_check", map[string]string{"id": "paused-trusted-asset"}, "wf")
	if err != nil {
		t.Fatal(err)
	}
	if job, err := a.claimJob(ctx, localJobs); err != nil || job.ID != asset.ID {
		t.Fatalf("paused asset check claim = %q, %v; want %q", job.ID, err, asset.ID)
	}

	drainAllWakes(a)
	if err := a.setControl(ctx, false); err != nil {
		t.Fatal(err)
	}
	for name, wake := range map[string]chan struct{}{"general": a.jobWake, "import": a.importWake, "subscription": a.subscriptionWake} {
		select {
		case <-wake:
		default:
			t.Fatalf("resume did not wake the %s lane", name)
		}
	}
	for lane, want := range map[jobLane]string{localJobs: general.ID, subscriptionJobs: subscription.ID, importJobs: importJob.ID} {
		job, err := a.claimJob(ctx, lane)
		if err != nil || job.ID != want {
			t.Fatalf("resumed lane %d claim = %q, %v; want %q", lane, job.ID, err, want)
		}
	}
}

// The queue poller probed data_version on its own ticker, refreshes the index
// when another connection commits, and wakes every lane so the foreign rows
// can be claimed immediately.
func TestQueuePollerDetectsForeignWritesAndWakesLanes(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	foreign := openForeignJobWriter(t, a)
	drainAllWakes(a)
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.queuePollerWith(pollCtx, 5*time.Millisecond, 10*time.Millisecond) }()
	defer func() { cancel(); <-done }()

	insertQueuedJobRow(t, foreign, "job_poll_scrape", "scrape", time.Now())
	insertQueuedJobRow(t, foreign, "job_poll_sub", "subscription", time.Now())
	insertQueuedJobRow(t, foreign, "job_poll_import", "import", time.Now())

	waitWake := func(ch chan struct{}, lane string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s lane was not woken after a foreign write", lane)
		}
	}
	waitWake(a.jobWake, "general")
	waitWake(a.subscriptionWake, "subscription")
	waitWake(a.importWake, "import")

	for lane, want := range map[jobLane]string{localJobs: "job_poll_scrape", subscriptionJobs: "job_poll_sub", importJobs: "job_poll_import"} {
		claimed, err := a.claimJob(ctx, lane)
		if err != nil || claimed.ID != want {
			t.Fatalf("lane %d claim after poller refresh = %q, %v; want %q", lane, claimed.ID, err, want)
		}
	}
}

// The import lane keeps a dedicated due heap. A future import never wakes it,
// a due import buried among many future entries still does, and the heap top
// reports the earliest due job without scanning every entry.
func TestImportDueHeapWakeAndOrdering(t *testing.T) {
	a := newTestApp(t)
	at := time.Now()
	const future = 20000
	for i := 0; i < future; i++ {
		a.indexEnqueue(Job{ID: fmt.Sprintf("job_import_future_%d", i), Kind: "import", State: "queued",
			Payload: []byte(`{}`), RunAt: at.Add(time.Hour).Unix(), CreatedAt: now(), UpdatedAt: now()})
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.importWake:
		t.Fatal("a future import woke the import lane")
	default:
	}
	if jobs := a.indexDue(importJobs, at, 1); len(jobs) != 0 {
		t.Fatalf("future imports were reported due: %+v", jobs)
	}
	if depth := a.indexDepth(); depth != future {
		t.Fatalf("index depth = %d, want %d", depth, future)
	}

	dueEarly := Job{ID: "job_import_due_early", Kind: "import", State: "queued", Payload: []byte(`{}`),
		RunAt: at.Add(-2 * time.Minute).Unix(), CreatedAt: now(), UpdatedAt: now()}
	dueLate := Job{ID: "job_import_due_late", Kind: "import", State: "queued", Payload: []byte(`{}`),
		RunAt: at.Add(-time.Minute).Unix(), CreatedAt: now(), UpdatedAt: now()}
	a.indexEnqueue(dueLate)
	a.indexEnqueue(dueEarly)
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.importWake:
	case <-time.After(time.Second):
		t.Fatal("a due import buried in the heap did not wake the import lane")
	}
	if jobs := a.indexDue(importJobs, at, 1); len(jobs) != 1 || jobs[0].ID != dueEarly.ID {
		t.Fatalf("earliest due import = %+v, want %q", jobs, dueEarly.ID)
	}
	if jobs := a.indexDue(importJobs, at, 2); len(jobs) != 2 || jobs[0].ID != dueEarly.ID || jobs[1].ID != dueLate.ID {
		t.Fatalf("due import order = %+v, want [%s %s]", jobs, dueEarly.ID, dueLate.ID)
	}
	// At a clock where the future batch is also due, the oldest due import is
	// still the heap top.
	if jobs := a.indexDue(importJobs, at.Add(2*time.Hour), 1); len(jobs) != 1 || jobs[0].ID != dueEarly.ID {
		t.Fatalf("earliest import two hours later = %+v, want %q", jobs, dueEarly.ID)
	}

	// Removing the due work stops the wake; future entries remain harmless.
	a.indexRemove(dueEarly.ID)
	a.indexRemove(dueLate.ID)
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.importWake:
		t.Fatal("removed imports still woke the import lane")
	default:
	}
}

// The subscription scheduler now ticks every 30 seconds: next_check is
// minute-level, so the doubled interval halves the full subscribe read/parse.
func TestSubscriptionSchedulerTickerInterval(t *testing.T) {
	if subscriptionSchedulerInterval != 30*time.Second {
		t.Fatalf("subscription scheduler interval = %s, want 30s", subscriptionSchedulerInterval)
	}
}
