package app

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Each business domain owns its list query, mirroring MoviePilot's per-domain
// Oper/repository classes. There is deliberately no generic List(kind) entry:
// a domain query names its table, its record discriminator, its ordering and
// the index it must use, so a missing index cannot silently turn into a full
// table scan shared by unrelated pages.
const (
	importPlanListSQL = `SELECT payload FROM import_plan INDEXED BY import_plan_list
 WHERE record_kind='import_plan' ORDER BY updated_at DESC,id LIMIT ? OFFSET ?`
	libraryAssetListSQL = `SELECT payload FROM library_asset INDEXED BY library_asset_list
 WHERE record_kind='asset' ORDER BY updated_at DESC,id LIMIT ? OFFSET ?`
	auditListSQL = `SELECT payload FROM plugin_record INDEXED BY plugin_record_updated
 WHERE kind='audit' ORDER BY updated_at DESC,id LIMIT ?`
	activeSubscriptionListSQL = `SELECT payload FROM subscribe
 WHERE record_kind='subscription' AND state='active' ORDER BY updated_at DESC,uid LIMIT ?`
	downloadIntentListSQL = `SELECT payload FROM downloadhistory INDEXED BY download_list
 WHERE record_kind='intent' ORDER BY updated_at DESC,uid LIMIT ? OFFSET ?`
	nativeDownloadListSQL = `SELECT payload FROM downloadhistory INDEXED BY download_list
 WHERE record_kind='native_download' ORDER BY updated_at DESC,uid LIMIT ? OFFSET ?`
	notificationRecordListSQL = `SELECT payload FROM message
 WHERE record_kind='notification' ORDER BY updated_at DESC,id LIMIT ?`
)

// scanPayloadRows is the only shared part: turn the selected payload column
// into records. It carries no table, kind or ordering decision.
func scanPayloadRows(rows *sql.Rows) ([]json.RawMessage, error) {
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(b))
	}
	return out, rows.Err()
}

func boundedListLimit(limit, fallback int) int {
	if limit < 1 || limit > 500 {
		return fallback
	}
	return limit
}

// importPlanRecords is GET /api/import/plans.
func (a *App) importPlanRecords(ctx context.Context, limit, offset int) ([]json.RawMessage, error) {
	if offset < 0 {
		offset = 0
	}
	rows, err := a.Store.reader().QueryContext(ctx, importPlanListSQL, min(boundedListLimit(limit, 100), 100), offset)
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}

// libraryAssetRecords is GET /api/assets.
func (a *App) libraryAssetRecords(ctx context.Context, limit, offset int) ([]json.RawMessage, error) {
	if offset < 0 {
		offset = 0
	}
	rows, err := a.Store.reader().QueryContext(ctx, libraryAssetListSQL, min(boundedListLimit(limit, 100), 100), offset)
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}

// auditRecords is GET /api/audit. MoviePilot has no audit table, so the records
// live in the plugin record table; this query is the only caller.
func (a *App) auditRecords(ctx context.Context, limit int) ([]json.RawMessage, error) {
	rows, err := a.Store.reader().QueryContext(ctx, auditListSQL, boundedListLimit(limit, 100))
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}

// activeSubscriptionRecords feeds the health payload's subscription summary.
func (a *App) activeSubscriptionRecords(ctx context.Context, limit int) ([]json.RawMessage, error) {
	rows, err := a.Store.reader().QueryContext(ctx, activeSubscriptionListSQL, boundedListLimit(limit, 500))
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}

// downloadIntentRecords is the intent half of GET /api/downloads.
func (a *App) downloadIntentRecords(ctx context.Context, limit, offset int) ([]json.RawMessage, error) {
	if offset < 0 {
		offset = 0
	}
	rows, err := a.Store.reader().QueryContext(ctx, downloadIntentListSQL, boundedListLimit(limit, 200), offset)
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}

// nativeDownloadRecords is the native-download half of GET /api/downloads.
func (a *App) nativeDownloadRecords(ctx context.Context, limit, offset int) ([]json.RawMessage, error) {
	if offset < 0 {
		offset = 0
	}
	rows, err := a.Store.reader().QueryContext(ctx, nativeDownloadListSQL, boundedListLimit(limit, 200), offset)
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}

// notificationRecords reads stored notifications; the visible notification list
// still uses its own read/unread ordering in notifications.go.
func (a *App) notificationRecords(ctx context.Context, limit int) ([]json.RawMessage, error) {
	rows, err := a.Store.reader().QueryContext(ctx, notificationRecordListSQL, boundedListLimit(limit, 100))
	if err != nil {
		return nil, err
	}
	return scanPayloadRows(rows)
}
