package app

import (
	"context"
	"database/sql"
	"errors"
)

// scheduler_state has a single id primary key while every scheduler clock used
// to store its row under id "main". The later writer replaced the other clock,
// so the site refresh clock never advanced past the first run once CookieCloud
// sync started writing its own "main" row. Each clock now owns a row keyed by
// its kind. A legacy "main" row is accepted only when record_kind names the
// requesting kind, so one clock can never be read as another.
func loadSchedulerClock(ctx context.Context, tx *sql.Tx, kind string) ([]byte, bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT payload FROM scheduler_state WHERE id=? AND record_kind=?`, kind, kind).Scan(&raw)
	if err == nil {
		return raw, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT payload FROM scheduler_state WHERE id='main' AND record_kind=?`, kind).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func putSchedulerClock(ctx context.Context, tx *sql.Tx, kind string, value any) error {
	if err := txPut(ctx, tx, kind, kind, value); err != nil {
		return err
	}
	// Retire only this kind's legacy row; the other clock's row must survive
	// until its own schedule migrates it.
	_, err := tx.ExecContext(ctx, `DELETE FROM scheduler_state WHERE id='main' AND record_kind=?`, kind)
	return err
}
