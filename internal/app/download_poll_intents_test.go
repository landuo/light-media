package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"light-media/internal/download"
)

// pollTagPeer is an owned qBittorrent wire fixture for the download poll. It
// serves one task and journals every tag write the poll actually sends. The
// addTags check follows sameHash so the 40/64 prefix cases exercise the real
// poll path instead of failing at the fixture.
type pollTagPeer struct {
	mu       sync.Mutex
	taskHash string
	progress float64
	tags     []string
	writes   [][]string
	lists    atomic.Int32
	failList bool
}

func (p *pollTagPeer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v2/torrents/info":
		p.lists.Add(1)
		p.mu.Lock()
		failList, hash, progress := p.failList, p.taskHash, p.progress
		tags := append([]string(nil), p.tags...)
		p.mu.Unlock()
		if failList {
			http.Error(w, "owned list failure", http.StatusServiceUnavailable)
			return
		}
		workflowJSON(w, []any{map[string]any{
			"hash": hash, "name": "Owned.2024.mkv", "save_path": "/downloads",
			"content_path": "/downloads/Owned.2024.mkv", "total_size": 1024,
			"completed": int64(1024 * progress), "progress": progress,
			"state": "uploading", "tags": strings.Join(tags, ","),
		}})
	case "/api/v2/torrents/addTags":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if !sameHash(r.Form.Get("hashes"), p.taskHash) {
			http.Error(w, "wrong hash", http.StatusBadRequest)
			return
		}
		tags := strings.Split(r.Form.Get("tags"), ",")
		p.writes = append(p.writes, tags)
		p.tags = append(p.tags, tags...)
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func (p *pollTagPeer) setProgress(progress float64) {
	p.mu.Lock()
	p.progress = progress
	p.mu.Unlock()
}

func (p *pollTagPeer) setFailList(fail bool) {
	p.mu.Lock()
	p.failList = fail
	p.mu.Unlock()
}

func (p *pollTagPeer) listCount() int { return int(p.lists.Load()) }

func (p *pollTagPeer) writeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.writes)
}

func (p *pollTagPeer) lastWrite() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.writes) == 0 {
		return nil
	}
	return append([]string(nil), p.writes[len(p.writes)-1]...)
}

func startPollTagPeer(t *testing.T, taskHash string, progress float64, tags ...string) (*pollTagPeer, *httptest.Server) {
	t.Helper()
	peer := &pollTagPeer{taskHash: taskHash, progress: progress, tags: tags}
	server := httptest.NewServer(http.HandlerFunc(peer.serveHTTP))
	t.Cleanup(server.Close)
	return peer, server
}

func pollTestDownloader(id, baseURL string) DownloaderConfig {
	return DownloaderConfig{
		Config:       download.Config{ID: id, Kind: "qb", BaseURL: baseURL, APIKey: "fixture"},
		Name:         id,
		DownloadPath: "/downloads",
	}
}

func pollSetDownloaders(t *testing.T, a *App, downloaders ...DownloaderConfig) {
	t.Helper()
	a.config.Downloaders = downloaders
	if len(downloaders) > 0 {
		a.config.DefaultDownloader = downloaders[0].ID
	}
	a.invalidateSettings()
}

// insertPollImportedHistory inserts imported intent history directly so a test
// can put a large number of newer rows ahead of one old intent without paying
// for hundreds of Store.Put transactions.
func insertPollImportedHistory(t *testing.T, a *App, downloaderID string, count int, updatedAt, keyPrefix string, hashBase int) {
	t.Helper()
	_, err := a.Store.DB.ExecContext(context.Background(), `WITH RECURSIVE seq(n) AS (
		SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?
	)
	INSERT INTO downloadhistory(uid,payload,updated_at,record_kind)
	SELECT ?||n,
		json_object('id',?||n,'state','imported','downloader_id',?,'hash',printf('%040x',n+?)),
		?,'intent'
	FROM seq`, count, keyPrefix, keyPrefix, downloaderID, hashBase, updatedAt)
	if err != nil {
		t.Fatal(err)
	}
}

