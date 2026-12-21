package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"light-media/internal/transferoverwrite"
)

type importSlot struct {
	media           string
	season, episode int
}

type importVersionScope struct {
	parents  map[string]struct{}
	identity transferoverwrite.Identity
}

type importAdmission struct {
	app           *App
	job, plan     string
	intent        string
	exclusive     bool
	scanVersions  bool
	versionScopes map[string]importVersionScope
	owned         map[string]managedFile
	extraTargets  map[string]bool
	identity      func(string) (transferoverwrite.Identity, error)
	sourcePaths   map[string]struct{}
	slots         map[importSlot]struct{}
	paths         map[string]struct{}
	sources       map[string]struct{}
	targets       map[string]struct{}
}

type importAdmissionKey struct{}

func parallelImport(ctx context.Context) *importAdmission {
	admission, _ := ctx.Value(importAdmissionKey{}).(*importAdmission)
	return admission
}

func (run *importAdmission) release() {
	if run.app == nil {
		return
	}
	run.app.importAdmissionsMu.Lock()
	if run.app.importAdmissions[run.job] == run {
		delete(run.app.importAdmissions, run.job)
	}
	run.app.importAdmissionsMu.Unlock()
	// Capacity changed: blocked candidates can now proceed without waiting for
	// the bounded backoff or a periodic sweep.
	run.app.wakeImportQueuedWork()
}

// Claim in queue order, but skip jobs whose scope is busy. A younger job
// may only pass a waiting job when it also has no conflict with that job.
const importClaimBatch = 64

func (a *App) claimImportJob(ctx context.Context) (Job, error) {
	job, _, err := a.claimImportJobAdmission(ctx)
	if err == nil {
		a.clearImportAdmissionBackoff()
	}
	return job, err
}

