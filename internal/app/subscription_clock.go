package app

import (
	"context"
	"database/sql"
	"strings"
)

// subscriptionClockJSON projects only the fields the 30-second subscription
// poll needs into a small JSON object. Building it in SQL at write time (and
// once at open for existing rows) avoids re-decoding every full subscription
// payload on each idle tick, while Go decoding the tiny object keeps the exact
// field-type and malformed-record skip behavior of the old full-payload scan.
func subscriptionClockJSON(payload string) string {
	return `CASE WHEN json_valid(` + payload + `) THEN json_object(
 'state', json_extract(` + payload + `,'$.state'),
 'next_check', json_extract(` + payload + `,'$.next_check'),
 'last_reason', json_extract(` + payload + `,'$.last_reason'),
 'schedule', json_extract(` + payload + `,'$.schedule')
) ELSE '' END`
}

// subscriptionClockSchema materializes the poll clock for every subscription
// row. A recovered backup, restored database or an older schema gets the table
// and triggers here; rebuildSubscriptionClock reconciles existing rows in the
// same startup before readers are opened.
func subscriptionClockSchema() string {
	clock := subscriptionClockJSON("NEW.payload")
	return `
CREATE TABLE IF NOT EXISTS subscription_clock(
 uid TEXT PRIMARY KEY,
 updated_at TEXT NOT NULL,
 clock TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS subscription_clock_order ON subscription_clock(updated_at DESC,uid,clock);
DROP TRIGGER IF EXISTS subscription_clock_insert;
CREATE TRIGGER subscription_clock_insert AFTER INSERT ON subscribe WHEN NEW.record_kind='subscription' BEGIN
 INSERT INTO subscription_clock(uid,updated_at,clock) VALUES(NEW.uid,NEW.updated_at,` + clock + `)
 ON CONFLICT(uid) DO UPDATE SET updated_at=excluded.updated_at,clock=excluded.clock;
END;
DROP TRIGGER IF EXISTS subscription_clock_update;
CREATE TRIGGER subscription_clock_update AFTER UPDATE ON subscribe WHEN NEW.record_kind='subscription' BEGIN
 DELETE FROM subscription_clock WHERE uid=OLD.uid AND OLD.uid<>NEW.uid;
 INSERT INTO subscription_clock(uid,updated_at,clock) VALUES(NEW.uid,NEW.updated_at,` + clock + `)
 ON CONFLICT(uid) DO UPDATE SET updated_at=excluded.updated_at,clock=excluded.clock;
END;
DROP TRIGGER IF EXISTS subscription_clock_kind;
CREATE TRIGGER subscription_clock_kind AFTER UPDATE OF record_kind ON subscribe
WHEN OLD.record_kind='subscription' AND NEW.record_kind IS NOT 'subscription' BEGIN
 DELETE FROM subscription_clock WHERE uid=OLD.uid;
END;
DROP TRIGGER IF EXISTS subscription_clock_delete;
CREATE TRIGGER subscription_clock_delete AFTER DELETE ON subscribe BEGIN
 DELETE FROM subscription_clock WHERE uid=OLD.uid;
END;`
}

// rebuildSubscriptionClock replaces the derived table from the canonical
// subscribe rows in one transaction. It runs after migrations on every open, so
// a legacy database, a restored backup or a crashed previous backfill cannot
// leave the scheduler reading a partial clock.
func rebuildSubscriptionClock(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM subscription_clock`); err != nil {
		return err
	}
	query := strings.Builder{}
	query.WriteString(`INSERT INTO subscription_clock(uid,updated_at,clock) SELECT uid,updated_at,`)
	query.WriteString(subscriptionClockJSON("payload"))
	query.WriteString(` FROM subscribe WHERE record_kind='subscription'`)
	if _, err = tx.ExecContext(ctx, query.String()); err != nil {
		return err
	}
	return tx.Commit()
}
