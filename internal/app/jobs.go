package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

func (a *App) enqueueTx(ctx context.Context, tx *sql.Tx, kind string, payload any, wf string) (Job, error) {
	return a.enqueueAcceptedTx(ctx, tx, kind, payload, wf, nil)
}

func (a *App) enqueueAcceptedTx(ctx context.Context, tx *sql.Tx, kind string, payload any, wf string, accepted *Job) (Job, error) {
	return a.enqueueAcceptedTxMode(ctx, tx, kind, payload, wf, accepted, false)
}

// enqueueAcceptedTxMode keeps the one-object-at-a-time guard unless the caller
// explicitly admits a follow-up behind a running job.
func (a *App) enqueueAcceptedTxMode(ctx context.Context, tx *sql.Tx, kind string, payload any, wf string, accepted *Job, allowRunningFollowUp bool) (Job, error) {
	phase := a.performanceStages(ctx, "job_enqueue", "identity")
	defer phase("")
	if kind == "import" {
		if err := guardOrganizePreparation(ctx, tx); err != nil {
			return Job{}, err
		}
	}
	b, e := json.Marshal(payload)
	if e != nil {
		return Job{}, e
	}
	// Preserve plugin DTO numbers while adding host trace fields. Decoding the
	// whole envelope into interface values would round integers through float64.
	var envelope map[string]json.RawMessage
	if e = json.Unmarshal(b, &envelope); e != nil || envelope == nil {
		return Job{}, bad("INVALID_JOB", "任务参数须为对象")
	}
	if trace, ok := ctx.Value(jobTraceKey{}).(jobTrace); ok {
		if trace.Job != "" {
			envelope["_parent_job_id"], _ = json.Marshal(trace.Job)
		}
		if trace.Request != "" {
			envelope["_request_id"], _ = json.Marshal(trace.Request)
		}
	}
	b, e = json.Marshal(envelope)
	if e != nil {
		return Job{}, e
	}
	var identity struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(b, &identity)
	if !allowRunningFollowUp && accepted == nil && identity.ID != "" && kind != "import" && kind != "organize_prepare" && a.subjectBusy(kind, identity.ID) {
		// The pending set lives in memory, so this refusal no longer costs a
		// query inside the caller's transaction.
		return Job{}, bad("JOB_EXISTS", "已有该对象的任务正在等待或执行")
	}
	if identity.ID != "" && (kind == "import" || kind == "organize_prepare") {
		var found string
		active := "state IN " + activeOrganizeStates
		if kind == "organize_prepare" {
			active = `(` + active + ` OR EXISTS(SELECT 1 FROM jobs child WHERE child.kind IN ('organize_file','import')
				AND child.state IN ` + activeOrganizeStates + ` AND json_extract(child.payload,'$._parent_job_id')=jobs.id))`
		}
		query := `SELECT id FROM jobs WHERE kind=? AND json_extract(payload,'$.id')=? AND ` + active
		args := []any{kind, identity.ID}
		if kind == "import" {
			// Disjoint files from one downloaded pack are independent tasks.
			query += ` AND (COALESCE(json_array_length(payload,'$.file_ids'),0)=0 OR COALESCE(json_array_length(?,'$.file_ids'),0)=0 OR EXISTS(SELECT 1 FROM json_each(payload,'$.file_ids') old JOIN json_each(?,'$.file_ids') new ON old.value=new.value))`
			args = append(args, string(b), string(b))
		}
		e = tx.QueryRowContext(ctx, query+` LIMIT 1`, args...).Scan(&found)
		if e == nil {
			if preparation, ok := payload.(organizePreparationPayload); ok && preparation.Request.Interactive {
				return Job{ID: found, Kind: kind}, nil
			}
			return Job{}, bad("JOB_EXISTS", "已有该对象的任务正在等待或执行")
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return Job{}, e
		}
	}
	phase("job_insert")
	j := Job{WorkflowID: wf, Kind: kind, State: "queued", Payload: b, RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	if accepted != nil {
		j.ID, j.CreatedAt, j.RunAt = accepted.ID, accepted.CreatedAt, accepted.RunAt
	} else {
		j.ID = id("job_")
	}
	readJobTrace(&j)
	_, e = tx.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, j.ID, wf, kind, j.State, b, j.RunAt, j.CreatedAt, j.UpdatedAt)
	if e == nil {
		phase("event_insert")
		_, e = tx.ExecContext(ctx, `INSERT INTO events(time,workflow_id,job_id,level,module,event,message) VALUES(?,?,?,?,?,?,?)`, now(), wf, j.ID, "INFO", kind, "queued", jobActionLabel(kind)+"：已加入队列")
	}
	if e == nil {
		phase("queue_group")
		e = a.registerOrganizeQueueTx(ctx, tx, j)
	}
	if e == nil {
		if kind == "organize_prepare" && a.organizeInbox != nil {
			a.organizeInbox.subjects.add(identity.ID)
		}
		// Registered now so a waiter wakes immediately after commit; the claim
		// confirms against the row, so an aborted transaction is harmless.
		a.indexEnqueue(j)
	}
	return j, e
}