func (a *App) claimImportJobAdmission(ctx context.Context) (Job, bool, error) {
	if a.importClaimProbe != nil {
		a.importClaimProbe()
	}
	if a.paused() {
		return Job{}, false, sql.ErrNoRows
	}
	at := time.Now()
	blocked := false
	native := a.canFreezeNativeImport()
	var waiting []*importAdmission
	lastCreated, lastID := "", ""
	for {
		jobs, err := a.queryJobs(ctx, `SELECT `+jobColumns+` FROM jobs INDEXED BY jobs_import_queued
 WHERE kind='import' AND state='queued'
 AND (created_at>? OR (created_at=? AND id>?))
 ORDER BY created_at,id LIMIT ?`, lastCreated, lastCreated, lastID, importClaimBatch)
		if err != nil {
			return Job{}, false, err
		}
		if len(jobs) == 0 {
			break
		}
		for _, job := range jobs {
			if err := ctx.Err(); err != nil {
				return Job{}, false, err
			}
			run := a.importJobScope(ctx, job, native)
			if job.RunAt > at.Unix() {
				// A deferred retry keeps its place for the same known paths and
				// slots without holding an import worker or blocking unrelated work.
				if !run.exclusive {
					waiting = append(waiting, run)
				}
				continue
			}
			// Scope reads happen outside the admission lock. Only the final
			// conflict check and conditional row claim need the lock.
			a.importAdmissionsMu.Lock()
			busy := false
			for _, active := range a.importAdmissions {
				if run.conflicts(active) {
					busy = true
					break
				}
			}
			for _, older := range waiting {
				if run.conflicts(older) {
					busy = true
					break
				}
			}
			if busy {
				a.importAdmissionsMu.Unlock()
				if run.exclusive {
					a.noteImportAdmissionBlocked(at)
					return Job{}, true, sql.ErrNoRows // Let active work drain before an exclusive operation.
				}
				waiting = append(waiting, run)
				blocked = true
				continue
			}
			job.UpdatedAt = now()
			result, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs
 SET state='running',attempt=attempt+1,generation=generation+1,updated_at=?
 WHERE id=? AND kind='import' AND generation=? AND state=? AND run_at<=?`,
				job.UpdatedAt, job.ID, job.Generation, job.State, at.Unix())
			if err != nil {
				a.importAdmissionsMu.Unlock()
				return Job{}, false, err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				a.importAdmissionsMu.Unlock()
				return Job{}, false, err
			}
			if changed == 0 {
				a.importAdmissionsMu.Unlock()
				continue
			}
			job.State, job.Attempt, job.Generation = "running", job.Attempt+1, job.Generation+1
			if a.importAdmissions == nil {
				a.importAdmissions = make(map[string]*importAdmission)
			}
			a.importAdmissions[job.ID] = run
			job.importRun = run
			a.importAdmissionsMu.Unlock()
			return job, false, nil
		}
		last := jobs[len(jobs)-1]
		lastCreated, lastID = last.CreatedAt, last.ID
		if len(jobs) < importClaimBatch {
			break
		}
	}
	if blocked {
		// Due imports exist but active/waiting admissions or the exclusive
		// barrier prevent a claim. Back off the periodic poller; real work,
		// admission release and backoff expiry clear or re-check this state.
		a.noteImportAdmissionBlocked(at)
	}
	return Job{}, blocked, sql.ErrNoRows
}

func (a *App) importJobScope(ctx context.Context, job Job, native bool) *importAdmission {
	run := &importAdmission{app: a, job: job.ID, exclusive: true}
	if !native {
		return run
	}
	var input struct {
		ID      string   `json:"id"`
		FileIDs []string `json:"file_ids"`
	}
	var plan ImportPlan
	var meta importMetadata
	if json.Unmarshal(job.Payload, &input) != nil || input.ID == "" ||
		a.Store.Get(ctx, "import_plan", input.ID, &plan) != nil || plan.ID != input.ID ||
		a.Store.Get(ctx, "import_meta", plan.ID, &meta) != nil || meta.Reorganize != nil || plan.ReorganizeAssetID != "" {
		return run
	}
	var special bool
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_record WHERE kind='subscription_quality_import' AND id=?1)
 OR EXISTS(SELECT 1 FROM directory_overwrite WHERE id>=?2 AND id<?3)
 OR EXISTS(SELECT 1 FROM import_receipt WHERE id>=?2 AND id<?3 AND json_extract(payload,'$.original_module_started')=1)`,
		plan.ID, plan.ID+"/", plan.ID+"0").Scan(&special); err != nil || special {
		return run
	}
	indices, err := selectImportFiles(plan, input.FileIDs)
	if err != nil {
		return run
	}
	run.plan, run.intent, run.scanVersions = plan.ID, plan.IntentID, importScansVersions(meta)
	run.identity, err = a.overwriteIdentityParser(ctx)
	if err != nil {
		return run
	}
	run.versionScopes = make(map[string]importVersionScope)
	run.extraTargets = make(map[string]bool)
	run.sourcePaths = make(map[string]struct{})
	run.slots, run.paths = make(map[importSlot]struct{}), make(map[string]struct{})
	run.sources, run.targets = make(map[string]struct{}), make(map[string]struct{})
	for _, index := range indices {
		file := plan.Files[index]
		if file.DirectoryDigest != "" || !run.addFile(file.Source, file.Target, meta) {
			return run
		}
		run.extraTargets[file.Target] = auxiliaryMaterialKind(file.MaterialKind)
		for _, slot := range file.inventorySlots(plan.Media.MediaType) {
			run.slots[importSlot{mediaKey(plan.Media), slot.Season, slot.Episode}] = struct{}{}
		}
		if base, ok := meta.OriginalNamingBases[file.ID]; ok {
			target, err := a.originalTransferNativeRename(ctx, plan.Media, file, base, meta.OriginalTransfer[file.ID], nil, false)
			if err != nil || !run.addTarget(target, meta) {
				return run
			}
			run.extraTargets[target] = auxiliaryMaterialKind(file.MaterialKind)
		}
		for i, side := range meta.Sidecars[file.ID] {
			if !run.addFile(side.Source, side.Target, meta) {
				return run
			}
			run.extraTargets[side.Target] = true
			if side.Original != nil && side.NamingBase != "" {
				extra := originalTransferSideFile(file, side, i)
				target, err := a.originalTransferNativeRename(ctx, plan.Media, extra, side.NamingBase, *side.Original, nil, false)
				if err != nil || !run.addTarget(target, meta) {
					return run
				}
				run.extraTargets[target] = true
			}
		}
	}
	if meta.Overwrite != nil {
		if err := run.includeOverwriteOwners(ctx, meta); err != nil {
			return run
		}
	}
	run.exclusive = false
	return run
}

func (run *importAdmission) addFile(source, target string, meta importMetadata) bool {
	if !run.addPath(source) || !run.addTarget(target, meta) {
		return false
	}
	scope := &importAdmission{paths: run.sourcePaths}
	if !scope.addPath(source) {
		return false
	}
	run.sources[source] = struct{}{}
	return true
}

func (run *importAdmission) addTarget(path string, meta importMetadata) bool {
	if !within(meta.RootPath, path) || !run.addPath(path) {
		return false
	}
	run.targets[path] = struct{}{}
	parents := &importAdmission{paths: make(map[string]struct{})}
	if !parents.addPath(filepath.Dir(path)) {
		return false
	}
	identity, err := run.identity(path)
	if err != nil {
		return false
	}
	run.versionScopes[path] = importVersionScope{parents: parents.paths, identity: identity}
	return true
}

func importScansVersions(meta importMetadata) bool {
	return meta.Overwrite != nil && (!meta.Overwrite.Policy.Known || meta.Overwrite.Policy.Mode != nil && *meta.Overwrite.Policy.Mode == "latest")
}

func (run *importAdmission) covers(plan ImportPlan, meta importMetadata, indices []int) bool {
	if plan.ID != run.plan || plan.IntentID != run.intent || meta.Reorganize != nil || plan.ReorganizeAssetID != "" || importScansVersions(meta) != run.scanVersions {
		return false
	}
	hasFile := func(source, target string) bool {
		_, sourceOK := run.sources[source]
		_, targetOK := run.targets[target]
		return sourceOK && targetOK
	}
	for _, index := range indices {
		file := plan.Files[index]
		if file.DirectoryDigest != "" || !hasFile(file.Source, file.Target) {
			return false
		}
		for _, slot := range file.inventorySlots(plan.Media.MediaType) {
			if _, ok := run.slots[importSlot{mediaKey(plan.Media), slot.Season, slot.Episode}]; !ok {
				return false
			}
		}
		for _, side := range meta.Sidecars[file.ID] {
			if !hasFile(side.Source, side.Target) {
				return false
			}
		}
	}
	return true
}

func guardParallelOverwrite(ctx context.Context, op directoryOverwriteOperation) error {
	run := parallelImport(ctx)
	if run == nil {
		return nil
	}
	_, sourceOK := run.sources[op.Source]
	_, targetOK := run.targets[op.Target]
	if !sourceOK || !targetOK {
		return bad("REVIEW_IMPORT_SCOPE_CHANGED", "覆盖收据的路径已超出当前整理范围")
	}
	for _, old := range op.Targets {
		if old.Owner != nil && !sameManagedFile(run.owned[old.Path], *old.Owner) {
			return bad("REVIEW_IMPORT_SCOPE_CHANGED", "待覆盖文件的归属已超出当前整理范围")
		}
		if old.Path != op.Target && !run.coversVersion(op, old.Path) {
			return bad("REVIEW_IMPORT_SCOPE_CHANGED", "覆盖旧文件已超出当前整理范围")
		}
	}
	return nil
}

// Keep lexical paths and identities rooted at each existing ancestor. The
// same file can appear through multiple NAS bind mounts, even when its target
// and target parent do not exist yet.
func (run *importAdmission) addPath(path string) bool {
	if !importPath(path) {
		return false
	}
	run.paths["/path"+path] = struct{}{}
	for ancestor := path; ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Lstat(ancestor)
		if err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || info.Mode()&os.ModeSymlink != 0 || ancestor != path && !info.IsDir() {
				return false
			}
			relative, err := filepath.Rel(ancestor, path)
			if err != nil {
				return false
			}
			run.paths[filepath.Join(fmt.Sprintf("/inode/%d/%d", stat.Dev, stat.Ino), relative)] = struct{}{}
		} else if !os.IsNotExist(err) {
			return false
		}
		if ancestor == filepath.Dir(ancestor) {
			return true
		}
	}
}

