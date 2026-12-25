package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// resetLogHistory removes the startup records from both the ring and app.jsonl
// so tests can build a small, deterministic recent window whose oldest ring
// record is older than the default 15-minute query window.
func resetLogHistory(t *testing.T, a *App) {
	t.Helper()
	flushTestLogs(t, a)
	a.logs.fileMu.Lock()
	if a.logs.file != nil {
		_ = a.logs.file.Sync()
		_ = a.logs.file.Close()
		a.logs.file = nil
	}
	path := filepath.Join(a.Dir, "logs", "app.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		a.logs.fileMu.Unlock()
		t.Fatal(err)
	}
	if err := a.logs.openFile(); err != nil {
		a.logs.fileMu.Unlock()
		t.Fatal(err)
	}
	a.logs.fileMu.Unlock()
	clearLogRing(a)
}

func writeAgedLog(t *testing.T, a *App, at time.Time, module, message string) {
	t.Helper()
	writeAgedEventLog(t, a, at, module, "ring_fixture", message)
}

func writeAgedEventLog(t *testing.T, a *App, at time.Time, module, event, message string) {
	t.Helper()
	a.writeLog(map[string]any{"time": at.UTC().Format(time.RFC3339Nano), "level": "INFO", "module": module, "event": event, "message": message})
}

func clearLogRing(a *App) {
	a.logs.mu.Lock()
	a.logs.ring = nil
	a.logs.ringBytes = 0
	a.logs.ringPos = nil
	a.logs.mu.Unlock()
}

func restoreLogRing(a *App, view ringLogView) {
	bytes := 0
	for _, e := range view.Entries {
		bytes += len(e.Data)
	}
	a.logs.mu.Lock()
	a.logs.ring = view.Entries
	a.logs.ringBytes = bytes
	a.logs.ringPos = view.Positions
	a.logs.mu.Unlock()
}

func parseTestLogCursor(t *testing.T, a *App, signed string) logCursor {
	t.Helper()
	c, err := a.parseLogCursor(signed)
	if err != nil {
		t.Fatalf("parse cursor: %v", err)
	}
	return c
}

func compareLogEntries(t *testing.T, label string, got, want []map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(want)
		t.Fatalf("%s entries differ\nring: %s\ndisk: %s", label, gb, wb)
	}
}

func compareLogPages(t *testing.T, label string, got, want logPage) {
	t.Helper()
	compareLogEntries(t, label, got.Entries, want.Entries)
	if got.Complete != want.Complete || got.Truncated != want.Truncated || got.Gap != want.Gap || got.OldestTime != want.OldestTime || got.historyGap != want.historyGap {
		t.Fatalf("%s flags differ: ring complete=%v truncated=%v gap=%v oldest=%q historyGap=%v; disk complete=%v truncated=%v gap=%v oldest=%q historyGap=%v",
			label, got.Complete, got.Truncated, got.Gap, got.OldestTime, got.historyGap,
			want.Complete, want.Truncated, want.Gap, want.OldestTime, want.historyGap)
	}
	if !reflect.DeepEqual(got.Retention, want.Retention) {
		t.Fatalf("%s retention differs: %v vs %v", label, got.Retention, want.Retention)
	}
	gh, wh := got.Health, want.Health
	// RingBytes describes the in-memory logger, which the disk reference run
	// deliberately clears to force the fallback path.
	gh.RingBytes, wh.RingBytes = 0, 0
	if gh != wh {
		t.Fatalf("%s health differs: ring %+v; disk %+v", label, gh, wh)
	}
}

