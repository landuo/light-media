package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
)

// Resolve the actual file represented by a source callback. Auxiliary IDs are
// independent history IDs, while their frozen I/O and intent belong to the
// parent's concrete plan. Never infer this binding from a client pathname.
func (a *App) historyPlannedFile(ctx context.Context, plan ImportPlan, item transferHistoryItem) (PlanFile, bool, string, error) {
	for _, file := range plan.Files {
		if file.ID == item.executionFileID() {
			if file.Source != item.Source {
				return PlanFile{}, false, "", coreDeleteInvalid()
			}
			return file, auxiliaryMaterialKind(file.MaterialKind), plan.ID + "/" + file.ID, nil
		}
	}
	var meta importMetadata
	if err := a.Store.Get(ctx, "import_meta", plan.ID, &meta); err != nil {
		return PlanFile{}, false, "", err
	}
	if err := a.requireNativeDirectoryAuthorizationTx(ctx, a.Store.DB, plan, meta); err != nil {
		return PlanFile{}, false, "", err
	}
	for _, parent := range plan.Files {
		for index, side := range meta.Sidecars[parent.ID] {
			if side.Source != item.Source {
				continue
			}
			// The original producer saved this exact callback key, including
			// for records that predate the history row's callback_id field.
			key := qualitySidecarKey(plan, parent, index)
			var callback originalTransferCallback
			err := a.Store.Get(ctx, "original_transfer_callback", key, &callback)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return PlanFile{}, false, "", err
			}
			if callback.File.ID != item.executionFileID() {
				continue
			}
			if callback.PlanID != plan.ID || callback.ParentFileID != parent.ID || callback.File.ParentFileID != parent.ID || callback.File.Source != item.Source || callback.File.Target != item.Target {
				return PlanFile{}, false, "", coreDeleteInvalid()
			}
			file := originalTransferSideFile(parent, side, index)
			file.ID, file.ParentFileID, file.AssetID = callback.File.ID, parent.ID, parent.AssetID
			return file, true, key, nil
		}
	}
	return PlanFile{}, false, "", coreDeleteInvalid()
}

func sameLifecycleSoftlinkProof(a, b *importSoftlinkProof, shared ...*importSharedDirectoryProof) bool {
	return sameSoftlinkProof(a, b) && (len(shared) == 0 || len(shared) == 2 && sameSharedDirectoryProof(shared[0], shared[1]))
}

type historyTargetRemoval struct {
	HistoryID, PlanID, ReceiptKey, AssetID, RootID string
	SourceSnapshot                                 importSnapshot
	File                                           assetRemovalFile
	State                                          string
}

// historyDirectoryDevice reads the current device of a directory that has
// already been authorized through importDir. It is evidence that a recorded
// device is stale while the rest of a file's identity still matches.
func historyDirectoryDevice(path string) (uint64, error) {
	dir, err := importDir(path, false)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return 0, err
	}
	stamp, err := originalDirectoryIdentity(info)
	if err != nil {
		return 0, err
	}
	return stamp.Device, nil
}

// historySnapshotDeviceDrift accepts exactly one difference: a stale device on
// a regular file. Inode, size and mtime must still match, the current device
// must equal the device of the directory that now contains the file, and
// directory snapshots (which carry a member digest and size) stay exact.
func historySnapshotDeviceDrift(recorded, current importSnapshot, currentDevice uint64) bool {
	if recorded.Directory != "" || current.Directory != "" {
		return false
	}
	if recorded.Device == current.Device || recorded.Inode == 0 || recorded.Inode != current.Inode {
		return false
	}
	if current.Device == 0 || current.Device != currentDevice {
		return false
	}
	return recorded.Size == current.Size && recorded.ModNS == current.ModNS
}

func historySnapshotsAgree(a, b importSnapshot, currentDevice uint64) bool {
	return a == b || historySnapshotDeviceDrift(a, b, currentDevice) || historySnapshotDeviceDrift(b, a, currentDevice)
}

// historySnapshotsMatch keeps exact comparison unless the caller has already
// established that this is a plain regular-file history target/source where
// device-only drift may be reconciled.
func historySnapshotsMatch(a, b importSnapshot, allowDeviceDrift bool, currentDevice uint64) bool {
	if a == b {
		return true
	}
	return allowDeviceDrift && historySnapshotsAgree(a, b, currentDevice)
}