// enqueueBehindSubject admits one follow-up for an object that is already
// running. A manual action uses it after checking that no follow-up is queued,
// so an explicit click is not lost to a long automatic pass.
func (a *App) enqueueBehindSubject(ctx context.Context, kind string, payload any, wf string) (Job, error) {
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return Job{}, e
	}
	defer tx.Rollback()
	j, e := a.enqueueAcceptedTxMode(ctx, tx, kind, payload, wf, nil, true)
	if e != nil {
		return Job{}, e
	}
	if e = tx.Commit(); e != nil {
		return Job{}, e
	}
	a.wakeQueuedJob(j.Kind)
	return j, nil
}

func (a *App) enqueue(ctx context.Context, kind string, payload any, wf string) (Job, error) {
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return Job{}, e
	}
	defer tx.Rollback()
	j, e := a.enqueueTx(ctx, tx, kind, payload, wf)
	if e != nil {
		return Job{}, e
	}
	if e = tx.Commit(); e != nil {
		return Job{}, e
	}
	a.wakeQueuedJob(j.Kind)
	return j, nil
}

// Signal after commit so an idle worker can see the new row when it wakes.
// Real import work also clears any admission backoff; the queue poller uses
// signalImportWake directly so its periodic tick cannot do that.
func (a *App) wakeQueuedJob(kind string) {
	if kind == "import" {
		a.wakeImportQueuedWork()
		return
	}
	wake := a.jobWake
	if kind == "subscription" {
		wake = a.subscriptionWake
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// wakeAllQueues releases workers that may discover queued rows only through
// the database, such as paused rows re-queued on resume. It also asks the next
// authoritative claim to re-read queued/running rows: the caller may have
// moved rows into queued through Store.DB (legacy resume) without touching the
// index, and data_version cannot see this process's own commits.
func (a *App) wakeAllQueues() {
	// Atomic, not ix.mu: setControl calls this while holding controlMu, and
	// indexDue locks ix.mu before asking paused() (controlMu). A mutex here
	// would invert that order and deadlock resume against a claim.
	a.index().reconcile.Store(true)
	a.wakeAllLaneChannels()
}

// wakeAllLaneChannels releases every sleeping worker without scheduling an
// index reconciliation. Callers use it after they refreshed the index already.
// A real state/work change also clears any import admission backoff.
func (a *App) wakeAllLaneChannels() {
	a.clearImportAdmissionBackoff()
	for _, target := range []struct {
		wake  chan struct{}
		count int
	}{
		{a.jobWake, generalWakeWorkers},
		{a.importWake, importWorkerCount},
		{a.subscriptionWake, subscriptionWorkerCount},
	} {
		for i := 0; i < target.count; i++ {
			select {
			case target.wake <- struct{}{}:
			default:
			}
		}
	}
}

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	j, e := scanJobRow(row)
	if e == nil {
		readJobTrace(&j)
	}
	return j, e
}

func scanJobRow(row interface{ Scan(...any) error }, extra ...any) (Job, error) {
	var j Job
	columns := []any{&j.ID, &j.WorkflowID, &j.Kind, &j.State, &j.Payload, &j.Attempt, &j.Generation, &j.RunAt, &j.ErrorCode, &j.ErrorMessage, &j.CreatedAt, &j.UpdatedAt}
	e := row.Scan(append(columns, extra...)...)
	return j, e
}

func readJobTrace(j *Job) {
	var v struct {
		Parent  string `json:"_parent_job_id"`
		Request string `json:"_request_id"`
	}
	if json.Unmarshal(j.Payload, &v) == nil {
		j.ParentJobID, j.RequestID = v.Parent, v.Request
	}
}

const jobColumns = `id,workflow_id,kind,state,payload,attempt,generation,run_at,error_code,error_message,created_at,updated_at`

func privateOrdinarySearchDownloadJob(j Job) bool {
	var payload struct {
		Parent json.RawMessage `json:"_ordinary_search_attempt"`
	}
	return j.Kind == "download" && json.Unmarshal(j.Payload, &payload) == nil &&
		len(payload.Parent) != 0 && string(payload.Parent) != "null" && string(payload.Parent) != `""`
}

func (a *App) jobs(ctx context.Context, limit int) ([]Job, error) {
	return a.queryJobs(ctx, `SELECT `+jobColumns+` FROM jobs ORDER BY created_at DESC LIMIT ?`, limit)
}

func (a *App) queryJobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, e := a.Store.reader().QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

const (
	importWorkerCount       = 2
	localWorkerCount        = 2
	externalWorkerCount     = 1
	subscriptionWorkerCount = 2
	generalWakeWorkers      = localWorkerCount + externalWorkerCount
)

type jobLane uint8

const (
	allJobs jobLane = iota
	generalJobs
	subscriptionJobs
	importJobs
	localJobs
	externalJobs
)

// Kinds whose work is dominated by remote HTTP/site waiting. They get their own
// worker so a slow site refresh cannot occupy both general slots.
const externalJobKindsSQL = `('site_refresh','site_cookiecloud_sync')`
const localQueueKindsSQL = `('subscription','import','lark_download','subscription_download','site_refresh','site_cookiecloud_sync')`

func externalJobKind(kind string) bool {
	switch kind {
	case "site_refresh", "site_cookiecloud_sync":
		return true
	}
	return false
}

func (a *App) claim(ctx context.Context) (Job, error) {
	return a.claimJob(ctx, allJobs)
}

// claimImportJobFromIndex keeps the import lane on the same trust rules as
// the other lanes. Import admission still runs in SQL because only it knows
// the path/slot conflicts and the created_at order, but the table is queried
// only when the trusted index already holds a due import. With no due import
// in a trusted, unchanged index the lane is idle without a table scan.
func (a *App) claimImportJobFromIndex(ctx context.Context) (Job, error) {
	if a.paused() {
		return Job{}, sql.ErrNoRows
	}
	if a.jobIndexTrusted() {
		if jobs := a.indexDue(importJobs, time.Now(), 1); len(jobs) > 0 {
			return a.claimImportJobTracked(ctx)
		}
	}
	if !a.jobIndexAuthoritative(ctx) {
		// The index was never loaded or could not be verified: keep the old
		// unconditional SQL admission rather than idling on a stale index.
		return a.claimImportJobTracked(ctx)
	}
	// Verification may have admitted rows written by another connection. Check
	// the heap again before declaring the lane idle.
	if jobs := a.indexDue(importJobs, time.Now(), 1); len(jobs) > 0 {
		return a.claimImportJobTracked(ctx)
	}
	return Job{}, sql.ErrNoRows
}

// claimImportJobTracked runs SQL import admission and mirrors the claimed row
// into the index. claimImportJob itself only updates the table, so without
// this the import heap would keep treating the now-running job as queued and
// wake the lane every second for the whole import.
func (a *App) claimImportJobTracked(ctx context.Context) (Job, error) {
	job, blocked, err := a.claimImportJobAdmission(ctx)
	if err == nil {
		a.clearImportAdmissionBackoff()
		a.indexRefresh(job)
		return job, nil
	}
	if errors.Is(err, sql.ErrNoRows) && !blocked {
		// SQL is authoritative for queued imports. A due heap entry for a row
		// cancelled/failed without an index update would otherwise wake this
		// lane every poll forever because admission has nothing to claim.
		a.pruneStaleImportIndex(ctx)
	}
	return job, err
}

func (a *App) claimJob(ctx context.Context, lane jobLane) (Job, error) {
	if lane == importJobs {
		return a.claimImportJobFromIndex(ctx)
	}
	// Dispatch reads the in-memory index; the row is only confirmed, never
	// searched. That removes the per-tick claim query entirely.
	if j, err := a.claimFromIndex(ctx, lane); err == nil {
		return j, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Job{}, err
	}
	// The index may be missing rows written by another connection. The
	// data_version probe is the only table access on this idle path, and it
	// refreshes the index additively when it has changed.
	if a.jobIndexAuthoritative(ctx) {
		// A refresh may just have admitted rows; make one more in-memory
		// attempt before declaring the lane empty. No claim query follows: a
		// trusted, verified index is authoritative, so an empty index means
		// the table has no runnable row for this lane either.
		if j, err := a.claimFromIndex(ctx, lane); err == nil {
			return j, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Job{}, err
		}
		return Job{}, sql.ErrNoRows
	}
	// Fallback: the index was never loaded or the probe failed, so it could be
	// empty because loading failed or because a row was written by another
	// path. One table lookup re-admits whatever it finds, so a damaged index
	// degrades to the old behaviour instead of a queue that silently stops
	// moving. In-process writes that bypass enqueueTx are the one case the
	// trusted path cannot see; they must go through enqueue/indexEnqueue.
	j, err := a.claimJobByQuery(ctx, lane)
	if err == nil {
		a.indexRefresh(j)
	}
	return j, err
}

// queueLaneIndexHint makes the planner use the small partial index for the
// lane instead of the broad state index, which still contains queued work for
// every other lane. Without the hint a busy import batch made subscription and
// local workers scan thousands of unrelated queued rows on every wakeup.
func queueLaneIndexHint(lane jobLane) string {
	switch lane {
	case localJobs:
		return " INDEXED BY jobs_local_queued"
	case subscriptionJobs:
		return " INDEXED BY jobs_subscription_queued"
	case externalJobs:
		return " INDEXED BY jobs_external_queued"
	case importJobs:
		return " INDEXED BY jobs_import_queued_due"
	}
	return ""
}

func queueClaimIndexHint(lane jobLane) string {
	if lane == importJobs {
		return " INDEXED BY jobs_import_queued"
	}
	return queueLaneIndexHint(lane)
}

func (a *App) claimJobByQuery(ctx context.Context, lane jobLane) (Job, error) {
	if lane == importJobs {
		return a.claimImportJobTracked(ctx)
	}
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return Job{}, e
	}
	defer tx.Rollback()
	// One pending state. Delayed work waits in "queued" behind run_at instead of
	// a separate "retry_wait", and a paused automation simply stops claiming
	// instead of parking rows in "waiting_paused".
	due := `SELECT ` + jobColumns + ` FROM jobs` + queueClaimIndexHint(lane) + ` WHERE state='queued'
		AND (kind!='download' OR COALESCE(json_extract(payload,'$._ordinary_search_attempt'),'')='')
		AND run_at<=?
		AND (kind='asset_check' OR ?)`
	claimAt := time.Now()
	runnable := 0
	if !a.paused() {
		runnable = 1
	}
	laneFilter := ` AND kind NOT IN ('lark_download','subscription_download')`
	switch lane {
	case subscriptionJobs:
		laneFilter = ` AND kind='subscription'`
	case generalJobs:
		laneFilter = ` AND kind NOT IN ('subscription','import','lark_download','subscription_download')`
	case localJobs:
		laneFilter = ` AND kind NOT IN ` + localQueueKindsSQL
	case externalJobs:
		laneFilter = ` AND kind IN ` + externalJobKindsSQL
	}
	find := func(filter string) (Job, error) {
		return scanJob(tx.QueryRowContext(ctx, due+laneFilter+filter+` ORDER BY run_at,created_at LIMIT 1`, claimAt.Unix(), runnable))
	}
	var j Job
	j, e = find("")
	if e == nil && (lane == generalJobs || lane == localJobs) {
		// Subscription downloads keep the existing file safety checks, but
		// can submit ahead of bulk organizing. Preserve FIFO for other work.
		// Look up the intent so jobs already queued by older builds also qualify.
		switch j.Kind {
		case "organize_prepare", "organize_file", "reorganize_cleanup", "quality_cleanup", "scrape", "fnos_sync":
			download, err := find(` AND kind='download' AND EXISTS (
				SELECT 1 FROM downloadhistory AS intent WHERE intent.record_kind='intent'
				AND intent.uid=json_extract(jobs.payload,'$.id')
				AND COALESCE(json_extract(intent.payload,'$.subscription_id'),'')!='')`)
			if err == nil {
				j = download
			} else if !errors.Is(err, sql.ErrNoRows) {
				return Job{}, err
			}
		}
	}
	if e != nil {
		return Job{}, e
	}
	j.State = "running"
	j.Attempt++
	j.Generation++
	j.UpdatedAt = now()
	_, e = tx.ExecContext(ctx, `UPDATE jobs SET state=?,attempt=?,generation=?,updated_at=? WHERE id=?`, j.State, j.Attempt, j.Generation, j.UpdatedAt, j.ID)
	if e != nil {
		return Job{}, e
	}
	return j, tx.Commit()
}
func (a *App) worker(ctx context.Context) {
	a.jobWorker(ctx, allJobs)
}

