package brushflowlanduo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	sdk "light-media/builtinplugins/internal/sdk"
)

type ownershipBatchHost struct {
	promotionHost
	denied           map[string]bool
	deleted          map[string]bool
	batchReannounce  [][]string
	singleReannounce [][]string
	batchDeletes     [][]string
	singleDeletes    [][]string
}

func (h *ownershipBatchHost) Torrents(context.Context, string) ([]DownloadState, error) {
	out := make([]DownloadState, 0, len(h.torrents))
	for _, d := range h.torrents {
		if !h.deleted[torrentHash(d)] {
			out = append(out, d)
		}
	}
	return out, nil
}

func (h *ownershipBatchHost) deniedSelection(hashes []string) bool {
	for _, hash := range hashes {
		if h.denied[hash] {
			return true
		}
	}
	return false
}

func (h *ownershipBatchHost) Reannounce(_ context.Context, _ string, hashes []string) error {
	selected := append([]string{}, hashes...)
	if len(selected) > 1 {
		h.batchReannounce = append(h.batchReannounce, selected)
	} else {
		h.singleReannounce = append(h.singleReannounce, selected)
	}
	if h.deniedSelection(selected) {
		return brushOwnershipDenied{err: errors.New("host: DOWNLOAD_NOT_MANAGED")}
	}
	return nil
}

func (h *ownershipBatchHost) Delete(_ context.Context, _ string, hashes []string, _ bool) (bool, error) {
	selected := append([]string{}, hashes...)
	if len(selected) > 1 {
		h.batchDeletes = append(h.batchDeletes, selected)
	} else {
		h.singleDeletes = append(h.singleDeletes, selected)
	}
	if h.deniedSelection(selected) {
		return false, brushOwnershipDenied{err: errors.New("host: DOWNLOAD_NOT_MANAGED")}
	}
	for _, hash := range selected {
		h.deleted[hash] = true
	}
	return true, nil
}

func ownershipTask() Task {
	return Task{Row{"id": "ubits", "name": "UBits", "site_id": 3, "downloader": "qb", "enabled": true,
		"seed_time": 1, "del_no_free": false, "check_interval": 5, "timezone_offset": 0}}
}

func ownershipState(hash string, tags string, now time.Time) DownloadState {
	return DownloadState{Kind: "qbittorrent", Raw: Row{
		"hash": hash, "name": "title-" + hash, "tags": tags,
		"progress": 1, "seeding_time": 7200, "total_size": 1 << 30,
		"added_on": now.Unix() - 7200, "completion_on": now.Unix() - 7200,
		"downloaded": 1 << 20, "uploaded": 1 << 20, "ratio": 1, "state": "stalledUP",
	}}
}

func ownershipRecord(hash string, now time.Time) Row {
	return Row{
		"task_id": "ubits", "task_name": "UBits", "site": 3, "site_name": "家园",
		"title": "title-" + hash, "size": 1 << 30, "deleted": false,
		"hit_and_run": false, "add_on": float64(now.Unix() - 7200),
		"downloaded": 1 << 20, "uploaded": 1 << 20, "ratio": 1,
	}
}

