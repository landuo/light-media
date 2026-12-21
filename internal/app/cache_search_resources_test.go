package app

import (
	"encoding/json"
	"fmt"
	"testing"

	"light-media/internal/sites"
)

func searchCacheResourcesFixture(count int) ([]sites.Resource, map[string]string) {
	resources := make([]sites.Resource, 0, count)
	queries := make(map[string]string, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("res-%04d", i)
		resources = append(resources, sites.Resource{
			ID: id, SiteID: "site-a", Title: fmt.Sprintf("测试影片 %04d (2024) 1080p", i),
			Subtitle: "WEB-DL H265", Size: int64(1+i) << 30, Seeders: 10 + i, Leechers: i,
			PublishedAt: "2026-12-20T10:00:00+08:00", DetailsURL: "https://site.invalid/details/" + id,
			Resolution: "1080p", Codec: "H265", Source: "WEB-DL",
		})
		queries[id] = "测试影片"
	}
	return resources, queries
}

func TestCacheSearchResourcesWritesEveryPublicRow(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	resources, queries := searchCacheResourcesFixture(4)
	if err := a.cacheSearchResources(ctx, resources, queries, 2, "movie:123"); err != nil {
		t.Fatal(err)
	}
	for _, resource := range resources {
		var raw []byte
		if err := a.Store.DB.QueryRowContext(ctx, `SELECT payload FROM cache_entry WHERE id=?`, resource.SiteID+":"+resource.ID).Scan(&raw); err != nil {
			t.Fatalf("resource %s not cached: %v", resource.ID, err)
		}
		got, err := decodeCachedResource(raw)
		if err != nil || got.Resource.ID != resource.ID || got.Query != "测试影片" || got.Page != 2 || got.MediaKey != "movie:123" {
			t.Fatalf("resource %s cached as %+v, err=%v", resource.ID, got, err)
		}
	}
	var contexts int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT count(*) FROM download_context WHERE id LIKE 'search_resource:site-a:%'`).Scan(&contexts); err != nil || contexts != 0 {
		t.Fatalf("native resource rows left %d download contexts, err=%v", contexts, err)
	}
	// Repeating the same page must update in place rather than duplicate rows.
	if err := a.cacheSearchResources(ctx, resources, queries, 2, "movie:123"); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT count(*) FROM cache_entry WHERE record_kind='resource'`).Scan(&rows); err != nil || rows != len(resources) {
		t.Fatalf("cached rows = %d, want %d, err=%v", rows, len(resources), err)
	}
}

type cachedResourceRow struct {
	Resource struct {
		ID string `json:"id"`
	} `json:"resource"`
	Query    string `json:"query"`
	Page     int    `json:"page"`
	MediaKey string `json:"media_key"`
}

func decodeCachedResource(raw []byte) (cachedResourceRow, error) {
	var row cachedResourceRow
	err := json.Unmarshal(raw, &row)
	return row, err
}

func BenchmarkCacheSearchResources(b *testing.B) {
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	a.pluginBuiltinDisabled = true
	b.Cleanup(func() { _ = a.Close() })
	resources, queries := searchCacheResourcesFixture(256)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err = a.cacheSearchResources(ctx, resources, queries, 1, "movie:123"); err != nil {
			b.Fatal(err)
		}
	}
}
