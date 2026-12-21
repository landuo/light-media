package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func insertSubscriptionClockFixture(t *testing.T, a *App, id, updatedAt string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(context.Background(),
		`INSERT INTO subscribe(uid,payload,updated_at,record_kind) VALUES(?,?,?,'subscription')`, id, string(raw), updatedAt); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

func subscriptionPollIDs(jobs []subscriptionPollJob) []string {
	out := make([]string, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, job.ID)
	}
	return out
}

func TestSubscriptionClockSemanticsAndTriggerMaintenance(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	base := func(id, state, mode, next, reason string, revision int) map[string]any {
		return map[string]any{"id": id, "revision": revision, "state": state, "next_check": next,
			"last_reason": reason, "schedule": map[string]any{"mode": mode}, "episodes": []int{1, 2}}
	}
	rows := []struct {
		id      string
		updated time.Time
		payload any
	}{
		{"due_oldest", at.Add(-10 * time.Minute), base("due_oldest", "active", "fixed", at.Add(-time.Hour).Format(time.RFC3339Nano), "", 3)},
		{"future", at.Add(-9 * time.Minute), base("future", "active", "fixed", at.Add(time.Hour).Format(time.RFC3339Nano), "", 4)},
		{"manual", at.Add(-8 * time.Minute), base("manual", "active", "manual", at.Add(-time.Hour).Format(time.RFC3339Nano), "", 5)},
		{"paused", at.Add(-7 * time.Minute), base("paused", "paused", "fixed", at.Add(-time.Hour).Format(time.RFC3339Nano), "", 6)},
		{"budget_full", at.Add(-6 * time.Minute), base("budget_full", "active", "follow", at.Add(time.Hour).Format(time.RFC3339Nano), "站点调用预算不足，已按最早恢复时间延期检查", 7)},
		{"budget_partial", at.Add(-5 * time.Minute), base("budget_partial", "active", "fixed", at.Add(time.Hour).Format(time.RFC3339Nano), "已检查；部分站点预算不足，检查将按恢复时间延期", 8)},
		{"bad_clock", at.Add(-4 * time.Minute), base("bad_clock", "active", "fixed", "not-a-time", "", 9)},
		{"bad_episodes", at.Add(-3 * time.Minute), map[string]any{"id": "bad_episodes", "revision": 10, "state": "active", "episodes": "not-an-array", "schedule": map[string]any{"mode": "fixed"}}},
		{"bad_schedule", at.Add(-2 * time.Minute), map[string]any{"id": "bad_schedule", "revision": 10, "state": "active", "next_check": at.Add(time.Hour).Format(time.RFC3339Nano), "schedule": "not-an-object"}},
		{"newest_future", at.Add(-1 * time.Minute), base("newest_future", "active", "fixed", at.Add(time.Hour).Format(time.RFC3339Nano), "", 11)},
	}
	for _, row := range rows {
		insertSubscriptionClockFixture(t, a, row.id, row.updated.Format(time.RFC3339Nano), row.payload)
	}
	var clockRows int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM subscription_clock`).Scan(&clockRows); err != nil || clockRows != len(rows) {
		t.Fatalf("clock rows = %d, want %d: %v", clockRows, len(rows), err)
	}
	due, err := a.dueSubscriptionChecks(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := subscriptionPollIDs(due), []string{"bad_clock", "budget_partial", "budget_full", "due_oldest"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("due = %v, want %v", got, want)
	}
	for _, job := range due {
		if job.ID == "due_oldest" && job.Revision != 3 || job.ID == "budget_full" && job.Revision != 7 {
			t.Fatalf("revision mismatch: %+v", job)
		}
	}

	// Raw payload UPDATE is projected by the trigger without any app helper.
	if _, err = a.Store.DB.Exec(`UPDATE subscribe SET payload=json_set(payload,'$.next_check',?,'$.revision',12),updated_at=? WHERE uid='newest_future'`,
		at.Add(-time.Minute).Format(time.RFC3339Nano), at.Add(-time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	due, err = a.dueSubscriptionChecks(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	if got := subscriptionPollIDs(due); !reflect.DeepEqual(got, []string{"newest_future", "bad_clock", "budget_partial", "budget_full", "due_oldest"}) || due[0].Revision != 12 {
		t.Fatalf("after raw update due = %+v", due)
	}

	// Ordinary store writes (upsert) must also refresh the clock: pause a due row.
	pausedPayload := base("due_oldest", "paused", "fixed", at.Add(-time.Hour).Format(time.RFC3339Nano), "", 13)
	if err = a.Store.Put(ctx, "subscription", "due_oldest", pausedPayload); err != nil {
		t.Fatal(err)
	}
	due, err = a.dueSubscriptionChecks(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	if got := subscriptionPollIDs(due); !reflect.DeepEqual(got, []string{"newest_future", "bad_clock", "budget_partial", "budget_full"}) {
		t.Fatalf("after pause due = %v", got)
	}

	// Deleting removes the clock row; a later active insert is picked up again.
	if _, err = a.Store.DB.Exec(`DELETE FROM subscribe WHERE uid='future'`); err != nil {
		t.Fatal(err)
	}
	insertSubscriptionClockFixture(t, a, "inserted_due", at.Add(-time.Second).Format(time.RFC3339Nano), base("inserted_due", "active", "fixed", at.Add(-time.Minute).Format(time.RFC3339Nano), "", 14))
	due, err = a.dueSubscriptionChecks(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	if got := subscriptionPollIDs(due); !reflect.DeepEqual(got, []string{"inserted_due", "newest_future", "bad_clock", "budget_partial", "budget_full"}) {
		t.Fatalf("after insert/delete due = %v", got)
	}
	var deletedClock int
	if err = a.Store.DB.QueryRow(`SELECT COUNT(*) FROM subscription_clock WHERE uid='future'`).Scan(&deletedClock); err != nil || deletedClock != 0 {
		t.Fatalf("deleted subscription clock row = %d, %v", deletedClock, err)
	}
}

func TestSubscriptionClockBackfillLegacyDatabaseAndMalformedRows(t *testing.T) {
	dir := t.TempDir()
	a, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	insertSubscriptionClockFixture(t, a, "legacy_active", at.Add(-time.Hour).Format(time.RFC3339Nano),
		map[string]any{"id": "legacy_active", "revision": 1, "state": "active", "next_check": at.Add(-time.Minute).Format(time.RFC3339Nano), "schedule": map[string]any{"mode": "fixed"}})
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a database created before subscription_clock existed.
	raw, err := sql.Open("sqlite", filepath.Join(dir, "light-media.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS subscription_clock_insert`,
		`DROP TRIGGER IF EXISTS subscription_clock_update`,
		`DROP TRIGGER IF EXISTS subscription_clock_kind`,
		`DROP TRIGGER IF EXISTS subscription_clock_delete`,
		`DROP TABLE IF EXISTS subscription_clock`,
	} {
		if _, err = raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}

	b, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatalf("reopen legacy database: %v", err)
	}
	defer b.Close()
	var count int
	if err = b.Store.DB.QueryRow(`SELECT COUNT(*) FROM subscription_clock`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("backfilled clock rows = %d, want 1: %v", count, err)
	}
	due, err := b.dueSubscriptionChecks(context.Background(), at)
	if err != nil || !reflect.DeepEqual(subscriptionPollIDs(due), []string{"legacy_active"}) || due[0].Revision != 1 {
		t.Fatalf("legacy due = %+v, %v", due, err)
	}
	// The reopened schema must keep maintaining the clock for new writes.
	insertSubscriptionClockFixture(t, b, "after_reopen", at.Add(-time.Second).Format(time.RFC3339Nano),
		map[string]any{"id": "after_reopen", "revision": 2, "state": "active", "next_check": at.Add(-time.Second).Format(time.RFC3339Nano), "schedule": map[string]any{"mode": "fixed"}})
	due, err = b.dueSubscriptionChecks(context.Background(), at)
	if err != nil || !reflect.DeepEqual(subscriptionPollIDs(due), []string{"after_reopen", "legacy_active"}) {
		t.Fatalf("after reopen due = %+v, %v", due, err)
	}
}

