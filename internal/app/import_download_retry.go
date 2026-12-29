package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Server-created proof: a manual file retry can continue its completed download
// without releasing that download's slots or losing asset provenance. Preview
// only records proof; intent binding and enqueue change in one transaction.
type downloadImportRetry struct {
	IntentID     string `json:"intent_id"`
	SourcePlanID string `json:"source_plan_id"`
	Fingerprint  string `json:"fingerprint"`
}

func findDownloadImportRetry(ctx context.Context, q qualityReader, owner string, plan ImportPlan, file PlanFile) (*downloadImportRetry, error) {
	var intent Intent
	if err := qualityRecord(ctx, q, "intent", owner, &intent); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if intent.ID != owner || intent.State != "downloaded" || intent.ImportPlanID == "" || intent.RootID != plan.RootID || mediaKey(intent.Media) != mediaKey(plan.Media) || intent.ChatWholeUnscoped || intent.Purpose == "quality" {
		return nil, nil
	}
	// A partial pack may have several failed files. Earlier failed plans remain
	// evidence after another file is retried; no active attempt may be replaced.
	var active bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j INDEXED BY jobs_due CROSS JOIN import_plan p ON p.id=json_extract(j.payload,'$.id') WHERE j.kind='import' AND j.state IN ('queued','running') AND json_extract(p.payload,'$.intent_id')=?)`, owner).Scan(&active); err != nil || active {
		return nil, err
	}
	var old ImportPlan
	if err := qualityRecord(ctx, q, "import_plan", intent.ImportPlanID, &old); err != nil {
		return nil, err
	}
	if !failedDownloadSource(old, file.Source) {
		var raw []byte
		// A plan whose submission failed before any execution keeps its
		// persisted preview state, so the failed job itself proves the attempt.
		err := q.QueryRowContext(ctx, `SELECT p.payload FROM import_plan p WHERE p.intent_id=? AND p.state IN ('preview','partial','failed','superseded')
			AND EXISTS(SELECT 1 FROM json_each(p.payload,'$.files') f WHERE json_extract(f.value,'$.source')=? AND json_extract(f.value,'$.status') IN ('error','blocked')
				AND EXISTS(SELECT 1 FROM jobs j WHERE j.kind='import' AND j.state='failed' AND json_extract(j.payload,'$.id')=p.id
					AND (COALESCE(json_array_length(j.payload,'$.file_ids'),0)=0 OR EXISTS(SELECT 1 FROM json_each(j.payload,'$.file_ids') x WHERE x.value=json_extract(f.value,'$.id')))))
			ORDER BY p.created_at DESC LIMIT 1`, owner, file.Source).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &old) != nil {
			return nil, nil
		}
	}
	if old.IntentID != owner || old.RootID != plan.RootID || mediaKey(old.Media) != mediaKey(plan.Media) {
		return nil, nil
	}
	// A preparation failure never assigns a target or episode slots. Match that
	// frozen source by path and snapshot and prove it was never published.
	var blocked *PlanFile
	for i := range old.Files {
		previous := &old.Files[i]
		if previous.Status == "blocked" && previous.Target == "" && previous.AssetID == "" && previous.MaterialKind == "" && previous.DirectoryDigest == "" && previous.Source == file.Source && planSnapshot(*previous) == planSnapshot(file) {
			blocked = previous
			break
		}
	}
	for _, slot := range file.inventorySlots(plan.Media.MediaType) {
		var reserved string
		err := q.QueryRowContext(ctx, `SELECT intent_id FROM reservations WHERE media_key=? AND season=? AND episode=?`, mediaKey(plan.Media), slot.Season, slot.Episode).Scan(&reserved)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if reserved != owner {
			return nil, nil
		}
		if blocked != nil {
			continue
		}
		allowed, err := failedImportSourceUnpublished(ctx, q, old, file, slot.Season, slot.Episode, true)
		if err != nil || !allowed {
			return nil, err
		}
	}
	if blocked != nil {
		allowed, err := blockedDownloadPreparationUnpublished(ctx, q, old, *blocked)
		if err != nil || !allowed {
			return nil, err
		}
	}
	return &downloadImportRetry{IntentID: owner, SourcePlanID: old.ID, Fingerprint: downloadReviewFingerprint(intent)}, nil
}

// blockedDownloadPreparationUnpublished accepts a failed preparation source
// only while the server's failed job proves the same blocked file and no later
// execution or receipt can have published anything for that plan.
func blockedDownloadPreparationUnpublished(ctx context.Context, q qualityReader, old ImportPlan, previous PlanFile) (bool, error) {
	if previous.Status != "blocked" || previous.Target != "" {
		return false, nil
	}
	var failed, active bool
	if err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM jobs WHERE kind='import' AND json_extract(payload,'$.id')=? AND state='failed'
			AND (COALESCE(json_array_length(payload,'$.file_ids'),0)=0 OR EXISTS(SELECT 1 FROM json_each(payload,'$.file_ids') f WHERE f.value=?))),
		EXISTS(SELECT 1 FROM jobs WHERE kind='import' AND json_extract(payload,'$.id')=? AND state IN ('queued','running'))`,
		old.ID, previous.ID, old.ID).Scan(&failed, &active); err != nil || !failed || active {
		return false, err
	}
	prefix := old.ID + "/"
	var pending bool
	if err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM import_receipt WHERE substr(id,1,?)=?)
		OR EXISTS(SELECT 1 FROM directory_overwrite WHERE substr(id,1,?)=?)`,
		len(prefix), prefix, len(prefix), prefix).Scan(&pending); err != nil || pending {
		return false, err
	}
	return true, nil
}

func failedDownloadSource(plan ImportPlan, source string) bool {
	if plan.State != "partial" && plan.State != "failed" && plan.State != "superseded" {
		return false
	}
	for _, file := range plan.Files {
		if file.Source == source && (file.Status == "error" || file.Status == "blocked") {
			return true
		}
	}
	return false
}

func confirmDownloadImportRetry(ctx context.Context, tx *sql.Tx, plan ImportPlan, proof downloadImportRetry) (*intentAdoption, error) {
	if !plan.Manual || len(plan.Files) != 1 || plan.IntentID != proof.IntentID {
		return nil, bad("REVIEW_IMPORT_RETRY", "下载重整范围已变化，请重新提交")
	}
	current, err := findDownloadImportRetry(ctx, tx, proof.IntentID, plan, plan.Files[0])
	if err != nil {
		return nil, err
	}
	if current == nil || *current != proof {
		return nil, bad("REVIEW_IMPORT_RETRY", "原下载或整理状态已变化，请重新提交")
	}
	var intent Intent
	if err := qualityRecord(ctx, tx, "intent", proof.IntentID, &intent); err != nil {
		return nil, err
	}
	var previous ImportPlan
	if err := qualityRecord(ctx, tx, "import_plan", intent.ImportPlanID, &previous); err != nil {
		return nil, err
	}
	previous.State = "superseded"
	if err := txPut(ctx, tx, "import_plan", previous.ID, previous); err != nil {
		return nil, err
	}
	restore := &intentAdoption{ImportPlanID: intent.ImportPlanID, RootID: intent.RootID, ImportMode: intent.ImportMode, Error: intent.Error}
	intent.ImportPlanID, intent.ImportMode, intent.Error, intent.UpdatedAt = plan.ID, plan.Mode, "", now()
	return restore, txPut(ctx, tx, "intent", intent.ID, intent)
}
