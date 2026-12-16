package app

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
)

func prepareTransferHistorySearch(db *sql.DB) bool {
	var version int
	err := db.QueryRow(`SELECT version FROM transfer_history_fts_meta WHERE id=1`).Scan(&version)
	if err == nil && version >= 1 {
		return true
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"history_search_unavailable\",\"reason\":%q}\n", err.Error())
		return false
	}
	if _, err = db.Exec(`INSERT INTO transfer_history_fts(transfer_history_fts) VALUES('rebuild')`); err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"history_search_rebuild_failed\",\"reason\":%q}\n", err.Error())
		return false
	}
	if _, err = db.Exec(`INSERT INTO transfer_history_fts_meta(id,version) VALUES(1,1) ON CONFLICT(id) DO UPDATE SET version=excluded.version`); err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"history_search_marker_failed\",\"reason\":%q}\n", err.Error())
		return false
	}
	return true
}
