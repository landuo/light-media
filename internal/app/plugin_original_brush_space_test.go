package app

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	native "light-media/internal/plugins/iyuuautoseed/native"
)

func TestBrushTorrentReservationUsesEffectiveFilesystem(t *testing.T) {
	zero, left, size, total, completed := int64(0), int64(9), int64(20), int64(25), int64(12)
	relation := func(path string) brushVolumeRelation {
		switch path {
		case "/target", "/target-alias":
			return brushVolumeTarget
		case "/other":
			return brushVolumeOther
		}
		return brushVolumeUnknown
	}
	for _, tc := range []struct {
		name, kind string
		row        brushSpaceTorrent
		want       int64
		denied     bool
	}{
		{"qB same device alias", "qbittorrent", brushSpaceTorrent{SavePath: "/target", DownloadPath: "/target-alias", AmountLeft: &left, Size: &size}, 9, false},
		{"qB reserve temp", "qbittorrent", brushSpaceTorrent{SavePath: "/other", DownloadPath: "/target", AmountLeft: &left}, 9, false},
		{"qB reserve completed move", "qbittorrent", brushSpaceTorrent{SavePath: "/target", DownloadPath: "/other", AmountLeft: &left, Size: &size, TotalSize: &total}, 20, false},
		{"qB already moving", "qbittorrent", brushSpaceTorrent{SavePath: "/target", DownloadPath: "/other", AmountLeft: &zero, State: "moving", TotalSize: &total}, 25, false},
		{"qB reserve from selected and completed bytes", "qbittorrent", brushSpaceTorrent{SavePath: "/target", Size: &size, Completed: &completed}, 8, false},
		{"qB fully known off target", "qbittorrent", brushSpaceTorrent{SavePath: "/other", DownloadPath: "/other"}, 0, false},
		{"qB completed", "qbittorrent", brushSpaceTorrent{AmountLeft: &zero}, 0, false},
		{"qB unknown remaining", "qbittorrent", brushSpaceTorrent{SavePath: "/target"}, 0, true},
		{"qB unknown path", "qbittorrent", brushSpaceTorrent{AmountLeft: &left}, 0, true},
		{"qB metadata downloading", "qbittorrent", brushSpaceTorrent{SavePath: "/target", State: "metaDL", AmountLeft: &zero, Size: &zero}, 0, true},
		{"TR remaining", "transmission", brushSpaceTorrent{TRDirectory: "/target", TRAmountLeft: &left}, 9, false},
		{"TR off target", "transmission", brushSpaceTorrent{TRDirectory: "/other"}, 0, false},
		{"TR unknown remaining", "transmission", brushSpaceTorrent{TRDirectory: "/target"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := brushTorrentReservation(tc.row, tc.kind, relation)
			if got != tc.want || (err != nil) != tc.denied {
				t.Fatalf("reservation=%d error=%v, want %d with denied=%v", got, err, tc.want, tc.denied)
			}
		})
	}
}

func TestOriginalBrushAvailableCapacityReadsEntireDaemonAndOnlyProbesManagedPaths(t *testing.T) {
	ctx := context.Background()
	a := newTestApp(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.brushRoots = []string{root}
	destination := filepath.Join(root, "target")
	other := filepath.Join(root, "other")
	for _, dir := range []string{destination, other} {
		if err = os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	symlink := filepath.Join(root, "link")
	if err = os.Symlink(other, symlink); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/torrents/info" || r.ParseForm() != nil || len(r.Form) != 0 {
			t.Error("expected a complete read-only qB listing")
			http.Error(w, "unexpected endpoint or selector", http.StatusBadRequest)
			return
		}
		rows := []map[string]any{{"save_path": "/unmanaged-other", "amount_left": math.MaxInt64}}
		if calls.Add(1) == 2 {
			rows = append(rows, map[string]any{"save_path": other + "/", "amount_left": math.MaxInt64})
		}
		if err := json.NewEncoder(w).Encode(rows); err != nil {
			t.Error(err)
		}
	}))
	defer daemon.Close()
	client, err := native.NewIYUUClient(native.Config{ID: "owned", Kind: "qbittorrent", BaseURL: daemon.URL}, native.IYUUOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err = a.originalBrushAvailableCapacity(ctx, client, "qbittorrent", symlink); pluginErrorCode(err) != "FILE_ROOT_REJECTED" || calls.Load() != 0 {
		t.Fatalf("symlink used as capacity probe: err=%v calls=%d", err, calls.Load())
	}
	available, err := a.originalBrushAvailableCapacity(ctx, client, "qbittorrent", destination)
	if err != nil || available <= 0 {
		t.Fatalf("unmanaged bytes reserved on target filesystem: available=%d err=%v", available, err)
	}
	available, err = a.originalBrushAvailableCapacity(ctx, client, "qbittorrent", destination)
	if err != nil || available != 0 || calls.Load() != 2 {
		t.Fatalf("same-device bytes were not reserved: available=%d calls=%d error=%v", available, calls.Load(), err)
	}
}
