package app

import (
	"os"
	"path/filepath"
	"testing"
)

func nativeMovedDirectoryHistoryFixture(t *testing.T) (*App, transferHistoryItem, importReceipt) {
	t.Helper()
	a, source, target := importTestApp(t)
	nativeMoveFixture(t, a)
	disc := filepath.Join(source, "History.Move.2024.BluRay")
	importWrite(t, filepath.Join(disc, "BDMV", "STREAM", "00001.m2ts"), []byte("native moved history disc"))
	importWrite(t, filepath.Join(disc, "BDMV", "index.bdmv"), []byte("native moved history index"))
	if err := os.Mkdir(filepath.Join(disc, "CERTIFICATE"), 0750); err != nil {
		t.Fatal(err)
	}
	out, err := a.manualOrganize(t.Context(), manualOrganizeRequest{Paths: []string{disc}, MediaType: "movie", TMDBID: 123, TargetPath: target, Mode: "move", Scraping: importFlag(false)})
	if err != nil || out.Failed != 0 || out.Submitted != 1 || len(out.Items) != 1 {
		t.Fatalf("actual directory move submission: %+v %v", out, err)
	}
	plan, job := historyUpsertAttempt(t, a, out.Items[0].JobID)
	runEpisodeGroupJob(t, a, job)
	item, err := a.transferHistoryItem(t.Context(), plan.Files[0].ID)
	if err != nil || item.Status != "success" || item.Mode != "move" {
		t.Fatalf("actual directory move history: %+v %v", item, err)
	}
	var receipt importReceipt
	if err = a.Store.Get(t.Context(), "import_receipt", plan.ID+"/"+plan.Files[0].ID, &receipt); err != nil || receipt.DirectoryMoveState != "completed" || receipt.MoveSourceSnapshot == nil || receipt.SourceSnapshot != planSnapshot(plan.Files[0]) {
		t.Fatalf("missing actual native empty-container evidence: %+v %v", receipt, err)
	}
	current, entries, err := snapshotOriginalDirectory(disc)
	if err != nil || current != *receipt.MoveSourceSnapshot || current == receipt.SourceSnapshot || !sameInode(current, receipt.SourceSnapshot) {
		t.Fatal("move did not freeze its own empty-container source change", current, receipt, err)
	}
	for _, entry := range entries {
		if !entry.Directory {
			t.Fatal("native move left a file in the source tree", entry)
		}
	}
	return a, item, receipt
}

func TestImportMoveDirectoryHistoryReconcilesMissingSourceOutsideCurrentRoots(t *testing.T) {
	a, item, _ := nativeMovedDirectoryHistoryFixture(t)
	if err := os.RemoveAll(item.Source); err != nil {
		t.Fatal(err)
	}
	// Removing an old source setting must not block a no-delete reconciliation
	// of the exact directory move which already completed.
	a.config.AllowedRoots = nil
	_, exists, err := a.historySourceForRemoval(t.Context(), item)
	if err != nil || exists {
		t.Fatal("completed missing directory was treated as a fresh deletion", exists, err)
	}
	importWrite(t, filepath.Join(item.Source, "new.mkv"), []byte("unrelated new source"))
	if _, _, err = a.historySourceForRemoval(t.Context(), item); err == nil {
		t.Fatal("absence proof granted deletion of recreated directory")
	}
}
