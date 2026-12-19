package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"light-media/internal/catalog"
)

type transferHistoryItem struct {
	mpRecord             bool `json:"-"`
	deleteFiles          *historyStoredFileSelection
	ID                   string        `json:"id"`
	FileID               string        `json:"file_id"`
	ResourceSource       string        `json:"-"`
	ExecutionKey         string        `json:"-"`
	PlanID               string        `json:"plan_id"`
	WorkflowID           string        `json:"workflow_id"`
	JobID                string        `json:"job_id"`
	JobState             string        `json:"job_state"`
	Media                catalog.Media `json:"media"`
	Category             string        `json:"category,omitempty"`
	EpisodeGroup         string        `json:"episode_group,omitempty"`
	Season               int           `json:"season"`
	Episodes             []int         `json:"episodes"`
	Part                 string        `json:"part,omitempty"`
	Source               string        `json:"source"`
	Target               string        `json:"target"`
	Mode                 string        `json:"mode"`
	Size                 int64         `json:"size"`
	Status               string        `json:"status"`
	FileStatus           string        `json:"file_status"`
	Error                string        `json:"error"`
	CreatedAt            string        `json:"created_at"`
	UpdatedAt            string        `json:"updated_at"`
	CanRetry             bool          `json:"can_retry"`
	CanRecognize         bool          `json:"can_recognize"`
	CapabilitiesDeferred bool          `json:"capabilities_deferred,omitempty"`
}

// MP reuses the destination only after a successful move. All history entry
// points must resolve the same source, including capability checks and queues.
func (item transferHistoryItem) organizeSource() string {
	if item.Status == "success" && item.Mode == "move" && item.Target != "" {
		return item.Target
	}
	return item.Source
}

func (item transferHistoryItem) executionFileID() string {
	if item.FileID != "" {
		return item.FileID
	}
	return item.ID
}

func (a *App) transferHistoryAPI(r *http.Request, p string) (any, error) {
	parts := strings.Split(p, "/")
	if p == "transfers/queue" && r.Method == "GET" {
		return a.organizeQueue(r.Context())
	}
	if len(parts) == 4 && parts[0] == "transfers" && parts[1] == "queue" && parts[3] == "cancel" && r.Method == "POST" {
		return a.cancelOrganizeQueueFile(r.Context(), parts[2])
	}
	if len(parts) == 1 && p == "transfers" && r.Method == "GET" {
		return a.transferHistory(r.Context(), r)
	}
	if len(parts) >= 2 && parts[0] == "transfers" {
		if len(parts) == 2 && r.Method == http.MethodDelete {
			item, err := a.transferHistoryDeleteSelection(r.Context(), parts[1])
			if err != nil {
				return nil, err
			}
			var in historyDeleteRequest
			if err := decodeBody(nil, r, &in); err != nil {
				return nil, err
			}
			return a.deleteTransferHistory(r.Context(), item, in)
		}
		if len(parts) == 2 && r.Method == "GET" {
			item, e := a.transferHistoryResolveID(r.Context(), parts[1])
			if e != nil {
				return nil, e
			}
			if r.URL.Query().Get("capabilities") == "checked" {
				a.transferHistoryCapabilities(r.Context(), &item)
			} else {
				item.CanRetry, item.CanRecognize, item.CapabilitiesDeferred = false, false, true
			}
			return item, nil
		}
		item, e := a.transferHistoryItem(r.Context(), parts[1])
		if e != nil {
			return nil, e
		}
		if len(parts) == 3 && parts[2] == "retry" && r.Method == "POST" {
			var in struct {
				Confirm bool `json:"confirm"`
			}
			if e = decodeBody(nil, r, &in); e != nil {
				return nil, e
			}
			if !in.Confirm {
				return nil, bad("CONFIRM_REQUIRED", "请确认重试所选整理记录")
			}
			if !item.CanRetry {
				return nil, bad("TRANSFER_RETRY_UNAVAILABLE", "该记录无法直接重试，请重新识别并预览")
			}
			var plan ImportPlan
			if e = a.Store.Get(r.Context(), "import_plan", item.PlanID, &plan); e != nil {
				return nil, e
			}
			_, _, _, e := a.historyPlannedFile(r.Context(), plan, item)
			if e != nil {
				return nil, e
			}
			return a.retryOriginalTransferHistory(r.Context(), item, plan)
		}
	}
	return nil, &APIError{"NOT_FOUND", "接口不存在", 404}
}
func (a *App) transferHistory(ctx context.Context, r *http.Request) (any, error) {
	phase := a.performanceStages(ctx, "history_list", "read_snapshot")
	defer phase("")
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("page_size"))
	if page < 1 {
		page = 1
	}
	if page > 100000 {
		page = 100000
	}
	if size < 1 || size > 1000 {
		size = 50
	}
	status := q.Get("status")
	if status != "" && status != "success" && status != "failed" && status != "pending" {
		return nil, bad("INVALID_HISTORY_STATUS", "整理状态筛选无效")
	}
	query := q.Get("q")
	if query == "成功" {
		status = "success"
		query = ""
	}
	if query == "失败" {
		status = "failed"
		query = ""
	}
	if len(query) > 256 {
		return nil, bad("INVALID_QUERY", "搜索内容过长")
	}
	pattern := historySearchPattern(query)
	if status == "pending" {
		return map[string]any{"items": []transferHistoryItem{}, "total": 0, "page": page, "page_size": size}, nil
	}
	if status != "pending" {
		mpItems, mpTotal, mpErr := a.transferHistoryMPFiltered(ctx, page, size, status, query, pattern)
		if mpErr != nil {
			return nil, mpErr
		}
		if q.Get("capabilities") == "checked" {
			for i := range mpItems {
				a.transferHistoryCapabilities(ctx, &mpItems[i])
			}
		} else {
			for i := range mpItems {
				mpItems[i].CanRetry, mpItems[i].CanRecognize, mpItems[i].CapabilitiesDeferred = false, false, true
			}
		}
		return map[string]any{"items": mpItems, "total": mpTotal, "page": page, "page_size": size}, nil
	}
	return map[string]any{"items": []transferHistoryItem{}, "total": 0, "page": page, "page_size": size}, nil
}

