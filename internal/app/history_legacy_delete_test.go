package app

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func historyTestPlanFile(t *testing.T, a *App, item transferHistoryItem) (ImportPlan, PlanFile, int) {
	t.Helper()
	ctx := t.Context()
	var plan ImportPlan
	if err := a.Store.Get(ctx, "import_plan", item.PlanID, &plan); err != nil {
		t.Fatal(err)
	}
	for index, file := range plan.Files {
		if file.ID == item.executionFileID() {
			return plan, file, index
		}
	}
	t.Fatalf("plan file %s not found", item.executionFileID())
	return plan, PlanFile{}, -1
}

// historyTestDropReceiptAndOwners turns a normal fixture row into the migrated
// 1277/1278/1279 shape: plan and archived metadata remain, but no publication
// receipt and no managed_file/library_asset rows exist.
func historyTestDropReceiptAndOwners(t *testing.T, a *App, item transferHistoryItem) (ImportPlan, PlanFile) {
	t.Helper()
	ctx := t.Context()
	plan, file, _ := historyTestPlanFile(t, a, item)
	var asset Asset
	assetErr := a.assetAtPath(ctx, item.Target, &asset)
	if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM import_receipt WHERE id=?`, plan.ID+"/"+file.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM managed_file WHERE id=?`, tokenHash(item.Target)); err != nil {
		t.Fatal(err)
	}
	if assetErr == nil {
		if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM library_asset WHERE id=?`, asset.ID); err != nil {
			t.Fatal(err)
		}
	}
	return plan, file
}

func historyTestStripImportMeta(t *testing.T, a *App, item transferHistoryItem) {
	t.Helper()
	ctx := t.Context()
	if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM import_meta WHERE id=?`, item.PlanID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE transferhistory SET src_fileitem=json_remove(src_fileitem,'$._import_meta') WHERE id=?`, item.ID); err != nil {
		t.Fatal(err)
	}
}

// historyTestMakeBlockedLegacyRow builds the 1476 shape: a failed plan with no
// target, root, metadata or receipts; the history row's physical destination
// remains in dest while dest_fileitem is JSON null as produced by migration.
func historyTestMakeBlockedLegacyRow(t *testing.T, a *App, item transferHistoryItem) {
	t.Helper()
	ctx := t.Context()
	plan, file, index := historyTestPlanFile(t, a, item)
	historyTestDropReceiptAndOwners(t, a, item)
	plan.Files[index].Target = ""
	plan.Files[index].Method = ""
	plan.Files[index].Status = "blocked"
	plan.Files[index].AssetID = ""
	plan.RootID = ""
	plan.DirectorySourceVersion = 0
	plan.State = "failed"
	plan.IntentID = ""
	if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	historyTestStripImportMeta(t, a, item)
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE transferhistory SET src_fileitem=json_set(COALESCE(src_fileitem,'{}'),'$.job_id','migrated','$.asset_id','','$.root_id',''), dest_fileitem='null' WHERE id=?`, item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM plugin_record WHERE kind='native_directory_selection' AND id=?`, plan.ID); err != nil {
		t.Fatal(err)
	}
	_ = file
}

func TestHistoryDeletionLegacyTargetWithoutReceiptUsesPlanSnapshot(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, _, _ := historyTestPlanFile(t, a, item)
	if _, err := a.archiveImportMeta(ctx, plan.ID, false); err != nil {
		t.Fatal(err)
	}
	var metaCount int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM import_meta WHERE id=?`, plan.ID).Scan(&metaCount); err != nil || metaCount != 0 {
		t.Fatalf("fixture metadata should be archived: %d, %v", metaCount, err)
	}
	historyTestDropReceiptAndOwners(t, a, item)
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteTarget: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("legacy target deletion: %v", err)
	}
	if _, err := os.Stat(item.Target); !os.IsNotExist(err) {
		t.Fatalf("legacy target still present: %v", err)
	}
	if _, err := os.Stat(item.Source); err != nil {
		t.Fatalf("target-only deletion changed source: %v", err)
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("history row retained: %v", err)
	}
	var receipt historyTargetRemoval
	if err := a.Store.Get(ctx, "history_target_removal", item.executionFileID(), &receipt); err != nil || receipt.State != "completed" || !receipt.File.Deleted {
		t.Fatalf("legacy target receipt: %+v, %v", receipt, err)
	}
}

