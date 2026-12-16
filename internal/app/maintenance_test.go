package app

import (
	"context"
	"errors"
	"testing"
)

func TestRuntimeMaintenanceRunsOnceAndOnlyMarksSuccess(t *testing.T) {
	ctx := context.Background()
	db, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, key := range []string{"asset_slots_backfill_v1", "bluray_stream_observations_v1", "deleted_directory_sources_v1"} {
		var applied int
		if err := db.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_maintenance WHERE key=?`, key).Scan(&applied); err != nil || applied != 1 {
			t.Fatalf("startup maintenance marker %s: %d %v", key, applied, err)
		}
	}
	calls := 0
	if _, err := runMaintenanceOnce(ctx, db.DB, "test_failure", func() error {
		calls++
		return errors.New("synthetic failure")
	}); err == nil || calls != 1 {
		t.Fatalf("failed maintenance: calls=%d err=%v", calls, err)
	}
	for i := 0; i < 2; i++ {
		ran, err := runMaintenanceOnce(ctx, db.DB, "test_once", func() error {
			calls++
			return nil
		})
		if err != nil || ran != (i == 0) {
			t.Fatalf("maintenance run %d: ran=%v err=%v", i, ran, err)
		}
	}
	if calls != 2 {
		t.Fatalf("maintenance ran more than once: calls=%d", calls)
	}
}