func compareLogCursors(t *testing.T, label string, got, want logCursor) {
	t.Helper()
	// Default from/to bounds are derived from each query's own clock, so two
	// independent default queries naturally differ there by milliseconds.
	gotFilters, wantFilters := map[string]string{}, map[string]string{}
	for k, v := range got.Filters {
		if k != "from" && k != "to" {
			gotFilters[k] = v
		}
	}
	for k, v := range want.Filters {
		if k != "from" && k != "to" {
			wantFilters[k] = v
		}
	}
	if got.Filters["from"] == "" || got.Filters["to"] == "" || want.Filters["from"] == "" || want.Filters["to"] == "" {
		t.Fatalf("%s cursor filters lost default bounds: ring=%v disk=%v", label, got.Filters, want.Filters)
	}
	if !reflect.DeepEqual(got.Files, want.Files) || got.Index != want.Index || got.Offset != want.Offset || got.Gap != want.Gap || !reflect.DeepEqual(gotFilters, wantFilters) {
		t.Fatalf("%s cursor differs: ring files=%d index=%d offset=%d gap=%v filters=%v; disk files=%d index=%d offset=%d gap=%v filters=%v",
			label, len(got.Files), got.Index, got.Offset, got.Gap, gotFilters,
			len(want.Files), want.Index, want.Offset, want.Gap, wantFilters)
	}
}

func collectLogPages(t *testing.T, a *App, cursor string, limit int) ([]map[string]any, []logPage) {
	t.Helper()
	entries := []map[string]any{}
	pages := []logPage{}
	for i := 0; cursor != "" && i < 20; i++ {
		page, err := a.queryLogs(context.Background(), map[string]string{"cursor": cursor, "limit": fmt.Sprint(limit)})
		if err != nil {
			t.Fatalf("cursor page %d: %v", i, err)
		}
		pages = append(pages, page)
		entries = append(entries, page.Entries...)
		cursor = page.NextCursor
	}
	if cursor != "" {
		t.Fatal("cursor pagination did not terminate")
	}
	return entries, pages
}

// The ring page must be byte-for-byte equivalent to the reverse disk scan,
// including sanitization, log descriptions, oldest time, cursor position and
// continuation pages that read from disk.
func TestLogsRingFastPathMatchesDiskAndPaginates(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	anchor := time.Now().Add(-25 * time.Minute).UTC()
	writeAgedLog(t, a, anchor, "ring_anchor", "anchor-outside-window")
	base := time.Now().Add(-3 * time.Minute).UTC()
	for i := 0; i < 125; i++ {
		module, event, message := "ring_fast", "ring_fixture", fmt.Sprintf("recent-%03d", i)
		switch i {
		case 40:
			message = "recent-040 password=ring-fast-secret"
		case 60:
			module, event, message = "sites", "search_failed", "site_protocol_changed"
		}
		writeAgedEventLog(t, a, base.Add(time.Duration(i)*100*time.Millisecond), module, event, message)
	}
	flushTestLogs(t, a)

	// Validation happens before the fast path, exactly as it does for disk.
	for _, tc := range []struct {
		q    map[string]string
		code string
	}{
		{map[string]string{"limit": "0"}, "INVALID_LOG_LIMIT"},
		{map[string]string{"level": "TRACE"}, "INVALID_LOG_FILTER"},
		{map[string]string{"from": "not-a-time"}, "INVALID_LOG_FILTER"},
	} {
		_, err := a.queryLogs(ctx, tc.q)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != tc.code {
			t.Fatalf("query %v error = %v, want %s", tc.q, err, tc.code)
		}
	}

	ringPage, err := a.queryLogs(ctx, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ringPage.Entries) != 100 || ringPage.Complete || ringPage.NextCursor == "" || ringPage.Truncated || ringPage.Gap {
		t.Fatalf("unexpected ring page shape: entries=%d complete=%v truncated=%v gap=%v", len(ringPage.Entries), ringPage.Complete, ringPage.Truncated, ringPage.Gap)
	}
	if ringPage.ScannedBytes != 0 {
		t.Fatalf("fast path scanned disk bytes: %d", ringPage.ScannedBytes)
	}
	if ringPage.Entries[0]["message"] != "recent-124" || ringPage.Entries[99]["message"] != "recent-025" {
		t.Fatalf("unexpected ring order: first=%v last=%v", ringPage.Entries[0]["message"], ringPage.Entries[99]["message"])
	}
	seenDescription, seenSecret := false, false
	for _, entry := range ringPage.Entries {
		if entry["event"] == "search_failed" {
			seenDescription = true
			if entry["message"] != "站点协议或页面结构已变化" || entry["action"] != "搜索站点资源" {
				t.Fatalf("ring entry was not described: %#v", entry)
			}
		}
		if entry["message"] == "recent-040 [REDACTED]" {
			seenSecret = true
		}
		if strings.Contains(fmt.Sprint(entry["message"]), "ring-fast-secret") {
			t.Fatalf("ring page leaked configured secret: %#v", entry)
		}
	}
	if !seenDescription || !seenSecret {
		t.Fatalf("missing described=%v secret-redacted=%v entries", seenDescription, seenSecret)
	}

	view := a.logs.ringLogView()
	clearLogRing(a)
	diskPage, err := a.queryLogs(ctx, map[string]string{})
	restoreLogRing(a, view)
	if err != nil {
		t.Fatal(err)
	}
	if diskPage.ScannedBytes == 0 {
		t.Fatal("disk reference did not scan app.jsonl")
	}
	compareLogPages(t, "default page", ringPage, diskPage)
	compareLogCursors(t, "default page", parseTestLogCursor(t, a, ringPage.NextCursor), parseTestLogCursor(t, a, diskPage.NextCursor))

	// Paginate with the ring emptied (as if entries were evicted after the
	// first page). Cursor requests always resume on disk.
	clearLogRing(a)
	ringEntries, ringPages := collectLogPages(t, a, ringPage.NextCursor, 100)
	diskEntries, diskPages := collectLogPages(t, a, diskPage.NextCursor, 100)
	restoreLogRing(a, view)
	if len(ringEntries) != 25 || len(diskEntries) != 25 {
		t.Fatalf("continuation entries: ring=%d disk=%d", len(ringEntries), len(diskEntries))
	}
	compareLogEntries(t, "continuation", ringEntries, diskEntries)
	if len(ringPages) != 1 || len(diskPages) != 1 {
		t.Fatalf("continuation pages: ring=%d disk=%d", len(ringPages), len(diskPages))
	}
	if !ringPages[0].Complete || ringPages[0].NextCursor != "" || ringPages[0].ScannedBytes == 0 {
		t.Fatalf("continuation did not finish via disk: %+v", ringPages[0])
	}
	compareLogPages(t, "continuation", ringPages[0], diskPages[0])
	if last := ringEntries[len(ringEntries)-1]["message"]; last != "recent-000" {
		t.Fatalf("oldest paginated entry = %v", last)
	}
	for _, entry := range ringEntries {
		if entry["module"] == "ring_anchor" {
			t.Fatalf("anchor outside window was returned: %#v", entry)
		}
	}
}

