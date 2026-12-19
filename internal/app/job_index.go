package app

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"
)

// The dispatch index holds every non-terminal job in memory. Workers claim from
// it instead of scanning the table, so a busy queue costs one primary-key update
// per task and an idle queue needs no per-worker table scan. The row remains
// the durable record used for restart recovery and audit; it is never the thing that decides
// what runs next.
//
// Two invariants keep the index honest:
//   - loading happens before any worker starts, so a row inserted by an older
//     build is claimable;
//   - a claim is confirmed with a conditional update, so a row that was
//     cancelled, retried or removed elsewhere is dropped instead of run twice.
type jobIndex struct {
	mu       sync.Mutex
	entries  map[string]Job
	subjects map[string]int
	ready    map[jobLane]*jobReadyHeap
}

func (a *App) index() *jobIndex {
	if a.jobIndex == nil {
		a.jobIndex = &jobIndex{entries: map[string]Job{}}
	}
	return a.jobIndex
}

// jobReadyHeap keeps queued jobs ordered by run_at, then creation. Stale heap
// entries are discarded against the authoritative entries map at claim time.
type jobReadyHeap []Job

func (h jobReadyHeap) Len() int           { return len(h) }
func (h jobReadyHeap) Less(i, j int) bool { return jobCandidateBefore(h[i], h[j]) }
func (h jobReadyHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *jobReadyHeap) Push(value any)    { *h = append(*h, value.(Job)) }
func (h *jobReadyHeap) Pop() any {
	old := *h
	last := len(old) - 1
	item := old[last]
	*h = old[:last]
	return item
}

func (ix *jobIndex) readyHeapLocked(lane jobLane) *jobReadyHeap {
	if lane == importJobs {
		lane = allJobs
	}
	if ix.ready == nil {
		ix.ready = map[jobLane]*jobReadyHeap{}
	}
	h := ix.ready[lane]
	if h == nil {
		value := &jobReadyHeap{}
		ix.ready[lane] = value
		h = value
	}
	return h
}

func (ix *jobIndex) pushQueuedLocked(j Job) {
	if j.State != "queued" {
		return
	}
	lanes := []jobLane{allJobs}
	switch j.Kind {
	case "subscription":
		lanes = append(lanes, subscriptionJobs)
	case "import":
	default:
		lanes = append(lanes, generalJobs)
		if externalJobKind(j.Kind) {
			lanes = append(lanes, externalJobs)
		} else {
			lanes = append(lanes, localJobs)
		}
	}
	for _, lane := range lanes {
		heap.Push(ix.readyHeapLocked(lane), j)
	}
}

func sameQueuedOrder(left, right Job) bool {
	return left.ID == right.ID && left.Kind == right.Kind && left.State == "queued" && right.State == "queued" &&
		left.Generation == right.Generation && left.RunAt == right.RunAt && left.CreatedAt == right.CreatedAt
}

// indexEnqueue registers a job as claimable. It is safe to call for a job whose
// transaction later rolls back: the claim confirms against the row first.
func (a *App) indexEnqueue(j Job) {
	if j.ID == "" || jobTerminal(j.State) {
		return
	}
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if old, ok := ix.entries[j.ID]; ok {
		ix.forgetSubjectLocked(old)
		if sameQueuedOrder(old, j) {
			ix.entries[j.ID] = j
			ix.rememberSubjectLocked(j)
			return
		}
	}
	ix.entries[j.ID] = j
	ix.rememberSubjectLocked(j)
	ix.pushQueuedLocked(j)
}

// indexRemove forgets a job once it reaches a terminal state.
func (a *App) indexRemove(id string) {
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if old, ok := ix.entries[id]; ok {
		ix.forgetSubjectLocked(old)
		delete(ix.entries, id)
	}
}

