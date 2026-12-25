package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"light-media/internal/download"
)

func compactTaskProgress(t *testing.T, result any) float64 {
	t.Helper()
	instances := result.(map[string]any)["instances"].([]map[string]any)
	if len(instances) != 1 {
		t.Fatalf("instances: %+v", instances)
	}
	tasks, _ := instances[0]["tasks"].([]download.Task)
	if len(tasks) != 1 {
		t.Fatalf("tasks: %+v", instances[0])
	}
	return tasks[0].Progress
}

func TestCompactDownloadInstancesCacheServesWarmPollsAndRefreshesStale(t *testing.T) {
	a, _, _ := importTestApp(t)
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			http.NotFound(w, r)
			return
		}
		n := calls.Add(1)
		task := workflowTask(strings.Repeat("a", 40), .5)
		if n > 1 {
			task["progress"] = .9
		}
		task["state"], task["tags"] = "downloading", "light-media"
		workflowJSON(w, []any{task})
	}))
	defer server.Close()
	a.config.Downloaders = []DownloaderConfig{{Config: download.Config{ID: "qb", Kind: "qb", BaseURL: server.URL}}}
	ctx := context.Background()

	// Cold miss polls synchronously and still returns the task strip.
	first, err := a.downloadListCompact(ctx, "qb", 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := compactTaskProgress(t, first); got != .5 || calls.Load() != 1 {
		t.Fatalf("cold poll: progress=%v calls=%d", got, calls.Load())
	}
	// A warm poll is served from the cache without touching the downloader.
	second, err := a.downloadListCompact(ctx, "qb", 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := compactTaskProgress(t, second); got != .5 || calls.Load() != 1 {
		t.Fatalf("warm poll: progress=%v calls=%d", got, calls.Load())
	}

	// Age the cached entry past the freshness window: the call returns the
	// stale snapshot immediately and one background refresh updates the cache.
	key := a.downloadInstancesCacheKey("qb")
	a.Store.downloadInstanceCacheMu.Lock()
	entry := a.Store.downloadInstanceCache[key]
	if entry == nil {
		a.Store.downloadInstanceCacheMu.Unlock()
		t.Fatal("compact poll did not populate the cache")
	}
	entry.fetchedAt = time.Now().Add(-time.Minute)
	a.Store.downloadInstanceCacheMu.Unlock()
	stale, err := a.downloadListCompact(ctx, "qb", 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := compactTaskProgress(t, stale); got != .5 {
		t.Fatalf("stale poll was not served from cache: %v", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		next, err := a.downloadListCompact(ctx, "qb", 200, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := compactTaskProgress(t, next); got == .9 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background refresh did not update cache (calls=%d)", calls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatalf("stale cache did not trigger a poll: calls=%d", calls.Load())
	}

	// A local mutation drops the cached poll so the next reload is fresh.
	a.invalidateDownloadInstances()
	before := calls.Load()
	if _, err := a.downloadListCompact(ctx, "qb", 200, 0); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before+1 {
		t.Fatalf("invalidation did not force a poll: before=%d after=%d", before, calls.Load())
	}
}

func TestDownloadInstancesPollEnabledDownloadersConcurrently(t *testing.T) {
	a, _, _ := importTestApp(t)
	entered := make(chan string, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	handler := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v2/torrents/info" {
				http.NotFound(w, r)
				return
			}
			entered <- name
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			workflowJSON(w, []any{})
		}
	}
	serverA := httptest.NewServer(handler("qb-a"))
	defer serverA.Close()
	serverB := httptest.NewServer(handler("qb-b"))
	defer serverB.Close()
	defer releaseAll()
	a.config.Downloaders = []DownloaderConfig{
		{Config: download.Config{ID: "qb-a", Kind: "qb", BaseURL: serverA.URL}},
		{Config: download.Config{ID: "qb-b", Kind: "qb", BaseURL: serverB.URL}},
	}

	type outcome struct {
		result any
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := a.downloadListCompact(context.Background(), "", 200, 0)
		done <- outcome{result, err}
	}()
	// Both downloaders must be polled before either request may finish; a
	// sequential implementation can never fill both entries.
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case name := <-entered:
			seen[name] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("downloaders were not polled concurrently; entered=%v", seen)
		}
	}
	if !seen["qb-a"] || !seen["qb-b"] {
		t.Fatalf("entered downloaders: %v", seen)
	}
	releaseAll()
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatal(out.err)
		}
		instances := out.result.(map[string]any)["instances"].([]map[string]any)
		if len(instances) != 2 || instances[0]["id"] != "qb-a" || instances[1]["id"] != "qb-b" {
			t.Fatalf("instances order: %+v", instances)
		}
		for _, instance := range instances {
			if instance["error"] != nil {
				t.Fatalf("unexpected downloader error: %+v", instance)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("compact listing did not finish after downloaders were released")
	}
}

func TestDownloadInstancesCacheKeyTracksSettingsAndSelector(t *testing.T) {
	a, _, _ := importTestApp(t)
	a.config.Downloaders = []DownloaderConfig{
		{Config: download.Config{ID: "qb", Kind: "qb", BaseURL: "http://127.0.0.1:1"}},
		{Config: download.Config{ID: "tr", Kind: "tr", BaseURL: "http://127.0.0.1:2"}},
	}
	all := a.downloadInstancesCacheKey("")
	selected := a.downloadInstancesCacheKey("qb")
	if all == selected {
		t.Fatal("selector did not change the compact instance cache key")
	}
	// Changing a downloader's connection parameters cannot reuse the old poll.
	a.config.Downloaders[0].BaseURL = "http://127.0.0.1:3"
	if changed := a.downloadInstancesCacheKey(""); changed == all {
		t.Fatal("edited downloader reused the compact instance cache key")
	}
	// The key is a digest; connection details are not embedded in it.
	if strings.Contains(all, "127.0.0.1") || len(all) != 64 {
		t.Fatalf("unexpected cache key shape: %q", all)
	}
}
