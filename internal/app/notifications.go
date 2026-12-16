package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

type Notification struct {
	Source     string          `json:"source,omitempty"`
	ID         string          `json:"id"`
	JobID      string          `json:"job_id"`
	WorkflowID string          `json:"workflow_id"`
	Title      string          `json:"title"`
	Message    string          `json:"message"`
	MType      string          `json:"mtype,omitempty"`
	Channel    string          `json:"channel,omitempty"`
	Image      string          `json:"image,omitempty"`
	UserID     *string         `json:"userid,omitempty"`
	Action     json.RawMessage `json:"action,omitempty"`
	Note       json.RawMessage `json:"note,omitempty"`
	Link       string          `json:"link,omitempty"`
	CreatedAt  string          `json:"created_at"`
	Read       bool            `json:"read"`
}

// Notification content can include private image and action URLs. Keep the
// ordinary record safe for diagnostics, and only restore its encrypted content
// when serving the authenticated notification history.
type notificationRecord struct {
	Notification
	ProtectedContent   []byte `json:"protected_content,omitempty"`
	SourceRegisteredAt string `json:"source_registered_at,omitempty"`
}

func (a *App) saveProtectedNotification(ctx context.Context, n Notification) error {
	sealed, err := a.Store.Seal(n)
	if err != nil {
		return err
	}
	projection := Notification{ID: n.ID, CreatedAt: n.CreatedAt, Read: n.Read}
	return a.Store.Put(ctx, "notification", n.ID, notificationRecord{Notification: projection, ProtectedContent: sealed})
}

func (a *App) openNotification(record notificationRecord) (Notification, error) {
	n := record.Notification
	if len(record.ProtectedContent) == 0 {
		return n, nil
	}
	if err := a.Store.Unseal(record.ProtectedContent, &n); err != nil {
		return Notification{}, err
	}
	// Read state changes independently of the immutable encrypted content.
	n.Read = record.Read
	return n, nil
}

func manualSubscriptionJob(j Job) bool {
	var payload originalChatPausedSearchPayload
	return j.Kind == "subscription" && j.ID != "" && json.Unmarshal(j.Payload, &payload) == nil && (payload.Manual || payload.UIManual) && payload.ID != "" && payload.Revision != nil && payload.LatestBatch == ""
}

func (a *App) notifyFailed(ctx context.Context, j Job, message string) {
	// A scheduled subscription check retries on its own and records the reason
	// on the subscription card and in job logs. Turning every provider outage
	// retry into a task notification produced thousands of identical alerts and
	// kept the bell unread; leave one-shot jobs as notifications instead.
	if j.Kind == "subscription" && !manualSubscriptionJob(j) {
		return
	}
	clean := a.clean(message)
	n := Notification{ID: "notice_" + j.ID, JobID: j.ID, WorkflowID: j.WorkflowID, Title: a.clean(jobActionLabel(j.Kind) + "失败"), Message: clean, CreatedAt: now()}
	_ = a.Store.Put(ctx, "notification", n.ID, n)
}

// cleanupFailedSubscriptionNotifications removes the pre-dedupe backlog of
// transient failed subscription notices. Job history and logs remain intact.
func cleanupFailedSubscriptionNotifications(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `DELETE FROM message WHERE record_kind='notification' AND json_valid(payload) AND json_extract(payload,'$.title')='检查订阅失败'`)
	return err
}

const notificationOrderIndex = `CREATE INDEX IF NOT EXISTS notification_read_time_uid ON message(read,updated_at DESC,uid) WHERE record_kind='notification'`
const notificationReadThroughSQL = `COALESCE((SELECT read_through FROM notification_read_state WHERE id=1),0)`
const notificationUnreadSQL = `SELECT COUNT(*) FROM message INDEXED BY notification_read_time_uid WHERE record_kind='notification' AND read=0 AND id > ` + notificationReadThroughSQL
const notificationUnreadPageSQL = `SELECT id,payload FROM message INDEXED BY notification_read_time_uid WHERE record_kind='notification' AND read=0 AND id > ? ORDER BY updated_at DESC,uid LIMIT ?`
const notificationReadPageSQL = `SELECT id,payload FROM message INDEXED BY notification_history_order WHERE record_kind='notification' AND (read=1 OR id <= ?) ORDER BY updated_at DESC,uid LIMIT ?`

