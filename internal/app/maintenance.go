package app

import (
	"context"
	"database/sql"
)

// runMaintenanceOnce records a completed one-time data migration in the
// database. The marker is committed only after fn succeeds, so a failed
// migration retries on the next start.
func runMaintenanceOnce(ctx context.Context, db *sql.DB, key string, fn func() error) (bool, error) {
	var done int
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runtime_maintenance WHERE key=?)`, key).Scan(&done); err != nil {
		return false, err
	}
	if done != 0 {
		return false, nil
	}
	if err := fn(); err != nil {
		return false, err
	}
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO runtime_maintenance(key,applied_at) VALUES(?,?)`, key, now()); err != nil {
		return false, err
	}
	return true, nil
}