// jobWorker claims until the queue is empty, then waits for the queue watcher
// or the slow database sweep. The index is authoritative for in-process
// enqueues, so waking a worker never requires a table scan.
func (a *App) jobWorker(ctx context.Context, lane jobLane) {
	wake := (<-chan struct{})(a.jobWake)
	if lane == importJobs {
		wake = a.importWake
	} else if lane == subscriptionJobs {
		wake = a.subscriptionWake
	}
	for {
		if ctx.Err() != nil {
			return
		}
		j, e := a.claimJob(ctx, lane)
		if e == nil {
			a.runClaimedJob(ctx, j)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		wait := jobDatabaseSweepInterval
		if a.jobIndexTrusted() {
			// A trusted index only misses foreign writes, and queuePoller
			// probes those every jobIndexVerifyInterval and wakes every lane.
			// This per-worker sweep is just a last-resort safety net.
			wait = jobIndexTrustedSweepInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-wake:
			timer.Stop()
		}
	}
}

// queuePoller is the only idle poll. It examines the in-memory index every
// second, so due work wakes a lane without seven workers querying SQLite. A
// per-worker database sweep remains the fallback for rows written outside
// enqueueTx when the index is not trusted.
//
// The data_version probe runs on its own ticker in its own goroutine because
// it shares the single writer connection with every job: a long write
// transaction must never delay the per-second in-memory wake scan.
func (a *App) queuePoller(ctx context.Context) {
	a.queuePollerWith(ctx, queuePollInterval, jobIndexVerifyInterval)
}

func (a *App) queuePollerWith(ctx context.Context, pollEvery, verifyEvery time.Duration) {
	go a.jobIndexTrustPoller(ctx, verifyEvery)
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.wakeDueIndexedJobs(time.Now())
		}
	}
}