func (a *App) transferHistoryResolveID(ctx context.Context, id string) (transferHistoryItem, error) {
	item, found, err := a.transferHistoryMPByID(ctx, id)
	if err != nil {
		return transferHistoryItem{}, err
	}
	if found {
		return item, nil
	}
	item, err = a.scanTransferHistoryMP(a.Store.reader().QueryRowContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory WHERE `+transferHistoryFileIDExpr+`=? ORDER BY id DESC LIMIT 1`, id))
	return item, err
}

func (a *App) transferHistoryItem(ctx context.Context, id string) (transferHistoryItem, error) {
	item, err := a.transferHistoryResolveID(ctx, id)
	if err != nil {
		return transferHistoryItem{}, err
	}
	a.transferHistoryCapabilities(ctx, &item)
	return item, nil
}

type historyStoredFileSelection struct {
	source, target bool
}

// A numeric selection is the primary key from the history page. Only this
// operation needs the presence of both stored FileItems.
func (a *App) transferHistoryDeleteSelection(ctx context.Context, id string) (transferHistoryItem, error) {
	where := "id=?"
	if !isMPHistoryID(id) {
		where = transferHistoryFileIDExpr + "=? ORDER BY id DESC LIMIT 1"
	}
	var row transferHistoryMPRow
	var srcItem, dest []byte
	fields := append(row.scanFields(), &srcItem, &dest)
	if err := a.Store.reader().QueryRowContext(ctx, `SELECT `+transferHistoryMPColumns+`,src_fileitem,dest_fileitem FROM transferhistory WHERE `+where, id).Scan(fields...); err != nil {
		return transferHistoryItem{}, err
	}
	item := row.item()
	targetPresent := historyHasFileItem(dest)
	// MoviePilot migration kept the physical destination in dest but lost its
	// dest_fileitem JSON. Do not silently drop the user's delete-target choice
	// for those rows: the removal path verifies the frozen plan snapshot
	// against the current target before touching anything.
	if !targetPresent && item.JobID == "migrated" && item.Target != "" {
		targetPresent = true
	}
	item.deleteFiles = &historyStoredFileSelection{source: historyHasFileItem(srcItem), target: targetPresent}
	return item, nil
}

func historyHasFileItem(raw []byte) bool {
	// Treat malformed nonempty storage data as present: a missing binding
	// must fail closed, rather than quietly completing a requested deletion.
	return len(raw) > 0 && (!json.Valid(raw) || originalBaseJSONTruthy(raw))
}

func (a *App) finishHistoryRowDeletion(ctx context.Context, item transferHistoryItem, in historyDeleteRequest) error {
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Reorganizing the same source creates a new row. It must survive even if
	// that publication happened while storage was processing the old deletion.
	result, err := tx.ExecContext(ctx, `DELETE FROM transferhistory WHERE id=? AND src=?
AND COALESCE(`+transferHistoryFileIDExpr+`, '')=?`, item.ID, item.Source, item.FileID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return bad("HISTORY_CHANGED", "整理记录已更新，请刷新后重新确认删除")
	}
	stamp, err := directoryDeletedSourceStamp(ctx, tx, item)
	if err != nil {
		return err
	}
	if err = txPut(ctx, tx, "transfer_history_hidden", item.ID, map[string]any{
		"source": item.Source, "source_snapshot": stamp,
		"at": now(), "plan_id": item.PlanID, "delete_source": in.DeleteSource, "delete_target": in.DeleteTarget,
		"file_id": item.executionFileID(), "execution_key": item.ExecutionKey,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// Both stable history IDs and execution aliases appear in attempts. Resolve
// their sources together, then hydrate only the current visible selections.
func (a *App) transferHistoryItemsForOrganize(ctx context.Context, ids []string) ([]transferHistoryItem, error) {
	items, err := a.transferHistorySelections(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.ID == "" {
			return nil, sql.ErrNoRows
		}
	}
	return items, nil
}

// Preserve the requested positions so a stale selection cannot suppress its peers.
func (a *App) transferHistorySelections(ctx context.Context, ids []string) ([]transferHistoryItem, error) {
	items := make([]transferHistoryItem, len(ids))
	if len(ids) == 1 {
		item, err := a.transferHistoryResolveID(ctx, ids[0])
		if errors.Is(err, sql.ErrNoRows) {
			return items, nil
		}
		items[0] = item
		return items, err
	}
	type selectedID struct {
		Key    string `json:"key"`
		Number int64  `json:"number"`
	}
	keys := make([]selectedID, len(ids))
	for i, id := range ids {
		keys[i].Key = id
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 {
			keys[i].Number = n
		}
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	// Resolve each requested position with the same primary-key precedence as
	// transferHistoryResolveID, then seek only the winning row.
	rows, err := a.Store.reader().QueryContext(ctx, `WITH selected(pos,history_key) AS MATERIALIZED (SELECT wanted.key,COALESCE(
   (SELECT id FROM transferhistory WHERE id=json_extract(wanted.value,'$.number') AND id>0),
   (SELECT id FROM transferhistory WHERE `+transferHistoryFileIDExpr+`=json_extract(wanted.value,'$.key') ORDER BY id DESC LIMIT 1)) FROM json_each(?) wanted)
 SELECT pos,`+transferHistoryMPColumns+` FROM selected CROSS JOIN transferhistory ON transferhistory.id=history_key`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pos int
		var row transferHistoryMPRow
		if err := rows.Scan(append([]any{&pos}, row.scanFields()...)...); err != nil {
			return nil, err
		}
		items[pos] = row.item()
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return items, nil
}

func (a *App) transferHistoryPlanFile(ctx context.Context, planID, fileID string) (transferHistoryItem, error) {
	item, err := a.scanTransferHistoryMP(a.Store.reader().QueryRowContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory WHERE `+transferHistoryFileIDExpr+`=? AND json_extract(src_fileitem,'$.plan_id')=? ORDER BY id DESC LIMIT 1`, fileID, planID))
	if err == nil {
		return item, nil
	}
	return transferHistoryItem{}, err
}

