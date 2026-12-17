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

func (a *App) historyIdle() bool {
	last := a.historyAccess.Load()
	return last != 0 && time.Since(time.Unix(0, last)) >= time.Second
}

// warmHistorySearch touches the compact search tables and the small history
// columns after startup. The NAS HDD can otherwise make the first cold history
// search take seconds even though the tables involved are tiny.
func (a *App) warmHistorySearch(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(4 * time.Second):
	}
	var n int
	_ = a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM history_search_terms`).Scan(&n)
	_ = a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM history_execution`).Scan(&n)
	var total int64
	_ = a.Store.reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(
		LENGTH(COALESCE(src,''))+LENGTH(COALESCE(dest,''))+LENGTH(COALESCE(mode,''))+
		LENGTH(COALESCE(type,''))+LENGTH(COALESCE(category,''))+LENGTH(COALESCE(title,''))+
		LENGTH(COALESCE(year,''))+LENGTH(COALESCE(media_source,''))+LENGTH(COALESCE(media_id,''))+
		LENGTH(COALESCE(seasons,''))+LENGTH(COALESCE(episodes,''))+LENGTH(COALESCE(errmsg,''))+
		LENGTH(COALESCE(date,''))+LENGTH(COALESCE(episode_group,''))+COALESCE(tmdbid,0)),0) FROM transferhistory`).Scan(&total)
}

func (a *App) runHistoryExecutionBackfill(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(6 * time.Second):
	}
	if a.historyAccess.Load() == 0 {
		a.historyAccess.Store(time.Now().UnixNano())
	}
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT t.id FROM transferhistory t
		LEFT JOIN history_execution e ON e.id=t.id WHERE e.id IS NULL ORDER BY t.id DESC`)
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
	for _, id := range ids {
		for ctx.Err() == nil && !a.historyIdle() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
		if ctx.Err() != nil {
			return
		}
		var exists int
		if err = a.Store.reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_execution WHERE id=?)`, id).Scan(&exists); err == nil && exists != 0 {
			continue
		}
		var raw []byte
		if err = a.Store.reader().QueryRowContext(ctx, `SELECT src_fileitem FROM transferhistory WHERE id=?`, id).Scan(&raw); err != nil {
			continue
		}
		var internal struct {
			PlanID, FileID, AssetID, JobID string
			Size                           int64
		}
		_ = json.Unmarshal(raw, &internal)
		_, err = a.Store.DB.ExecContext(ctx, `INSERT INTO history_execution(id,plan_id,file_id,asset_id,job_id,size) VALUES(?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET plan_id=excluded.plan_id,file_id=excluded.file_id,asset_id=excluded.asset_id,job_id=excluded.job_id,size=excluded.size`,
			id, internal.PlanID, internal.FileID, internal.AssetID, internal.JobID, internal.Size)
		if err != nil {
			return
		}
		a.historyPageCache.Store(nil)
	}
}