func TestOwnershipDeniedSeedDoesNotBlockBatchOrRepeatFailures(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 31, 1, 0, 0, 0, time.FixedZone("CST", 8*3600))
	const ownedA, ownedB, legacy = "owned-a", "owned-b", "legacy"
	task := ownershipTask()
	host := &ownershipBatchHost{
		promotionHost: promotionHost{now: now, data: map[string]json.RawMessage{}},
		denied:        map[string]bool{legacy: true},
		deleted:       map[string]bool{},
	}
	tags := func(hash string) string {
		if hash == legacy {
			return GlobalTag
		}
		return "已整理, " + GlobalTag + ", " + task.Tag()
	}
	for _, hash := range []string{ownedA, ownedB, legacy} {
		host.torrents = append(host.torrents, ownershipState(hash, tags(hash), now))
	}
	records := Rows{}
	for _, hash := range []string{ownedA, ownedB, legacy} {
		records[hash] = ownershipRecord(hash, now)
	}
	if err := host.Put(ctx, taskKey(task.ID(), "torrents"), records); err != nil {
		t.Fatal(err)
	}
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})

	if err := core.Check(ctx, task.ID(), true); err != nil {
		t.Fatalf("first check should isolate the unowned seed instead of failing: %v", err)
	}
	if !host.deleted[ownedA] || !host.deleted[ownedB] || host.deleted[legacy] {
		t.Fatalf("expected only the proven seeds deleted: %v", host.deleted)
	}
	if len(host.batchReannounce) != 1 || len(host.batchReannounce[0]) != 3 {
		t.Fatalf("expected one full ownership verification batch before isolation: %v", host.batchReannounce)
	}
	if len(host.singleReannounce) != 3 {
		t.Fatalf("expected per-hash reannounce fallback for all three hashes: %v", host.singleReannounce)
	}
	for _, batch := range host.batchDeletes {
		if slices.Contains(batch, legacy) {
			t.Fatalf("the unowned seed reached a delete batch: %v", host.batchDeletes)
		}
	}
	if len(host.batchDeletes) != 1 || len(host.batchDeletes[0]) != 2 {
		t.Fatalf("expected the proven pair to be deleted as one batch: %v", host.batchDeletes)
	}
	stored, err := core.records(ctx, task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	if !truth(stored.Values[ownedA]["deleted"]) || !truth(stored.Values[ownedB]["deleted"]) || truth(stored.Values[legacy]["deleted"]) {
		t.Fatalf("wrong deletion records: %v", stored.Values)
	}
	if !truth(stored.Values[legacy]["ownership_unverified"]) || !truth(stored.Values[legacy]["ownership_denied_at"]) {
		t.Fatalf("the unowned seed was not marked for review: %v", stored.Values[legacy])
	}
	runs, err := core.runs(ctx, task.ID())
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected one run report: %v %v", runs, err)
	}
	report := row(runs[0])
	if report["success"] != true || report["deleted_count"] != float64(2) || report["ownership_skipped_count"] != float64(1) {
		t.Fatalf("expected a successful report with the skipped seed counted: %v", report)
	}

	// The next scheduled check must not retry the unowned seed or report a
	// failure. It stays visible as active until it is repaired or removed.
	beforeBatchReannounce := len(host.batchReannounce)
	beforeBatchDeletes := len(host.batchDeletes)
	if err := core.Check(ctx, task.ID(), true); err != nil {
		t.Fatalf("second check should skip the unowned seed without failing: %v", err)
	}
	if len(host.batchReannounce) != beforeBatchReannounce || len(host.batchDeletes) != beforeBatchDeletes {
		t.Fatalf("unowned seed was retried on the next check: %v %v", host.batchReannounce, host.batchDeletes)
	}
	runs, err = core.runs(ctx, task.ID())
	if err != nil || len(runs) != 2 {
		t.Fatalf("expected a second run report: %v %v", runs, err)
	}
	if report = row(runs[0]); report["success"] != true || report["ownership_skipped_count"] != float64(1) {
		t.Fatalf("the skipped seed should be reported without failing: %v", report)
	}

	// Repairing the source-generated marker makes the host accept the seed
	// again. The record is retried and deleted on the next check.
	for i := range host.torrents {
		if torrentHash(host.torrents[i]) == legacy {
			host.torrents[i].Raw["tags"] = "已整理, " + GlobalTag + ", " + task.Tag()
		}
	}
	delete(host.denied, legacy)
	if err := core.Check(ctx, task.ID(), true); err != nil {
		t.Fatalf("repaired seed check failed: %v", err)
	}
	stored, err = core.records(ctx, task.ID(), "torrents")
	if err != nil {
		t.Fatal(err)
	}
	if !truth(stored.Values[legacy]["deleted"]) || truth(stored.Values[legacy]["ownership_unverified"]) {
		t.Fatalf("repaired seed was not retried and deleted: %v", stored.Values[legacy])
	}
}

func TestOwnershipDenialClassification(t *testing.T) {
	codedError := func(code string) error {
		return &hostCodedTestError{code: code}
	}
	for _, err := range []error{
		wrapOwnershipDenied(codedError("DOWNLOAD_NOT_MANAGED")),
		wrapOwnershipDenied(&sdk.Error{Code: "DOWNLOAD_NOT_MANAGED"}),
		wrapOwnershipDenied(fmt.Errorf("wrapped: %w", codedError("DOWNLOAD_NOT_MANAGED"))),
	} {
		if !ownershipDenied(err) {
			t.Fatalf("ownership denial was not classified: %T %v", err, err)
		}
	}
	if ownershipDenied(wrapOwnershipDenied(codedError("DOWNLOADER_FAILED"))) {
		t.Fatal("a non-ownership host error was classified as ownership denial")
	}
	if hostErrorCode(codedError("DOWNLOAD_NOT_MANAGED")) != "DOWNLOAD_NOT_MANAGED" {
		t.Fatal("host error code was not read through the in-process interface")
	}
	if hostErrorCode(&sdk.Error{Code: "DOWNLOAD_NOT_MANAGED"}) != "DOWNLOAD_NOT_MANAGED" {
		t.Fatal("host error code was not read through the worker protocol error")
	}
}

type hostCodedTestError struct{ code string }

func (e *hostCodedTestError) Error() string         { return "host: " + e.code }
func (e *hostCodedTestError) HostErrorCode() string { return e.code }
