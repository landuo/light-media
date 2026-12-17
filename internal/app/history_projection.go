package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

func ensureHistorySearchTerms(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_search_terms LIMIT 1)`).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return nil
	}
	var total int
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM transferhistory LIMIT 1)`).Scan(&total); err != nil || total == 0 {
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO history_search_terms(id,title,src,dest)
		SELECT id,COALESCE(title,''),src,COALESCE(dest,'') FROM transferhistory`)
	return err
}

func (a *App) runHistoryExecutionBackfill(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Second):
	}
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT t.id,t.src_fileitem FROM transferhistory t
		LEFT JOIN history_execution e ON e.id=t.id WHERE e.id IS NULL ORDER BY t.id`)
	if err != nil {
		return
	}
	type ref struct {
		id                     int64
		plan, file, asset, job string
		size                   int64
	}
	batch := make([]ref, 0, 128)
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		tx, e := a.Store.DB.BeginTx(ctx, nil)
		if e != nil {
			return false
		}
		for _, item := range batch {
			if _, e = tx.ExecContext(ctx, `INSERT INTO history_execution(id,plan_id,file_id,asset_id,job_id,size) VALUES(?,?,?,?,?,?)
				ON CONFLICT(id) DO UPDATE SET plan_id=excluded.plan_id,file_id=excluded.file_id,asset_id=excluded.asset_id,job_id=excluded.job_id,size=excluded.size`,
				item.id, item.plan, item.file, item.asset, item.job, item.size); e != nil {
				_ = tx.Rollback()
				return false
			}
		}
		if e = tx.Commit(); e != nil {
			return false
		}
		batch = batch[:0]
		return true
	}
	for rows.Next() {
		if ctx.Err() != nil {
			_ = rows.Close()
			return
		}
		var id int64
		var item []byte
		if rows.Scan(&id, &item) != nil {
			continue
		}
		var internal struct {
			PlanID, FileID, AssetID, JobID string
			Size                           int64
		}
		_ = json.Unmarshal(item, &internal)
		batch = append(batch, ref{id, internal.PlanID, internal.FileID, internal.AssetID, internal.JobID, internal.Size})
		if len(batch) >= 128 && !flush() {
			_ = rows.Close()
			return
		}
	}
	_ = rows.Close()
	if !flush() {
		return
	}
	time.Sleep(25 * time.Millisecond)
}
