package app

import (
	"context"
	"database/sql"
	"time"
)

// Search results and provider pages are cached in cache_entry so a repeat view
// is cheap, and an expired copy still answers when the provider is down
// (fetchCachedRead stale fallback). The longest private cache TTL is 7 days;
// keeping a month preserves that fallback while bounding a table that otherwise
// grows with every search, explore query and daily recommendation key.
const cacheEntryRetention = 30 * 24 * time.Hour

// cleanupCacheEntries deletes only entries older than the retention window in
// bounded batches. Callers give it the hourly maintenance context; remaining
// rows are picked up by the next pass.
func cleanupCacheEntries(ctx context.Context, db *sql.DB, now time.Time) error {
	cutoff := now.Add(-cacheEntryRetention).UTC().Format(time.RFC3339Nano)
	for ctx.Err() == nil {
		result, err := db.ExecContext(ctx, `DELETE FROM cache_entry WHERE id IN (SELECT id FROM cache_entry WHERE updated_at<? ORDER BY updated_at LIMIT 500)`, cutoff)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n < 500 {
			return nil
		}
	}
	return ctx.Err()
}
