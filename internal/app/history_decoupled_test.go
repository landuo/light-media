package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A successful history row with no asset/receipt can still be reorganized. Its
// recorded destination is replaced and a new record is written from the source.
func TestHistoryRedoWithoutAssetReplacesRecordedDestination(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	media := importFixture(t, a, "movie")
	plan, _ := historyParityPlan(t, a, source, target, "unavailable", "Old Film", "succeeded", "imported", "Old.mkv")
	oldTarget := plan.Files[0].Target
	importWrite(t, oldTarget, []byte("old destination"))
	var historyID string
	for _, item := range historyParityReadPage(t, a, "page_size=100").Items {
		if item.Source == plan.Files[0].Source {
			historyID = item.ID
		}
	}
	if historyID == "" {
		t.Fatal("legacy history row missing")
	}
	out, err := a.manualOrganize(ctx, manualOrganizeRequest{
		HistoryIDs: []string{historyID}, TargetPath: target, Mode: "hardlink",
		MediaType: "movie", TMDBID: media.ID, Scraping: importFlag(false),
	})
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 || out.Items[0].JobID == "" {
		t.Fatalf("history redo without asset = %+v, %v", out, err)
	}
	next, job := historyUpsertAttempt(t, a, out.Items[0].JobID)
	if next.IntentID != "" || next.ReorganizeAssetID != "" {
		t.Fatalf("history redo reused ownership: %+v", next)
	}
	reorgRunJob(t, a, job)
	if _, err := os.Stat(oldTarget); !os.IsNotExist(err) {
		t.Fatalf("recorded old destination was not replaced: %v", err)
	}
	if _, err := os.Stat(next.Files[0].Target); err != nil {
		t.Fatalf("new destination was not published: %v", err)
	}
	var status int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT status FROM transferhistory WHERE src=?`, plan.Files[0].Source).Scan(&status); err != nil || status != 1 {
		t.Fatalf("redo history status=%d err=%v", status, err)
	}
}

// Deleting history with the recorded source and library file selected must not
// be blocked by changed snapshots, a stale asset owner or a download record.
// The media files and history row are removed by their recorded paths.
func TestHistoryDeleteIgnoresOwnershipAndSnapshotChanges(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	media := importFixture(t, a, "movie")
	path := filepath.Join(source, "Owned.2024.mkv")
	importWrite(t, path, []byte("source video"))
	out, err := a.manualOrganize(ctx, manualOrganizeRequest{
		Paths: []string{path}, TargetPath: target, Mode: "hardlink",
		MediaType: "movie", TMDBID: media.ID, Scraping: importFlag(false),
	})
	if err != nil || out.Failed != 0 || out.Submitted != 1 {
		t.Fatalf("setup organize = %+v, %v", out, err)
	}
	plan, job := historyUpsertAttempt(t, a, out.Items[0].JobID)
	reorgRunJob(t, a, job)
	mediaPath := plan.Files[0].Target
	item, err := a.transferHistoryItem(ctx, plan.Files[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	// Replace the media files with different inodes and change their content.
	// A changed snapshot or owner must not stop a history delete.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	importWrite(t, path, []byte("changed source video"))
	if err := os.Remove(mediaPath); err != nil {
		t.Fatal(err)
	}
	importWrite(t, mediaPath, []byte("changed library video"))
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT OR REPLACE INTO reservations(media_key,season,episode,intent_id) VALUES(?,?,?,?)`, mediaKey(media), 0, 0, "foreign-intent"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, item, historyDeleteRequest{Confirm: true, FileID: item.executionFileID(), DeleteSource: true, DeleteTarget: true}); err != nil {
		t.Fatalf("history delete depended on ownership/snapshot state: %v", err)
	}
	for _, removed := range []string{path, mediaPath} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("recorded media file was not removed: %s %v", removed, err)
		}
	}
	if _, err := a.transferHistoryItem(ctx, plan.Files[0].ID); err == nil {
		t.Fatal("history row remained")
	}
}
