package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	fnosSuccessLibGUID  = "0123456789abcdef0123456789abcdef"
	fnosSuccessRootGUID = "abcdef0123456789abcdef0123456789"
)

type fnosSuccessFixture struct {
	app     *App
	ctx     context.Context
	video   string
	asset   Asset
	job     Job
	started chan struct{}
	release chan struct{}
	server  *httptest.Server
}

func newFNOSSuccessFixture(t *testing.T, blockPath string) *fnosSuccessFixture {
	t.Helper()
	a, _, target := importTestApp(t)
	ctx := context.Background()
	identity := importFixture(t, a, "movie")
	video := filepath.Join(target, "movies", "movie.mkv")
	importWrite(t, video, []byte("synthetic movie"))
	asset := Asset{ID: "asset-fnos-success", RootID: "root", Media: identity, Path: video, State: "present", ScrapeState: "scraped", FNOSState: "unverified", CreatedAt: now()}
	if err := a.Store.Put(ctx, "asset", asset.ID, asset); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	write := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if blockPath != "" && path == blockPath {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		switch path {
		case "/v/api/v1/sys/version":
			write(w, map[string]string{"version": "0.9.8", "mediasrvVersion": "0.9.8"})
		case "/v/api/v1/login":
			write(w, map[string]string{"token": "synthetic-token"})
		case "/v/api/v1/user/info":
			write(w, map[string]any{"is_admin": 1})
		case "/v/api/v1/mdb/list", "/v/api/v1/mediadb/list":
			write(w, []map[string]any{{"guid": fnosSuccessLibGUID, "name": "Movies", "category": "Movie", "dir_list": []string{target}}})
		case "/v/api/v1/mdb/scan/" + fnosSuccessLibGUID:
			write(w, true)
		case "/v/api/v1/search/list":
			write(w, []map[string]any{{"guid": fnosSuccessRootGUID, "type": "Movie", "title": "测试影片"}})
		case "/v/api/v1/item/" + fnosSuccessRootGUID:
			write(w, map[string]any{"guid": fnosSuccessRootGUID, "ancestor_guid": fnosSuccessLibGUID, "parent_guid": "", "type": "Movie", "title": "测试影片", "trim_id": ""})
		case "/v/api/v1/media/itemfile/" + fnosSuccessRootGUID:
			write(w, []map[string]any{{"item_guid": fnosSuccessRootGUID, "ancestor_guid": fnosSuccessLibGUID, "mdb_guid": fnosSuccessLibGUID, "parent_guid": "", "item_type": "Movie", "file_path": video}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cfg := a.Settings()
	cfg.FNOS = FNConfig{Host: server.URL, Username: "synthetic-user", Password: "synthetic-password", Enabled: true}
	if err := a.saveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	job, err := a.enqueue(ctx, "fnos_sync", map[string]string{"id": asset.ID}, "wf-fnos-success")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='running',generation=1 WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	job.State, job.Generation = "running", 1
	return &fnosSuccessFixture{app: a, ctx: ctx, video: video, asset: asset, job: job, started: started, release: release, server: server}
}

func (f *fnosSuccessFixture) run() <-chan error {
	done := make(chan error, 1)
	go func() { done <- f.app.runFNOSSync(f.ctx, f.job, f.asset.ID) }()
	return done
}

func (f *fnosSuccessFixture) waitStarted(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case <-f.started:
	case err := <-done:
		t.Fatalf("fnOS sync stopped before %s: %v", f.server.URL, err)
	case <-time.After(5 * time.Second):
		t.Fatal("fnOS sync did not reach the blocked endpoint")
	}
}

// A checkAsset state transition to missing during Scan must not be overwritten
// back to present/visible by the sync's pre-network asset snapshot.
func TestFNOSSyncScanSuccessPreservesConcurrentMissingState(t *testing.T) {
	f := newFNOSSuccessFixture(t, "/v/api/v1/mdb/scan/"+fnosSuccessLibGUID)
	done := f.run()
	f.waitStarted(t, done)
	if err := os.Remove(f.video); err != nil {
		t.Fatal(err)
	}
	if err := f.app.checkAsset(f.ctx, f.asset.ID); err != nil {
		t.Fatalf("concurrent checkAsset: %v", err)
	}
	close(f.release)
	if err := <-done; err == nil {
		t.Fatal("sync succeeded after concurrent missing check")
	}
	var final Asset
	if err := f.app.Store.Get(f.ctx, "asset", f.asset.ID, &final); err != nil {
		t.Fatal(err)
	}
	if final.State != "missing_suspected" || final.Error != "首次成功检查未找到视频；保留资产占用，等待复核" {
		t.Fatalf("sync overwrote concurrent missing state: %+v", final)
	}
	if final.FNOSState == "visible" || final.FNOSGUID != "" {
		t.Fatalf("sync claimed fnOS visibility after missing check: %+v", final)
	}
}

// If another sync publishes visible while Verify is in flight, the older
// success path must preserve that newer state/GUID/scan metadata.
func TestFNOSSyncVerifySuccessPreservesConcurrentVisibleSync(t *testing.T) {
	f := newFNOSSuccessFixture(t, "/v/api/v1/media/itemfile/"+fnosSuccessRootGUID)
	done := f.run()
	f.waitStarted(t, done)
	const concurrentScanAt = "2030-01-01T00:00:00Z"
	f.app.importMu.Lock()
	current := Asset{}
	if err := f.app.Store.Get(f.ctx, "asset", f.asset.ID, &current); err != nil {
		f.app.importMu.Unlock()
		t.Fatal(err)
	}
	current.FNOSState = "visible"
	current.FNOSGUID = "concurrent-guid"
	current.FNOSScanAt = concurrentScanAt
	current.FNOSScanScope = "concurrent-scope"
	if err := f.app.Store.Put(f.ctx, "asset", f.asset.ID, current); err != nil {
		f.app.importMu.Unlock()
		t.Fatal(err)
	}
	f.app.importMu.Unlock()
	close(f.release)
	if err := <-done; err != nil {
		t.Fatalf("sync did not complete: %v", err)
	}
	var final Asset
	if err := f.app.Store.Get(f.ctx, "asset", f.asset.ID, &final); err != nil {
		t.Fatal(err)
	}
	if final.FNOSGUID != "concurrent-guid" || final.FNOSState != "visible" || final.FNOSScanAt != concurrentScanAt || final.FNOSScanScope != "concurrent-scope" {
		t.Fatalf("old success snapshot overwrote concurrent fnOS result: %+v", final)
	}
}