// StorageChain.delete_media_file removes the selected published file. Other
// subtitles/audio remain media files and prevent its parent cleanup. Each
// history therefore uses its own receipt, including the main video history.
func (a *App) removeHistoricalPublishedTarget(ctx context.Context, item transferHistoryItem, plan ImportPlan, file PlanFile, key string, auxiliary bool) error {
	a.importMu.Lock()
	defer a.importMu.Unlock()
	var published importReceipt
	publishedErr := a.Store.Get(ctx, "import_receipt", key, &published)
	if errors.Is(publishedErr, sql.ErrNoRows) {
		// MoviePilot-migrated rows may have a durable plan and history but no
		// publication receipt. Reconcile those from the frozen plan snapshot.
		return a.removeLegacyHistoricalPublishedTarget(ctx, item, plan, file, key, auxiliary)
	}
	if publishedErr != nil {
		return publishedErr
	}
	root, err := a.importRoot(plan.RootID)
	if err != nil {
		return err
	}
	var meta importMetadata
	if err := a.Store.Get(ctx, "import_meta", plan.ID, &meta); err != nil {
		return err
	}
	if err := a.requireNativeDirectoryAuthorizationTx(ctx, a.Store.DB, plan, meta); err != nil {
		return err
	}
	if root.Path != meta.RootPath || file.Target != item.Target || !within(root.Path, file.Target) || file.Target == file.Source {
		return bad("HISTORY_TARGET_CHANGED", "关联文件目标与原整理归属不一致")
	}
	driftAllowed := published.Softlink == nil && published.SharedDirectory == nil && published.StageSnapshot.Directory == ""
	var rootDevice uint64
	if driftAllowed {
		rootDevice, err = historyDirectoryDevice(root.Path)
		if err != nil {
			return err
		}
	}
	sourceMatches := published.SourceSnapshot == planSnapshot(file)
	if !sourceMatches && driftAllowed && (file.Method == "hardlink" || file.Method == "move") {
		sourceMatches = historySnapshotsAgree(published.SourceSnapshot, planSnapshot(file), rootDevice)
	}
	if published.State != "published" || published.Source != file.Source || published.Target != file.Target || !sourceMatches {
		return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
	}
	var owned managedFile
	ownedErr := a.Store.Get(ctx, "managed_file", tokenHash(item.Target), &owned)
	if ownedErr != nil && !errors.Is(ownedErr, sql.ErrNoRows) {
		return ownedErr
	}
	validKind := owned.Kind == "video"
	if auxiliary {
		validKind = auxiliaryMaterialKind(owned.Kind)
	}
	managedSourceMatches := owned.SourceSnapshot == published.SourceSnapshot
	if !managedSourceMatches && driftAllowed && (file.Method == "hardlink" || file.Method == "move") {
		managedSourceMatches = historySnapshotsAgree(owned.SourceSnapshot, published.SourceSnapshot, rootDevice)
	}
	if ownedErr == nil && (!validKind || owned.AssetID != file.AssetID || owned.RootID != plan.RootID || owned.Path != file.Target || !historySnapshotsMatch(owned.Snapshot, published.StageSnapshot, driftAllowed, rootDevice) || !managedSourceMatches || !sameLifecycleSoftlinkProof(owned.Softlink, published.Softlink, owned.SharedDirectory, published.SharedDirectory)) {
		return bad("HISTORY_TARGET_CHANGED", "关联文件已被其他整理结果接管")
	}
	var asset Asset
	assetErr := a.Store.Get(ctx, "asset", file.AssetID, &asset)
	hasAsset := !auxiliary
	if !auxiliary {
		if assetErr != nil {
			return assetErr
		}
		if asset.Path != file.Target || asset.RootID != plan.RootID || asset.SourcePath == file.Target {
			return bad("HISTORY_TARGET_CHANGED", "目标资产路径或原始资源归属已变化")
		}
	}
	return a.removeHistoricalTargetPublication(ctx, item, plan, file, key, root, published, owned, ownedErr == nil, asset, hasAsset, auxiliary, driftAllowed, rootDevice, file.Target)
}

