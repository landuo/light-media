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

// A confirmed correction review stays valid for its 10-minute preview window;
// keeping a week after expiry leaves room for retries/audit before the row is
// bounded. Unconfirmed review rows are never removed because they are the only
// guard that blocks direct execution of their import plan.
const downloadReviewRetention = 7 * 24 * time.Hour

// cleanupDownloadPreviews removes expired preview/review rows in bounded
// batches. Ordinary previews must not be referenced by an intent, sealed
// download context, quality snapshot or season proof. Confirmed correction
// reviews are removed only after their grace window and once no active import
// job or non-terminal intent still references their plan.
func cleanupDownloadPreviews(ctx context.Context, db *sql.DB, now time.Time) error {
	ordinaryCutoff := now.UTC().Format(time.RFC3339Nano)
	reviewCutoff := now.Add(-downloadReviewRetention).UTC().Format(time.RFC3339Nano)
	for ctx.Err() == nil {
		deleted := int64(0)
		result, err := db.ExecContext(ctx, `DELETE FROM download_preview WHERE id IN (
			SELECT p.id FROM download_preview p
			WHERE p.expires_at<?
			  AND json_extract(p.payload,'$.intent_id') IS NULL
			  AND p.id NOT IN (SELECT json_extract(h.payload,'$.preview_id') FROM downloadhistory h WHERE h.record_kind='intent' AND json_extract(h.payload,'$.preview_id') IS NOT NULL)
			  AND NOT EXISTS (SELECT 1 FROM download_context c WHERE c.id='download_preview:'||p.id)
			  AND NOT EXISTS (SELECT 1 FROM plugin_record r WHERE r.kind='subscription_quality_download' AND r.id='download_preview:'||p.id)
			  AND NOT EXISTS (SELECT 1 FROM download_selection s WHERE s.id='download_preview:'||p.id)
			ORDER BY p.expires_at LIMIT 500)`, ordinaryCutoff)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			deleted += n
		}
		result, err = db.ExecContext(ctx, `DELETE FROM download_preview WHERE id IN (
			SELECT p.id FROM download_preview p
			WHERE p.expires_at<?
			  AND json_extract(p.payload,'$.intent_id') IS NOT NULL
			  AND json_extract(p.payload,'$.confirmed')=1
			  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind='import' AND j.state NOT IN ('succeeded','cancelled','failed','needs_review') AND json_extract(j.payload,'$.id')=p.id)
			  AND p.id NOT IN (SELECT json_extract(h.payload,'$.import_plan_id') FROM downloadhistory h WHERE h.record_kind='intent' AND json_extract(h.payload,'$.state') NOT IN ('imported','cancelled') AND json_extract(h.payload,'$.import_plan_id') IS NOT NULL)
			ORDER BY p.expires_at LIMIT 500)`, reviewCutoff)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			deleted += n
		}
		if deleted < 500 {
			return nil
		}
	}
	return ctx.Err()
}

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