func (a *App) notifications(ctx context.Context) (any, error) {
	// One read transaction gives the count and both pages one SQLite snapshot.
	// The read-all watermark avoids rewriting every row and its indexes.
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var through int64
	if err := tx.QueryRowContext(ctx, `SELECT `+notificationReadThroughSQL).Scan(&through); err != nil {
		return nil, err
	}
	var unread int
	if err := tx.QueryRowContext(ctx, notificationUnreadSQL).Scan(&unread); err != nil {
		return nil, err
	}
	items := []json.RawMessage{}
	appendRows := func(query string, through int64, limit int, effectiveRead bool) error {
		rows, err := tx.QueryContext(ctx, query, through, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				return err
			}
			var record notificationRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return err
			}
			n, err := a.openNotification(record)
			if err != nil {
				return err
			}
			// The indexed column is the per-row read flag. Bulk operations
			// advance the watermark in notification_read_state instead.
			n.Read = effectiveRead || record.Read
			content, err := json.Marshal(n)
			if err != nil {
				return err
			}
			items = append(items, content)
			if len(items) >= 50 {
				break
			}
		}
		return rows.Err()
	}
	if err := appendRows(notificationUnreadPageSQL, through, 50, false); err != nil {
		return nil, err
	}
	if len(items) < 50 {
		if err := appendRows(notificationReadPageSQL, through, 50-len(items), true); err != nil {
			return nil, err
		}
	}
	return map[string]any{"items": items, "unread": unread}, nil
}

func (a *App) notificationAPI(r *http.Request, p string) (any, error) {
	if p == "read-all" && r.Method == http.MethodPost {
		// Advance one watermark instead of updating every notification row and
		// its indexes on a cold HDD. New rows get ids above the watermark.
		ctx := r.Context()
		tx, err := a.Store.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var through, maxID int64
		if err = tx.QueryRowContext(ctx, `SELECT `+notificationReadThroughSQL).Scan(&through); err != nil {
			return nil, err
		}
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM message WHERE record_kind='notification'`).Scan(&maxID); err != nil {
			return nil, err
		}
		updated := int64(0)
		if maxID > through {
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM message INDEXED BY notification_read_time_uid WHERE record_kind='notification' AND read=0 AND id > ? AND id <= ?`, through, maxID).Scan(&updated); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE notification_read_state SET read_through=? WHERE id=1`, maxID); err != nil {
				return nil, err
			}
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return map[string]int64{"updated": updated}, nil
	}
	key := strings.TrimSuffix(p, "/read")
	if !strings.HasSuffix(p, "/read") || r.Method != "POST" {
		return nil, &APIError{"NOT_FOUND", "通知不存在", 404}
	}
	var record notificationRecord
	if e := a.Store.Get(r.Context(), "notification", key, &record); e != nil {
		return nil, e
	}
	record.Read = true
	if e := a.Store.Put(r.Context(), "notification", key, record); e != nil {
		return nil, e
	}
	return a.openNotification(record)
}
func requestAuditRecord(operation, request string, status int) map[string]any {
	return map[string]any{"time": now(), "actor": "admin", "operation": operation, "request_id": request, "http_status": status}
}

type organizeAuditKey struct{}

// This state belongs to one HTTP request and is never serialized into a job.
type organizeRequestAudit struct {
	id, request    string
	committed      bool
	displayPreview bool
}

func (audit *organizeRequestAudit) commit(ctx context.Context, tx *sql.Tx) error {
	if audit == nil {
		return tx.Commit()
	}
	// Auditing is best effort. A failed INSERT still allows SQLite to commit
	// the business records and the HTTP middleware to retry the audit row.
	auditErr := txPut(ctx, tx, "audit", audit.id, requestAuditRecord("POST.files", audit.request, http.StatusOK))
	err := tx.Commit()
	audit.committed = err == nil && auditErr == nil
	return err
}

func (a *App) auditRequest(ctx context.Context, operation, request string, status int) {
	var key string
	if audit, _ := ctx.Value(organizeAuditKey{}).(*organizeRequestAudit); audit != nil && audit.request == request && operation == "POST.files" {
		if audit.committed && status == http.StatusOK {
			return
		}
		if audit.displayPreview {
			// The fully encoded preview has already been delivered. A client
			// navigating away must not cancel its audit write.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
		}
		finish := a.performanceStages(ctx, "organize_request", "audit_write")
		defer finish("")
		key = audit.id // Reuse the row even following an uncertain commit.
	} else {
		key = id("audit_")
	}
	_ = a.Store.Put(ctx, "audit", key, requestAuditRecord(operation, request, status))
}
func (a *App) decisionRecords(ctx context.Context, wf string) ([]json.RawMessage, error) {
	rows, e := a.Store.reader().QueryContext(ctx, `SELECT payload FROM decision_log WHERE workflow_id=? ORDER BY updated_at LIMIT 10`, wf)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		out = append(out, json.RawMessage(b))
	}
	return out, rows.Err()
}