// removeLegacyHistoricalPublishedTarget deletes a migrated target that has no
// import_receipt. The plan file's frozen snapshot is the ownership proof: it
// must still match the current target inode/size/mtime (a stale device is
// accepted only with current-root-device evidence) and no different
// managed_file/library_asset may claim the path. Anything less fails closed.
func (a *App) removeLegacyHistoricalPublishedTarget(ctx context.Context, item transferHistoryItem, plan ImportPlan, file PlanFile, key string, auxiliary bool) error {
	if auxiliary {
		return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
	}
	if item.Target == "" || !importPath(item.Target) || item.Target == file.Source {
		return bad("HISTORY_TARGET_CHANGED", "关联文件目标与原整理归属不一致")
	}
	if file.Target != "" && file.Target != item.Target {
		return bad("HISTORY_TARGET_CHANGED", "关联文件目标与原整理归属不一致")
	}
	if file.Method == "softlink" {
		return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
	}
	var meta importMetadata
	metaErr := a.Store.Get(ctx, "import_meta", plan.ID, &meta)
	metaPresent := metaErr == nil
	if metaErr != nil && !errors.Is(metaErr, sql.ErrNoRows) {
		return metaErr
	}
	if !metaPresent && plan.DirectorySourceVersion != 0 {
		return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少可核对的整理元数据")
	}
	root, err := a.historyLegacyTargetRoot(plan, meta, metaPresent, item)
	if err != nil {
		return err
	}
	if !within(root.Path, item.Target) || item.Target == root.Path {
		return bad("HISTORY_TARGET_CHANGED", "关联文件目标与原整理归属不一致")
	}
	if metaPresent && root.Path != meta.RootPath {
		return bad("HISTORY_TARGET_CHANGED", "关联文件目标与原整理归属不一致")
	}
	if err := a.requireNativeDirectoryAuthorizationTx(ctx, a.Store.DB, plan, meta); err != nil {
		return err
	}
	expected := planSnapshot(file)
	if expected.Inode == 0 || expected.Directory != "" {
		return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
	}
	rootDevice, err := historyDirectoryDevice(root.Path)
	if err != nil {
		return err
	}
	var owned managedFile
	ownedErr := a.Store.Get(ctx, "managed_file", tokenHash(item.Target), &owned)
	if ownedErr != nil && !errors.Is(ownedErr, sql.ErrNoRows) {
		return ownedErr
	}
	hasOwner := ownedErr == nil
	var pathAsset Asset
	pathAssetErr := a.assetAtPath(ctx, item.Target, &pathAsset)
	if pathAssetErr != nil && !errors.Is(pathAssetErr, sql.ErrNoRows) {
		return pathAssetErr
	}
	hasPathAsset := pathAssetErr == nil
	if hasOwner && hasPathAsset && pathAsset.ID != owned.AssetID {
		return bad("HISTORY_TARGET_CHANGED", "关联文件已被其他整理结果接管")
	}
	var asset Asset
	hasAsset := false
	targetSnapshot := expected
	if hasOwner {
		if owned.Kind != "video" || owned.Path != item.Target || owned.RootID != root.ID || owned.Softlink != nil || owned.SharedDirectory != nil {
			return bad("HISTORY_TARGET_CHANGED", "关联文件已被其他整理结果接管")
		}
		if file.AssetID == "" || owned.AssetID != file.AssetID {
			return bad("HISTORY_TARGET_CHANGED", "关联文件已被其他整理结果接管")
		}
		sourceMatches := owned.SourceSnapshot == expected
		if !sourceMatches && (file.Method == "hardlink" || file.Method == "move") {
			sourceMatches = historySnapshotsAgree(owned.SourceSnapshot, expected, rootDevice)
		}
		if !sourceMatches {
			return bad("HISTORY_TARGET_CHANGED", "关联文件已被其他整理结果接管")
		}
		if err := a.Store.Get(ctx, "asset", file.AssetID, &asset); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少可核对的媒体库归属")
			}
			return err
		}
		if asset.Path != item.Target || asset.RootID != root.ID || asset.SourcePath == item.Target {
			return bad("HISTORY_TARGET_CHANGED", "目标资产路径或原始资源归属已变化")
		}
		hasAsset = true
		switch file.Method {
		case "copy":
			targetSnapshot = owned.Snapshot
		case "", "hardlink", "move":
			if actual, actualErr := snapshotTransferPath(item.Target); actualErr == nil {
				if !historySnapshotsAgree(expected, actual, rootDevice) || !historySnapshotsAgree(owned.Snapshot, actual, rootDevice) {
					return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
				}
				targetSnapshot = actual
			} else if !errors.Is(actualErr, os.ErrNotExist) {
				return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
			}
		default:
			return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
		}
	} else {
		if hasPathAsset {
			if file.AssetID == "" || pathAsset.ID != file.AssetID {
				return bad("HISTORY_TARGET_CHANGED", "关联文件已被其他整理结果接管")
			}
			if pathAsset.Path != item.Target || pathAsset.RootID != root.ID || pathAsset.SourcePath == item.Target {
				return bad("HISTORY_TARGET_CHANGED", "目标资产路径或原始资源归属已变化")
			}
			asset, hasAsset = pathAsset, true
		}
		if file.Method == "copy" {
			return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
		}
		if file.Method != "" && file.Method != "hardlink" && file.Method != "move" {
			return bad("HISTORY_TARGET_UNMANAGED", "关联文件缺少已确认的实际发布收据")
		}
		if actual, actualErr := snapshotTransferPath(item.Target); actualErr == nil {
			if !historySnapshotsAgree(expected, actual, rootDevice) {
				return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
			}
			targetSnapshot = actual
		} else if !errors.Is(actualErr, os.ErrNotExist) {
			return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
		}
	}
	published := importReceipt{ID: key, State: "published", Source: file.Source, Target: item.Target, SourceSnapshot: expected, StageSnapshot: targetSnapshot}
	return a.removeHistoricalTargetPublication(ctx, item, plan, file, key, root, published, owned, hasOwner, asset, hasAsset, false, true, rootDevice, item.Target)
}

