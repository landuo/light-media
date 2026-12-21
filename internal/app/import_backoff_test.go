package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"light-media/internal/catalog"
)

func queueDummyImportJob(t *testing.T, a *App, id string, runAt time.Time) Job {
	t.Helper()
	job := Job{
		ID: "job_" + id, WorkflowID: "wf_" + id, Kind: "import", State: "queued",
		Payload: []byte(`{"id":"` + id + `"}`), RunAt: runAt.Unix(), CreatedAt: now(), UpdatedAt: now(),
	}
	if _, err := a.Store.DB.ExecContext(context.Background(),
		`INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		job.ID, job.WorkflowID, job.Kind, job.State, job.Payload, job.RunAt, job.CreatedAt, job.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	a.indexEnqueue(job)
	return job
}

func TestBlockedImportAdmissionBacksOffPeriodicWakeAndExpires(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	attempts := 0
	a.importClaimProbe = func() { attempts++ }
	now := time.Now()
	first := queueDummyImportJob(t, a, "active", now.Add(-2*time.Second))
	blockedJob := queueDummyImportJob(t, a, "blocked", now.Add(-time.Second))

	active, err := a.claimJob(ctx, importJobs)
	if err != nil || active.ID != first.ID || active.importRun == nil {
		t.Fatalf("claim active import = %+v, %v", active, err)
	}
	defer active.importRun.release()
	if attempts != 1 {
		t.Fatalf("attempts after first claim = %d, want 1", attempts)
	}
	if job, err := a.claimJob(ctx, importJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("blocked claim = %+v, %v", job, err)
	}
	if attempts != 2 {
		t.Fatalf("attempts after blocked claim = %d, want 2", attempts)
	}
	until, step, due := a.importBackoffState()
	if step != 1 || due != 1 || time.Until(until) <= time.Second || time.Until(until) > 3*time.Second {
		t.Fatalf("backoff after first block = until %s step %d due %d", time.Until(until), step, due)
	}
	drainWake(a.importWake)

	// The periodic poller must neither wake the import lane nor touch the
	// probe while the blocked pass is still inside its backoff.
	for _, at := range []time.Time{time.Now(), until.Add(-time.Millisecond)} {
		a.wakeDueIndexedJobs(at)
		select {
		case <-a.importWake:
			t.Fatalf("blocked backoff woke import lane at %s", at)
		default:
		}
	}
	if attempts != 2 {
		t.Fatalf("periodic waking scanned admission again: attempts = %d", attempts)
	}
	// Expiry is the no-missed-wake safety net; it wakes without clearing state.
	a.wakeDueIndexedJobs(until)
	select {
	case <-a.importWake:
	default:
		t.Fatal("backoff expiry did not wake the import lane")
	}
	if attempts != 2 {
		t.Fatalf("poller cleared or bypassed admission: attempts = %d", attempts)
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(until.Add(time.Second))
	select {
	case <-a.importWake:
	default:
		t.Fatal("expired backoff did not retry after a missed wake")
	}
	drainWake(a.importWake)

	// The worker at expiry re-checks admission and grows the backoff.
	if job, err := a.claimJob(ctx, importJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired blocked claim = %+v, %v", job, err)
	}
	if attempts != 3 {
		t.Fatalf("attempts after expiry check = %d, want 3", attempts)
	}
	until2, _, _ := a.importBackoffState()
	if !until2.After(time.Now()) {
		t.Fatalf("blocked claim left no active backoff: %s", until2)
	}

	// A future import becoming due changes the due count and must still wake
	// the lane even while the older blocked row keeps the backoff.
	futureAt := time.Now().Add(5 * time.Second)
	queueDummyImportJob(t, a, "future", futureAt)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
		t.Fatal("future import woke the lane before it was due")
	default:
	}
	a.wakeDueIndexedJobs(futureAt.Add(time.Millisecond))
	select {
	case <-a.importWake:
	default:
		t.Fatal("future import becoming due was suppressed by the backoff")
	}
	drainWake(a.importWake)

	// Releasing the active admission clears the backoff and wakes immediately.
	active.importRun.release()
	select {
	case <-a.importWake:
	default:
		t.Fatal("admission release did not wake the import lane")
	}
	if until, step, due := a.importBackoffState(); !until.IsZero() || step != 0 || due != 0 {
		t.Fatalf("release left backoff state: %s %d %d", until, step, due)
	}
	drainWake(a.importWake)
	next, err := a.claimJob(ctx, importJobs)
	if err != nil || next.ID != blockedJob.ID || next.importRun == nil {
		t.Fatalf("claim after release = %+v, %v", next, err)
	}
	next.importRun.release()
}

func TestBlockedImportBackoffClearedByNewEnqueue(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	attempts := 0
	a.importClaimProbe = func() { attempts++ }
	now := time.Now()
	first := queueDummyImportJob(t, a, "active2", now.Add(-2*time.Second))
	queueDummyImportJob(t, a, "blocked2", now.Add(-time.Second))
	active, err := a.claimJob(ctx, importJobs)
	if err != nil || active.ID != first.ID {
		t.Fatalf("claim active2 = %+v, %v", active, err)
	}
	defer active.importRun.release()
	if _, err = a.claimJob(ctx, importJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("blocked2 claim = %v", err)
	}
	drainWake(a.importWake)

	if err = a.Store.Put(ctx, "import_plan", "new-enqueue", ImportPlan{ID: "new-enqueue"}); err != nil {
		t.Fatalf("new import plan: %v", err)
	}
	if _, err = a.enqueue(ctx, "import", map[string]string{"id": "new-enqueue"}, "wf_new"); err != nil {
		t.Fatalf("new import enqueue: %v", err)
	}
	select {
	case <-a.importWake:
	default:
		t.Fatal("new import enqueue did not wake the import lane")
	}
	if until, step, due := a.importBackoffState(); !until.IsZero() || step != 0 || due != 0 {
		t.Fatalf("new enqueue left backoff state: %s %d %d", until, step, due)
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
	default:
		t.Fatal("cleared backoff did not let the poller wake due imports")
	}
	if attempts != 2 {
		t.Fatalf("backoff-clear should not run admission by itself: attempts = %d", attempts)
	}
	drainWake(a.importWake)
}

func TestBlockedImportBackoffDelaysAreBounded(t *testing.T) {
	a := newTestApp(t)
	t0 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	at := t0
	for i, want := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
		a.noteImportAdmissionBlocked(at)
		at = at.Add(want)
		until, step, due := a.importBackoffState()
		wantStep := i + 1
		if wantStep > len(importBackoffDelays) {
			wantStep = len(importBackoffDelays)
		}
		if step != wantStep || !until.Equal(at) || due != 0 {
			t.Fatalf("step %d: until %s step %d due %d, want %s step %d", i+1, until.Sub(t0), step, due, at.Sub(t0), wantStep)
		}
	}
	a.clearImportAdmissionBackoff()
	if until, step, due := a.importBackoffState(); !until.IsZero() || step != 0 || due != 0 {
		t.Fatalf("clear left state: %s %d %d", until, step, due)
	}
}

// A younger import with a disjoint scope must still claim immediately after
// new enqueue work clears the backoff; the older overlapping row stays blocked.
func TestBlockedImportBackoffDoesNotBlockIndependentYoungerImport(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	overwriteRule(a, source, target, "never", true)
	media := importFixture(t, a, "tv")
	importCache(t, a, "season:123:1", catalog.Season{ID: 901, SeriesID: media.ID, SeasonNumber: 1, Episodes: []catalog.Episode{
		{ID: 9101, SeasonNumber: 1, EpisodeNumber: 1, Name: "第一集"},
		{ID: 9102, SeasonNumber: 1, EpisodeNumber: 2, Name: "第二集"},
	}})
	resolved, err := sourceTMDBMediaInfo(json.RawMessage(`{"id":123,"name":"测试剧集","original_name":"Test Film","first_air_date":"2024-01-01","genres":[],"credits":{"cast":[],"crew":[]},"external_ids":{}}`), "tv", "image.tmdb.org", "")
	if err != nil {
		t.Fatal(err)
	}
	queue := func(name string, episode int) (ImportPlan, Job) {
		path := filepath.Join(source, name)
		meta, err := a.originalTransferPathMeta(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return queueParallelImport(t, a, media, ImportFileRequest{Path: path, Season: 1, Episodes: []int{episode}, originalResolvedMeta: meta}, resolved)
	}
	firstPlan, firstQueued := queue("Backoff.S01E01.mkv", 1)
	firstClaim := claimParallelImport(t, a, firstQueued.ID)
	defer firstClaim.importRun.release()

	// Raw overlapping queued import for the same plan/files (older than the
	// independent job queued below, so it is considered first and blocks).
	rawPayload, _ := json.Marshal(map[string]any{"id": firstPlan.ID, "file_ids": []string{firstPlan.Files[0].ID}})
	rawJob := Job{ID: "job_overlap_blocked", WorkflowID: "wf_overlap", Kind: "import", State: "queued",
		Payload: rawPayload, RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	if _, err = a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		rawJob.ID, rawJob.WorkflowID, rawJob.Kind, rawJob.State, rawJob.Payload, rawJob.RunAt, rawJob.CreatedAt, rawJob.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	a.indexEnqueue(rawJob)
	drainWake(a.importWake)

	attempts := 0
	a.importClaimProbe = func() { attempts++ }
	if job, err := a.claimJob(ctx, importJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("blocked overlap claim = %+v, %v", job, err)
	}
	if _, step, _ := a.importBackoffState(); step != 1 {
		t.Fatalf("overlap block did not start backoff: step %d", step)
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
		t.Fatal("blocked overlap woke the import lane during backoff")
	default:
	}

	// Queueing the independent episode is real work: it wakes and clears the
	// backoff, and the same admission pass can claim it ahead of the blocked row.
	secondPlan, secondQueued := queue("Backoff.S01E02.mkv", 2)
	select {
	case <-a.importWake:
	default:
		t.Fatal("independent enqueue did not wake the import lane")
	}
	if _, step, _ := a.importBackoffState(); step != 0 {
		t.Fatalf("independent enqueue left backoff step %d", step)
	}
	secondClaim := claimParallelImport(t, a, secondQueued.ID)
	if secondClaim.importRun == nil || secondPlan.ID == firstPlan.ID {
		t.Fatalf("independent younger import did not claim: %+v", secondClaim)
	}
	secondClaim.importRun.release()
	if attempts != 2 {
		t.Fatalf("claim passes attempted %d admissions, want 2", attempts)
	}
}

func BenchmarkImportBlockedAdmission(b *testing.B) {
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	a.pluginBuiltinDisabled = true
	b.Cleanup(func() { _ = a.Close() })
	ctx := context.Background()
	benchNow := time.Now()
	activeJob := Job{ID: "job_bench_active", WorkflowID: "wf", Kind: "import", State: "queued",
		Payload: []byte(`{"id":"bench-active"}`), RunAt: benchNow.Add(-2 * time.Second).Unix(), CreatedAt: now(), UpdatedAt: now()}
	for _, job := range []Job{activeJob, {ID: "job_bench_blocked", WorkflowID: "wf", Kind: "import", State: "queued",
		Payload: []byte(`{"id":"bench-blocked"}`), RunAt: benchNow.Add(-time.Second).Unix(), CreatedAt: now(), UpdatedAt: now()}} {
		if _, err = a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			job.ID, job.WorkflowID, job.Kind, job.State, job.Payload, job.RunAt, job.CreatedAt, job.UpdatedAt); err != nil {
			b.Fatal(err)
		}
		a.indexEnqueue(job)
	}
	active, err := a.claimJob(ctx, importJobs)
	if err != nil {
		b.Fatal(err)
	}
	defer active.importRun.release()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if job, _, err := a.claimImportJobAdmission(ctx); !errors.Is(err, sql.ErrNoRows) {
			b.Fatalf("blocked admission = %+v, %v", job, err)
		}
	}
}