// A downloader without any intent must not be listed by pollDownloads. The
// directory rule case is the regression guard: its downloader is still polled
// by pollDirectoryFilesFor, so adding it as a poll candidate only bought an
// extra, empty List RPC.
func TestPollDownloadsSkipsListWithoutIntent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		directory bool
	}{
		{name: "empty"},
		{name: "directory rule without intent", directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t)
			peer, server := startPollTagPeer(t, strings.Repeat("a", 40), 1, "light-media")
			d := pollTestDownloader("poll-idle", server.URL)
			pollSetDownloaders(t, a, d)
			if tc.directory {
				a.config.Directories = []DirectoryRule{{
					ID: "poll-rule", Name: "poll rule", DownloaderID: d.ID, DownloadPath: d.DownloadPath,
					RootID: "root", MediaType: "movie", MonitorType: "downloader", Enabled: true,
				}}
				a.invalidateSettings()
			}
			if err := a.pollDownloads(context.Background()); err != nil {
				t.Fatal(err)
			}
			if peer.listCount() != 0 {
				t.Fatalf("poll listed the downloader %d times without any intent, want 0", peer.listCount())
			}
		})
	}
}

func TestPollDownloadsProgressesActiveIntent(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	hash := strings.Repeat("b", 40)
	peer, server := startPollTagPeer(t, hash, 1, "light-media")
	d := pollTestDownloader("poll-active", server.URL)
	pollSetDownloaders(t, a, d)
	intent := Intent{ID: "poll-active-intent", Hash: hash, DownloaderID: d.ID, State: "accepted", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	// Progress below 1 keeps the poll on the progress path; the loaded task is
	// delivered to saveIntentProgress instead of being treated as imported.
	peer.setProgress(.5)
	if err := a.pollDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	var current Intent
	if err := a.Store.Get(ctx, "intent", intent.ID, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "downloading" || current.Progress != .5 {
		t.Fatalf("active intent did not advance: state=%s progress=%v", current.State, current.Progress)
	}
	if peer.listCount() != 1 || peer.writeCount() != 0 {
		t.Fatalf("active poll list=%d writes=%d, want 1 and 0", peer.listCount(), peer.writeCount())
	}
}

func TestPollDownloadsMarksMatchingImportedIntent(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	hash := strings.Repeat("c", 40)
	peer, server := startPollTagPeer(t, hash, 1, "light-media")
	d := pollTestDownloader("poll-imported", server.URL)
	pollSetDownloaders(t, a, d)
	intent := Intent{ID: "poll-imported-intent", Hash: hash, State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	if err := a.pollDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if peer.writeCount() != 1 || !reflect.DeepEqual(peer.lastWrite(), []string{"已整理"}) {
		t.Fatalf("matching imported intent tag writes = %d %v", peer.writeCount(), peer.lastWrite())
	}
	// Once the task carries the tag, the next poll must neither rewrite it nor
	// decode the imported intent again.
	if err := a.pollDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if peer.writeCount() != 1 {
		t.Fatalf("already tagged torrent was written again: %d", peer.writeCount())
	}
}

func TestPollDownloadsImportedTagRequiresCompleteAndRunning(t *testing.T) {
	t.Run("incomplete task", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		hash := strings.Repeat("d", 40)
		peer, server := startPollTagPeer(t, hash, .99, "light-media")
		d := pollTestDownloader("poll-partial", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-partial-intent", Hash: hash, State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 0 {
			t.Fatalf("incomplete torrent was tagged: %v", peer.lastWrite())
		}
		peer.setProgress(1)
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("completed torrent tag writes = %d, want 1", peer.writeCount())
		}
	})
	t.Run("paused automation", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		hash := strings.Repeat("e", 40)
		peer, server := startPollTagPeer(t, hash, 1, "light-media")
		d := pollTestDownloader("poll-paused", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-paused-intent", Hash: hash, State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.setControl(ctx, true); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 0 {
			t.Fatalf("paused automation tagged a torrent: %v", peer.lastWrite())
		}
		if err := a.setControl(ctx, false); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("resumed automation tag writes = %d, want 1", peer.writeCount())
		}
	})
}

// TransferChain's all-history-hit fallback must still find an imported intent
// that older-import limits would hide: both when the same downloader has more
// than 500 newer imported rows and when other downloaders crowd it out of a
// global recent window.
func TestPollDownloadsFindsImportedIntentBeyondRecentHistory(t *testing.T) {
	t.Run("same downloader", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		hash := strings.Repeat("f", 40)
		peer, server := startPollTagPeer(t, hash, 1, "light-media")
		d := pollTestDownloader("poll-history", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-old-import", Hash: hash, State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.DB.ExecContext(ctx, `UPDATE downloadhistory SET updated_at='2020-01-01T00:00:00Z' WHERE uid=?`, intent.ID); err != nil {
			t.Fatal(err)
		}
		insertPollImportedHistory(t, a, d.ID, 501, "2026-12-01T00:00:00Z", "recent-same-", 1000)
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("old imported intent beyond 500 newer rows tag writes = %d, want 1", peer.writeCount())
		}
	})
	t.Run("crowded out of global recent window", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		hash := strings.Repeat("9", 40)
		peer, server := startPollTagPeer(t, hash, 1, "light-media")
		d := pollTestDownloader("poll-old-downloader", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-crowded-import", Hash: hash, State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.DB.ExecContext(ctx, `UPDATE downloadhistory SET updated_at='2020-01-01T00:00:00Z' WHERE uid=?`, intent.ID); err != nil {
			t.Fatal(err)
		}
		// The 501 newer rows belong to an unconfigured downloader, so only the
		// old intent's own downloader can be listed here.
		insertPollImportedHistory(t, a, "recent-only", 501, "2026-12-01T00:00:00Z", "recent-other-", 2000)
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("old downloader outside recent window tag writes = %d, want 1", peer.writeCount())
		}
	})
}

