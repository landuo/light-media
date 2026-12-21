package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"light-media/internal/catalog"
)

func scrapeErrorCode(err error) string {
	var api *APIError
	if errors.As(err, &api) {
		return api.Code
	}
	return ""
}

func putScrapeFixtureAsset(t *testing.T, ctx context.Context, a *App, id, path, state string) Asset {
	t.Helper()
	asset := Asset{ID: id, Path: path, State: state, Media: catalog.Media{ID: 1001, MediaType: "movie", Title: "测试影片"}}
	if err := a.Store.Put(ctx, "asset", id, asset); err != nil {
		t.Fatal(err)
	}
	return asset
}

func scrapeFixtureJobs(t *testing.T, out any) []Job {
	t.Helper()
	result, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("unexpected scrape result %T", out)
	}
	jobs, ok := result["jobs"].([]Job)
	if !ok {
		t.Fatalf("unexpected jobs payload %T", result["jobs"])
	}
	return jobs
}

func TestBrowserScrapeReadsOnlySelectedSubtreesAndPreservesSemantics(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	a.config.AllowedRoots = []string{"/library"}
	under := putScrapeFixtureAsset(t, ctx, a, "asset_under", "/library/Show/Show.S01E01.mkv", "active")
	nested := putScrapeFixtureAsset(t, ctx, a, "asset_nested", "/library/Show/Sub/Extra.mkv", "active")
	putScrapeFixtureAsset(t, ctx, a, "asset_removed", "/library/Show/Show.S01E02.mkv", "removed")
	putScrapeFixtureAsset(t, ctx, a, "asset_sibling", "/library/Show2/Other.mkv", "active")
	putScrapeFixtureAsset(t, ctx, a, "asset_outside", "/library/Film.mkv", "active")
	// A row outside the selection that cannot decode into Asset must not be read.
	// The old full-table scan failed here; the path-indexed query never touches it.
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO library_asset(id,payload,updated_at,record_kind,path,state) VALUES(?,?,?,?,?,?)`,
		"asset_broken", `{"id":123}`, now(), "asset", "/elsewhere/broken.mkv", "active"); err != nil {
		t.Fatal(err)
	}
	existing, err := a.enqueue(ctx, "scrape", map[string]string{"id": under.ID}, id("wf_"))
	if err != nil {
		t.Fatal(err)
	}

	out, err := a.browserScrape(ctx, []string{"/library/Show"})
	if err != nil {
		t.Fatalf("scrape selected subtree: %v", err)
	}
	jobs := scrapeFixtureJobs(t, out)
	if len(jobs) != 2 {
		t.Fatalf("selected subtree jobs = %d, want 2 (removed/sibling/outside excluded): %+v", len(jobs), jobs)
	}
	ids := map[string]int{}
	var existingJobs, newJobs int
	for _, job := range jobs {
		var payload struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(job.Payload, &payload)
		ids[payload.ID]++
		if job.ID == existing.ID {
			existingJobs++
		} else {
			newJobs++
		}
	}
	if ids[under.ID] != 1 || ids[nested.ID] != 1 || existingJobs != 1 || newJobs != 1 {
		t.Fatalf("scrape jobs ids=%v existing=%d new=%d", ids, existingJobs, newJobs)
	}

	// Overlapping selections must not enqueue the same nested asset twice.
	out, err = a.browserScrape(ctx, []string{"/library/Show", "/library/Show/Sub"})
	if err != nil {
		t.Fatalf("overlapping selection: %v", err)
	}
	if jobs = scrapeFixtureJobs(t, out); len(jobs) != 2 {
		t.Fatalf("overlapping selection jobs = %d, want 2", len(jobs))
	}
	var queued int
	if err = a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE kind='scrape' AND state='queued'`).Scan(&queued); err != nil || queued != 2 {
		t.Fatalf("queued scrape jobs = %d, %v", queued, err)
	}
}

func TestBrowserScrapeRejectsMissingAndOversizedSelections(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	a.config.AllowedRoots = []string{"/library"}

	if _, err := a.browserScrape(ctx, []string{"/library/Missing"}); err == nil || scrapeErrorCode(err) != "FILE_MEDIA_UNIDENTIFIED" {
		t.Fatalf("missing selection error = %v", err)
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 201; i++ {
		asset := Asset{ID: fmt.Sprintf("asset_big_%03d", i), Path: fmt.Sprintf("/library/Big/file-%03d.mkv", i), State: "active", Media: catalog.Media{ID: 1002, MediaType: "movie"}}
		if err = txPut(ctx, tx, "asset", asset.ID, asset); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = a.browserScrape(ctx, []string{"/library/Big"}); err == nil || scrapeErrorCode(err) != "FILE_SELECTION_LIMIT" {
		t.Fatalf("oversized selection error = %v", err)
	}
}

func TestBrowserScrapeRootSelectionCoversAllAbsolutePaths(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	a.config.AllowedRoots = []string{"/"}
	inside := putScrapeFixtureAsset(t, ctx, a, "asset_root_inside", "/library/Show/E01.mkv", "active")
	outside := putScrapeFixtureAsset(t, ctx, a, "asset_root_outside", "/other/Show/E02.mkv", "active")
	putScrapeFixtureAsset(t, ctx, a, "asset_root_removed", "/library/Show/E03.mkv", "removed")
	out, err := a.browserScrape(ctx, []string{"/"})
	if err != nil {
		t.Fatalf("root scrape: %v", err)
	}
	jobs := scrapeFixtureJobs(t, out)
	if len(jobs) != 2 {
		t.Fatalf("root selection jobs = %d, want 2: %+v", len(jobs), jobs)
	}
	ids := map[string]bool{}
	for _, job := range jobs {
		var payload struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(job.Payload, &payload)
		ids[payload.ID] = true
	}
	if !ids[inside.ID] || !ids[outside.ID] {
		t.Fatalf("root selection ids = %v", ids)
	}
}

func BenchmarkBrowserScrapeSelectedSubtree(b *testing.B) {
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	a.pluginBuiltinDisabled = true
	b.Cleanup(func() { _ = a.Close() })
	a.config.AllowedRoots = []string{"/library"}
	ctx := context.Background()
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		asset := Asset{ID: fmt.Sprintf("asset_bulk_%04d", i), Path: fmt.Sprintf("/library/Bulk/file-%04d.mkv", i), State: "active", Media: catalog.Media{ID: 1003, MediaType: "movie"}}
		if err = txPut(ctx, tx, "asset", asset.ID, asset); err != nil {
			tx.Rollback()
			b.Fatal(err)
		}
	}
	selected := Asset{ID: "asset_selected", Path: "/library/Show/Target.mkv", State: "active", Media: catalog.Media{ID: 1004, MediaType: "movie"}}
	if err = txPut(ctx, tx, "asset", selected.ID, selected); err != nil {
		tx.Rollback()
		b.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err = a.browserScrape(ctx, []string{"/library/Show"}); err != nil {
			b.Fatal(err)
		}
	}
}
