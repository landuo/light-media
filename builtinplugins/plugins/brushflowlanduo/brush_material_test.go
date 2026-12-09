package brushflowlanduo

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// A single release whose material cannot be downloaded must not fail the round:
// the original plugin treats the .torrent fetch as best effort and keeps going.
type brushMaterialHost struct {
	globalPartialHost
	attempts int
	added    int
}

func (*brushMaterialHost) Sites(context.Context) ([]Site, error) {
	return []Site{{ID: 1, Name: "UBits"}}, nil
}

func (*brushMaterialHost) Downloaders(context.Context) ([]Downloader, error) {
	return []Downloader{{Name: "qb", Kind: "qbittorrent", Active: true}}, nil
}

func (*brushMaterialHost) Torrents(context.Context, string) ([]DownloadState, error) { return nil, nil }
func (*brushMaterialHost) TransferInfo(context.Context) ([]Transfer, error)          { return nil, nil }
func (*brushMaterialHost) Sleep(context.Context, time.Duration) error                { return nil }
func (*brushMaterialHost) RandomTag() string                                         { return "marker" }
func (*brushMaterialHost) Event(context.Context, Event) error                        { return nil }

func (*brushMaterialHost) Browse(context.Context, int, bool) ([]Row, error) {
	return []Row{
		{"title": "first", "site_name": "UBits", "brush_material_id": "material-1"},
		{"title": "second", "site_name": "UBits", "brush_material_id": "material-2"},
	}, nil
}

func (h *brushMaterialHost) Download(_ context.Context, _ Task, candidate, _ Row, _ string) (string, error) {
	h.attempts++
	if text(candidate["brush_material_id"]) == "material-1" {
		return "", errBrushMaterialUnavailable
	}
	h.added++
	return fmt.Sprintf("hash-%d", h.added), nil
}

func TestBrushSkipsUnavailableMaterial(t *testing.T) {
	ctx := t.Context()
	task := Task{Row{"id": "ubits", "name": "UBits", "site_id": 1, "downloader": "qb", "enabled": true}}
	host := &brushMaterialHost{globalPartialHost: globalPartialHost{data: map[string]json.RawMessage{}}}
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})
	if err := core.Brush(ctx, task.ID()); err != nil {
		t.Fatalf("Brush failed over a single unavailable material: %v", err)
	}
	if host.attempts != 2 || host.added != 1 {
		t.Fatalf("attempts=%d added=%d, want two candidates and one addition", host.attempts, host.added)
	}
	runs, err := core.runs(ctx, task.ID())
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected one run report, got %v (%v)", runs, err)
	}
	report := row(runs[0])
	if report["success"] != true || report["error"] != nil {
		t.Fatalf("one skipped candidate must not fail the round: %v", report)
	}
	if got := number(row(report["reason_counts"])[errBrushMaterialUnavailable.Error()]); got != 1 {
		t.Fatalf("reason count = %v, want one skipped candidate (%v)", got, report["reason_counts"])
	}
}