func TestSubscriptionClockBackfillSkipsMalformedPayload(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	insertSubscriptionClockFixture(t, a, "valid_due", at.Add(-time.Minute).Format(time.RFC3339Nano),
		map[string]any{"id": "valid_due", "revision": 5, "state": "active", "next_check": at.Add(-time.Minute).Format(time.RFC3339Nano), "schedule": map[string]any{"mode": "fixed"}})
	// Malformed JSON predates the JSON expression indexes and projection
	// triggers. Remove those before inserting the legacy row, then exercise the
	// rebuild path and poll directly (a reopened database would reject the row
	// when recreating its JSON indexes).
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS subscription_clock_insert`,
		`DROP TRIGGER IF EXISTS subscription_clock_update`,
		`DROP TRIGGER IF EXISTS subscribe_project_insert`,
		`DROP TRIGGER IF EXISTS subscribe_project_update`,
		`DROP INDEX IF EXISTS subscription_visible_order`,
		`DROP INDEX IF EXISTS subscription_media_key_status`,
		`DROP INDEX IF EXISTS subscription_media_key`,
		`INSERT INTO subscribe(uid,payload,updated_at,record_kind,state) VALUES('legacy_bad','{not-json','2026-03-01T10:00:00Z','subscription','active')`,
	} {
		if _, err := a.Store.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := rebuildSubscriptionClock(ctx, a.Store.DB); err != nil {
		t.Fatal(err)
	}
	var badClock string
	if err := a.Store.DB.QueryRow(`SELECT clock FROM subscription_clock WHERE uid='legacy_bad'`).Scan(&badClock); err != nil || badClock != "" {
		t.Fatalf("malformed clock = %q, %v", badClock, err)
	}
	due, err := a.dueSubscriptionChecks(ctx, at)
	if err != nil || !reflect.DeepEqual(subscriptionPollIDs(due), []string{"valid_due"}) || due[0].Revision != 5 {
		t.Fatalf("malformed payload affected due = %+v, %v", due, err)
	}
}