// A complete page that stops because 64 consecutive records precede the window
// must match the disk scan, including the oldest_time window peek.
func TestLogsRingFastPathCompleteOlderRunMatchesDisk(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	oldBase := time.Now().Add(-25 * time.Minute).UTC()
	for i := 0; i < 70; i++ {
		writeAgedLog(t, a, oldBase.Add(time.Duration(i)*100*time.Millisecond), "ring_old", fmt.Sprintf("old-%02d", i))
	}
	recentBase := time.Now().Add(-2 * time.Minute).UTC()
	for i := 0; i < 5; i++ {
		message := fmt.Sprintf("new-%d", i)
		if i == 3 {
			message = "new-3 近期关键字"
		}
		writeAgedLog(t, a, recentBase.Add(time.Duration(i)*time.Second), "ring_recent", message)
	}
	flushTestLogs(t, a)

	check := func(query map[string]string, wantEntries int, wantOldest time.Time) {
		t.Helper()
		ringPage, err := a.queryLogs(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		view := a.logs.ringLogView()
		clearLogRing(a)
		diskPage, err := a.queryLogs(ctx, query)
		restoreLogRing(a, view)
		if err != nil {
			t.Fatal(err)
		}
		if len(ringPage.Entries) != wantEntries || !ringPage.Complete || ringPage.NextCursor != "" || ringPage.Truncated || ringPage.ScannedBytes != 0 {
			t.Fatalf("query %v unexpected ring shape: entries=%d complete=%v cursor=%q truncated=%v scanned=%d", query, len(ringPage.Entries), ringPage.Complete, ringPage.NextCursor, ringPage.Truncated, ringPage.ScannedBytes)
		}
		if ringPage.OldestTime != wantOldest.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("query %v ring oldest=%q want %q", query, ringPage.OldestTime, wantOldest.UTC().Format(time.RFC3339Nano))
		}
		compareLogPages(t, fmt.Sprintf("query %v", query), ringPage, diskPage)
	}
	// The 64th older record is old-06 and is not scanned into oldest_time; the
	// last scanned older record is old-07.
	oldestPeek := oldBase.Add(700 * time.Millisecond)
	check(map[string]string{}, 5, oldestPeek)
	// A non-ASCII keyword has no byte prefilter, so the older-run cutoff still
	// applies while matching only the recent record that contains the keyword.
	check(map[string]string{"q": "近期关键字"}, 1, oldestPeek)
}

