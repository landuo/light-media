package brushflowlanduo

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// brushOwnershipDenied is a host refusal that proves the selected torrent is
// not reliably owned by this brush instance. The host rejects the selection
// before dispatching any daemon mutation, so it is not an uncertain effect.
type brushOwnershipDenied struct{ err error }

func (e brushOwnershipDenied) Error() string       { return e.err.Error() }
func (e brushOwnershipDenied) Unwrap() error       { return e.err }
func (brushOwnershipDenied) OwnershipDenied() bool { return true }
func ownershipDenied(err error) bool {
	var denied interface{ OwnershipDenied() bool }
	return errors.As(err, &denied) && denied.OwnershipDenied()
}

// ownershipRetryInterval bounds how long an unverified legacy record is
// skipped when its tags never change. Tag repair clears the marker
// immediately; this timer only recovers from external receipt/config fixes.
const ownershipRetryInterval = 6 * time.Hour

func ownershipMarkerPresent(t Task, tags []string) bool {
	return contains(tags, "已整理") && contains(tags, GlobalTag) && contains(tags, t.Tag())
}

func ownershipSkipped(rs *RecordSet, hash string) bool {
	r := rs.Values[hash]
	return r != nil && truth(r["ownership_unverified"])
}

func ownershipSkippedCount(rs *RecordSet) int {
	n := 0
	for _, r := range rs.Values {
		if truth(r["ownership_unverified"]) {
			n++
		}
	}
	return n
}

func filterOwnershipSkipped(rs *RecordSet, hashes []string) []string {
	out := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		if ownershipSkipped(rs, hash) {
			continue
		}
		out = append(out, hash)
	}
	return out
}

// markOwnershipUnverified records a host ownership refusal. The seed stays in
// the task and in the downloader; it is simply no longer included in
// destructive batches until its task marker is repaired or the retry timer
// expires. Logging once per denial keeps the scheduled runs quiet.
func (p *Core) markOwnershipUnverified(ctx context.Context, t Task, rs *RecordSet, hash string) {
	r := rs.Values[hash]
	if r == nil || truth(r["ownership_unverified"]) {
		return
	}
	r["ownership_unverified"] = true
	r["ownership_denied_at"] = float64(p.h.Now().UnixNano()) / 1e9
	p.h.Log(ctx, "warning", fmt.Sprintf("刷流任务 [%s] 跳过归属无法核实的种子：%s；补齐当前任务标记后会自动重试", t.Name(), text(r["title"])))
}

// clearRepairedOwnership returns a skipped seed to normal management when the
// full source-generated tag set is present again, or after the bounded retry
// interval so a receipt/config repair outside the tags is not hidden forever.
func (p *Core) clearRepairedOwnership(t Task, rs *RecordSet, torrents []DownloadState) {
	now := float64(p.h.Now().UnixNano()) / 1e9
	for _, d := range torrents {
		hash := torrentHash(d)
		r := rs.Values[hash]
		if r == nil || !truth(r["ownership_unverified"]) {
			continue
		}
		retry := ownershipMarkerPresent(t, torrentLabels(d))
		if !retry {
			deniedAt := number(r["ownership_denied_at"])
			retry = deniedAt > 0 && now-deniedAt >= ownershipRetryInterval.Seconds()
		}
		if retry {
			delete(r, "ownership_unverified")
			delete(r, "ownership_denied_at")
		}
	}
}

// reannounceSelected reannounces a batch. The host verifies ownership for the
// whole selection before dispatching; on an ownership refusal it reannounces
// one hash at a time so one unproven legacy seed cannot suppress the rest.
// Ownership refusals are recorded and are not returned as errors.
func (p *Core) reannounceSelected(ctx context.Context, t Task, rs *RecordSet, hashes []string) error {
	if len(hashes) == 0 {
		return nil
	}
	err := p.h.Reannounce(ctx, t.S("downloader"), hashes)
	if err == nil || !ownershipDenied(err) {
		return err
	}
	var firstErr error
	for _, hash := range hashes {
		err := p.h.Reannounce(ctx, t.S("downloader"), []string{hash})
		if err == nil {
			continue
		}
		if ownershipDenied(err) {
			p.markOwnershipUnverified(ctx, t, rs, hash)
			continue
		}
		if boundary(err) {
			return err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// deleteSelected deletes a batch and returns the hashes the daemon confirmed.
// On an ownership refusal the host did not dispatch the batch, so each hash is
// retried individually: proven seeds are still deleted while the unproven seed
// is marked and skipped. A daemon-side refusal or uncertain receipt remains an
// error for the caller, preserving the existing failure and read-back paths.
func (p *Core) deleteSelected(ctx context.Context, t Task, rs *RecordSet, hashes []string) ([]string, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	ok, err := p.h.Delete(ctx, t.S("downloader"), hashes, true)
	if err == nil {
		if !ok {
			return nil, nil
		}
		return markDeletedRecords(p, rs, hashes), nil
	}
	if !ownershipDenied(err) {
		return nil, err
	}
	deleted := []string{}
	var firstErr error
	for _, hash := range hashes {
		ok, err := p.h.Delete(ctx, t.S("downloader"), []string{hash}, true)
		if err == nil {
			if ok {
				deleted = append(deleted, markDeletedRecords(p, rs, []string{hash})...)
			}
			continue
		}
		if ownershipDenied(err) {
			p.markOwnershipUnverified(ctx, t, rs, hash)
			continue
		}
		if boundary(err) {
			return deleted, err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return deleted, firstErr
}

func markDeletedRecords(p *Core, rs *RecordSet, hashes []string) []string {
	now := float64(p.h.Now().UnixNano()) / 1e9
	out := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		if r := rs.Values[hash]; r != nil {
			r["deleted"] = true
			r["deleted_time"] = now
			out = append(out, hash)
		}
	}
	return out
}