// jobIndexTrustPoller is the single process-wide data_version probe. Each
// probe is bounded by jobIndexProbeTimeout so a writer transaction holding
// Store.DB only delays this goroutine; the wake scan keeps running and claims
// fall back to SQL while the index cannot be verified.
func (a *App) jobIndexTrustPoller(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probeCtx, cancel := context.WithTimeout(ctx, jobIndexProbeTimeout)
			a.verifyJobIndex(probeCtx)
			cancel()
		}
	}
}

func (a *App) wakeDueIndexedJobs(at time.Time) {
	// Every lane reads its own ready heap, so the import due check is a heap
	// top probe rather than a scan of all indexed entries.
	for _, lane := range []jobLane{localJobs, externalJobs, subscriptionJobs, importJobs} {
		if lane == importJobs {
			// Blocked admission stays asleep until the bounded backoff expires
			// or new work becomes due; the poller never clears the backoff.
			if a.importBackoffHolds(at) {
				continue
			}
			if jobs := a.indexDue(importJobs, at, 1); len(jobs) > 0 {
				a.signalImportWake()
			}
			continue
		}
		if jobs := a.indexDue(lane, at, 1); len(jobs) > 0 {
			a.wakeQueuedJob(jobs[0].Kind)
		}
	}
}

const (
	// Workers keep the short sweep when the index is not trusted: only the
	// table fallback can find missing rows then.
	jobDatabaseSweepInterval = 30 * time.Second
	// A trusted index is refreshed by queuePoller's probe, so the per-worker
	// sweep is only a last-resort safety net.
	jobIndexTrustedSweepInterval = 5 * time.Minute
	queuePollInterval            = time.Second
	// jobIndexVerifyInterval bounds how long a commit from another connection
	// can stay invisible to idle workers.
	jobIndexVerifyInterval = 30 * time.Second
	// jobIndexProbeTimeout bounds one data_version probe on the single writer
	// connection; a timeout leaves trust unchanged and claims fall back to SQL.
	jobIndexProbeTimeout = 2 * time.Second
	// next_check is minute-level; a 30-second tick still catches every due
	// subscription within one interval and halves the subscribe read/parse.
	subscriptionSchedulerInterval = 30 * time.Second
)

