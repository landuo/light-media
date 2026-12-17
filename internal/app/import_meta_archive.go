package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const importMetaArchiveKey = "_import_meta"

// Completed import plans keep no full import_meta row and no separate history
// metadata table. A small, trimmed execution context is kept in the history
// row's internal FileItem extension for local redo/plugin hooks. Active/queued
// plans keep the normal import_meta row so restart recovery works as before.
func encodeImportMetaArchive(raw []byte) (string, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(buf.Bytes()), nil
}

func decodeImportMetaArchive(encoded string) ([]byte, error) {
	compressed, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, 16<<20))
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// trimImportMetadataForHistory drops the two bulk recognition payloads that
// MoviePilot history does not persist. The remaining fields are small execution
// references needed by local history redo/plugin hooks; the bulk media/episode
// data is re-recognized when a later operation actually needs it.
func trimImportMetadataForHistory(meta importMetadata) importMetadata {
	if meta.OriginalTransfer != nil {
		trimmed := make(map[string]originalTransferFileContext, len(meta.OriginalTransfer))
		for id, source := range meta.OriginalTransfer {
			source.Media = nil
			source.Episodes = nil
			trimmed[id] = source
		}
		meta.OriginalTransfer = trimmed
	}
	if meta.Sidecars != nil {
		trimmed := make(map[string][]importSidecar, len(meta.Sidecars))
		for parent, sides := range meta.Sidecars {
			copied := make([]importSidecar, len(sides))
			for i, side := range sides {
				if side.Original != nil {
					original := *side.Original
					original.Media = nil
					original.Episodes = nil
					side.Original = &original
				}
				copied[i] = side
			}
			trimmed[parent] = copied
		}
		meta.Sidecars = trimmed
	}
	return meta
}

func encodeImportMetaForHistory(raw []byte) (string, error) {
	var meta importMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", err
	}
	slim, err := json.Marshal(trimImportMetadataForHistory(meta))
	if err != nil {
		return "", err
	}
	return encodeImportMetaArchive(slim)
}

func archivedImportMetaRaw(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, planID string) ([]byte, error) {
	var encoded sql.NullString
	err := q.QueryRowContext(ctx, `SELECT json_extract(src_fileitem,'$.`+importMetaArchiveKey+`')
		FROM transferhistory
		WHERE json_extract(src_fileitem,'$.plan_id')=? AND json_extract(src_fileitem,'$.`+importMetaArchiveKey+`') IS NOT NULL
		LIMIT 1`, planID).Scan(&encoded)
	if err == nil && encoded.Valid && encoded.String != "" {
		return decodeImportMetaArchive(encoded.String)
	}
	// Transitional read for databases not yet migrated by the startup
	// maintenance job. Once migration finishes the table is dropped.
	var legacy sql.NullString
	if legacyErr := q.QueryRowContext(ctx, `SELECT payload FROM history_recovery WHERE plan_id=?`, planID).Scan(&legacy); legacyErr == nil && legacy.Valid && legacy.String != "" {
		return decodeImportMetaArchive(legacy.String)
	}
	return nil, sql.ErrNoRows
}

func (s *Store) getArchivedImportMeta(ctx context.Context, planID string, dst any) error {
	raw, err := archivedImportMetaRaw(ctx, s.reader(), planID)
	if err != nil {
		return err
	}
	return decodeImportMetaJSON(raw, dst)
}

func decodeImportMetaJSON(raw []byte, dst any) error {
	// The compacted archive contains the original importMetadata JSON object.
	return json.Unmarshal(raw, dst)
}

// archiveImportMeta moves one completed plan's metadata into the transfer
// history extension. If no history row exists, deleteWithoutHistory controls
// whether the now-terminal metadata is discarded; failed/partial plans keep it
// so the existing retry/review flow remains recoverable.

