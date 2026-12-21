package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// A failed fnOS sync must not write its stale pre-network asset snapshot over
// a newer removal/state change made while the network call ran without importMu.
func TestFNOSSyncErrorDoesNotOverwriteAssetChangedDuringScan(t *testing.T) {
	a, _, target := importTestApp(t)
	ctx := context.Background()
	identity := importFixture(t, a, "movie")
	video := filepath.Join(target, "movies", "movie.mkv")
	importWrite(t, video, []byte("synthetic movie"))
	asset := Asset{ID: "asset-fnos-atomic", RootID: "root", Media: identity, Path: video, State: "present", ScrapeState: "scraped", FNOSState: "unverified", CreatedAt: now()}
	if err := a.Store.Put(ctx, "asset", asset.ID, asset); err != nil {
		t.Fatal(err)
	}
	const libraryGUID = "0123456789abcdef0123456789abcdef"
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
		}
		switch r.URL.Path {
		case "/v/api/v1/sys/version":
			write(map[string]string{"version": "0.9.8", "mediasrvVersion": "0.9.8"})
		case "/v/api/v1/login":
			write(map[string]string{"token": "synthetic-token"})
		case "/v/api/v1/user/info":
			write(map[string]any{"is_admin": 1})
		case "/v/api/v1/mdb/list", "/v/api/v1/mediadb/list":
			write([]map[string]any{{"guid": libraryGUID, "name": "Movies", "category": "Movie", "dir_list": []string{target}}})
		case "/v/api/v1/mdb/scan/" + libraryGUID:
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			write(true)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := a.Settings()
	cfg.FNOS = FNConfig{Host: server.URL, Username: "synthetic-user", Password: "synthetic-password", Enabled: true}
	if err := a.saveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	job, err := a.enqueue(ctx, "fnos_sync", map[string]string{"id": asset.ID}, "wf-fnos-atomic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='running',generation=1 WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	job.State, job.Generation = "running", 1
	done := make(chan error, 1)
	go func() { done <- a.runFNOSSync(ctx, job, asset.ID) }()
	select {
	case <-started:
	case err = <-done:
		t.Fatalf("fnOS sync stopped before scan: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fnOS sync did not request the library scan")
	}
	a.importMu.Lock()
	current := Asset{}
	if err = a.Store.Get(ctx, "asset", asset.ID, &current); err != nil {
		a.importMu.Unlock()
		t.Fatal(err)
	}
	current.State = "removed"
	current.FNOSState = "needs_attention"
	current.Error = "资产已由用户移除；下载源和下载器任务保留"
	if err = a.Store.Put(ctx, "asset", asset.ID, current); err != nil {
		a.importMu.Unlock()
		t.Fatal(err)
	}
	a.importMu.Unlock()
	close(release)
	if err = <-done; err == nil {
		t.Fatal("sync after removal succeeded")
	}
	var final Asset
	if err = a.Store.Get(ctx, "asset", asset.ID, &final); err != nil {
		t.Fatal(err)
	}
	if final.State != "removed" || final.FNOSState != "needs_attention" || final.Error != current.Error {
		t.Fatalf("sync failure overwrote newer asset state: %+v", final)
	}
}