// jobExecutionTimeout bounds accidental hangs without putting a short limit on
// legitimate large media operations. Cancellation from the API still cancels
// the same context immediately.
func jobExecutionTimeout(kind string) time.Duration {
	switch kind {
	case "site_refresh", "site_cookiecloud_sync", "subscription_add", "subscription_stats", "subscription_completion_prepare", "subscription_completion":
		return 30 * time.Minute
	case "download", "native_download", "download_file_deleted", "scrape", "fnos_sync", "library_scan", "asset_check", "directory_check":
		return 2 * time.Hour
	case "import", "organize_prepare", "organize_file", "reorganize_cleanup", "quality_cleanup":
		return 24 * time.Hour
	default:
		return 6 * time.Hour
	}
}

func (a *App) runClaimedJob(ctx context.Context, j Job) {
	if j.Kind == "import" || j.Kind == "organize_file" {
		defer a.organizeLive.copies.Delete(j.ID)
		a.organizeLive.changed(j.ID)
		defer a.organizeLive.changed(j.ID)
	}
	if j.importRun != nil {
		defer j.importRun.release()
	}
	jobCtx, cancel := context.WithTimeout(ctx, jobExecutionTimeout(j.Kind))
	defer cancel()
	a.registerRunningJob(j.ID, cancel)
	defer a.unregisterRunningJob(j.ID)
	meta := a.jobLogMeta(jobCtx, j)
	jobCtx = withJobLogMeta(jobCtx, meta)
	a.eventResult(jobCtx, j, "INFO", j.Kind, "started", logResultStarted, "")
	e := a.safeRun(a.traceContext(jobCtx, j.WorkflowID, j.ID, j.RequestID), j)
	if ctx.Err() != nil {
		return
	}
	if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
		if e == nil || errors.Is(e, context.DeadlineExceeded) {
			e = bad("JOB_TIMEOUT", "任务执行超过允许时间，已停止")
		}
	}
	var currentState string
	var currentGeneration int
	stateErr := a.Store.DB.QueryRowContext(ctx, `SELECT state,generation FROM jobs WHERE id=?`, j.ID).Scan(&currentState, &currentGeneration)
	if stateErr != nil || currentState != "running" || currentGeneration != j.Generation {
		// The row moved while this execution ran: cancelled, retried, promoted
		// to another kind (organize_file -> queued import), or claimed by
		// another process. finishJob is skipped in that case, so reconcile the
		// index here; otherwise a promotion would never reach the ready heap.
		if stateErr == nil || errors.Is(stateErr, sql.ErrNoRows) {
			a.syncIndexAfterRowMoved(ctx, j.ID)
		}
		return
	}
	state, code, message := "succeeded", "", ""
	runAt := time.Now().Unix()
	if e != nil {
		message = a.clean(e.Error())
		state = "failed"
		code = "TASK_FAILED"
		var api *APIError
		if errors.As(e, &api) {
			code = api.Code
		}
		// Some cases ask for their own delay; everything else fails outright and
		// waits for the next scheduled cycle, which is what a periodic schedule
		// already provides. No attempt counter, no exponential backoff.
		if code == "DIRECTORY_HISTORY_DELETED" || code == "DIRECTORY_SOURCE_GONE" || code == "ORGANIZE_FILE_SKIPPED" {
			state = "cancelled"
		} else if code == "PLUGIN_REFRESH_PENDING" {
			state = "queued"
			runAt = time.Now().Add(2 * time.Second).Unix()
		} else if code == "DIRECTORY_DOWNLOAD_PENDING" {
			state = "queued"
			runAt = time.Now().Add(5 * time.Second).Unix()
		} else if code == "DOWNLOADER_DISABLED" {
			state = "queued"
			runAt = time.Now().Add(time.Minute).Unix()
		} else if code == "AUTOMATION_PAUSED" {
			state = "queued"
		}
	}
	changed, updateErr := a.finishJob(ctx, j, state, code, message, runAt)
	if updateErr != nil {
		a.log("ERROR", "jobs", "state_persist_failed", "任务状态无法保存，自动化已暂停，请检查配置盘", j.WorkflowID, j.ID)
		_ = a.setControl(ctx, true)
		return
	}
	if changed && state == "failed" {
		if j.Kind == "download" {
			if settled, settleErr := a.settleFailedDownloadIntent(ctx, j, message); settleErr != nil {
				a.log("ERROR", "downloads", "stale_download_settle_failed", "释放未提交下载任务的季集占用失败："+a.clean(settleErr.Error()), j.WorkflowID, j.ID)
			} else if settled {
				a.log("INFO", "downloads", "stale_download_settled", "下载任务未提交下载器，已释放季集占用", j.WorkflowID, j.ID)
			}
		}
		a.notifyFailed(ctx, j, message)
	}
	if changed {
		level, event, result, detail := jobCompletionFields(j, state, code, message)
		description := composeLogMessage(meta.Action, meta.Target, result, detail)
		a.writeLog(a.logEntry(level, j.Kind, event, description, meta.Action, meta.Target, result, detail, j.WorkflowID, j.ID, nil))
	}
}