// indexRefresh replaces a tracked job's copy without changing its position.
func (a *App) indexRefresh(j Job) {
	if j.ID == "" {
		return
	}
	if jobTerminal(j.State) {
		a.indexRemove(j.ID)
		return
	}
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if old, ok := ix.entries[j.ID]; ok {
		ix.forgetSubjectLocked(old)
		if sameQueuedOrder(old, j) {
			ix.entries[j.ID] = j
			ix.rememberSubjectLocked(j)
			return
		}
	} else if ix.entries == nil {
		ix.entries = map[string]Job{}
	}
	ix.entries[j.ID] = j
	ix.rememberSubjectLocked(j)
	ix.pushQueuedLocked(j)
}

// registerRunningJob installs the cancellation owner for one execution. The
// API cancel path cancels this context; finishJob persists the resulting state.
func (a *App) registerRunningJob(id string, cancel context.CancelFunc) {
	if id == "" || cancel == nil {
		return
	}
	a.jobRunningMu.Lock()
	if a.jobRunning == nil {
		a.jobRunning = map[string]context.CancelFunc{}
	}
	a.jobRunning[id] = cancel
	a.jobRunningMu.Unlock()
}

func (a *App) unregisterRunningJob(id string) {
	a.jobRunningMu.Lock()
	delete(a.jobRunning, id)
	a.jobRunningMu.Unlock()
}