func TestHistoryDeletionLegacyTargetWithoutReceiptRefusesChangedTarget(t *testing.T) {
	a, item := historyRemovalFixture(t)
	historyTestDropReceiptAndOwners(t, a, item)
	if err := os.Remove(item.Target); err != nil {
		t.Fatal(err)
	}
	const replacement = "replacement target bytes"
	importWrite(t, item.Target, []byte(replacement))
	selected, err := a.transferHistoryDeleteSelection(t.Context(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.deleteTransferHistory(t.Context(), selected, historyDeleteRequest{Confirm: true, DeleteTarget: true, FileID: item.executionFileID()})
	if fileCode(err) != "FILE_SNAPSHOT_CHANGED" {
		t.Fatalf("changed legacy target should be refused, got %v", err)
	}
	if got, err := os.ReadFile(item.Target); err != nil || string(got) != replacement {
		t.Fatalf("replacement target was changed: %v", err)
	}
	if _, err := a.transferHistoryResolveID(t.Context(), item.ID); err != nil {
		t.Fatalf("failed deletion must retain history: %v", err)
	}
}

func TestHistoryDeletionLegacyTargetWithoutReceiptRefusesTakeover(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, file, _ := historyTestPlanFile(t, a, item)
	if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM import_receipt WHERE id=?`, plan.ID+"/"+file.ID); err != nil {
		t.Fatal(err)
	}
	var owned managedFile
	if err := a.Store.Get(ctx, "managed_file", tokenHash(item.Target), &owned); err != nil {
		t.Fatal(err)
	}
	owned.AssetID = "replacement-owner"
	if err := a.Store.Put(ctx, "managed_file", tokenHash(item.Target), owned); err != nil {
		t.Fatal(err)
	}
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteTarget: true, FileID: item.executionFileID()})
	if fileCode(err) != "HISTORY_TARGET_CHANGED" {
		t.Fatalf("taken-over legacy target should be refused, got %v", err)
	}
	if _, err := os.Stat(item.Target); err != nil {
		t.Fatalf("taken-over target was touched: %v", err)
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); err != nil {
		t.Fatalf("failed deletion must retain history: %v", err)
	}
}

func TestHistoryDeletionLegacyNullDestinationHonorsBothFiles(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	historyTestMakeBlockedLegacyRow(t, a, item)
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if selected.deleteFiles == nil || !selected.deleteFiles.source || !selected.deleteFiles.target {
		t.Fatalf("migrated null dest_fileitem must honor the stored destination: %+v", selected.deleteFiles)
	}
	if _, err := a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteSource: true, DeleteTarget: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("migrated target+source deletion: %v", err)
	}
	for _, path := range []string{item.Target, item.Source} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected migrated file removed %s: %v", path, err)
		}
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("history row retained: %v", err)
	}
	var receipt historyTargetRemoval
	if err := a.Store.Get(ctx, "history_target_removal", item.executionFileID(), &receipt); err != nil || receipt.State != "completed" || !receipt.File.Deleted {
		t.Fatalf("migrated target receipt: %+v, %v", receipt, err)
	}
}

func TestHistoryDeletionLegacyMissingTargetRecordsAbsent(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	historyTestMakeBlockedLegacyRow(t, a, item)
	if err := os.Remove(item.Target); err != nil {
		t.Fatal(err)
	}
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteSource: true, DeleteTarget: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("migrated absent target + source deletion: %v", err)
	}
	if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
		t.Fatalf("expected source removed: %v", err)
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("history row retained: %v", err)
	}
	var receipt historyTargetRemoval
	if err := a.Store.Get(ctx, "history_target_removal", item.executionFileID(), &receipt); err != nil || receipt.State != "absent" || receipt.File.Deleted {
		t.Fatalf("migrated absent target receipt: %+v, %v", receipt, err)
	}
}

func TestHistoryDeletionLegacySourceResumesWithoutImportMeta(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, _, index := historyTestPlanFile(t, a, item)
	// Simulate the production 1476 state: the source-removal receipt was
	// written as "deleting", then the old code failed in
	// originalHistoryFrozenItem because import_meta no longer exists.
	historyTestDropReceiptAndOwners(t, a, item)
	plan.IntentID = ""
	if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	historyTestStripImportMeta(t, a, item)
	_ = index
	sourceSnapshot, err := snapshotTransferPath(item.Source)
	if err != nil {
		t.Fatal(err)
	}
	stuck := historySourceRemoval{HistoryID: item.executionFileID(), State: "deleting", File: assetRemovalFile{
		Path: item.Source, Kind: "source", Snapshot: sourceSnapshot, Quarantine: ".light-media-remove-legacy1476.part",
	}}
	if err := a.Store.Put(ctx, "history_source_removal", item.executionFileID(), stuck); err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, item, historyDeleteRequest{Confirm: true, DeleteSource: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("legacy source resume: %v", err)
	}
	if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
		t.Fatalf("expected source removed: %v", err)
	}
	if _, err := os.Stat(item.Target); err != nil {
		t.Fatalf("source-only deletion touched target: %v", err)
	}
	var final historySourceRemoval
	if err := a.Store.Get(ctx, "history_source_removal", item.executionFileID(), &final); err != nil || final.State != "completed" || !final.File.Deleted {
		t.Fatalf("legacy source receipt: %+v, %v", final, err)
	}
}

func TestHistoryDeletionSourceToleratesStaleDevice(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, _, index := historyTestPlanFile(t, a, item)
	device, err := historyDirectoryDevice(filepath.Dir(item.Source))
	if err != nil {
		t.Fatal(err)
	}
	stale := device + 7919
	plan.Files[index].Device = stale
	if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, item, historyDeleteRequest{Confirm: true, DeleteSource: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("stale-device source deletion: %v", err)
	}
	if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
		t.Fatalf("expected source removed: %v", err)
	}
	if _, err := os.Stat(item.Target); err != nil {
		t.Fatalf("source-only deletion touched target: %v", err)
	}
}

func TestHistoryDeletionSourceStaleDeviceStillRefusesChangedInode(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, _, index := historyTestPlanFile(t, a, item)
	device, err := historyDirectoryDevice(filepath.Dir(item.Source))
	if err != nil {
		t.Fatal(err)
	}
	plan.Files[index].Device = device + 7919
	if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(item.Source); err != nil {
		t.Fatal(err)
	}
	const replacement = "changed legacy source"
	importWrite(t, item.Source, []byte(replacement))
	_, err = a.deleteTransferHistory(ctx, item, historyDeleteRequest{Confirm: true, DeleteSource: true, FileID: item.executionFileID()})
	if fileCode(err) != "FILE_SNAPSHOT_CHANGED" {
		t.Fatalf("changed source should still be refused: %v", err)
	}
	if got, err := os.ReadFile(item.Source); err != nil || string(got) != replacement {
		t.Fatalf("replacement source was changed: %v", err)
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); err != nil {
		t.Fatalf("failed deletion must retain history: %v", err)
	}
}

func TestHistoryDeletionStaleDeviceReceiptAllowsTargetAndSource(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, file, _ := historyTestPlanFile(t, a, item)
	device, err := historyDirectoryDevice(filepath.Dir(item.Target))
	if err != nil {
		t.Fatal(err)
	}
	stale := device + 7919
	var receipt importReceipt
	if err := a.Store.Get(ctx, "import_receipt", plan.ID+"/"+file.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	receipt.StageSnapshot.Device = stale
	receipt.SourceSnapshot.Device = stale
	if err := a.Store.Put(ctx, "import_receipt", plan.ID+"/"+file.ID, receipt); err != nil {
		t.Fatal(err)
	}
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteSource: true, DeleteTarget: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("stale-device receipt deletion: %v", err)
	}
	for _, path := range []string{item.Target, item.Source} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected file removed %s: %v", path, err)
		}
	}
	var removal historyTargetRemoval
	if err := a.Store.Get(ctx, "history_target_removal", item.executionFileID(), &removal); err != nil || removal.State != "completed" || removal.File.Snapshot.Device != device {
		t.Fatalf("target receipt should carry current device %d: %+v, %v", device, removal, err)
	}
}

func TestHistoryDeletionStaleDeviceReceiptStillRefusesChangedTarget(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	plan, file, _ := historyTestPlanFile(t, a, item)
	device, err := historyDirectoryDevice(filepath.Dir(item.Target))
	if err != nil {
		t.Fatal(err)
	}
	var receipt importReceipt
	if err := a.Store.Get(ctx, "import_receipt", plan.ID+"/"+file.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	receipt.StageSnapshot.Device = device + 7919
	receipt.SourceSnapshot.Device = device + 7919
	if err := a.Store.Put(ctx, "import_receipt", plan.ID+"/"+file.ID, receipt); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(item.Target); err != nil {
		t.Fatal(err)
	}
	const replacement = "changed target under stale receipt"
	importWrite(t, item.Target, []byte(replacement))
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteTarget: true, FileID: item.executionFileID()})
	if fileCode(err) != "FILE_SNAPSHOT_CHANGED" {
		t.Fatalf("changed target should be refused: %v", err)
	}
	if got, err := os.ReadFile(item.Target); err != nil || string(got) != replacement {
		t.Fatalf("replacement target was changed: %v", err)
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); err != nil {
		t.Fatalf("failed deletion must retain history: %v", err)
	}
}

func TestHistoryDeletionLegacyRetryResumesStuckSourceAndDeletesTarget(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	historyTestMakeBlockedLegacyRow(t, a, item)
	sourceSnapshot, err := snapshotTransferPath(item.Source)
	if err != nil {
		t.Fatal(err)
	}
	stuck := historySourceRemoval{HistoryID: item.executionFileID(), State: "deleting", File: assetRemovalFile{
		Path: item.Source, Kind: "source", Snapshot: sourceSnapshot, Quarantine: ".light-media-remove-legacy1476.part",
	}}
	if err := a.Store.Put(ctx, "history_source_removal", item.executionFileID(), stuck); err != nil {
		t.Fatal(err)
	}
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteSource: true, DeleteTarget: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("legacy retry with stuck source receipt: %v", err)
	}
	for _, path := range []string{item.Target, item.Source} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected migrated file removed %s: %v", path, err)
		}
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("history row retained: %v", err)
	}
}

func TestHistoryDeletionLegacyAbsentSourceOutsideAllowedRootsIsAbsent(t *testing.T) {
	a, item := historyRemovalFixture(t)
	ctx := t.Context()
	historyTestDropReceiptAndOwners(t, a, item)
	if err := os.Remove(item.Source); err != nil {
		t.Fatal(err)
	}
	// The historic download directory is no longer configured. Absence must be
	// recorded, not rejected as an unauthorized source path.
	a.config.AllowedRoots = nil
	a.invalidateSettings()
	selected, err := a.transferHistoryDeleteSelection(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteTransferHistory(ctx, selected, historyDeleteRequest{Confirm: true, DeleteSource: true, FileID: item.executionFileID()}); err != nil {
		t.Fatalf("absent legacy source outside allowed roots: %v", err)
	}
	if _, err := os.Stat(item.Target); err != nil {
		t.Fatalf("source-only deletion touched target: %v", err)
	}
	if _, err := a.transferHistoryResolveID(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("history row retained: %v", err)
	}
	var receipt historySourceRemoval
	if err := a.Store.Get(ctx, "history_source_removal", item.executionFileID(), &receipt); err != nil || receipt.State != "absent" {
		t.Fatalf("legacy absent source receipt: %+v, %v", receipt, err)
	}
}