// historyLegacyTargetRoot resolves the library root for a migrated row whose
// plan predates stable root ids or lost its metadata. The target must still be
// strictly inside a currently configured root; when one is present, the frozen
// meta root path must match.
func (a *App) historyLegacyTargetRoot(plan ImportPlan, meta importMetadata, metaPresent bool, item transferHistoryItem) (Root, error) {
	if plan.RootID != "" {
		if root, err := a.importRoot(plan.RootID); err == nil {
			if !metaPresent || meta.RootPath == "" || root.Path == meta.RootPath {
				return root, nil
			}
			return Root{}, bad("HISTORY_TARGET_CHANGED", "关联文件目标与原整理归属不一致")
		}
	}
	var best Root
	bestScore := -1
	for _, root := range a.Settings().Roots {
		if root.Path == "" || !importPath(root.Path) || !within(root.Path, item.Target) || root.Path == item.Target {
			continue
		}
		if metaPresent && meta.RootPath != "" && root.Path != meta.RootPath {
			continue
		}
		score := 0
		if root.Kind == item.Media.MediaType {
			score = 2
		} else if root.Kind == "mixed" {
			score = 1
		}
		if best.ID == "" || len(root.Path) > len(best.Path) || (len(root.Path) == len(best.Path) && score > bestScore) || (len(root.Path) == len(best.Path) && score == bestScore && root.ID < best.ID) {
			best, bestScore = root, score
		}
	}
	if best.ID == "" {
		return Root{}, bad("INVALID_ROOT", "关联文件目标不在当前媒体库目录内")
	}
	return best, nil
}

