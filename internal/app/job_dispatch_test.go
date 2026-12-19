package app

import (
	"context"
	"testing"
	"time"
)

// The queue watcher wakes lanes from the in-memory index. No worker pays for a
// table scan while the queue is idle; the database sweep remains the fallback.
func TestWakeDueIndexedJobs(t *testing.T) {
	a := newTestApp(t)
	at := time.Now()

	a.indexEnqueue(Job{ID: "job_far", Kind: "scrape", State: "queued",
		RunAt: at.Add(time.Hour).Unix(), CreatedAt: now(), UpdatedAt: now()})
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.jobWake:
		t.Fatal("a far-future job woke the worker")
	default:
	}

	a.indexEnqueue(Job{ID: "job_near", Kind: "scrape", State: "queued",
		RunAt: at.Add(-time.Second).Unix(), CreatedAt: now(), UpdatedAt: now()})
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.jobWake:
	case <-time.After(time.Second):
		t.Fatal("a due job did not wake the local worker")
	}
}

func TestWakeDueIndexedImport(t *testing.T) {
	a := newTestApp(t)
	at := time.Now()
	a.indexEnqueue(Job{ID: "job_import", Kind: "import", State: "queued",
		RunAt: at.Unix(), CreatedAt: now(), UpdatedAt: now()})
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.importWake:
	case <-time.After(time.Second):
		t.Fatal("a due import did not wake the import worker")
	}
	select {
	case <-a.jobWake:
		t.Fatal("an import woke the local worker")
	default:
	}
}

func TestWakeDueIndexedPaused(t *testing.T) {
	a := newTestApp(t)
	at := time.Now()
	a.controlMu.Lock()
	a.control = "paused"
	a.controlMu.Unlock()

	a.indexEnqueue(Job{ID: "job_paused_scrape", Kind: "scrape", State: "queued",
		RunAt: at.Unix(), CreatedAt: now(), UpdatedAt: now()})
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.jobWake:
		t.Fatal("paused automation woke a worker")
	default:
	}

	a.indexEnqueue(Job{ID: "job_paused_asset", Kind: "asset_check", State: "queued",
		RunAt: at.Unix(), CreatedAt: now(), UpdatedAt: now()})
	a.wakeDueIndexedJobs(at)
	select {
	case <-a.jobWake:
	case <-time.After(time.Second):
		t.Fatal("an explicit asset check did not wake the local worker")
	}
}

func TestQueuePollerWakesDueIndexedJob(t *testing.T) {
	a := newTestApp(t)
	a.indexEnqueue(Job{ID: "job_poll", Kind: "scrape", State: "queued",
		RunAt: time.Now().Add(-time.Second).Unix(), CreatedAt: now(), UpdatedAt: now()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.queuePoller(ctx) }()
	defer func() { cancel(); <-done }()

	select {
	case <-a.jobWake:
	case <-time.After(3 * time.Second):
		t.Fatal("the queue poller did not wake a due job")
	}
}
