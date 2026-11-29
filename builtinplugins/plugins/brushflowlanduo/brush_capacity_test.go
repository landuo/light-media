package brushflowlanduo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
)

type brushCapacityHost struct {
	brushDownloadLimitHost
	candidates []Row
	failures   map[string]error
	attempted  []string
}

func (h *brushCapacityHost) Browse(context.Context, int, bool) ([]Row, error) {
	return h.candidates, nil
}

func (h *brushCapacityHost) Download(_ context.Context, _ Task, candidate, _ Row, _ string) (string, error) {
	title := text(candidate["title"])
	h.attempted = append(h.attempted, title)
	if err := h.failures[title]; err != nil {
		return "", err
	}
	return "hash-" + title, nil
}

func brushCapacityFixture(candidates []Row, failures map[string]error) *brushCapacityHost {
	return &brushCapacityHost{
		brushDownloadLimitHost: brushDownloadLimitHost{
			globalPartialHost: globalPartialHost{data: map[string]json.RawMessage{}},
			reads:             map[string]int{},
		},
		candidates: candidates,
		failures:   failures,
	}
}

func brushCapacityReport(t *testing.T, core *Core, taskID string) Row {
	t.Helper()
	runs, err := core.runs(t.Context(), taskID)
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected one run report, got %v (%v)", runs, err)
	}
	return row(runs[0])
}

func TestBrushCandidateCapacitySkipsOversizedTorrent(t *testing.T) {
	const gib = 1 << 30
	candidates := []Row{
		{"title": "excluded", "size": 5 * gib},
		{"title": "eligible-too-large", "size": 5 * gib},
		{"title": "eligible-first", "size": 3 * gib},
		{"title": "eligible-at-limit", "size": gib},
		{"title": "eligible-second", "size": gib / 2},
	}
	for _, quota := range []string{"任务", "全局"} {
		t.Run(quota, func(t *testing.T) {
			task := Task{Row{"id": "ubits", "name": "UBits", "site_id": 1, "downloader": "qb", "enabled": true, "include": "^eligible"}}
			settings := Row{"enabled": true}
			if quota == "任务" {
				task.Row["disksize"] = 10
			} else {
				settings["global_disksize"] = 10
			}
			host := brushCapacityFixture(slices.Clone(candidates), nil)
			host.torrents = map[string][]DownloadState{"qb": {{Kind: "qbittorrent", Raw: Row{"total_size": 6 * gib}}}}
			records := Rows{"old": Row{"title": "old", "size": 6 * gib}}
			if err := host.Put(t.Context(), taskKey(task.ID(), "torrents"), records); err != nil {
				t.Fatal(err)
			}
			core := newCore(host, Config{Settings: settings, Tasks: []Task{task}})
			if err := core.Brush(t.Context(), task.ID()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(host.attempted, []string{"eligible-first", "eligible-second"}) {
				t.Fatalf("unexpected download attempts: %v", host.attempted)
			}
			report := brushCapacityReport(t, core, task.ID())
			reasons := row(report["reason_counts"])
			if report["result"] != "completed" || number(report["added_count"]) != 2 || number(report["filtered_count"]) != 3 ||
				len(reasons) != 3 || number(reasons["不符合包含规则"]) != 1 {
				t.Fatalf("unexpected run: %v", report)
			}
			for _, projected := range []float64{11, 10} {
				key := fmt.Sprintf("添加后将达到 %.1f GB，超过%s保种上限 10 GB，等待保种释放", projected, quota)
				if number(reasons[key]) != 1 {
					t.Fatalf("missing capacity reason %q: %v", key, report)
				}
			}
		})
	}
}

func TestBrushCandidateDiskSpaceRejectionPreservesDownloadSlot(t *testing.T) {
	task := Task{Row{"id": "ubits", "name": "UBits", "site_id": 1, "downloader": "qb", "enabled": true, "maxdlcount": 1}}
	stopErr := errors.New("download state is uncertain")
	for _, tc := range []struct {
		name       string
		candidates []Row
		failure    error
		attempted  []string
		wantResult string
		wantAdded  int
		wantErr    error
	}{
		{
			name:       "later torrent fits",
			candidates: []Row{{"title": "blocked"}, {"title": "fits"}, {"title": "after-slot-limit"}},
			failure:    fmt.Errorf("download rejected: %w", errBrushInsufficientSpace),
			attempted:  []string{"blocked", "fits"},
			wantResult: "precondition_blocked",
			wantAdded:  1,
		},
		{
			name:       "every torrent is rejected",
			candidates: []Row{{"title": "blocked"}},
			failure:    errBrushInsufficientSpace,
			attempted:  []string{"blocked"},
			wantResult: "waiting_for_space",
		},
		{
			name:       "unknown outcome stops the run",
			candidates: []Row{{"title": "blocked"}, {"title": "fits"}},
			failure:    stopErr,
			attempted:  []string{"blocked"},
			wantErr:    stopErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := brushCapacityFixture(tc.candidates, map[string]error{"blocked": tc.failure})
			core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})
			err := core.Brush(t.Context(), task.ID())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("unexpected run error: %v", err)
			}
			report := brushCapacityReport(t, core, task.ID())
			if !slices.Equal(host.attempted, tc.attempted) || text(report["result"]) != tc.wantResult ||
				number(report["added_count"]) != float64(tc.wantAdded) {
				t.Fatalf("unexpected run: download attempts %v, report %v", host.attempted, report)
			}
			reasons := row(report["reason_counts"])
			if errors.Is(tc.failure, errBrushInsufficientSpace) && number(reasons[errBrushInsufficientSpace.Error()]) != 1 {
				t.Fatalf("missing disk space reason: %v", report)
			}
			if tc.wantAdded == 1 && number(reasons["同时下载任务数达到上限 1"]) != 1 {
				t.Fatalf("missing download slot reason: %v", report)
			}
		})
	}
}
