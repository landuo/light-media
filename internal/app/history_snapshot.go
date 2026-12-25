package app

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

// historySnapshotCache is the bounded read model for the history page. It keeps
// only MP's history columns; the large import-recovery archive is not read.
type historySnapshotCache struct {
	version int64
	rows    []transferHistoryMPRow
}

// historySnapshotQuery reads the complete bounded history snapshot used by
// text-search filtering. The unfiltered and status-only pages read a single
// indexed page instead (transferHistoryMPPageByStatus).
const historySnapshotQuery = `SELECT ` + transferHistoryMPColumns + ` FROM transferhistory ORDER BY date DESC,id DESC`

func (a *App) historySnapshotRows(ctx context.Context) ([]transferHistoryMPRow, error) {
	// Fast path: a cache hit must not wait behind a slow full-table reload.
	if rows, ok, err := a.cachedHistorySnapshot(ctx); err != nil || ok {
		return rows, err
	}
	// One loader scans at a time; the cache mutex protects only the pointer.
	a.Store.historySnapshotLoadMu.Lock()
	defer a.Store.historySnapshotLoadMu.Unlock()
	if rows, ok, err := a.cachedHistorySnapshot(ctx); err != nil || ok {
		return rows, err
	}

	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var version int64
	if err = tx.QueryRowContext(ctx, "SELECT version FROM navigation_list_versions WHERE name='history'").Scan(&version); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, historySnapshotQuery)
	if err != nil {
		return nil, err
	}
	loaded := []transferHistoryMPRow{}
	for rows.Next() {
		var row transferHistoryMPRow
		if err = rows.Scan(row.scanFields()...); err != nil {
			_ = rows.Close()
			return nil, err
		}
		loaded = append(loaded, row)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	a.historySnapshotMu.Lock()
	if a.historySnapshot == nil || a.historySnapshot.version < version {
		a.historySnapshot = &historySnapshotCache{version: version, rows: loaded}
	}
	result := a.historySnapshot.rows
	a.historySnapshotMu.Unlock()
	return result, nil
}

// cachedHistorySnapshot returns the cached rows only when they match the
// committed history revision read in the same short read transaction.
func (a *App) cachedHistorySnapshot(ctx context.Context) ([]transferHistoryMPRow, bool, error) {
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var version int64
	if err = tx.QueryRowContext(ctx, "SELECT version FROM navigation_list_versions WHERE name='history'").Scan(&version); err != nil {
		return nil, false, err
	}
	a.historySnapshotMu.Lock()
	cached := a.historySnapshot
	a.historySnapshotMu.Unlock()
	if cached == nil || cached.version != version {
		return nil, false, nil
	}
	return cached.rows, true, nil
}

func (a *App) primeHistorySnapshot() {
	if _, err := a.historySnapshotRows(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
		a.log("WARN", "history", "snapshot_warm_failed", "整理历史读取缓存预热失败，将在首次读取时重试", "", "")
	}
}

func historyASCIILower(value string) string {
	lowered := []byte(value)
	for i, c := range lowered {
		if c >= 'A' && c <= 'Z' {
			lowered[i] = c + ('a' - 'A')
		}
	}
	return string(lowered)
}

// historyLikeRegexp converts the already-jieba-built SQL LIKE pattern used by
// MP into the equivalent in-memory matcher. ESCAPE is always backslash.
func historyLikeRegexp(pattern string) (*regexp.Regexp, error) {
	runes := []rune(historyASCIILower(pattern))
	var b strings.Builder
	b.WriteString("(?s)^")
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '\\':
			if i+1 < len(runes) {
				i++
				b.WriteString(regexp.QuoteMeta(string(runes[i])))
			} else {
				b.WriteString(regexp.QuoteMeta(`\`))
			}
		case '%':
			b.WriteString(".*")
		case '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func historyRowMatches(row transferHistoryMPRow, re *regexp.Regexp) bool {
	return re.MatchString(historyASCIILower(row.Title.String)) ||
		re.MatchString(historyASCIILower(row.Src)) ||
		re.MatchString(historyASCIILower(row.Dest.String))
}
