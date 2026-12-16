package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

func transferHistorySearchPrepared(db *sql.DB) bool {
	var version int
	err := db.QueryRow(`SELECT version FROM history_search_fts_meta WHERE id=1`).Scan(&version)
	return err == nil && version >= 1
}

func prepareTransferHistorySearch(ctx context.Context, db *sql.DB) bool {
	var version int
	err := db.QueryRowContext(ctx, `SELECT version FROM history_search_fts_meta WHERE id=1`).Scan(&version)
	if err == nil && version >= 1 {
		return true
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"history_search_unavailable\",\"reason\":%q}\n", err.Error())
		}
		return false
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO history_search_fts(history_search_fts) VALUES('rebuild')`); err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"history_search_rebuild_failed\",\"reason\":%q}\n", err.Error())
		}
		return false
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO history_search_fts_meta(id,version) VALUES(1,1) ON CONFLICT(id) DO UPDATE SET version=excluded.version`); err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"history_search_marker_failed\",\"reason\":%q}\n", err.Error())
		}
		return false
	}
	return true
}
