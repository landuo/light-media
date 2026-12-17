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

func (a *App) historySnapshotRows(ctx context.Context) ([]transferHistoryMPRow, error) {
	a.historySnapshotMu.Lock()
	defer a.historySnapshotMu.Unlock()

	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var version int64
	if err = tx.QueryRowContext(ctx, "SELECT version FROM navigation_list_versions WHERE name='history'").Scan(&version); err != nil {
		return nil, err
	}
	if cached := a.historySnapshot; cached != nil && cached.version == version {
		return cached.rows, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory ORDER BY date DESC,id DESC`)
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
	a.historySnapshot = &historySnapshotCache{version: version, rows: loaded}
	return loaded, nil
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