// The ring covers the window but holds fewer than 64 records older than it,
// while older rotated files hold plenty more. Only the disk scan can decide
// oldest_time/completeness there, so the query must fall back instead of
// returning the ring's shallower scan.
func TestLogsRingFallsBackWhenOlderRunIncomplete(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	legacyBase := time.Now().Add(-3 * time.Hour).UTC()
	legacy := &strings.Builder{}
	for i := 0; i < 70; i++ {
		row, err := json.Marshal(map[string]any{"time": legacyBase.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano), "id": fmt.Sprintf("legacy-short-%02d", i), "level": "INFO", "module": "ring_short_legacy", "event": "ring_fixture", "message": fmt.Sprintf("legacy-old-%02d", i)})
		if err != nil {
			t.Fatal(err)
		}
		legacy.Write(row)
		legacy.WriteByte('\n')
	}
	legacyPath := filepath.Join(a.Dir, "logs", fmt.Sprintf("app-%020d-short.jsonl", time.Now().UnixNano()))
	if err := os.WriteFile(legacyPath, []byte(legacy.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacyPath, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ringOldBase := time.Now().Add(-16 * time.Minute).UTC()
	for i := 0; i < 10; i++ {
		writeAgedLog(t, a, ringOldBase.Add(time.Duration(i)*3*time.Second), "ring_short_old", fmt.Sprintf("ring-old-%02d", i))
	}
	recentBase := time.Now().Add(-2 * time.Minute).UTC()
	for i := 0; i < 5; i++ {
		writeAgedLog(t, a, recentBase.Add(time.Duration(i)*10*time.Second), "ring_short_recent", fmt.Sprintf("ring-new-%d", i))
	}
	flushTestLogs(t, a)

	page, err := a.queryLogs(ctx, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 5 || !page.Complete || page.ScannedBytes == 0 {
		t.Fatalf("incomplete older run was served from ring: entries=%d complete=%v scanned=%d", len(page.Entries), page.Complete, page.ScannedBytes)
	}
	oldest, err := time.Parse(time.RFC3339Nano, page.OldestTime)
	if err != nil {
		t.Fatal(err)
	}
	if !oldest.Before(ringOldBase.Add(-time.Hour)) {
		t.Fatalf("oldest_time=%q did not come from the older rotated history (ring oldest %q)", page.OldestTime, ringOldBase.Format(time.RFC3339Nano))
	}
	view := a.logs.ringLogView()
	clearLogRing(a)
	diskPage, err := a.queryLogs(ctx, map[string]string{})
	restoreLogRing(a, view)
	if err != nil {
		t.Fatal(err)
	}
	compareLogPages(t, "incomplete older run fallback", page, diskPage)
}

// The ring must not be used when it cannot prove coverage of the window:
// a young ring, a cleared ring after restart, or an explicit older range that
// reaches files/records evicted from the ring. The disk fallback returns the
// old records in each case.
func TestLogsRingFallsBackWhenRingLacksWindow(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	recentBase := time.Now().Add(-2 * time.Minute).UTC()
	for i := 0; i < 5; i++ {
		writeAgedLog(t, a, recentBase.Add(time.Duration(i)*time.Second), "ring_fallback", fmt.Sprintf("fallback-%d", i))
	}
	flushTestLogs(t, a)

	// The oldest ring record is newer than the default 15-minute from bound.
	young, err := a.queryLogs(ctx, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(young.Entries) != 5 || young.ScannedBytes == 0 || !young.Complete {
		t.Fatalf("young ring was served from memory: entries=%d scanned=%d complete=%v", len(young.Entries), young.ScannedBytes, young.Complete)
	}

	// Empty ring after a restart, with the same historical file on disk.
	clearLogRing(a)
	restarted, err := a.queryLogs(ctx, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(restarted.Entries) != 5 || restarted.ScannedBytes == 0 {
		t.Fatalf("empty ring did not fall back to disk: entries=%d scanned=%d", len(restarted.Entries), restarted.ScannedBytes)
	}
	compareLogPages(t, "restart fallback", restarted, young)

	// Explicit range reaching older rotated history that never entered the ring.
	legacyTime := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)
	legacy := fmt.Sprintf(`{"time":%q,"id":"legacy-ring","level":"INFO","module":"ring_fallback","event":"ring_fixture","message":"legacy-window-entry"}`+"\n", legacyTime)
	legacyPath := filepath.Join(a.Dir, "logs", fmt.Sprintf("app-%020d-legacy.jsonl", time.Now().UnixNano()))
	if err := os.WriteFile(legacyPath, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgedLog(t, a, time.Now().Add(-time.Minute).UTC(), "ring_fallback", "recent-window-entry")
	flushTestLogs(t, a)
	old, err := a.queryLogs(ctx, map[string]string{"from": time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339Nano), "to": now(), "module": "ring_fallback"})
	if err != nil {
		t.Fatal(err)
	}
	seenLegacy, seenRecent := false, false
	for _, entry := range old.Entries {
		switch entry["message"] {
		case "legacy-window-entry":
			seenLegacy = true
		case "recent-window-entry":
			seenRecent = true
		}
	}
	if !seenLegacy || !seenRecent || old.ScannedBytes == 0 {
		t.Fatalf("older range missing disk history: legacy=%v recent=%v scanned=%d entries=%#v", seenLegacy, seenRecent, old.ScannedBytes, old.Entries)
	}
}

// Filters that reach a full page or the older-run cutoff are served from the
// ring with the same results as the disk scan, including the ASCII keyword
// byte prefilter.
func TestLogsRingFastPathFiltersMatchDisk(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	writeAgedLog(t, a, time.Now().Add(-25*time.Minute).UTC(), "ring_anchor", "anchor-outside-window")
	base := time.Now().Add(-3 * time.Minute).UTC()
	for i := 0; i < 120; i++ {
		message := fmt.Sprintf("needle-%03d", i)
		if i%10 == 0 {
			message = fmt.Sprintf("no-hit-%03d", i)
		}
		writeAgedLog(t, a, base.Add(time.Duration(i)*100*time.Millisecond), "ring_search", message)
	}
	flushTestLogs(t, a)

	for _, query := range []map[string]string{
		{"q": "needle", "limit": "50"},
		{"module": "ring_search", "limit": "50"},
		{"q": "needle", "module": "ring_search", "limit": "50"},
		{
			"module": "ring_search",
			"limit":  "50",
			"from":   base.Add(-time.Second).Format(time.RFC3339Nano),
			"to":     base.Add(5 * time.Second).Format(time.RFC3339Nano),
		},
	} {
		ringPage, err := a.queryLogs(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		if len(ringPage.Entries) != 50 || ringPage.Complete || ringPage.NextCursor == "" || ringPage.ScannedBytes != 0 {
			t.Fatalf("query %v was not served as a full ring page: entries=%d complete=%v scanned=%d", query, len(ringPage.Entries), ringPage.Complete, ringPage.ScannedBytes)
		}
		view := a.logs.ringLogView()
		clearLogRing(a)
		diskPage, err := a.queryLogs(ctx, query)
		restoreLogRing(a, view)
		if err != nil {
			t.Fatal(err)
		}
		compareLogPages(t, fmt.Sprintf("query %v", query), ringPage, diskPage)
		compareLogCursors(t, fmt.Sprintf("query %v", query), parseTestLogCursor(t, a, ringPage.NextCursor), parseTestLogCursor(t, a, diskPage.NextCursor))
	}
}

// The fast path must not wait for the writer or touch app.jsonl. Hold fileMu so
// the writer cannot flush and verify a complete ring page is still returned
// from queued in-memory records while the file on disk is empty.
func TestLogsRingFastPathDoesNotWaitForWriter(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	a.logs.fileMu.Lock()
	locked := true
	defer func() {
		if locked {
			a.logs.fileMu.Unlock()
		}
	}()
	oldBase := time.Now().Add(-25 * time.Minute).UTC()
	for i := 0; i < 70; i++ {
		writeAgedLog(t, a, oldBase.Add(time.Duration(i)*100*time.Millisecond), "ring_live_old", fmt.Sprintf("live-old-%02d", i))
	}
	recentBase := time.Now().Add(-time.Minute).UTC()
	for i := 0; i < 5; i++ {
		writeAgedLog(t, a, recentBase.Add(time.Duration(i)*time.Second), "ring_live", fmt.Sprintf("live-new-%d", i))
	}
	type result struct {
		page logPage
		err  error
	}
	done := make(chan result, 1)
	go func() {
		page, err := a.queryLogs(ctx, map[string]string{})
		done <- result{page, err}
	}()
	var got result
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		a.logs.fileMu.Unlock()
		locked = false
		t.Fatal("ring query waited for the blocked writer")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	if len(got.page.Entries) != 5 || !got.page.Complete || got.page.ScannedBytes != 0 || got.page.Truncated {
		t.Fatalf("queued ring age was not served in memory: entries=%d complete=%v scanned=%d", len(got.page.Entries), got.page.Complete, got.page.ScannedBytes)
	}
	if got.page.Health.QueuedBytes == 0 || got.page.Gap {
		t.Fatalf("expected queued in-memory records without a gap: %+v", got.page.Health)
	}
	a.logs.fileMu.Unlock()
	locked = false
	// Let the blocked writer finish so the test cleanup can close the logger.
	flushTestLogs(t, a)
}

// A full ring page whose oldest record is the first line of a rotated file
// must sign offset 0 at that file; following it moves to the older file, then
// to a final empty page that only peeks past the window for oldest_time.
func TestLogsRingFastPathCursorSpansRotatedFiles(t *testing.T) {
	a := newTestApp(t)
	resetLogHistory(t, a)
	ctx := context.Background()
	writeAgedLog(t, a, time.Now().Add(-25*time.Minute).UTC(), "ring_anchor", "anchor-outside-window")
	within := time.Now().Add(-5 * time.Minute).UTC()
	for i := 0; i < 5; i++ {
		writeAgedLog(t, a, within.Add(time.Duration(i)*time.Second), "ring_oldfile", fmt.Sprintf("oldfile-%d", i))
	}
	flushTestLogs(t, a)
	a.logs.fileMu.Lock()
	_ = a.logs.file.Sync()
	_ = a.logs.file.Close()
	a.logs.file = nil
	path := filepath.Join(a.Dir, "logs", "app.jsonl")
	rotated := filepath.Join(a.Dir, "logs", fmt.Sprintf("app-%020d-ring.jsonl", time.Now().UnixNano()))
	if err := os.Rename(path, rotated); err != nil {
		a.logs.fileMu.Unlock()
		t.Fatal(err)
	}
	if err := a.logs.openFile(); err != nil {
		a.logs.fileMu.Unlock()
		t.Fatal(err)
	}
	a.logs.fileMu.Unlock()
	for i := 0; i < 5; i++ {
		writeAgedLog(t, a, within.Add(10*time.Second+time.Duration(i)*time.Second), "ring_newfile", fmt.Sprintf("newfile-%d", i))
	}
	flushTestLogs(t, a)

	query := map[string]string{"limit": "5"}
	ringPage, err := a.queryLogs(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if len(ringPage.Entries) != 5 || ringPage.Complete || ringPage.ScannedBytes != 0 {
		t.Fatalf("rotated fixture did not use the ring page: entries=%d complete=%v scanned=%d", len(ringPage.Entries), ringPage.Complete, ringPage.ScannedBytes)
	}
	ringCursor := parseTestLogCursor(t, a, ringPage.NextCursor)
	if len(ringCursor.Files) != 2 || ringCursor.Index != 1 || ringCursor.Offset != ringCursor.Files[1].Size {
		t.Fatalf("oldest returned record is the first line of the rotated file; cursor files=%d index=%d offset=%d want second file size", len(ringCursor.Files), ringCursor.Index, ringCursor.Offset)
	}
	view := a.logs.ringLogView()
	clearLogRing(a)
	diskPage, err := a.queryLogs(ctx, query)
	restoreLogRing(a, view)
	if err != nil {
		t.Fatal(err)
	}
	compareLogPages(t, "rotated first page", ringPage, diskPage)
	compareLogCursors(t, "rotated first page", ringCursor, parseTestLogCursor(t, a, diskPage.NextCursor))

	clearLogRing(a)
	ringEntries, ringPages := collectLogPages(t, a, ringPage.NextCursor, 5)
	diskEntries, diskPages := collectLogPages(t, a, diskPage.NextCursor, 5)
	restoreLogRing(a, view)
	if len(ringEntries) != 5 || len(diskEntries) != 5 {
		t.Fatalf("rotated continuation entries: ring=%d disk=%d", len(ringEntries), len(diskEntries))
	}
	compareLogEntries(t, "rotated continuation", ringEntries, diskEntries)
	if len(ringPages) != 2 || len(diskPages) != 2 {
		t.Fatalf("rotated continuation pages: ring=%d disk=%d", len(ringPages), len(diskPages))
	}
	for i := range ringPages {
		compareLogPages(t, fmt.Sprintf("rotated continuation page %d", i), ringPages[i], diskPages[i])
	}
	if len(ringPages[0].Entries) != 5 || ringPages[0].Complete {
		t.Fatalf("older file page = %+v", ringPages[0])
	}
	if len(ringPages[1].Entries) != 0 || !ringPages[1].Complete || ringPages[1].NextCursor != "" {
		t.Fatalf("final empty page = %+v", ringPages[1])
	}
}

func newBenchmarkLogsApp(b *testing.B) (*App, time.Time) {
	b.Helper()
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = a.Close() })
	// Approximate the production recent window: an old anchor plus 2000 recent
	// records (enough to fill several pages at the default limit of 100).
	base := time.Now().Add(-25 * time.Minute).UTC()
	for i := 0; i < 2000; i++ {
		a.writeLog(map[string]any{"time": base.Add(time.Duration(i) * 500 * time.Millisecond).Format(time.RFC3339Nano), "level": "INFO", "module": "bench", "event": "bench", "message": fmt.Sprintf("entry-%04d", i)})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !a.logs.flush(ctx) {
		b.Fatal("logger did not flush")
	}
	return a, base
}

func BenchmarkLogsDefaultRingFastPath(b *testing.B) {
	a, _ := newBenchmarkLogsApp(b)
	query := map[string]string{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := a.queryLogs(context.Background(), query)
		if err != nil || len(page.Entries) != 100 || page.ScannedBytes != 0 {
			b.Fatalf("ring fast path not used: entries=%d scanned=%d err=%v", len(page.Entries), page.ScannedBytes, err)
		}
	}
}

// BenchmarkLogsDefaultDiskFallback forces the pre-existing path by asking for
// a bound just before the oldest ring record (the ring cannot prove coverage),
// which is what production did when the ring window did not reach the query.
func BenchmarkLogsDefaultDiskFallback(b *testing.B) {
	a, base := newBenchmarkLogsApp(b)
	query := map[string]string{"from": base.Add(-time.Second).Format(time.RFC3339Nano), "to": now()}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := a.queryLogs(context.Background(), query)
		if err != nil || len(page.Entries) != 100 || page.ScannedBytes == 0 {
			b.Fatalf("disk fallback not used: entries=%d scanned=%d err=%v", len(page.Entries), page.ScannedBytes, err)
		}
	}
}