// Queue controls address an exact execution, never a stable-history redirect.
func (a *App) transferHistoryExecution(ctx context.Context, fileID string) (transferHistoryItem, error) {
	item, err := a.scanTransferHistoryMP(a.Store.reader().QueryRowContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory WHERE `+transferHistoryFileIDExpr+`=? ORDER BY id DESC LIMIT 1`, fileID))
	return item, err
}
func (a *App) transferHistoryCapabilities(ctx context.Context, item *transferHistoryItem) {
	path := item.organizeSource()
	_, e := snapshotTransferPath(path)
	item.CanRecognize = e == nil && a.importSourceAllowed(path, true)
	if !item.CanRecognize {
		item.CanRetry = false
		return
	}
	if item.CanRetry {
		var active int
		if e := a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE kind='import' AND json_extract(payload,'$.id')=? AND state IN ('queued','running')`, item.PlanID).Scan(&active); e != nil || active > 0 {
			item.CanRetry = false
			return
		}
		var plan ImportPlan
		if a.Store.Get(ctx, "import_plan", item.PlanID, &plan) != nil {
			item.CanRetry = false
			return
		}
		root, rootErr := a.importRoot(plan.RootID)
		var meta importMetadata
		if rootErr != nil || a.Store.Get(ctx, "import_meta", plan.ID, &meta) != nil || meta.RootPath != root.Path || a.importIntentActive(ctx, plan) != nil {
			item.CanRetry = false
			return
		}
		for _, file := range plan.Files {
			if file.ID == item.executionFileID() {
				current, e := snapshotTransferPath(item.Source)
				if e != nil || current != planSnapshot(file) {
					item.CanRetry = false
				}
				break
			}
		}
	}
}

func isMPHistoryID(id string) bool {
	number, err := strconv.ParseInt(id, 10, 64)
	return err == nil && number > 0
}

func (a *App) transferHistoryReadTx(ctx context.Context) (*sql.Tx, error) {
	return a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}
