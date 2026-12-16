package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"light-media/internal/download"
)

func TestDownloaderClientCacheReusesSessionAndInvalidatesOnSettingsChange(t *testing.T) {
	var logins atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "fixture", Path: "/"})
			io.WriteString(w, "Ok.")
		case "/api/v2/torrents/info":
			if _, err := r.Cookie("SID"); err != nil {
				http.Error(w, "not logged in", http.StatusForbidden)
				return
			}
			io.WriteString(w, "[]")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	app := &App{}
	downloader := DownloaderConfig{Config: download.Config{ID: "cache-test", Kind: "qbittorrent", BaseURL: server.URL, Username: "user", Password: "password"}}
	ctx := context.Background()
	first, err := app.downloadClient(downloader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = first.List(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := app.downloadClient(downloader)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("downloader client was rebuilt without a configuration change")
	}
	if _, err = second.List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logins.Load(); got != 1 {
		t.Fatalf("login count = %d, want 1", got)
	}
	app.invalidateSettings()
	third, err := app.downloadClient(downloader)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("settings invalidation reused the old downloader client")
	}
	if _, err = third.List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logins.Load(); got != 2 {
		t.Fatalf("login count after invalidation = %d, want 2", got)
	}
}

func TestDirectoryDownloaderCycleReusesTaskList(t *testing.T) {
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/torrents/info" {
			lists.Add(1)
			io.WriteString(w, "[]")
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	app := &App{}
	downloader := DownloaderConfig{Config: download.Config{ID: "cycle-test", Kind: "qbittorrent", BaseURL: server.URL, APIKey: "fixture"}}
	client, err := app.downloadClient(downloader)
	if err != nil {
		t.Fatal(err)
	}
	ctx := withDirectoryDownloaderCycle(context.Background())
	if _, err = app.directoryDownloaderTasks(ctx, client, downloader.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = app.directoryDownloaderTasks(ctx, client, downloader.ID); err != nil {
		t.Fatal(err)
	}
	if got := lists.Load(); got != 1 {
		t.Fatalf("directory poll listed the downloader %d times in one cycle, want 1", got)
	}
}