func (a *App) cancelRunningJob(id string) {
	a.jobRunningMu.Lock()
	cancel := a.jobRunning[id]
	a.jobRunningMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// syncIndexFromRow reconciles the in-memory entry after a state change made
// outside finishJob (cancel/retry or a race with another writer).
func (a *App) syncIndexFromRow(ctx context.Context, id string) {
	job, err := scanJob(a.Store.reader().QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		a.indexRemove(id)
		return
	}
	if err == nil {
		a.indexRefresh(job)
	}
}

// Subject indexes make the in-transaction duplicate check O(1), including
// when a large organize batch is being enqueued. Only non-terminal jobs count.
func (a *jobIndex) rememberSubjectLocked(j Job) {
	key := jobIndexSubjectKey(j)
	if key == "" {
		return
	}
	if a.subjects == nil {
		a.subjects = map[string]int{}
	}
	a.subjects[key]++
}

func (a *jobIndex) forgetSubjectLocked(j Job) {
	key := jobIndexSubjectKey(j)
	if key == "" || a.subjects[key] == 0 {
		return
	}
	a.subjects[key]--
	if a.subjects[key] == 0 {
		delete(a.subjects, key)
	}
}

func jobIndexSubjectKey(j Job) string {
	if j.ID == "" || jobTerminal(j.State) {
		return ""
	}
	var payload struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(j.Payload, &payload) != nil || payload.ID == "" {
		return ""
	}
	return j.Kind + "\x00" + payload.ID
}

// indexDepth reports how many jobs are tracked, for the health probe.
func (a *App) indexDepth() int {
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return len(ix.entries)
}

// indexDue returns claimable jobs for a lane in the order the SQL claim used:
// run_at then creation, with the two subscription-download priorities preserved.
func jobCandidateBefore(left, right Job) bool {
	if left.RunAt != right.RunAt {
		return left.RunAt < right.RunAt
	}
	return left.CreatedAt < right.CreatedAt
}

type jobCandidateMaxHeap []Job

func (h jobCandidateMaxHeap) Len() int { return len(h) }
func (h jobCandidateMaxHeap) Less(i, j int) bool {
	return jobCandidateBefore(h[j], h[i])
}
func (h jobCandidateMaxHeap) Swap(i, j int)   { h[i], h[j] = h[j], h[i] }
func (h *jobCandidateMaxHeap) Push(value any) { *h = append(*h, value.(Job)) }
func (h *jobCandidateMaxHeap) Pop() any {
	old := *h
	last := len(old) - 1
	item := old[last]
	*h = old[:last]
	return item
}

// indexDueKind reports a due queued job of one kind. The import claim has its
// own admission and ordering rules, so it cannot use a lane heap.
func (a *App) indexDueKind(kind string, at time.Time) bool {
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if a.paused() {
		return false
	}
	for _, j := range ix.entries {
		if j.State == "queued" && j.Kind == kind && j.RunAt <= at.Unix() {
			return true
		}
	}
	return false
}

func (a *App) indexDue(lane jobLane, at time.Time, limit int) []Job {
	if limit <= 0 {
		return nil
	}
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if a.paused() {
		// Paused automation is rare and only asset_check may run. Keep the scan
		// path here so the heap can retain all queued work for resume.
		best := make(jobCandidateMaxHeap, 0, min(limit, 32))
		for _, j := range ix.entries {
			if j.State != "queued" || j.RunAt > at.Unix() || !laneAllows(lane, j.Kind) || j.Kind != "asset_check" {
				continue
			}
			if len(best) < limit {
				heap.Push(&best, j)
				continue
			}
			if jobCandidateBefore(j, best[0]) {
				best[0] = j
				heap.Fix(&best, 0)
			}
		}
		sort.Slice(best, func(i, j int) bool { return jobCandidateBefore(best[i], best[j]) })
		return best
	}
	h := ix.readyHeapLocked(lane)
	candidates := make([]Job, 0, limit)
	popped := make([]Job, 0, limit)
	for len(*h) > 0 && len(candidates) < limit {
		top := (*h)[0]
		current, ok := ix.entries[top.ID]
		if !ok || current.State != "queued" || current.Generation != top.Generation || current.RunAt != top.RunAt || current.Kind != top.Kind || !laneAllows(lane, current.Kind) {
			heap.Pop(h)
			continue
		}
		if current.RunAt > at.Unix() {
			break
		}
		heap.Pop(h)
		if privateOrdinarySearchDownloadJob(current) {
			continue // Never claimable through a normal worker lane.
		}
		candidates = append(candidates, current)
		popped = append(popped, current)
	}
	for _, j := range popped {
		heap.Push(h, j)
	}
	sort.Slice(candidates, func(i, j int) bool { return jobCandidateBefore(candidates[i], candidates[j]) })
	return candidates
}

// laneAllows mirrors the kind filter the SQL claim applied per lane.
func laneAllows(lane jobLane, kind string) bool {
	switch kind {
	case "lark_download", "subscription_download":
		return false
	}
	switch lane {
	case subscriptionJobs:
		return kind == "subscription"
	case generalJobs:
		return kind != "subscription" && kind != "import"
	case localJobs:
		return kind != "subscription" && kind != "import" && !externalJobKind(kind)
	case externalJobs:
		return externalJobKind(kind)
	case importJobs:
		return true
	}
	return true
}

func jobTerminal(state string) bool {
	switch state {
	case "succeeded", "failed", "cancelled", "needs_review":
		return true
	}
	return false
}

// loadJobIndex populates the index from rows left by a previous run. Rows a
// crash left running are requeued first so they become claimable again.
func (a *App) loadJobIndex(ctx context.Context) error {
	rows, err := a.Store.DB.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM jobs WHERE state IN ('queued','running') ORDER BY run_at,created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	loaded := 0
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return err
		}
		if j.State == "running" {
			j.State = "queued"
		}
		a.indexEnqueue(j)
		loaded++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if loaded > 0 {
		a.log("INFO", "jobs", "index_loaded", "已把待执行任务装入内存调度索引", "", "")
	}
	return nil
}

// subjectBusy replaces the per-enqueue table lookup that refused a second task
// for the same object. The index already knows every pending job, so the check
// is a memory scan instead of a query inside the caller's transaction.
func (a *App) subjectBusy(kind, subjectID string) bool {
	if subjectID == "" {
		return false
	}
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.subjects[kind+"\x00"+subjectID] > 0
}