func (a *App) archiveImportMetaTx(ctx context.Context, tx *sql.Tx, planID string, deleteWithoutHistory bool) (bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT payload FROM import_meta WHERE id=?`, planID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var hasHistory int
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM transferhistory WHERE json_extract(src_fileitem,'$.plan_id')=?)`, planID).Scan(&hasHistory); err != nil {
		return false, err
	}
	if hasHistory != 0 {
		encoded, encErr := encodeImportMetaForHistory(raw)
		if encErr != nil {
			return false, encErr
		}
		if _, err = tx.ExecContext(ctx, `UPDATE transferhistory
			SET src_fileitem=json_set(src_fileitem,'$.`+importMetaArchiveKey+`',?)
			WHERE json_extract(src_fileitem,'$.plan_id')=?`, encoded, planID); err != nil {
			return false, err
		}
	} else if !deleteWithoutHistory {
		return false, nil
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM import_meta WHERE id=?`, planID); err != nil {
		return false, err
	}
	return hasHistory != 0, nil
}

func (a *App) archiveImportMeta(ctx context.Context, planID string, deleteWithoutHistory bool) (bool, error) {
	// Recovery state for a queued/running import must survive even if an older
	// terminal job for the same plan happens to finish first.
	var active int
	if err := a.Store.reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs
		WHERE state IN ('queued','running') AND json_extract(payload,'$.id')=?)`, planID).Scan(&active); err == nil && active != 0 {
		return false, nil
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ok, err := a.archiveImportMetaTx(ctx, tx, planID, deleteWithoutHistory)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return ok, nil
}

// archiveImportMetaForJob is called after a terminal job has committed its
// transferhistory rows. It only removes import_meta rows that have a durable
// history row to fall back on.
func (a *App) archiveImportMetaForJob(ctx context.Context, jobID string) {
	if jobID == "" {
		return
	}
	archiveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	rows, err := a.Store.DB.QueryContext(archiveCtx, `SELECT DISTINCT json_extract(src_fileitem,'$.plan_id')
		FROM transferhistory WHERE json_extract(src_fileitem,'$.job_id')=?`, jobID)
	if err != nil {
		return
	}
	var plans []string
	for rows.Next() {
		var planID sql.NullString
		if rows.Scan(&planID) == nil && planID.String != "" {
			plans = append(plans, planID.String)
		}
	}
	_ = rows.Close()
	for _, planID := range plans {
		if _, err = a.archiveImportMeta(archiveCtx, planID, false); err != nil {
			a.log("WARN", "imports", "import_meta_archive_failed", "整理完成后归档运行元数据失败，将在后续维护中重试", "", "")
			return
		}
	}
}

// runImportMetaArchive is a startup catch-up for plans completed by older
// builds or by a crash before the terminal archive hook ran. It deliberately
// waits before touching the database and only processes terminal plans.
func (a *App) runImportMetaArchive(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(60 * time.Second):
	}
	archived, processed := 0, 0
	lastID := ""
	for ctx.Err() == nil {
		rows, err := a.Store.reader().QueryContext(ctx, `SELECT m.id, json_extract(p.payload,'$.state')
			FROM import_meta m JOIN import_plan p ON p.id=m.id
			WHERE json_extract(p.payload,'$.state') IN ('complete','failed','partial','superseded','cancelled')
			AND m.id>?
			ORDER BY m.id LIMIT 100`, lastID)
		if err != nil {
			return
		}
		type todo struct{ id, state string }
		batch := []todo{}
		for rows.Next() {
			var item todo
			if rows.Scan(&item.id, &item.state) == nil && item.id != "" {
				batch = append(batch, item)
			}
		}
		_ = rows.Close()
		if len(batch) == 0 {
			break
		}
		active := map[string]bool{}
		activeRows, aerr := a.Store.reader().QueryContext(ctx, `SELECT DISTINCT json_extract(payload,'$.id') FROM jobs WHERE state IN ('queued','running')`)
		if aerr == nil {
			for activeRows.Next() {
				var id sql.NullString
				if activeRows.Scan(&id) == nil && id.String != "" {
					active[id.String] = true
				}
			}
			_ = activeRows.Close()
		}
		tx, txErr := a.Store.DB.BeginTx(ctx, nil)
		if txErr != nil {
			a.log("WARN", "imports", "import_meta_archive_failed", "历史导入元数据归档失败，将在下次启动重试", "", "")
			return
		}
		batchArchived := 0
		batchProcessed := 0
		for _, item := range batch {
			lastID = item.id
			if active[item.id] {
				continue
			}
			deleteWithoutHistory := item.state == "complete" || item.state == "superseded" || item.state == "cancelled"
			ok, err := a.archiveImportMetaTx(ctx, tx, item.id, deleteWithoutHistory)
			if err != nil {
				_ = tx.Rollback()
				a.log("WARN", "imports", "import_meta_archive_failed", "历史导入元数据归档失败，将在下次启动重试", "", "")
				return
			}
			if ok {
				batchArchived++
			}
			batchProcessed++
		}
		if txErr = tx.Commit(); txErr != nil {
			a.log("WARN", "imports", "import_meta_archive_failed", "历史导入元数据归档失败，将在下次启动重试", "", "")
			return
		}
		archived += batchArchived
		processed += batchProcessed
		time.Sleep(25 * time.Millisecond)
	}
	if archived > 0 || processed > 0 {
		a.log("INFO", "imports", "import_meta_archived", fmt.Sprintf("已处理 %d 条旧整理运行记录，其中 %d 条归档到 MP 整理历史", processed, archived), "", "")
	}
}

