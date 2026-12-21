package app

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// The dispatch index holds every non-terminal job in memory. Workers claim from
// it instead of scanning the table, so a busy queue costs one primary-key update
// per task and an idle queue needs no per-worker table scan. The row remains
// the durable record used for restart recovery and audit; it is never the thing that decides
// what runs next.
//
// Three invariants keep the index honest:
//   - loading happens before any worker starts, so a row inserted by an older
//     build is claimable;
//   - the index is trusted only after that load succeeds, and a trusted index
//     is probed against SQLite data_version on the single writer connection
//     so rows committed by another connection are refreshed additively;
//   - a claim is confirmed with a conditional update, so a row that was
//     cancelled, retried or removed elsewhere is dropped instead of run twice.
type jobIndex struct {
	mu       sync.Mutex
	entries  map[string]Job
	subjects map[string]int
	ready    map[jobLane]*jobReadyHeap
	// trusted is set only by a successful load and cleared when a load fails.
	// While false, claim paths keep the SQL fallback: the index may be
	// missing rows. Probe or refresh errors never clear it; a transient error
	// makes that one claim unverifiable, and the next probe retries.
	trusted bool
	// dataVersion is PRAGMA data_version observed on Store.DB, the single
	// writer connection, right before the load or refresh whose rows are in
	// the index. It stays comparable only on that same physical connection.
	dataVersion int64
	// reconcile asks the next authoritative claim to re-read queued/running
	// rows once. wakeAllQueues sets it because a caller may have moved rows
	// into queued through Store.DB without an index update (the resume path
	// releases rows parked by older builds), which data_version cannot see.
	// It is atomic because wakeAllQueues runs under controlMu: taking ix.mu
	// there would invert indexDue's ix.mu -> controlMu (paused) order.
	reconcile atomic.Bool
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
		// Import admission has its own due heap: its idle check is a heap top
		// lookup, never a scan of every queued import.
		lanes = append(lanes, importJobs)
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

// importDueCount counts queued due imports from the in-memory heap without
// touching SQL. A backoff only suppresses the poller while this count is
// unchanged, so future RunAt work still wakes the lane when it becomes due.
func (a *App) importDueCount(at time.Time) int {
	if a.paused() {
		return 0
	}
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	h := ix.readyHeapLocked(importJobs)
	popped := make([]Job, 0)
	count := 0
	for len(*h) > 0 {
		top := (*h)[0]
		current, ok := ix.entries[top.ID]
		if !ok || current.State != "queued" || current.Generation != top.Generation || current.RunAt != top.RunAt || current.Kind != top.Kind || !laneAllows(importJobs, current.Kind) {
			heap.Pop(h)
			continue
		}
		if current.RunAt > at.Unix() {
			break
		}
		heap.Pop(h)
		if privateOrdinarySearchDownloadJob(current) {
			continue
		}
		count++
		popped = append(popped, current)
	}
	for _, j := range popped {
		heap.Push(h, j)
	}
	return count
}

// pruneStaleImportIndex drops due import heap entries whose authoritative row
// is gone or is no longer the same queued generation. It runs only after the
// SQL admission found no runnable queued import at all, so it never masks a
// blocked admission or a real claim race.
func (a *App) pruneStaleImportIndex(ctx context.Context) {
	due := a.indexDue(importJobs, time.Now(), importClaimBatch)
	if len(due) == 0 {
		return
	}
	ids := make([]string, 0, len(due))
	for _, job := range due {
		ids = append(ids, job.ID)
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return
	}
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT id,state,generation FROM jobs WHERE id IN (SELECT value FROM json_each(?))`, string(raw))
	if err != nil {
		return
	}
	defer rows.Close()
	type rowState struct {
		state      string
		generation int
	}
	found := make(map[string]rowState, len(due))
	for rows.Next() {
		var id string
		var current rowState
		if err := rows.Scan(&id, &current.state, &current.generation); err != nil {
			return
		}
		found[id] = current
	}
	if rows.Err() != nil {
		return
	}
	for _, job := range due {
		current, ok := found[job.ID]
		if !ok || current.state != "queued" || current.generation != job.Generation {
			a.indexRemove(job.ID)
		}
	}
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

// jobIndexDataVersion reads SQLite's data_version on Store.DB's single writer
// connection. It changes only when a different connection commits, so it is a
// cheap detector for rows written outside enqueueTx (an older build, a
// migration, another process). This process's own Store.DB writes and the
// read-only pool's reads do not change it. Values are comparable only while
// they come from the same physical connection: Store.DB is capped at one
// connection and sets no lifetime, so load, refresh and probe normally share
// it. A driver-side reconnect would reset the counter; that can at worst turn
// a probe into a redundant refresh.
func (a *App) jobIndexDataVersion(ctx context.Context) (int64, error) {
	var version int64
	if err := a.Store.DB.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return 0, err
	}
	return version, nil
}

// markJobIndexUntrusted keeps dispatch on the SQL fallback after a failed load.
func (a *App) markJobIndexUntrusted() {
	ix := a.index()
	ix.mu.Lock()
	ix.trusted, ix.dataVersion = false, 0
	ix.mu.Unlock()
}

func (a *App) jobIndexTrusted() bool {
	ix := a.index()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.trusted
}

// loadJobIndex populates the index from rows left by a previous run. Rows a
// crash left running are requeued first so they become claimable again.
// Trust is granted only when both the data_version sample and every row read
// succeed; a partial or failed load stays on the table fallback.
func (a *App) loadJobIndex(ctx context.Context) error {
	// Startup only: OpenStore has already requeued rows a crash left running,
	// and any running row seen here is treated as a leftover from before this
	// process. Runtime reloads use reloadJobIndex so a live running row is not
	// turned back into queued work.
	return a.loadJobIndexWith(ctx, true)
}

// reloadJobIndex is verifyJobIndex's recovery path for an untrusted index.
// Workers may be live at this point, so running rows stay running.
func (a *App) reloadJobIndex(ctx context.Context) error {
	return a.loadJobIndexWith(ctx, false)
}

func (a *App) loadJobIndexWith(ctx context.Context, requeueRunning bool) error {
	// Sample data_version before reading rows. A commit that lands between the
	// sample and the read leaves a newer version for the next probe to notice;
	// sampling afterwards could absorb that commit into the baseline and lose
	// the row.
	version, err := a.jobIndexDataVersion(ctx)
	if err != nil {
		a.markJobIndexUntrusted()
		return err
	}
	if err := a.loadJobIndexRows(ctx, requeueRunning); err != nil {
		a.markJobIndexUntrusted()
		return err
	}
	ix := a.index()
	ix.mu.Lock()
	ix.trusted, ix.dataVersion = true, version
	ix.mu.Unlock()
	return nil
}

func (a *App) loadJobIndexRows(ctx context.Context, requeueRunning bool) error {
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
		if requeueRunning && j.State == "running" {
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

// refreshJobIndexRows admits rows committed by another connection. It is
// deliberately additive: an entry may be an in-process enqueue whose
// transaction has not committed yet, so a refresh racing with enqueueTx must
// never remove an entry the table cannot see. Rows that moved on are dropped
// by the claim's conditional update when they are next considered.
func (a *App) refreshJobIndexRows(ctx context.Context) error {
	rows, err := a.Store.DB.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM jobs WHERE state IN ('queued','running') ORDER BY run_at,created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return err
		}
		// A running row is not queued and is not pushed to a ready heap; it
		// still updates the copy used for duplicate and subject checks.
		a.indexRefresh(j)
	}
	return rows.Err()
}

// jobIndexAuthoritative reports whether the in-memory index may be taken as
// the complete set of claimable rows for this claim. A trusted index whose
// data_version is unchanged and that has no pending reconciliation proves no
// other connection has committed since it was loaded or refreshed. A mismatch
// triggers one additive refresh, after which every lane is woken to look for
// the newly visible rows.
//
// Probe or refresh failures do not change trust. They only make this claim
// unverifiable, so the caller uses the table fallback and the next probe
// retries. This keeps a writer transaction that holds Store.DB from making
// the index permanently suspicious.
func (a *App) jobIndexAuthoritative(ctx context.Context) bool {
	ix := a.index()
	ix.mu.Lock()
	trusted, version := ix.trusted, ix.dataVersion
	ix.mu.Unlock()
	if !trusted {
		return false
	}
	// Consume a pending reconciliation before sampling. Any row change whose
	// wake set the flag committed before it, so the refresh below sees it; a
	// wake arriving after this swap sets it again for the next claim.
	reconcile := ix.reconcile.Swap(false)
	current, err := a.jobIndexDataVersion(ctx)
	if err == nil && (current != version || reconcile) {
		err = a.refreshJobIndexRows(ctx)
	}
	if err != nil {
		if reconcile {
			ix.reconcile.Store(true) // let another claim retry the refresh
		}
		return false
	}
	if current == version && !reconcile {
		return true
	}
	ix.mu.Lock()
	ix.trusted, ix.dataVersion = true, current
	ix.mu.Unlock()
	// The refreshed rows are in memory now; wake all lanes instead of waiting
	// for each lane's own sweep.
	a.wakeAllLaneChannels()
	return true
}

// syncIndexAfterRowMoved reconciles the index when an execution finds that its
// row moved on while it ran. The important case is organize_file promotion:
// the runner turns its own running organize_file row into a queued import
// (same id, newer generation) and sends one import wake while the index still
// holds the old running organize_file entry. Without this, the trusted import
// lane would see no due import and skip the SQL admission that used to find
// the promoted row. A read failure makes the index untrusted so the poller's
// reload and the SQL fallback take over instead of guessing.
func (a *App) syncIndexAfterRowMoved(ctx context.Context, id string) {
	job, err := scanJob(a.Store.reader().QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		a.indexRemove(id)
		return
	}
	if err != nil {
		a.markJobIndexUntrusted()
		a.wakeAllQueues()
		return
	}
	a.indexRefresh(job)
	if job.State == "queued" {
		// The row may now belong to a different lane than the job this worker
		// ran; wake the lane for its new kind directly.
		a.wakeQueuedJob(job.Kind)
	}
}

// verifyJobIndex is the poller's periodic maintenance. A trusted index is
// probed for foreign commits; an untrusted one is reloaded, so a transient
// startup load failure recovers without a restart. Trust is only ever granted
// by a successful load; a failed probe leaves it as it was.
func (a *App) verifyJobIndex(ctx context.Context) {
	if a.jobIndexTrusted() {
		a.jobIndexAuthoritative(ctx)
		return
	}
	if err := a.reloadJobIndex(ctx); err == nil {
		// The reload just read every queued/running row, so no reconciliation
		// pass is needed; only release the sleeping lanes.
		a.wakeAllLaneChannels()
	}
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