func TestPollDownloadsImportedHashPrefixAndNearMiss(t *testing.T) {
	t.Run("40 intent matches 64 task", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		taskHash := strings.Repeat("a", 64)
		peer, server := startPollTagPeer(t, taskHash, 1, "light-media")
		d := pollTestDownloader("poll-prefix-40", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-prefix-40-intent", Hash: taskHash[:40], State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("40-character imported hash did not match 64-character task: writes=%d", peer.writeCount())
		}
	})
	t.Run("64 intent matches 40 task", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		taskHash := strings.Repeat("b", 40)
		peer, server := startPollTagPeer(t, taskHash, 1, "light-media")
		d := pollTestDownloader("poll-prefix-64", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-prefix-64-intent", Hash: taskHash + strings.Repeat("c", 24), State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("64-character imported hash did not match 40-character task: writes=%d", peer.writeCount())
		}
	})
	t.Run("uppercase imported hash still matches", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		taskHash := strings.Repeat("a", 40)
		peer, server := startPollTagPeer(t, taskHash, 1, "light-media")
		d := pollTestDownloader("poll-uppercase", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-uppercase-intent", Hash: strings.ToUpper(taskHash), State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 1 {
			t.Fatalf("uppercase imported hash did not match lowercase task: writes=%d", peer.writeCount())
		}
	})
	t.Run("non-matching imported history", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		taskHash := strings.Repeat("d", 40)
		peer, server := startPollTagPeer(t, taskHash, 1, "light-media")
		d := pollTestDownloader("poll-nomatch", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-nomatch-intent", Hash: strings.Repeat("e", 40), State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.listCount() != 1 {
			t.Fatalf("imported history downloader list count = %d, want 1", peer.listCount())
		}
		if peer.writeCount() != 0 {
			t.Fatalf("non-matching imported intent was tagged: %v", peer.lastWrite())
		}
	})
	t.Run("64 intent sharing a 40 prefix with a 64 task is a near miss", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		taskHash := strings.Repeat("f", 64)
		peer, server := startPollTagPeer(t, taskHash, 1, "light-media")
		d := pollTestDownloader("poll-near-miss", server.URL)
		pollSetDownloaders(t, a, d)
		intent := Intent{ID: "poll-near-miss-intent", Hash: taskHash[:40] + strings.Repeat("0", 24), State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
		if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
			t.Fatal(err)
		}
		if err := a.pollDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if peer.writeCount() != 0 {
			t.Fatalf("64/64 near-miss sharing only the 40 prefix was tagged: %v", peer.lastWrite())
		}
	})
}

func TestPollDownloadsListFailureRecordsActiveIntentOnly(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	hash := strings.Repeat("7", 40)
	peer, server := startPollTagPeer(t, hash, 1, "light-media")
	peer.setFailList(true)
	d := pollTestDownloader("poll-fail", server.URL)
	pollSetDownloaders(t, a, d)
	active := Intent{ID: "poll-fail-active", Hash: hash, State: "accepted", DownloaderID: d.ID}
	imported := Intent{ID: "poll-fail-imported", Hash: hash, State: "imported", DownloaderID: d.ID, DownloaderSnapshot: downloaderSnapshot(d)}
	for _, in := range []Intent{active, imported} {
		if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.pollDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	var gotActive, gotImported Intent
	if err := a.Store.Get(ctx, "intent", active.ID, &gotActive); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Get(ctx, "intent", imported.ID, &gotImported); err != nil {
		t.Fatal(err)
	}
	if gotActive.Error == "" {
		t.Fatal("active intent kept no error after a failed List")
	}
	if gotActive.State != "accepted" {
		t.Fatalf("active intent changed state on failed List: %s", gotActive.State)
	}
	if gotImported.Error != "" || gotImported.State != "imported" {
		t.Fatalf("imported history was rewritten by a failed List: error=%q state=%s", gotImported.Error, gotImported.State)
	}
}
