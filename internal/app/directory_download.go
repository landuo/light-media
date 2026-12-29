package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"light-media/internal/download"
	"path/filepath"
)

func effectiveIntentDownloadPath(in Intent, d DownloaderConfig) string {
	if in.DownloadPath != "" {
		return in.DownloadPath
	}
	return d.DownloadPath
}
func subscriptionLegacyRoot(s Subscription) string {
	if s.DownloadPath == "" && s.DirectoryID == "" {
		return s.RootID
	}
	return ""
}

// A downloader's save location is frozen independently from the library rule.
// Missing/disabled rules never turn a completed download into a library write.
func (a *App) guardIntentDirectory(ctx context.Context, in Intent, forImport bool) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	if in.DirectoryID == "" {
		if forImport && in.RootID == "" {
			return bad("DIRECTORY_MONITOR_NOT_CONFIGURED", "下载已完成；此下载目录未配置启用的整理规则")
		}
		return nil
	}
	rule, e := a.getDirectory(in.DirectoryID)
	if e != nil {
		return e
	}
	if in.DirectorySnapshot == "" || directoryFingerprint(rule) != in.DirectorySnapshot {
		return bad("REVIEW_DIRECTORY_CHANGED", "目录整理规则已改变，请核对已下载文件后手动整理")
	}
	if rule.DownloaderID != "" && (rule.DownloaderID != in.DownloaderID || !within(rule.DownloadPath, in.DownloadPath)) {
		return bad("REVIEW_DIRECTORY_CHANGED", "下载器或保存目录与已确认规则不符")
	}
	d, e := a.downloader(in.DownloaderID)
	if e != nil {
		return e
	}
	source, e := mapDownloaderPath(a.Settings(), d, in.DownloadPath)
	if e != nil {
		return e
	}
	ruleSource, e := a.directorySource(rule)
	if e != nil || !sharedDirectoryContains(ruleSource, source) {
		return bad("REVIEW_DIRECTORY_CHANGED", "下载目录已离开已确认监听范围")
	}
	if forImport && (!rule.Enabled || rule.MonitorType == "none") {
		return bad("DIRECTORY_MONITOR_DISABLED", "下载已完成；目录监听未启用，源文件保留")
	}
	return nil
}
func (a *App) bindCompletedDirectory(ctx context.Context, in *Intent, task download.Task, d DownloaderConfig) error {
	if in.DirectoryID == "" && in.RootID == "" {
		destination, e := a.resolveDownloadDestinationContext(ctx, d, "", effectiveIntentDownloadPath(*in, d), "", in.Media.MediaType)
		if e != nil {
			return e
		}
		if destination.Rule.ID != "" {
			// The poll resolved this rule from the old snapshot. A concurrent
			// manual organize or directory plan may have taken ownership while
			// it was resolving; only fill the fields when the intent is still
			// unbound, then reload whatever state actually won.
			updated := now()
			if _, e = a.Store.DB.ExecContext(ctx, `UPDATE downloadhistory
				SET payload=json_set(payload,'$.directory_id',?,'$.directory_snapshot',?,'$.root_id',?,'$.import_mode',?,'$.updated_at',?),
					updated_at=?
				WHERE uid=? AND record_kind='intent' AND state='downloaded'
					AND COALESCE(json_extract(payload,'$.directory_id'),'')=''
					AND COALESCE(json_extract(payload,'$.root_id'),'')=''
					AND COALESCE(json_extract(payload,'$.import_plan_id'),'')=''`,
				destination.Rule.ID, destination.Snapshot, destination.Root, destination.Mode, updated,
				updated, in.ID); e != nil {
				return e
			}
			var current Intent
			if e = a.Store.Get(ctx, "intent", in.ID, &current); e != nil {
				return e
			}
			*in = current
		}
	}
	if e := a.guardIntentDirectory(ctx, *in, true); e != nil {
		return e
	}
	if in.ImportPlanID == "" && in.DownloadPath != "" && filepath.Clean(task.DownloadDir) != filepath.Clean(in.DownloadPath) {
		return bad("REVIEW_DOWNLOAD_PATH_CHANGED", "下载器实际保存目录与确认路径不同，请人工核对")
	}
	if in.DirectoryID != "" && !directoryTaskComplete(task) {
		return bad("DOWNLOAD_NOT_COMPLETE", "下载器尚未确认文件完成或正在校验，等待下一轮")
	}
	return nil
}
func (a *App) guardImportDirectory(ctx context.Context, plan ImportPlan) error {
	if e := a.guardDirectoryFilePlan(ctx, plan.ID); e != nil {
		return e
	}
	if plan.IntentID == "" {
		return nil
	}
	if plan.Manual {
		var meta importMetadata
		if err := a.Store.Get(ctx, "import_meta", plan.ID, &meta); err != nil {
			return err
		}
		if meta.DownloadRetry != nil && meta.DownloadRetry.IntentID == plan.IntentID && meta.Overwrite != nil {
			// The manual retry seals the currently selected directory. Requiring
			// the old automatic download's directory fingerprint would reject
			// exactly the policy correction for which manual retry is needed.
			// Submission still atomically proves the same source/download owner.
			return a.guardNativeDirectorySelectionReference(ctx, meta.Overwrite.Selection)
		}
		// Manual organize chooses and reviews its own destination. The automatic
		// rule selected by the old download neither authorizes nor blocks it;
		// adoptDownloadIntentTargetTx hands ownership to this plan's target.
		return nil
	}
	// A plan queued by an enabled directory rule is authorized by that rule.
	// A completed download whose own download directory has no matching rule
	// can therefore still be claimed by a monitoring rule covering the file.
	directoryPlan, e := a.planDirectoryAuthorized(ctx, plan.ID)
	if e != nil {
		return e
	}
	if directoryPlan {
		return nil
	}
	var in Intent
	if e := a.Store.Get(ctx, "intent", plan.IntentID, &in); e != nil {
		return e
	}
	// An explicit human review is separately authorized and may override a rule.
	var review downloadReviewRecord
	if a.Store.Get(ctx, "download_review", plan.ID, &review) == nil && review.Confirmed {
		return nil
	}
	return a.guardIntentDirectory(ctx, in, true)
}

