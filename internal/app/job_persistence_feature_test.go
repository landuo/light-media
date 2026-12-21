package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestManualOrganizeFailureRemovesFailedImportFromIndex(t *testing.T) {
	a, source, _ := importTestApp(t)
	path := filepath.Join(source, "Failure.NoMatch.mkv")
	importWrite(t, path, []byte("synthetic failure source"))
	job, err := a.recordManualOrganizeFailure(context.Background(), path, "wf_feature_fail", bad("MEDIA_NOT_FOUND", "feature audit failure"))
	if err != nil {
		t.Fatal(err)
	}
	if job.State != "failed" {
		t.Fatalf("failed preparation job state = %q", job.State)
	}
	if depth := a.indexDepth(); depth != 0 {
		t.Fatalf("failed preparation left %d queued index entries", depth)
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
		t.Fatal("failed preparation kept waking the import lane")
	default:
	}
}

func TestStaleImportIndexEntryPrunedAfterEmptyAdmission(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	queueDummyImportJob(t, a, "stale", time.Now().Add(-time.Second))
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	// Cancel the row outside the index (the shape left by direct cancellation
	// paths and older bugs); the index still thinks it is queued and due.
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='cancelled',generation=generation+1,updated_at=? WHERE id='job_stale'`, now()); err != nil {
		t.Fatal(err)
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now())
	select {
	case <-a.importWake:
	default:
		t.Fatal("stale queued import did not wake the lane before cleanup")
	}
	attempts := 0
	a.importClaimProbe = func() { attempts++ }
	if job, err := a.claimJob(ctx, importJobs); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale admission = %+v, %v", job, err)
	}
	if attempts != 1 {
		t.Fatalf("stale admission attempts = %d, want 1", attempts)
	}
	if depth := a.indexDepth(); depth != 0 {
		t.Fatalf("stale import entry survived empty admission: depth %d", depth)
	}
	drainWake(a.importWake)
	a.wakeDueIndexedJobs(time.Now().Add(time.Second))
	select {
	case <-a.importWake:
		t.Fatal("pruned stale import kept waking the lane")
	default:
	}
}

func TestCancelQueuedOrganizeFileSyncsIndex(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	job := Job{ID: "job_cancel_organize", WorkflowID: "wf_cancel", Kind: "organize_file", State: "queued",
		Payload: []byte(`{}`), RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		job.ID, job.WorkflowID, job.Kind, job.State, job.Payload, job.RunAt, job.CreatedAt, job.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	a.indexEnqueue(job)
	if _, err := a.cancelOrganizeFile(ctx, job); err != nil {
		t.Fatalf("cancel queued organize file: %v", err)
	}
	if depth := a.indexDepth(); depth != 0 {
		t.Fatalf("cancelled organize file left %d index entries", depth)
	}
	drainWake(a.jobWake)
	a.wakeDueIndexedJobs(time.Now().Add(time.Second))
	select {
	case <-a.jobWake:
		t.Fatal("cancelled organize file kept waking the local lane")
	default:
	}
}