func (a *App) safeRun(ctx context.Context, j Job) (err error) {
	defer func() {
		if recover() != nil {
			err = bad("INTERNAL_TASK_ERROR", "任务出现内部错误，已保留状态供重试")
			a.writeLog(map[string]any{"id": id("log_"), "time": now(), "level": "ERROR", "module": "jobs", "event": "panic_recovered", "message": err.Error(), "stack": a.clean(string(debug.Stack())), "workflow_id": j.WorkflowID, "job_id": j.ID, "error_code": "INTERNAL_TASK_ERROR"})
		}
	}()
	var p struct {
		ID       string   `json:"id"`
		Revision int      `json:"revision"`
		RootID   string   `json:"root_id"`
		FileIDs  []string `json:"file_ids"`
	}
	if e := json.Unmarshal(j.Payload, &p); e != nil {
		return bad("INVALID_JOB", "任务参数无效")
	}
	switch j.Kind {
	case "lark_message":
		return bad("PLUGIN_ADAPTER_UNAVAILABLE", "历史插件消息任务尚未适配新的标准模块")
	case "site_refresh":
		return a.runSiteRefresh(ctx, j)
	case "site_cookiecloud_sync":
		return a.runCookieCloudSync(ctx, j)
	case "download_file_deleted":
		return a.runDownloadFileDeleted(ctx, j, p.ID)
	case "native_download":
		return a.runNativeDownload(ctx, j, p.ID)
	case "download":
		return a.runDownload(ctx, j, p.ID)
	case "import":
		return a.runImport(ctx, j, p.ID, p.FileIDs)
	case "organize_prepare":
		return a.runOrganizePreparation(ctx, j)
	case "organize_file":
		return a.runOrganizeFile(ctx, j)
	case "quality_cleanup":
		return a.runQualityCleanup(ctx, j, p.ID)
	case "reorganize_cleanup":
		return a.runReorganizeCleanup(ctx, j, p.ID)
	case "scrape":
		return a.runScrape(ctx, j, p.ID)
	case "fnos_sync":
		return a.runFNOSSync(ctx, j, p.ID)
	case "subscription_add":
		return a.runUISubscriptionAdd(ctx, j, p.ID)
	case "subscription_acquisition_receipt":
		return a.runAcquisitionReceipt(ctx, j, p.ID)
	case "subscription_stats":
		return a.runSubscriptionStats(ctx, j, p.ID)
	case "subscription_completion_prepare":
		return a.prepareSubscriptionCompletion(ctx, j, p.ID, p.Revision)
	case "subscription_completion":
		return a.runSubscriptionCompletion(ctx, j, p.ID)
	case "subscription":
		return a.checkSubscription(ctx, j, p.ID, p.Revision)
	case "directory_check":
		return a.runDirectoryCheck(ctx, p.ID)
	case "library_scan":
		return a.scanLibrary(ctx, j, p.RootID)
	case "asset_check":
		return a.checkAsset(ctx, p.ID)
	}
	return bad("INVALID_JOB", "未知任务类型")
}
func (a *App) jobCancelled(ctx context.Context, j Job) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if a.paused() {
		return &APIError{"AUTOMATION_PAUSED", "自动化已暂停，将在恢复后继续", 409}
	}
	var state string
	var gen int
	e := a.Store.DB.QueryRowContext(ctx, `SELECT state,generation FROM jobs WHERE id=?`, j.ID).Scan(&state, &gen)
	if e != nil {
		return e
	}
	if state != "running" || gen != j.Generation {
		return bad("JOB_CANCELLED", "任务已取消")
	}
	return nil
}

func organizeJobState(j Job) map[string]string {
	return map[string]string{"id": j.ID, "kind": j.Kind, "state": j.State, "error_code": j.ErrorCode, "error_message": j.ErrorMessage}
}

