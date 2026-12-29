package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// recordHistoryMediaRemoval removes the physical media file named by the
// history record and then updates local inventory rows on a best-effort basis.
// Organize and history deletion are authorized by the recorded source/media
// path itself, not by download records, reservations or managed-file ownership.
func (a *App) removeHistoryRecordedTarget(ctx context.Context, path string) error {
	if _, err := a.removeHistoryMediaPath(path); err != nil {
		return err
	}
	a.forgetHistoryMediaIndex(ctx, path)
	return nil
}

// removeHistoryMediaPath follows MoviePilot StorageChain.delete_media_file:
// regular files are removed, a Blu-ray directory may be removed as a unit, and
// ordinary directories are left untouched. A root or first-level path is never
// eligible. Empty parents are pruned only outside configured media boundaries.
func (a *App) removeHistoryMediaPath(path string) (bool, error) {
	clean := filepath.Clean(path)
	if !historyMediaPathDeletable(clean) {
		return false, bad("INVALID_SOURCE", "文件路径不允许直接删除")
	}
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		bluray := false
		for _, name := range []string{"BDMV", "CERTIFICATE"} {
			if child, statErr := os.Lstat(filepath.Join(clean, name)); statErr == nil && child.IsDir() {
				bluray = true
				break
			}
		}
		if !bluray {
			return false, nil
		}
		if err := os.RemoveAll(clean); err != nil {
			return false, err
		}
	} else if err := os.Remove(clean); err != nil {
		return false, err
	}
	a.pruneHistoryMediaParents(clean)
	return true, nil
}

func historyMediaPathDeletable(path string) bool {
	if path == "" || path == string(filepath.Separator) || !importPath(path) || browserInternal(path) {
		return false
	}
	relative, err := filepath.Rel(string(filepath.Separator), path)
	if err != nil || relative == "." || strings.HasPrefix(relative, "..") {
		return false
	}
	// MoviePilot refuses to delete a root or first-level directory. A path
	// directly below the root (for example /media/file) is already eligible.
	return strings.Count(relative, string(filepath.Separator)) >= 1
}

func (a *App) pruneHistoryMediaParents(path string) {
	boundaries := a.historyMediaBoundaries()
	parent := filepath.Dir(path)
	for parent != "" && parent != string(filepath.Separator) && historyMediaPathDeletable(parent) {
		if boundaries[parent] {
			return
		}
		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 0 {
			return
		}
		if err := os.Remove(parent); err != nil {
			return
		}
		parent = filepath.Dir(parent)
	}
}

func (a *App) historyMediaBoundaries() map[string]bool {
	settings := a.Settings()
	out := map[string]bool{}
	for _, path := range settings.AllowedRoots {
		out[filepath.Clean(path)] = true
	}
	for _, root := range settings.Roots {
		if root.Path != "" {
			out[filepath.Clean(root.Path)] = true
		}
	}
	for _, rule := range settings.Directories {
		for _, path := range []string{rule.SourcePath, rule.DownloadPath, rule.LibraryPath} {
			if path != "" {
				out[filepath.Clean(path)] = true
			}
		}
	}
	return out
}

// forgetHistoryMediaIndex drops only derived inventory ownership for a file
// whose media path the user just removed. Errors are deliberately ignored: a
// stale index row must not make a successful file/history removal fail.
func (a *App) forgetHistoryMediaIndex(ctx context.Context, path string) {
	rows, err := a.Store.DB.QueryContext(ctx, `SELECT id FROM library_asset WHERE path=?`, path)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		_, _ = a.Store.DB.ExecContext(ctx, `UPDATE library_asset
 SET payload=CAST(json_set(payload,'$.state','removed','$.fnos_state','needs_attention','$.error','媒体文件已从整理历史移除') AS BLOB),
     state='removed', updated_at=?
 WHERE id=?`, now(), id)
		_, _ = a.Store.DB.ExecContext(ctx, `DELETE FROM asset_slots WHERE asset_id=?`, id)
		_, _ = a.Store.DB.ExecContext(ctx, `DELETE FROM library_asset_proof WHERE asset_id=?`, id)
	}
	_, _ = a.Store.DB.ExecContext(ctx, `DELETE FROM managed_file WHERE id=?`, tokenHash(path))
}
