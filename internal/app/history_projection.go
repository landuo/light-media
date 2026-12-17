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
	for ctx.Err() == nil {
		rows, err := a.Store.reader().QueryContext(ctx, `SELECT t.id FROM transferhistory t
			LEFT JOIN history_execution e ON e.id=t.id
			WHERE e.id IS NULL ORDER BY t.id LIMIT 100`)
		if err != nil {
			return
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		if len(ids) == 0 {
			return
		}
		raw, _ := json.Marshal(ids)
		rows, err = a.Store.reader().QueryContext(ctx, `SELECT id,src_fileitem FROM transferhistory
			WHERE id IN (SELECT value FROM json_each(?))`, string(raw))
		if err != nil {
			return
		}
		type ref struct {
			id                     int64
			plan, file, asset, job string
			size                   int64
		}
		refs := []ref{}
		for rows.Next() {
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
			refs = append(refs, ref{id, internal.PlanID, internal.FileID, internal.AssetID, internal.JobID, internal.Size})
		}
		_ = rows.Close()
		if len(refs) == 0 {
			return
		}
		tx, err := a.Store.DB.BeginTx(ctx, nil)
		if err != nil {
			return
		}
		for _, item := range refs {
			if _, err = tx.ExecContext(ctx, `INSERT INTO history_execution(id,plan_id,file_id,asset_id,job_id,size) VALUES(?,?,?,?,?,?)
				ON CONFLICT(id) DO UPDATE SET plan_id=excluded.plan_id,file_id=excluded.file_id,asset_id=excluded.asset_id,job_id=excluded.job_id,size=excluded.size`,
				item.id, item.plan, item.file, item.asset, item.job, item.size); err != nil {
				_ = tx.Rollback()
				return
			}
		}
		if err = tx.Commit(); err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}