func (a *App) jobAPI(w http.ResponseWriter, r *http.Request, p string) (any, error) {
	parts := strings.Split(p, "/")
	if len(parts) == 2 && parts[1] == "cancel" && r.Method == http.MethodPost {
		defer a.organizeLive.changed(parts[0])
	}
	if len(parts) > 2 || parts[0] == "" {
		return nil, bad("INVALID_JOB", "任务ID无效")
	}
	ctx := r.Context()
	if len(parts) == 2 && r.Method == http.MethodPost {
		var changed bool
		var err error
		switch parts[1] {
		case "cancel":
			changed, err = a.cancelPendingOrganizeJob(ctx, parts[0])
		case "retry":
			changed, err = a.retryPendingOrganizeJob(ctx, parts[0])
		}
		if err != nil || changed {
			return map[string]bool{"accepted": changed}, err
		}
	}
	// In that order, a handoff cannot leave the job missing from both reads.
	pending, err := a.pendingOrganizeJob(ctx, parts[0])
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	j, e := scanJob(a.Store.reader().QueryRowContext(r.Context(), `SELECT `+jobColumns+` FROM jobs WHERE id=?`, parts[0]))
	if errors.Is(e, sql.ErrNoRows) && pending.ID != "" {
		if len(parts) == 1 && r.Method == http.MethodGet {
			if r.URL.Query().Get("view") == "organize" {
				return map[string]any{"job": organizeJobState(pending)}, nil
			}
			settings := a.settingsSnapshot()
			view, err := summarizeJob(pending, jobSummaryInput{}, *settings, settingsRedactions(*settings))
			if err != nil {
				return nil, err
			}
			return map[string]any{"job": view, "events": []Event{}, "decisions": []json.RawMessage{}}, nil
		}
		if len(parts) == 2 && r.Method == http.MethodPost && parts[1] == "cancel" && pending.State == "cancelled" {
			return nil, bad("JOB_TERMINAL", "该任务已结束")
		}
		if len(parts) == 2 && r.Method == http.MethodPost && parts[1] == "retry" && pending.State == "queued" {
			return nil, bad("JOB_NOT_RETRYABLE", "只能重试失败、取消或待核对的任务")
		}
	}
	if e != nil {
		return nil, e
	}
	if len(parts) == 1 && r.Method == "GET" {
		if r.URL.Query().Get("view") == "organize" {
			result := map[string]any{"job": organizeJobState(j)}
			return a.organizeJobResult(r.Context(), j, result)
		}

		rows, e := a.Store.reader().QueryContext(r.Context(), `SELECT seq,time,workflow_id,job_id,level,module,event,message FROM events WHERE job_id=? ORDER BY seq LIMIT 1000`, j.ID)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		events := []Event{}
		for rows.Next() {
			var v Event
			if e = rows.Scan(&v.Seq, &v.Time, &v.WorkflowID, &v.JobID, &v.Level, &v.Module, &v.Event, &v.Message); e != nil {
				return nil, e
			}
			events = append(events, v)
		}
		rowErr := rows.Err()
		rows.Close()
		if rowErr != nil {
			return nil, rowErr
		}
		decisions := []json.RawMessage{}
		view, e := a.jobView(r.Context(), j)
		if e != nil {
			return nil, e
		}
		result := map[string]any{"job": view, "events": events, "decisions": decisions}
		return a.organizeJobResult(r.Context(), j, result)
	}
	if len(parts) == 2 && r.Method == "POST" {
		action := parts[1]
		var result sql.Result
		switch parts[1] {
		case "retry":
			if privateOrdinarySearchDownloadJob(j) {
				return nil, bad("JOB_NOT_RETRYABLE", "该下载任务仅由原订阅搜索处理")
			}
			if j.State != "failed" && j.State != "cancelled" && j.State != "needs_review" {
				return nil, bad("JOB_NOT_RETRYABLE", "只能重试失败、取消或待核对的任务")
			}
			result, e = a.retryOriginalScrapeJob(r.Context(), j)
		case "cancel":
			if j.State == "succeeded" || j.State == "cancelled" || j.State == "failed" {
				return nil, bad("JOB_TERMINAL", "该任务已结束")
			}
			result, e = a.Store.DB.ExecContext(r.Context(), `UPDATE jobs SET state='cancelled',generation=generation+1,updated_at=? WHERE id=? AND generation=? AND state=?`, now(), j.ID, j.Generation, j.State)
		default:
			return nil, bad("INVALID_ACTION", "未知任务操作")
		}
		if e != nil {
			return nil, e
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return nil, bad("JOB_CHANGED", "任务状态已变化，请刷新后操作")
		}
		if action == "cancel" {
			a.cancelRunningJob(j.ID)
			a.indexRemove(j.ID)
		} else {
			a.syncIndexFromRow(r.Context(), j.ID)
			a.wakeQueuedJob(j.Kind)
		}
		if (j.Kind == "import" || j.Kind == "organize_file" || j.Kind == "reorganize_cleanup" || j.Kind == "quality_cleanup") && parts[1] == "cancel" {
			if e = a.closeOriginalScrapeBatch(r.Context(), originalScrapeBatchID(j), false); e != nil {
				return nil, e
			}
		}
		description := "已重新加入队列"
		if parts[1] == "cancel" {
			description = "已取消"
		}
		a.event(r.Context(), j, "INFO", "jobs", parts[1], jobActionLabel(j.Kind)+"："+description)
		return map[string]bool{"accepted": true}, nil
	}
	return nil, &APIError{"NOT_FOUND", "接口不存在", 404}
}
func (a *App) scheduler(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	lastPoll := time.Time{}
	lastMaterialCleanup := time.Time{}
	lastMonitorReconcile := time.Time{}
	lastPeriodicSchedule := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if time.Since(lastMaterialCleanup) >= time.Hour {
			if e := a.cleanupMaterialOrphans(ctx); e != nil {
				a.log("WARN", "downloads", "material_cleanup_failed", "未确认的种子材料清理失败", "", "")
			}
			if e := cleanupDownloadPreviews(ctx, a.Store.DB, time.Now()); e != nil {
				a.log("WARN", "downloads", "preview_cleanup_failed", "过期下载预览清理失败", "", "")
			}
			lastMaterialCleanup = time.Now()
		}
		if time.Since(lastPoll) >= 30*time.Second {
			if e := a.pollDownloads(ctx); e != nil {
				a.log("WARN", "downloads", "poll_failed", "轮询下载任务失败："+e.Error(), "", "")
			}
			if !a.paused() {
				// Downloader rules have no inotify feed and keep their 30-second
				// inventory cadence. Monitor rules are driven by directory events;
				// a full recursive reconciliation every 30 seconds was the largest
				// idle CPU consumer in the production profile.
				if e := a.pollDirectoryFilesFor(ctx, "downloader"); e != nil {
					a.log("WARN", "directories", "poll_failed", "轮询受监控目录失败："+e.Error(), "", "")
				}
			}
			lastPoll = time.Now()
		}
		if a.paused() {
			continue
		}
		if time.Since(lastMonitorReconcile) >= 5*time.Minute {
			if e := a.pollDirectoryFilesFor(ctx, "monitor"); e != nil {
				a.log("WARN", "directories", "poll_failed", "轮询受监控目录失败："+e.Error(), "", "")
			}
			lastMonitorReconcile = time.Now()
		}
		// Site refresh and CookieCloud clocks move in hours or minutes. Polling
		// them every 15 seconds only opened two unnecessary SQLite write
		// transactions per tick.
		if time.Since(lastPeriodicSchedule) >= 5*time.Minute {
			if err := a.scheduleSiteDataRefresh(ctx, time.Now()); err != nil {
				a.log("ERROR", "site", "refresh_schedule_failed", "站点数据刷新调度失败，已保留原调度状态", "", "")
			}
			if err := a.scheduleCookieCloudSync(ctx, time.Now()); err != nil {
				a.log("ERROR", "site", "cookiecloud_schedule_failed", "CookieCloud 站点同步调度失败，已保留原调度状态", "", "")
			}
			lastPeriodicSchedule = time.Now()
		}
	}
}