// removeHistoricalTargetPublication performs the receipt-checked physical
// removal once the target's ownership has been reconciled. The caller holds
// importMu. targetPath is the verified history destination (which may differ
// from an empty plan file target on blocked migrated rows).
func (a *App) removeHistoricalTargetPublication(ctx context.Context, item transferHistoryItem, plan ImportPlan, file PlanFile, key string, root Root, published importReceipt, owned managedFile, hasOwner bool, asset Asset, hasAsset bool, auxiliary bool, driftAllowed bool, rootDevice uint64, targetPath string) error {
	var receipt historyTargetRemoval
	readErr := a.Store.Get(ctx, "history_target_removal", item.executionFileID(), &receipt)
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		return readErr
	}
	terminal := readErr == nil && ((receipt.State == "completed" && receipt.File.Deleted) || receipt.State == "absent")
	targetSnapshot := published.StageSnapshot
	if driftAllowed && !terminal {
		if actual, actualErr := snapshotTransferPath(targetPath); actualErr == nil {
			if !historySnapshotsAgree(published.StageSnapshot, actual, rootDevice) {
				return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
			}
			targetSnapshot = actual
		} else if errors.Is(actualErr, os.ErrNotExist) {
			if hasOwner && historySnapshotsAgree(owned.Snapshot, published.StageSnapshot, rootDevice) {
				targetSnapshot = owned.Snapshot
			}
		} else {
			return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
		}
	}
	if errors.Is(readErr, sql.ErrNoRows) {
		actual, err := snapshotOwnedTransferPath(targetPath, targetSnapshot, published.Softlink, false, published.SharedDirectory)
		missing := errors.Is(err, os.ErrNotExist)
		if !missing && (err != nil || actual != targetSnapshot) {
			return bad("FILE_SNAPSHOT_CHANGED", "关联目标文件发生变化，未删除")
		}
		receipt = historyTargetRemoval{HistoryID: item.executionFileID(), PlanID: plan.ID, ReceiptKey: key, AssetID: file.AssetID, RootID: root.ID, SourceSnapshot: published.SourceSnapshot,
			File: assetRemovalFile{Path: targetPath, Kind: "auxiliary", Snapshot: targetSnapshot, Softlink: published.Softlink, SharedDirectory: published.SharedDirectory, Quarantine: ".light-media-remove-" + tokenHash(item.executionFileID() + now())[:32] + ".part"}, State: "deleting"}
		if missing {
			// An older host version may have frozen this exact file in an
			// asset-removal preview. Adopt only that selected quarantine entry;
			// never resume its other subtitle/audio files as a group.
			var raw []byte
			err := a.Store.DB.QueryRowContext(ctx, `SELECT payload FROM removal_preview WHERE asset_id=? AND state='deleting' ORDER BY updated_at DESC LIMIT 1`, file.AssetID).Scan(&raw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var previous assetRemovalPreview
			found := false
			if err == nil {
				if json.Unmarshal(raw, &previous) != nil || previous.RootID != root.ID || previous.RootPath != root.Path {
					return bad("HISTORY_TARGET_CHANGED", "旧目标删除收据归属不一致")
				}
				for _, selected := range previous.Files {
					if selected.Path != targetPath || selected.Deleted || !historySnapshotsMatch(selected.Snapshot, targetSnapshot, driftAllowed, rootDevice) || !sameLifecycleSoftlinkProof(selected.Softlink, published.Softlink, selected.SharedDirectory, published.SharedDirectory) || selected.Quarantine == "" {
						continue
					}
					location, e := removalLocation(selected)
					if e != nil {
						return e
					}
					if location == "quarantine" {
						receipt.File, found = selected, true
					}
				}
			}
			if !found {
				receipt.State = "absent"
				return a.finishHistoricalTargetRemoval(ctx, item, receipt, owned, hasOwner, asset, hasAsset, auxiliary)
			}
		}
		if err := a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt); err != nil {
			return err
		}
	} else {
		if receipt.HistoryID != item.executionFileID() || receipt.PlanID != plan.ID || receipt.ReceiptKey != key || receipt.AssetID != file.AssetID || receipt.RootID != root.ID || receipt.SourceSnapshot != published.SourceSnapshot || receipt.File.Path != targetPath || !historySnapshotsMatch(receipt.File.Snapshot, targetSnapshot, driftAllowed, rootDevice) || !sameLifecycleSoftlinkProof(receipt.File.Softlink, published.Softlink, receipt.File.SharedDirectory, published.SharedDirectory) {
			return bad("HISTORY_TARGET_CHANGED", "关联目标删除收据不一致")
		}
		if driftAllowed && !terminal {
			current := targetSnapshot
			if receipt.File.Quarantine != "" {
				if actual, err := snapshotTransferPath(filepath.Join(filepath.Dir(receipt.File.Path), receipt.File.Quarantine)); err == nil && historySnapshotsAgree(receipt.File.Snapshot, actual, rootDevice) {
					current = actual
				}
			}
			if receipt.File.Snapshot != current {
				receipt.File.Snapshot = current
				if err := a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt); err != nil {
					return err
				}
			}
		}
	}
	if receipt.State == "completed" && receipt.File.Deleted || receipt.State == "absent" {
		// Parent cleanup may already have removed this directory. Resume its
		// own receipt without reopening or repeating the completed file write.
		return nil
	}
	release, err := a.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	parent, err := importDir(filepath.Dir(targetPath), false)
	if err != nil {
		return err
	}
	defer parent.Close()
	softlinkResumed := receipt.File.Softlink != nil && receipt.File.SourceOperation != ""
	if softlinkResumed {
		err = a.originalHistoryStorageDelete(ctx, &receipt.File, parent, func() error { return a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt) }, nil)
		if err != nil && !originalHistoryDeleteRejected(err) {
			return err
		}
	}
	location, err := removalLocation(receipt.File)
	if err != nil {
		return err
	}
	if location == "source" {
		frozen, err := a.historyRemovalFrozenItem(ctx, item, false)
		if err != nil {
			return err
		}
		if !softlinkResumed {
			err = a.originalHistoryStorageDelete(ctx, &receipt.File, parent, func() error { return a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt) }, frozen)
		}
		if err != nil && !originalHistoryDeleteRejected(err) {
			return err
		}
		location, err = removalLocation(receipt.File)
		if err != nil {
			return err
		}
		if location == "source" {
			// The pinned endpoint ignores a false target deletion result. Keep
			// its real file and ownership, while allowing record-only removal.
			receipt.State = "rejected"
			if receipt.File.DirectoryRetained {
				receipt.State = "retained"
			}
			return a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt)
		}
	}
	name := filepath.Base(targetPath)
	if location == "source" {
		if err := importRenameExclusive(int(parent.Fd()), name, receipt.File.Quarantine); err != nil {
			return err
		}
		actual, err := snapshotOwnedTransferPath(filepath.Join(filepath.Dir(targetPath), receipt.File.Quarantine), receipt.File.Snapshot, receipt.File.Softlink, false, receipt.File.SharedDirectory)
		if err != nil || actual != receipt.File.Snapshot {
			_ = importRenameExclusive(int(parent.Fd()), receipt.File.Quarantine, name)
			_ = parent.Sync()
			return bad("FILE_SNAPSHOT_CHANGED", "删除时关联目标发生变化，已保留数据")
		}
		if err := parent.Sync(); err != nil {
			return err
		}
	}
	if location != "gone" {
		if err := parent.Sync(); err != nil {
			return err
		}
		receipt.File.Quarantined = true
		if err := a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt); err != nil {
			return err
		}
		if err := a.removeHistoryQuarantine(ctx, &receipt.File, parent, func() error { return a.Store.Put(ctx, "history_target_removal", item.executionFileID(), receipt) }); err != nil {
			if !receipt.File.DirectoryRemovalStarted {
				_ = importRenameExclusive(int(parent.Fd()), receipt.File.Quarantine, name)
			}
			return err
		}
	}
	if err := parent.Sync(); err != nil {
		return err
	}
	receipt.State, receipt.File.Deleted = "completed", true
	return a.finishHistoricalTargetRemoval(ctx, item, receipt, owned, hasOwner, asset, hasAsset, auxiliary)
}