// claimFromIndex picks a candidate from memory and confirms it with a single
// conditional update. A job that is no longer queued in the row (cancelled,
// retried, removed) is dropped from the index rather than executed.
func (a *App) claimFromIndex(ctx context.Context, lane jobLane) (Job, error) {
	at := time.Now()
	candidates := a.indexDue(lane, at, 32)
	if len(candidates) == 0 {
		return Job{}, sql.ErrNoRows
	}
	// When the general lane is about to run organizing work, a subscription
	// download is allowed to go first: it carries the file-safety checks that
	// the rest of the pipeline waits on.
	if lane == generalJobs || lane == localJobs {
		organizing := false
		for _, j := range candidates {
			switch j.Kind {
			case "organize_prepare", "organize_file", "reorganize_cleanup", "quality_cleanup", "scrape", "fnos_sync":
				organizing = true
			}
			if organizing {
				break
			}
		}
		if organizing {
			if download, ok := a.preferSubscriptionDownload(ctx, at); ok {
				ordered := []Job{download}
				for _, j := range candidates {
					if j.ID != download.ID {
						ordered = append(ordered, j)
					}
				}
				candidates = ordered
			}
		}
	}
	for _, j := range candidates {
		if ctx.Err() != nil {
			return Job{}, ctx.Err()
		}
		j.State = "running"
		j.Attempt++
		j.Generation++
		j.UpdatedAt = now()
		result, err := a.Store.DB.ExecContext(ctx,
			`UPDATE jobs SET state=?,attempt=?,generation=?,updated_at=? WHERE id=? AND state='queued'`,
			j.State, j.Attempt, j.Generation, j.UpdatedAt, j.ID)
		if err != nil {
			return Job{}, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			// Someone else moved this row: forget the stale copy and try the next.
			a.indexRemove(j.ID)
			continue
		}
		a.indexRefresh(j)
		return j, nil
	}
	return Job{}, sql.ErrNoRows
}

// preferSubscriptionDownload finds a queued download that belongs to a
// subscription, if one is waiting.
func (a *App) preferSubscriptionDownload(ctx context.Context, at time.Time) (Job, bool) {
	ix := a.index()
	ix.mu.Lock()
	candidates := make([]Job, 0, 8)
	for _, j := range ix.entries {
		if j.Kind != "download" || j.State != "queued" || j.RunAt > at.Unix() || privateOrdinarySearchDownloadJob(j) {
			continue
		}
		candidates = append(candidates, j)
	}
	ix.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool { return jobCandidateBefore(candidates[i], candidates[j]) })
	type candidate struct {
		job Job
		id  string
	}
	entries := make([]candidate, 0, len(candidates))
	missing := make([]string, 0)
	for _, j := range candidates {
		var payload struct {
			ID             string `json:"id"`
			SubscriptionID string `json:"subscription_id"`
		}
		if json.Unmarshal(j.Payload, &payload) != nil || payload.ID == "" {
			continue
		}
		if payload.SubscriptionID != "" {
			return j, true
		}
		entries = append(entries, candidate{j, payload.ID})
		missing = append(missing, payload.ID)
	}
	if len(missing) == 0 {
		return Job{}, false
	}
	raw, _ := json.Marshal(missing)
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT uid FROM downloadhistory
		WHERE record_kind='intent' AND uid IN (SELECT value FROM json_each(?))
		AND COALESCE(json_extract(payload,'$.subscription_id'),'')!=''`, string(raw))
	if err != nil {
		return Job{}, false
	}
	defer rows.Close()
	found := make(map[string]bool, len(missing))
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			found[id] = true
		}
	}
	for _, entry := range entries {
		if found[entry.id] {
			return entry.job, true
		}
	}
	return Job{}, false
}

// activeSubjectJob reports the non-terminal jobs for one object so a manual
// action can reuse a queued follow-up instead of stacking another.
func (a *App) activeSubjectJob(kind, subjectID string) (running, queued *Job) {
	if subjectID == "" {
		return nil, nil
	}
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for _, j := range ix.entries {
		if j.Kind != kind || jobTerminal(j.State) {
			continue
		}
		var payload struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(j.Payload, &payload) != nil || payload.ID != subjectID {
			continue
		}
		copy := j
		switch j.State {
		case "queued":
			queued = &copy
		case "running":
			running = &copy
		}
	}
	return running, queued
}