func (a *App) subscriptionScheduler(ctx context.Context) {
	ticker := time.NewTicker(subscriptionSchedulerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.scheduleSubscriptions(ctx, time.Now())
	}
}

// scheduleSubscriptions runs one scheduler tick; the supplied clock also makes
// the exact due boundary testable without waiting for the background ticker.
func (a *App) scheduleSubscriptions(ctx context.Context, at time.Time) {
	if a.paused() {
		return
	}
	due, err := a.dueSubscriptionChecks(ctx, at)
	if err != nil {
		return
	}
	for _, check := range due {
		_, _ = a.enqueue(ctx, "subscription", check, id("wf_"))
	}
}

type subscriptionPollJob struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
}

func (a *App) dueSubscriptionChecks(ctx context.Context, at time.Time) ([]subscriptionPollJob, error) {
	// One read snapshot covers the materialized clock and the candidate
	// payload validation, so a concurrent edit cannot make a row due under one
	// payload and queue another.
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// subscription_clock is maintained by triggers on subscribe and rebuilt on
	// open. The covering index returns the newest 500 rows in the same order as
	// the old full-payload query without decoding subscription bodies.
	rows, err := tx.QueryContext(ctx, `SELECT uid,clock FROM subscription_clock ORDER BY updated_at DESC,uid LIMIT 500`)
	if err != nil {
		return nil, err
	}
	type candidate struct{ uid string }
	var candidates []candidate
	for rows.Next() {
		var uid, clockJSON string
		if err = rows.Scan(&uid, &clockJSON); err != nil {
			rows.Close()
			return nil, err
		}
		var clock struct {
			State      string `json:"state"`
			NextCheck  string `json:"next_check"`
			LastReason string `json:"last_reason"`
			Schedule   struct {
				Mode string `json:"mode"`
			} `json:"schedule"`
		}
		if json.Unmarshal([]byte(clockJSON), &clock) != nil || clock.State != "active" || clock.Schedule.Mode == "manual" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, clock.NextCheck)
		// Earlier versions could store a delay caused by the retired daily
		// site budget. Let that check run and calculate its normal schedule.
		oldBudgetDelay := clock.LastReason == "站点调用预算不足，已按最早恢复时间延期检查" ||
			strings.HasSuffix(clock.LastReason, "；部分站点预算不足，检查将按恢复时间延期")
		if !oldBudgetDelay && err == nil && t.After(at) {
			continue
		}
		candidates = append(candidates, candidate{uid: uid})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// Preserve the full record validation for candidates. A malformed episode
	// map, for example, must not result in a queued check. Usually only a few
	// subscriptions are due in one tick.
	uids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		uids = append(uids, c.uid)
	}
	rawIDs, _ := json.Marshal(uids)
	payloadRows, err := tx.QueryContext(ctx, `SELECT uid,payload FROM subscribe WHERE record_kind='subscription' AND uid IN (SELECT value FROM json_each(?))`, string(rawIDs))
	if err != nil {
		return nil, err
	}
	payloads := make(map[string][]byte, len(candidates))
	for payloadRows.Next() {
		var uid string
		var payload []byte
		if err = payloadRows.Scan(&uid, &payload); err != nil {
			payloadRows.Close()
			return nil, err
		}
		payloads[uid] = payload
	}
	err = payloadRows.Err()
	payloadRows.Close()
	if err != nil {
		return nil, err
	}
	var due []subscriptionPollJob
	for _, c := range candidates {
		// The full record is authoritative for the queued identity and revision,
		// exactly as the previous full-payload decode was.
		var s Subscription
		if json.Unmarshal(payloads[c.uid], &s) == nil {
			due = append(due, subscriptionPollJob{ID: s.ID, Revision: s.Revision})
		}
	}
	return due, nil
}

func jobErr(code string, e error) error { return bad(code, fmt.Sprint(e)) }