func (a *App) finishHistoricalTargetRemoval(ctx context.Context, item transferHistoryItem, receipt historyTargetRemoval, owned managedFile, hasOwner bool, asset Asset, hasAsset bool, auxiliary bool) error {
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if hasOwner {
		var currentRaw []byte
		var current managedFile
		if err := tx.QueryRowContext(ctx, `SELECT payload FROM managed_file WHERE id=?`, tokenHash(item.Target)).Scan(&currentRaw); err != nil || json.Unmarshal(currentRaw, &current) != nil || !reflect.DeepEqual(current, owned) {
			return bad("HISTORY_TARGET_CHANGED", "关联目标归属已变化，删除收据需要核对")
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM managed_file WHERE id=? AND payload=?`, tokenHash(item.Target), currentRaw)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return bad("HISTORY_TARGET_CHANGED", "关联目标归属已变化，删除收据需要核对")
		}
	}
	if !auxiliary && hasAsset {
		var current Asset
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT payload FROM library_asset WHERE id=?`, asset.ID).Scan(&raw); err != nil {
			return err
		}
		if json.Unmarshal(raw, &current) != nil || current.Path != asset.Path || current.RootID != asset.RootID || current.SourcePath != asset.SourcePath {
			return bad("HISTORY_TARGET_CHANGED", "删除期间目标资产归属已变化")
		}
		current.State, current.FNOSState = "removed", "needs_attention"
		if receipt.State == "absent" {
			current.Error = "整理历史中的媒体库文件已经缺失"
		} else {
			current.Error = "视频文件已由用户从整理历史移除；其他关联文件保留"
		}
		if err := txPut(ctx, tx, "asset", current.ID, current); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM asset_slots WHERE asset_id=?`, current.ID); err != nil {
			return err
		}
	}
	if err := txPut(ctx, tx, "history_target_removal", item.executionFileID(), receipt); err != nil {
		return err
	}
	return tx.Commit()
}