func (a *App) planDirectoryAuthorized(ctx context.Context, planID string) (bool, error) {
	var authorized bool
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM directory_import WHERE id=?)`, planID).Scan(&authorized); err != nil {
		return false, err
	}
	return authorized, nil
}

// adoptDownloadIntentTargetTx gives a completed download that has no pending
// import plan to the explicit destination chosen by a manual organize or by an
// enabled directory rule covering the file. The old empty intent root would
// otherwise reject the plan or leave its reservation owned by a download that
// can never finish. A download that already has a rule-selected root may be
// adopted only when the plan uses that same root. The returned previous values
// let cancellation restore ownership and keep the download's reservation.
func (a *App) adoptDownloadIntentTargetTx(ctx context.Context, tx *sql.Tx, plan ImportPlan) (*intentAdoption, error) {
	if plan.IntentID == "" {
		return nil, nil
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT payload FROM downloadhistory WHERE uid=?`, plan.IntentID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil // importIntentTx reports the missing intent.
		}
		return nil, err
	}
	var in Intent
	if json.Unmarshal(raw, &in) != nil {
		return nil, nil // importIntentTx rejects an unreadable intent.
	}
	if in.State != "downloaded" || in.ImportPlanID != "" {
		return nil, nil
	}
	newTarget := in.DirectoryID == "" && in.RootID == ""
	if !newTarget && in.RootID != plan.RootID {
		return nil, nil
	}
	if !plan.Manual {
		var directoryPlan bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM directory_import WHERE id=?)`, plan.ID).Scan(&directoryPlan); err != nil {
			return nil, err
		}
		if !directoryPlan {
			return nil, nil
		}
	}
	previous := &intentAdoption{RootID: in.RootID, ImportMode: in.ImportMode, Error: in.Error}
	if newTarget {
		in.RootID = plan.RootID
	}
	in.ImportMode, in.ImportPlanID, in.Error = plan.Mode, plan.ID, ""
	in.UpdatedAt = now()
	if err := txPut(ctx, tx, "intent", in.ID, in); err != nil {
		return nil, err
	}
	return previous, nil
}

// rollbackAdoptedDownloadIntentTx undoes a queued plan's adoption of a
// completed download. The reservation belongs to the download and stays, so
// another explicit organize or rule can claim it again.
func (a *App) rollbackAdoptedDownloadIntentTx(ctx context.Context, tx *sql.Tx, plan ImportPlan) (bool, error) {
	if plan.IntentID == "" {
		return false, nil
	}
	var rawPlan []byte
	if err := tx.QueryRowContext(ctx, `SELECT payload FROM import_plan WHERE id=?`, plan.ID).Scan(&rawPlan); err != nil {
		return false, err
	}
	var current ImportPlan
	if json.Unmarshal(rawPlan, &current) != nil || current.State != "queued" {
		return false, nil
	}
	var rawMeta []byte
	if err := tx.QueryRowContext(ctx, `SELECT payload FROM import_meta WHERE id=?`, plan.ID).Scan(&rawMeta); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var meta importMetadata
	if json.Unmarshal(rawMeta, &meta) != nil || meta.IntentAdoption == nil {
		return false, nil
	}
	var rawIntent []byte
	if err := tx.QueryRowContext(ctx, `SELECT payload FROM downloadhistory WHERE uid=?`, plan.IntentID).Scan(&rawIntent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var in Intent
	if json.Unmarshal(rawIntent, &in) != nil || in.State != "downloaded" || in.ImportPlanID != plan.ID {
		return false, nil
	}
	in.RootID, in.ImportMode, in.Error = meta.IntentAdoption.RootID, meta.IntentAdoption.ImportMode, meta.IntentAdoption.Error
	in.ImportPlanID = meta.IntentAdoption.ImportPlanID
	in.UpdatedAt = now()
	if err := txPut(ctx, tx, "intent", in.ID, in); err != nil {
		return false, err
	}
	return true, nil
}

// missingDownloadRule reports that a completed download's selected save
// directory matches no directory rule. It is not a failed organize: the source
// stays in place until a later rule or an explicit manual organize claims it.
func missingDownloadRule(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Code == "DIRECTORY_MONITOR_NOT_CONFIGURED"
}

// directoryPlanAwaitsDownload reports that one of the plan's slots is still
// reserved by an in-flight download. The directory monitor may see a complete
// file before the downloader poll advances its intent, so the plan waits for
// that update instead of failing or taking over the reservation.
func (a *App) directoryPlanAwaitsDownload(ctx context.Context, plan ImportPlan) (bool, error) {
	for _, file := range plan.Files {
		if auxiliaryMaterialKind(file.MaterialKind) {
			continue
		}
		for _, slot := range file.inventorySlots(plan.Media.MediaType) {
			var owner string
			err := a.Store.reader().QueryRowContext(ctx, `SELECT intent_id FROM reservations WHERE media_key=? AND season=? AND episode=?`, mediaKey(plan.Media), slot.Season, slot.Episode).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return false, err
			}
			if owner == "" || owner == plan.IntentID {
				continue
			}
			var in Intent
			if err := a.Store.Get(ctx, "intent", owner, &in); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return false, err
			}
			switch in.State {
			case "planned", "submitting", "accepted", "downloading", "reconcile_pending":
				return true, nil
			}
		}
	}
	return false, nil
}

func (a *App) recordDirectoryDownloaderStatus(ctx context.Context, downloaderID string, err error) {
	state := managedConnection{Status: "ok", CheckedAt: now()}
	if err != nil {
		state.Status = "error"
		state.Error = a.clean(err.Error())
	}
	for _, rule := range a.Settings().Directories {
		if rule.Enabled && rule.MonitorType == "downloader" && rule.DownloaderID == downloaderID {
			_ = a.Store.Put(ctx, "directory_status", rule.ID, state)
		}
	}
}
func (a *App) recordDirectoryIntentError(ctx context.Context, in Intent, err error) {
	if in.DirectoryID == "" {
		return
	}
	rule, e := a.getDirectory(in.DirectoryID)
	if e != nil || rule.MonitorType != "downloader" {
		return
	}
	_ = a.Store.Put(ctx, "directory_status", rule.ID, managedConnection{Status: "error", CheckedAt: now(), Error: a.clean(err.Error())})
}

func directoryTaskComplete(task download.Task) bool {
	return task.Progress >= 1 && task.TotalSize > 0 && task.Completed >= task.TotalSize && (task.Status == "seeding" || task.Status == "paused" || task.Status == "queued")
}