func (run *importAdmission) coversVersion(op directoryOverwriteOperation, path string) bool {
	want, ok := run.versionScopes[op.Target]
	if !ok || !run.scanVersions || !op.Decision.DeleteVersions || filepath.Dir(path) != filepath.Dir(op.Target) {
		return false
	}
	old, err := run.identity(path)
	return err == nil && transferoverwrite.VersionMatches(want.identity, old)
}

// Latest replacement matches season/episode/part within the target directory,
// not every video in that season. Keep source files protected even if a second
// task reads an older version through another bind mount.
func (run *importAdmission) versionConflict(other *importAdmission) bool {
	if !run.scanVersions {
		return false
	}
	for _, scope := range run.versionScopes {
		if importPathScopesOverlap(other.sourcePaths, scope.parents) {
			return true
		}
		for _, next := range other.versionScopes {
			sameParent := false
			for parent := range scope.parents {
				if _, ok := next.parents[parent]; ok {
					sameParent = true
					break
				}
			}
			if sameParent && transferoverwrite.VersionMatches(scope.identity, next.identity) {
				return true
			}
		}
	}
	return false
}

func (run *importAdmission) conflicts(other *importAdmission) bool {
	if run.exclusive || other.exclusive || run.plan == other.plan || run.intent != "" && run.intent == other.intent {
		return true
	}
	for slot := range run.slots {
		if _, exists := other.slots[slot]; exists {
			return true
		}
	}
	return run.versionConflict(other) || other.versionConflict(run) || importPathScopesOverlap(run.paths, other.paths) || importPathScopesOverlap(other.paths, run.paths)
}

func importPathScopesOverlap(paths, other map[string]struct{}) bool {
	for path := range paths {
		for ancestor := path; ancestor != "/"; ancestor = filepath.Dir(ancestor) {
			if _, exists := other[ancestor]; exists {
				return true
			}
		}
	}
	return false
}

// Mutating providers are selected at admission. Changes to the plugin
// registry apply to later jobs; observers can still receive ordinary events.
func (a *App) canFreezeNativeImport() bool {
	for _, object := range a.originalLoadedPluginSnapshot() {
		if slices.Contains(object.manifest.Methods, "get_module") {
			return false
		}
	}
	a.pluginOriginalEventsMu.Lock()
	defer a.pluginOriginalEventsMu.Unlock()
	for name, handlers := range a.pluginOriginalChainHandlers {
		if len(handlers) != 0 && importMutationEvent(name) {
			return false
		}
	}
	return true
}

func importMutationEvent(name string) bool {
	switch name {
	case "transfer.rename.build", "transfer.rename", "transfer.intercept", "transfer.overwrite.check", "storage.operation":
		return true
	}
	return false
}