// runHistoryRecoveryMigration converts the temporary history_recovery table
// into trimmed per-history-row metadata, then removes the table. The history
// list/search snapshot never reads this table; migration can run in background.
func (a *App) runHistoryRecoveryMigration(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	a.migrateHistoryRecovery(ctx)
}

func (a *App) migrateHistoryRecovery(ctx context.Context) {
	var exists int
	if err := a.Store.reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='history_recovery')`).Scan(&exists); err != nil || exists == 0 {
		return
	}
	historyIDs := map[string][]int64{}
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT id,COALESCE(json_extract(src_fileitem,'$.plan_id'),'') FROM transferhistory`)
	if err != nil {
		return
	}
	for rows.Next() {
		var id int64
		var planID string
		if rows.Scan(&id, &planID) == nil && planID != "" {
			historyIDs[planID] = append(historyIDs[planID], id)
		}
	}
	_ = rows.Close()
	lastID := ""
	for ctx.Err() == nil {
		recoveryRows, err := a.Store.reader().QueryContext(ctx, `SELECT plan_id,payload FROM history_recovery WHERE plan_id>? ORDER BY plan_id LIMIT 100`, lastID)
		if err != nil {
			return
		}
		type item struct {
			plan    string
			payload string
		}
		batch := []item{}
		for recoveryRows.Next() {
			var value item
			if recoveryRows.Scan(&value.plan, &value.payload) == nil && value.plan != "" {
				batch = append(batch, value)
			}
		}
		_ = recoveryRows.Close()
		if len(batch) == 0 {
			break
		}
		tx, err := a.Store.DB.BeginTx(ctx, nil)
		if err != nil {
			return
		}
		for _, value := range batch {
			lastID = value.plan
			raw, decodeErr := decodeImportMetaArchive(value.payload)
			if decodeErr != nil {
				_ = tx.Rollback()
				return
			}
			encoded, encodeErr := encodeImportMetaForHistory(raw)
			if encodeErr != nil {
				_ = tx.Rollback()
				return
			}
			if len(historyIDs[value.plan]) == 0 {
				// Keep terminal failure metadata that has no history row yet; it
				// must stay available to the retry/review flow.
				continue
			}
			for _, id := range historyIDs[value.plan] {
				if _, err = tx.ExecContext(ctx, `UPDATE transferhistory SET src_fileitem=json_set(src_fileitem,'$.`+importMetaArchiveKey+`',?) WHERE id=?`, encoded, id); err != nil {
					_ = tx.Rollback()
					return
				}
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM history_recovery WHERE plan_id=?`, value.plan); err != nil {
				_ = tx.Rollback()
				return
			}
		}
		if err = tx.Commit(); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ctx.Err() == nil {
		var remaining int
		if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM history_recovery`).Scan(&remaining); err == nil && remaining == 0 {
			_, _ = a.Store.DB.ExecContext(ctx, `DROP TABLE IF EXISTS history_recovery`)
		}
	}
}
