package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// historyTestRow seeds one transferhistory row with the internal FileItem
// fields the history read model extracts.
func historyTestRow(t *testing.T, a *App, src, title, date string, status int, internal string) {
	t.Helper()
	if _, err := a.Store.DB.Exec(`INSERT INTO transferhistory(src,src_fileitem,dest,mode,type,title,status,date) VALUES(?,?,?,?,?,?,?,?)`,
		src, internal, "/library/"+title, "hardlink", "电影", title, status, date); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryPageReadsDirectlyWithStableOrderingAndStatusFilter(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	// Same date on purpose: the tie-breaker is id DESC. Two rows also carry a
	// large embedded archive so JSON extraction is exercised exactly as in
	// production.
	archive := fmt.Sprintf(`{"_import_meta":%q}`, string(make([]byte, 4096)))
	historyTestRow(t, a, "/src/a.mkv", "A", "2026-12-01 10:00:00", 1,
		`{"plan_id":"plan-a","file_id":"file-a","asset_id":"asset-a","job_id":"job-a","size":11}`)
	historyTestRow(t, a, "/src/b.mkv", "B", "2026-12-02 10:00:00", 0,
		`{"plan_id":"plan-b","file_id":"file-b","size":22}`)
	historyTestRow(t, a, "/src/c.mkv", "C", "2026-12-03 10:00:00", 1,
		`{"plan_id":"plan-c","file_id":"file-c","asset_id":"asset-c","job_id":"job-c","size":33}`)
	historyTestRow(t, a, "/src/d.mkv", "D", "2026-12-03 10:00:00", 0,
		`{"plan_id":"plan-d","file_id":"file-d","size":44}`)
	historyTestRow(t, a, "/src/e.mkv", "E", "2026-12-03 10:00:00", 1,
		`{"plan_id":"plan-e","file_id":"file-e","size":55}`)
	historyTestRow(t, a, "/src/f.mkv", "F", "2026-12-03 10:00:00", 1, archive)
	historyTestRow(t, a, "/src/g.mkv", "G", "2026-12-03 10:00:00", 1, `not-json`)

	// Newest date first; equal dates break by id DESC, including G/E/F/D.
	items, total, err := a.transferHistoryMPPage(ctx, 1, 3)
	if err != nil || total != 7 || len(items) != 3 {
		t.Fatalf("page 1: %d/%d %v", len(items), total, err)
	}
	if items[0].Media.Title != "G" || items[1].Media.Title != "F" || items[2].Media.Title != "E" {
		t.Fatalf("page 1 order: %s %s %s", items[0].Media.Title, items[1].Media.Title, items[2].Media.Title)
	}
	// Invalid source JSON keeps the legacy empty internal fields; missing
	// fields extract empty/zero instead of dropping the row.
	if items[0].PlanID != "" || items[0].FileID != "" || items[0].Size != 0 || items[0].ID == "" {
		t.Fatalf("invalid src_fileitem: %+v", items[0])
	}
	// C is id 3 (behind G=7, F=6, E=5, D=4) and carries valid internal fields.
	items, total, err = a.transferHistoryMPPage(ctx, 2, 3)
	if err != nil || total != 7 || len(items) != 3 {
		t.Fatalf("page 2: %d/%d %v", len(items), total, err)
	}
	if items[0].Media.Title != "D" || items[1].Media.Title != "C" || items[2].Media.Title != "B" {
		t.Fatalf("page 2 order: %s %s %s", items[0].Media.Title, items[1].Media.Title, items[2].Media.Title)
	}
	if items[1].PlanID != "plan-c" || items[1].FileID != "file-c" || items[1].Size != 33 {
		t.Fatalf("C internal fields: %+v", items[1])
	}
	items, total, err = a.transferHistoryMPPage(ctx, 3, 3)
	if err != nil || total != 7 || len(items) != 1 || items[0].Media.Title != "A" {
		t.Fatalf("page 3: %+v/%d %v", items, total, err)
	}
	items, total, err = a.transferHistoryMPPage(ctx, 9, 3)
	if err != nil || total != 7 || len(items) != 0 {
		t.Fatalf("beyond last page: %+v/%d %v", items, total, err)
	}

	// Status-only filters page through the same index and preserve totals.
	success, total, err := a.transferHistoryMPFiltered(ctx, 1, 2, "success", "", "")
	if err != nil || total != 5 || len(success) != 2 || success[0].Media.Title != "G" || success[1].Media.Title != "F" {
		t.Fatalf("success filter: %+v/%d %v", success, total, err)
	}
	failed, total, err := a.transferHistoryMPFiltered(ctx, 1, 50, "failed", "", "")
	if err != nil || total != 2 || len(failed) != 2 || failed[0].Media.Title != "D" || failed[1].Media.Title != "B" {
		t.Fatalf("failed filter: %+v/%d %v", failed, total, err)
	}

	// Committed out-of-band writes are visible on the very next page read (no
	// stale snapshot cache involved in the paged path).
	if _, err := a.Store.DB.Exec(`UPDATE transferhistory SET title='F-updated' WHERE title='F'`); err != nil {
		t.Fatal(err)
	}
	items, _, err = a.transferHistoryMPPage(ctx, 1, 2)
	if err != nil || len(items) != 2 || items[1].Media.Title != "F-updated" {
		t.Fatalf("page missed committed update: %+v %v", items, err)
	}

	// The HTTP route uses the paged path for the default history query and
	// preserves the response envelope.
	r := httptest.NewRequest("GET", "/api/history/transfers?page=1&page_size=3&capabilities=deferred", nil)
	out, err := a.transferHistory(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	body := out.(map[string]any)
	if body["total"] != 7 || body["page"] != 1 || body["page_size"] != 3 {
		t.Fatalf("envelope: %+v", body)
	}
	routeItems := body["items"].([]transferHistoryItem)
	if len(routeItems) != 3 || routeItems[0].Media.Title != "G" || routeItems[1].Media.Title != "F-updated" || !routeItems[0].CapabilitiesDeferred {
		t.Fatalf("route items: %+v", routeItems)
	}

	// Quick search "成功"/"失败" maps to the status filter.
	for query, want := range map[string]int{"成功": 5, "失败": 2} {
		r := httptest.NewRequest("GET", "/api/history/transfers?q="+query+"&page=1&page_size=50", nil)
		out, err := a.transferHistory(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if got := out.(map[string]any)["total"]; got != want {
			t.Fatalf("%s total: %v want %d", query, got, want)
		}
	}
}

func TestHistorySearchKeepsSnapshotRegexSemanticsAfterPageOptimization(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	historyTestRow(t, a, "/src/x-keep.mkv", "Keep 目标", "2026-12-01 10:00:00", 1, `{"plan_id":"p1","file_id":"f1","size":1}`)
	historyTestRow(t, a, "/src/y-keep.mkv", "Other", "2026-12-02 10:00:00", 0, `{"plan_id":"p2","file_id":"f2","size":2}`)
	historyTestRow(t, a, "/src/z-drop.mkv", "Drop", "2026-12-03 10:00:00", 1, `{"plan_id":"p3","file_id":"f3","size":3}`)

	items, total, err := a.transferHistoryMPFiltered(ctx, 1, 50, "", "目标", "%目标%")
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != "1" {
		t.Fatalf("search: %+v/%d %v", items, total, err)
	}
	// Status and query combine as before (y-keep matches the src text and is
	// failed; x-keep matches the title and is successful).
	items, total, err = a.transferHistoryMPFiltered(ctx, 1, 50, "failed", "keep", "%keep%")
	if err != nil || total != 1 || len(items) != 1 || items[0].Media.Title != "Other" {
		t.Fatalf("search+status: %+v/%d %v", items, total, err)
	}
	// Snapshot extraction parses src_fileitem once and preserves the legacy
	// field mapping for malformed/missing internal JSON.
	historyTestRow(t, a, "/src/bad.mkv", "Bad", "2026-11-01 10:00:00", 0, `not-json`)
	historyTestRow(t, a, "/src/missing.mkv", "Missing", "2026-11-02 10:00:00", 0, `{"job_id":"j-only"}`)
	rows, err := a.historySnapshotRows(ctx)
	if err != nil || len(rows) != 5 {
		t.Fatalf("snapshot rows: %d %v", len(rows), err)
	}
	byTitle := map[string]transferHistoryMPRow{}
	for _, row := range rows {
		byTitle[row.Title.String] = row
	}
	if row := byTitle["Bad"]; row.PlanID != "" || row.FileID != "" || row.Size != 0 {
		t.Fatalf("malformed row: %+v", row)
	}
	if row := byTitle["Missing"]; row.JobID != "j-only" || row.PlanID != "" || row.Size != 0 {
		t.Fatalf("missing row: %+v", row)
	}
	if row := byTitle["Keep 目标"]; row.PlanID != "p1" || row.FileID != "f1" || row.Size != 1 {
		t.Fatalf("valid row: %+v", row)
	}
	// Rows are ordered date DESC, id DESC.
	if rows[0].Title.String != "Drop" || rows[len(rows)-1].Title.String != "Bad" {
		t.Fatalf("snapshot order: first=%s last=%s", rows[0].Title.String, rows[len(rows)-1].Title.String)
	}
	// The snapshot cache invalidates when a committed write bumps the version.
	if _, err := a.Store.DB.Exec(`UPDATE transferhistory SET title='Drop-updated' WHERE title='Drop'`); err != nil {
		t.Fatal(err)
	}
	rows, err = a.historySnapshotRows(ctx)
	if err != nil || len(rows) != 5 || rows[0].Title.String != "Drop-updated" {
		t.Fatalf("snapshot missed committed update: %+v %v", rows[0], err)
	}
}

func TestHistoryReadsConcurrentWithCommittedWrites(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	historyTestRow(t, a, "/src/seed.mkv", "Seed", "2026-12-01 10:00:00", 1, `{"plan_id":"p","file_id":"f","size":1}`)
	if _, err := a.Store.DB.Exec(`INSERT INTO transferhistory(src,src_fileitem,status,date) VALUES('/src/archive.mkv','{"plan_id":"a","file_id":"af","size":2}',0,'2026-12-02 10:00:00')`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := a.transferHistoryMPPage(ctx, 1, 1); err != nil {
					errs <- err
					return
				}
				if _, _, err := a.transferHistoryMPFiltered(ctx, 1, 50, "", "archive", "%archive%"); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	for i := 0; i < 12; i++ {
		if _, err := a.Store.DB.Exec(`UPDATE transferhistory SET title=? WHERE src='/src/archive.mkv'`, fmt.Sprintf("Archive-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	items, total, err := a.transferHistoryMPFiltered(ctx, 1, 50, "failed", "Archive", "%archive%")
	if err != nil || total != 1 || len(items) != 1 || items[0].Media.Title != "Archive-11" {
		t.Fatalf("final written title not visible: %+v/%d %v", items, total, err)
	}
	// JSON round-trip guard for the paged SQL result on a non-trivial row.
	body, err := json.Marshal(items[0])
	if err != nil || len(body) == 0 {
		t.Fatal(body, err)
	}
}

// BenchmarkHistoryPageReads compares the previous full-table snapshot scan
// with the index-paged query now used by the unfiltered/status-only history
// view, on a synthetic 1696-row history table whose rows embed a compressed
// import archive (~8 MB total, matching the production table observed during
// the 0.58.170 audit).
func BenchmarkHistoryPageReads(b *testing.B) {
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = a.Close() })
	a.pluginBuiltinDisabled = true
	archive := strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo0NTY3ODkw", 90) // ~3.9 KB per archive
	tx, err := a.Store.DB.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO transferhistory(src,src_fileitem,dest,mode,type,title,status,date) VALUES(?,?,?,?,?,?,?,?)`)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 1696; i++ {
		internal := fmt.Sprintf(`{"plan_id":"plan-%d","file_id":"file-%d","asset_id":"asset-%d","job_id":"job-%d","size":%d,"_import_meta":%q}`, i, i, i, i, 1000+i, archive)
		if _, err := stmt.Exec(fmt.Sprintf("/src/%d.mkv", i), internal, fmt.Sprintf("/library/%d.mkv", i), "hardlink", "电影", fmt.Sprintf("Title %d", i), i%2, fmt.Sprintf("2026-12-%02d 10:%02d:00", 1+i%28, i%60)); err != nil {
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.Run("full-snapshot-scan", func(b *testing.B) {
		ctx := context.Background()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rows, err := a.Store.reader().QueryContext(ctx, historySnapshotQuery)
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
				var row transferHistoryMPRow
				if err := rows.Scan(row.scanFields()...); err != nil {
					b.Fatal(err)
				}
			}
			if err := rows.Err(); err != nil {
				b.Fatal(err)
			}
			rows.Close()
		}
	})
	b.Run("paged-50", func(b *testing.B) {
		ctx := context.Background()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			items, total, err := a.transferHistoryMPPageByStatus(ctx, 1, 50, "")
			if err != nil || total != 1696 || len(items) != 50 {
				b.Fatalf("page: %d/%d %v", len(items), total, err)
			}
		}
	})
}
