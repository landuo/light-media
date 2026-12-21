package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestCacheEntryRetentionKeepsLiveRecentAndStaleFallback(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	now := time.Now().UTC()
	oldAt := now.Add(-31 * 24 * time.Hour).Format(time.RFC3339Nano)
	recentAt := now.Add(-29 * 24 * time.Hour).Format(time.RFC3339Nano)
	tenDaysAt := now.Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	rows := []struct{ id, kind, updated, payload string }{
		{"cache_old", "cache", oldAt, `{"at":"2026-01-01T00:00:00Z","data":{}}`},
		{"resource_old", "resource", oldAt, `{"query":"old","page":1}`},
		{"cache_recent", "cache", recentAt, `{"at":"2026-01-01T00:00:00Z","data":{}}`},
		{"cache_fresh", "cache", now.Format(time.RFC3339Nano), `{"at":"2026-01-01T00:00:00Z","data":{}}`},
		{"resource_recent", "resource", recentAt, `{"query":"q","page":1}`},
		{"cache_expired_ttl_retained", "cache", tenDaysAt, `{"at":"2020-01-01T00:00:00Z","data":{}}`},
	}
	for _, row := range rows {
		if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO cache_entry(id,payload,updated_at,record_kind) VALUES(?,?,?,?)`, row.id, row.payload, row.updated, row.kind); err != nil {
			t.Fatal(err)
		}
	}
	a.logs.cleanupHistory()
	remaining := map[string]bool{}
	rowsLeft, err := a.Store.DB.QueryContext(ctx, `SELECT id FROM cache_entry ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rowsLeft.Next() {
		var id string
		if err = rowsLeft.Scan(&id); err != nil {
			rowsLeft.Close()
			t.Fatal(err)
		}
		remaining[id] = true
	}
	err = rowsLeft.Err()
	rowsLeft.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"cache_old", "resource_old"} {
		if remaining[gone] {
			t.Fatalf("expired cache row %s survived cleanup", gone)
		}
	}
	for _, kept := range []string{"cache_recent", "cache_fresh", "resource_recent", "cache_expired_ttl_retained"} {
		if !remaining[kept] {
			t.Fatalf("live or stale-fallback cache row %s was deleted", kept)
		}
	}

	// An entry whose TTL elapsed ten days ago is still the stale fallback for a
	// provider outage until the retention window ends.
	at := now.Add(-10 * 24 * time.Hour)
	if err = a.Store.Put(ctx, "cache", "stale:fallback", map[string]any{"at": at, "data": map[string]string{"v": "kept"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE cache_entry SET updated_at=? WHERE id=?`, at.Format(time.RFC3339Nano), "stale:fallback"); err != nil {
		t.Fatal(err)
	}
	a.logs.cleanupHistory()
	var dst map[string]string
	if _, err = a.cached(ctx, "stale:fallback", time.Hour, &dst, func() (any, error) {
		return nil, errors.New("provider down")
	}); err != nil || dst["v"] != "kept" {
		t.Fatalf("stale fallback after cleanup = %v, %v", dst, err)
	}
}

func TestCacheEntryRetentionDeletesInBoundedBatches(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	oldAt := time.Now().UTC().Add(-40 * 24 * time.Hour).Format(time.RFC3339Nano)
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 505; i++ {
		if _, err = tx.ExecContext(ctx, `INSERT INTO cache_entry(id,payload,updated_at,record_kind) VALUES(?,?,?,'cache')`, fmt.Sprintf("bulk_old_%03d", i), `{"at":"2020-01-01T00:00:00Z","data":{}}`, oldAt); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	a.logs.cleanupHistory()
	var left int
	if err = a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM cache_entry WHERE id LIKE 'bulk_old_%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("old cache rows left = %d, %v", left, err)
	}
}
