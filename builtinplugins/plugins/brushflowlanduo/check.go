package brushflowlanduo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Boundary errors stop subsequent external calls. The App creates them from
// its private dispatch/owner receipts, never from HTTP wording or worker data.
type effectBoundary interface{ StopExternalEffects() bool }

func boundary(e error) bool { var b effectBoundary; return errors.As(e, &b) && b.StopExternalEffects() }
func (p *Core) Check(ctx context.Context, id string, wait bool) error {
	t, ok := p.task(id)
	if !ok || !p.Enabled() || !t.B("enabled") {
		return nil
	}
	lock := p.taskLock(id)
	// Scheduled checks and the promotion clock use the lock as a try-lock. A
	// brush run can hold it for minutes; blocking that scheduler thread would
	// pile up ticks and hide the next promotion deadline. The next clock tick
	// retries instead. Only an explicit caller waits.
	if wait {
		lock.Lock()
	} else if !lock.TryLock() {
		p.h.Log(ctx, "info", fmt.Sprintf("刷流任务 [%s] 已有操作执行中，本轮检查跳过", t.Name()))
		return nil
	}
	t, ok = p.task(id)
	if !ok || !p.Enabled() || !t.B("enabled") {
		lock.Unlock()
		return nil
	}
	r := p.newReport("check")
	p.SetRuntime(id, Row{"state": "running", "operation": "check", "last_error": nil, "last_check_at": float64(p.h.Now().Unix())})
	err := p.runCheck(ctx, t, r)
	if err != nil {
		r["success"] = false
		r["error"] = err.Error()
		p.SetRuntime(id, Row{"state": "idle", "operation": nil, "last_error": err.Error()})
		p.h.Log(ctx, "error", fmt.Sprintf("刷流任务 [%s] 检查失败：%s", t.Name(), err))
	} else {
		r["success"] = r["result"] != "downloader_unavailable" && r["result"] != "downloader_error"
	}
	result := text(r["result"])
	if err != nil || result == "downloader_unavailable" || result == "downloader_error" {
		p.markPromotionFailure(id)
	} else {
		p.clearPromotionFailure(id)
	}
	lock.Unlock()
	globalRan := false
	if p.Config().GlobalDynamic() && err == nil && !boundary(err) {
		globalRan = true
		n, e := p.GlobalDelete(ctx)
		if e == nil || n > 0 {
			r["global_deleted_count"] = n
			r["deleted_count"] = number(r["deleted_count"]) + float64(n)
		}
		if e != nil {
			r["success"] = false
			r["error"] = e.Error()
			p.SetRuntime(id, Row{"last_error": e.Error()})
			p.h.Log(ctx, "error", "全局动态删种失败："+e.Error())
			if err == nil {
				err = e
			}
		}
	}
	if globalRan {
		// Global dynamic deletion may update progress or mark records deleted
		// in any task, so the per-task promotion clocks are stale now.
		p.invalidateAllPromotionNext()
	}
	r["finished_at"] = p.h.Now().Format(time.RFC3339)
	saveErr := p.appendRun(ctx, id, r)
	p.SetRuntime(id, Row{"state": "idle", "operation": nil})
	if err != nil {
		return err
	}
	return saveErr
}
func (p *Core) syncTags(ctx context.Context, t Task, ds *Downloader, ss []Site, ts, unmanaged *RecordSet, torrents []DownloadState) error {
	if ds == nil || ds.Kind != "qbittorrent" {
		return nil
	}
	var e error
	added, removed, reset := []Row{}, []Row{}, []Row{}
	for _, d := range torrents {
		hash := torrentHash(d)
		tags := torrentLabels(d)
		r, exists := ts.Values[hash]
		hasUnique, hasGlobal := contains(tags, t.Tag()), contains(tags, GlobalTag)
		primary := false
		if hasGlobal && !exists {
			site, _ := p.siteByTorrent(d, ss)
			if site == t.SiteID() {
				for _, v := range p.Config().Tasks {
					if v.SiteID() == site {
						primary = v.ID() == t.ID()
						break
					}
				}
			}
		}
		managed := hasUnique || hasGlobal && exists || hasGlobal && !exists && primary
		if managed {
			if !exists {
				r = unmanaged.Del(hash)
				if r == nil {
					r = p.convertRecord(t, d, ss)
				}
				r["task_id"] = t.ID()
				r["task_name"] = t.Name()
				ts.Set(hash, r)
				added = append(added, r)
			} else if truth(r["deleted"]) {
				r["deleted"] = false
				delete(r, "deleted_time")
				reset = append(reset, r)
			}
		} else if exists {
			unmanaged.Set(hash, ts.Del(hash))
			removed = append(removed, unmanaged.Values[hash])
		}
	}
	// Most checks see the same tag membership; do not rewrite both full record
	// sets when nothing was added, removed or restored.
	if len(added) == 0 && len(removed) == 0 && len(reset) == 0 {
		return nil
	}
	if e = p.put(ctx, t.ID(), "torrents", ts); e != nil {
		return e
	}
	if e = p.put(ctx, t.ID(), "unmanaged", unmanaged); e != nil {
		return e
	}
	for _, v := range []struct {
		title, status, reason string
		rs                    []Row
	}{{"【刷流任务种子加入】", "纳入刷流管理", "刷流任务标签匹配", added}, {"【刷流任务种子移除】", "移除刷流管理", "刷流任务标签移除", removed}, {"【刷流任务状态更新】", "恢复为正常", "下载器中仍存在对应种子", reset}} {
		if e = p.syncNotice(ctx, t, v.title, v.status, v.reason, v.rs); e != nil {
			return e
		}
	}
	return nil
}
func (p *Core) missing(ctx context.Context, t Task, ts *RecordSet, check []string, ds []DownloadState) error {
	exists := map[string]bool{}
	for _, d := range ds {
		exists[torrentHash(d)] = true
	}
	removed := []Row{}
	for _, k := range check {
		r := ts.Values[k]
		if r != nil && !exists[k] && !truth(r["deleted"]) {
			r["deleted"] = true
			r["deleted_time"] = float64(p.h.Now().UnixNano()) / 1e9
			removed = append(removed, r)
		}
	}
	return p.syncNotice(ctx, t, "【刷流任务状态更新】", "更新为已删除", "下载器中找不到对应种子", removed)
}
func (p *Core) runCheck(ctx context.Context, t Task, r Row) error {
	valid, ss, e := p.loadReference(ctx, t, true)
	if e != nil {
		return fmt.Errorf("校验站点/下载器引用失败: %w", e)
	}
	if !valid {
		r["result"] = "downloader_unavailable"
		return nil
	}
	ds, e := p.service(ctx, t)
	if e != nil {
		return fmt.Errorf("读取下载器服务失败: %w", e)
	}
	if ds == nil {
		r["result"] = "downloader_unavailable"
		return nil
	}
	ts, e := p.records(ctx, t.ID(), "torrents")
	if e != nil {
		return fmt.Errorf("读取任务种子记录失败: %w", e)
	}
	unmanaged, e := p.records(ctx, t.ID(), "unmanaged")
	if e != nil {
		return fmt.Errorf("读取未管理记录失败: %w", e)
	}
	torrents, e := p.h.Torrents(ctx, t.S("downloader"))
	if e != nil {
		// The daemon state is unavailable. Never leave unfinished brush
		// torrents downloading on an unverified promotion: pause them from the
		// stored hashes, which needs no second daemon listing. This is the
		// fail-closed path that stops a paid download while the read is broken.
		if t.B("del_no_free") {
			paused, pauseErr := p.pauseUnverified(ctx, t, ts, "")
			if pauseErr != nil {
				if boundary(pauseErr) {
					return pauseErr
				}
				p.h.Log(ctx, "error", fmt.Sprintf("刷流任务 [%s] 促销兜底暂停失败：%s", t.Name(), pauseErr))
			} else if len(paused) > 0 {
				r["paused_count"] = len(paused)
				p.h.Log(ctx, "warning", fmt.Sprintf("刷流任务 [%s] 无法读取下载器种子列表，已暂停 %d 个未完成种子等待促销复核：%s", t.Name(), len(paused), e))
			}
			if putErr := p.put(ctx, t.ID(), "torrents", ts); putErr != nil {
				return putErr
			}
		}
		r["result"] = "downloader_error"
		return configError("连接下载器出错: " + e.Error())
	}
	if e = p.syncTags(ctx, t, ds, ss, ts, unmanaged, torrents); e != nil {
		return fmt.Errorf("同步标签失败: %w", e)
	}
	p.clearRepairedOwnership(t, ts, torrents)
	hashes := append([]string{}, ts.Order...)
	if len(hashes) == 0 {
		if e = p.CleanupTaskTag(ctx, t, torrents); e != nil {
			return e
		}
		r["result"] = "no_managed_torrents"
		r["active_count"] = 0
		if _, e = p.recalculateFrom(ctx, t.ID(), ts, nil); e != nil {
			return e
		}
		p.refreshPromotionNext(ctx, t, ts)
		return nil
	}
	byHash := map[string]DownloadState{}
	for _, d := range torrents {
		byHash[torrentHash(d)] = d
	}
	check := []DownloadState{}
	for _, hash := range hashes {
		if d, ok := byHash[hash]; ok {
			check = append(check, d)
		}
	}
	updateRecords(p, check, ts)
	// Persist progress before promotion checks and deletes. A later host error
	// must not discard counters that were already read successfully.
	if e = p.put(ctx, t.ID(), "torrents", ts); e != nil {
		return fmt.Errorf("保存种子进度失败: %w", e)
	}
	if e = p.missing(ctx, t, ts, hashes, torrents); e != nil {
		return e
	}
	// A seed the host refused to verify stays in the task and in the downloader
	// but must not keep poisoning promotion or deletion batches. Keep updating
	// its progress above; only the destructive decisions are withheld.
	eligible := make([]DownloadState, 0, len(check))
	for _, d := range check {
		if ownershipSkipped(ts, torrentHash(d)) {
			continue
		}
		eligible = append(eligible, d)
	}
	promotionDelete, promotionPause, e := p.protectPromotion(ctx, t, eligible, ts)
	if e != nil {
		return fmt.Errorf("促销保护检查失败: %w", e)
	}
	filtered := []DownloadState{}
	for _, d := range eligible {
		if !contains(promotionDelete, torrentHash(d)) {
			filtered = append(filtered, d)
		}
	}
	filtered = filterTags(filtered, t.S("delete_except_tags"))
	deletes := []string{}
	if !p.Config().GlobalDynamic() {
		if t.B("proxy_delete") && t.S("delete_size_range") != "" {
			deletes, e = p.taskDynamicDelete(ctx, t, filtered, ts)
		} else {
			deletes, e = p.conditionDeletes(ctx, t, filtered, ts, false)
		}
		if e != nil {
			return e
		}
	}
	deletes = unique(append(promotionDelete, deletes...))
	deleted := false
	var deletedHashes []string
	if len(deletes) > 0 {
		// A refused delete (for example, files shared with a seeding torrent)
		// must not discard the promotion evidence just collected for this task.
		if t.B("del_no_free") {
			if e := p.put(ctx, t.ID(), "torrents", ts); e != nil {
				return fmt.Errorf("保存种子促销核验结果失败: %w", e)
			}
		}
		if ds.Kind == "qbittorrent" {
			reannounce := []string{}
			protected := append(append([]string{}, promotionDelete...), promotionPause...)
			for _, h := range deletes {
				if !contains(protected, h) {
					reannounce = append(reannounce, h)
				}
			}
			if len(reannounce) > 0 {
				if e = p.reannounceSelected(ctx, t, ts, reannounce); e != nil {
					if boundary(e) {
						return e
					}
					p.h.Log(ctx, "error", "强制重新汇报 Tracker 失败："+e.Error())
				}
			}
		}
		// A host ownership refusal can surface while reannouncing or deleting.
		// Drop the now-marked seeds before the batch delete and before the
		// promotion read-back; the remaining proven seeds still proceed.
		deletes = filterOwnershipSkipped(ts, deletes)
		promotionDelete = filterOwnershipSkipped(ts, promotionDelete)
		deletedHashes, e = p.deleteSelected(ctx, t, ts, deletes)
		if e != nil {
			return e
		}
		deletes = filterOwnershipSkipped(ts, deletes)
		promotionDelete = filterOwnershipSkipped(ts, promotionDelete)
		if len(deletedHashes) > 0 {
			deleted = true
		} else if len(promotionDelete) > 0 {
			// The daemon can apply a batch delete while the host's post-delete
			// receipt stays incomplete. Read the list once to distinguish a
			// cleanup bookkeeping gap from a delete that did not happen; the
			// torrents were already paused above, so a true failure is safe.
			remaining, readErr := p.h.Torrents(ctx, t.S("downloader"))
			if readErr == nil {
				present := map[string]bool{}
				for _, d := range remaining {
					present[torrentHash(d)] = true
				}
				allGone := true
				for _, h := range deletes {
					if present[h] {
						allGone = false
						break
					}
				}
				if allGone {
					deleted = true
					deletedHashes = markDeletedRecords(p, ts, deletes)
					p.h.Log(ctx, "info", "刷流任务删除回执未确认，但下载器列表已无对应种子，按已删除记录")
				}
			}
			if !deleted {
				return configError("促销已结束或状态无法核实的种子未能删除，请立即检查下载器")
			}
		}
	}
	arch, e := p.archive(ctx, t, ts)
	if e != nil {
		return e
	}
	cleanupTorrents := torrents
	if deleted {
		cleanupTorrents = nil
	}
	if e = p.CleanupTaskTag(ctx, t, cleanupTorrents); e != nil {
		return e
	}
	if e = p.put(ctx, t.ID(), "torrents", ts); e != nil {
		return e
	}
	if _, e = p.recalculateFrom(ctx, t.ID(), ts, arch); e != nil {
		return e
	}
	active := 0
	for _, v := range ts.Values {
		if !truth(v["deleted"]) {
			active++
		}
	}
	n := len(deletedHashes)
	if skipped := ownershipSkippedCount(ts); skipped > 0 {
		r["ownership_skipped_count"] = skipped
	}
	r["result"] = "completed"
	r["deleted_count"] = n
	r["paused_count"] = len(promotionPause)
	r["active_count"] = active
	p.refreshPromotionNext(ctx, t, ts)
	return nil
}
func (p *Core) protectPromotion(ctx context.Context, t Task, torrents []DownloadState, ts *RecordSet) ([]string, []string, error) {
	del, pause := []string{}, []string{}
	if !t.B("del_no_free") {
		return del, pause, nil
	}
	for _, d := range torrents {
		hash := torrentHash(d)
		record := ts.Values[hash]
		if record == nil || truth(record["deleted"]) {
			continue
		}
		info := p.torrentInfo(d)
		if complete(info) {
			continue
		}
		// A record that was never free is intentionally paused and is never
		// resumed automatically; skip the repeated promotion probe.
		if truth(record["promotion_paused_at"]) && text(record["promotion_pause_reason"]) == promotionPauseNotFree {
			continue
		}
		expired, why, e := p.promotionExpired(ctx, t, info, record)
		if e != nil {
			return nil, nil, e
		}
		if expired {
			del = append(del, hash)
			if e = p.deleteNotice(ctx, t, record, why); e != nil {
				return nil, nil, e
			}
			p.h.Log(ctx, "info", "刷流任务删除种子："+text(record["title"])+"，原因："+why)
			continue
		}
		// The host only allows "start" in the brush phase, so a check cannot
		// resume a paused torrent. Keep the safe record paused; an explicit
		// operator action decides whether to resume it.
		if p.promotionSafe(t, record) {
			// A torrent paused earlier over an unverified promotion is safe again
			// once the site confirms it free, with or without a deadline. A check
			// may not start torrents, so hand it to the next brush round.
			if truth(record["promotion_paused_at"]) && text(record["promotion_pause_reason"]) == promotionPauseVerify {
				record["promotion_resume_pending"] = true
			}
			continue
		}
		pause = append(pause, hash)
	}
	stop := unique(append(append([]string{}, del...), pause...))
	stopped := true
	var e error
	if len(stop) > 0 {
		stopped, e = p.h.Pause(ctx, t.S("downloader"), stop)
		if e != nil {
			if boundary(e) {
				return nil, nil, e
			}
			p.h.Log(ctx, "error", "刷流任务促销安全暂停接口异常："+e.Error())
			stopped = false
		}
	}
	if len(stop) > 0 && !stopped {
		p.h.Log(ctx, "error", "刷流任务促销安全暂停失败，改为删除受影响的未完成种子")
		del = stop
		pause = []string{}
	} else {
		now := float64(p.h.Now().UnixNano()) / 1e9
		for _, h := range pause {
			r := ts.Values[h]
			if r == nil {
				continue
			}
			if !truth(r["promotion_paused_at"]) {
				p.h.Log(ctx, "warning", "刷流任务暂停促销状态无法确认的种子："+text(r["title"])+"，需确认优惠后手动恢复")
			}
			r["promotion_paused_at"] = now
			r["promotion_pause_reason"] = promotionPauseReason(r)
		}
	}
	return del, pause, nil
}
func downloadTimeoutReason(t Task, info Row) string {
	seconds, known := info["dltime"].(int64)
	hours := t.N("download_time")
	if known && hours > 0 && float64(seconds) >= hours*3600 {
		return "累计下载时间达到 " + text(t.Row["download_time"]) + " 小时"
	}
	return ""
}

func (p *Core) deleteCondition(ctx context.Context, t Task, info, r Row) (bool, string, error) {
	expired, why, e := p.promotionExpired(ctx, t, info, r)
	if e != nil || expired {
		return expired, why, e
	}
	if truth(r["hit_and_run"]) && (t.N("hr_seed_time") != 0 || t.N("seed_ratio") != 0) {
		if t.N("hr_seed_time") != 0 && number(info["seeding_time"]) >= t.N("hr_seed_time")*3600 {
			return true, "H&R 做种时间达到 " + text(t.Row["hr_seed_time"]) + " 小时", nil
		}
		if t.N("seed_ratio") != 0 && number(info["ratio"]) >= t.N("seed_ratio") {
			return true, "H&R 分享率达到 " + text(t.Row["seed_ratio"]), nil
		}
		return false, "H&R 种子尚未满足删除条件", nil
	}
	checks := []struct {
		key, field string
		factor     float64
		reason     string
	}{{"seed_time", "seeding_time", 3600, "做种时间达到 %s 小时"}, {"seed_ratio", "ratio", 1, "分享率达到 %s"}, {"seed_size", "uploaded", 1024 * 1024 * 1024, "上传量达到 %s GB"}}
	for _, c := range checks {
		if t.N(c.key) != 0 && number(info[c.field]) >= t.N(c.key)*c.factor {
			return true, fmt.Sprintf(c.reason, text(t.Row[c.key])), nil
		}
	}
	if why := downloadTimeoutReason(t, info); why != "" {
		return true, why, nil
	}
	if t.N("seed_avgspeed") != 0 && number(info["avg_upspeed"]) <= t.N("seed_avgspeed")*1024 && number(info["seeding_time"]) >= 1800 {
		return true, "平均上传速度低于 " + text(t.Row["seed_avgspeed"]) + " KB/s", nil
	}
	if t.N("seed_inactivetime") != 0 && number(info["iatime"]) >= t.N("seed_inactivetime")*60 {
		return true, "未活动时间达到 " + text(t.Row["seed_inactivetime"]) + " 分钟", nil
	}
	return false, "尚未满足删除条件", nil
}
func (p *Core) conditionDeletes(ctx context.Context, t Task, ds []DownloadState, rs *RecordSet, dynamic bool) ([]string, error) {
	out := []string{}
	for _, d := range ds {
		hash := torrentHash(d)
		r := rs.Values[hash]
		if r == nil {
			continue
		}
		ok, why, e := p.deleteCondition(ctx, t, p.torrentInfo(d), r)
		if e != nil {
			return nil, e
		}
		if !ok {
			continue
		}
		out = append(out, hash)
		if dynamic {
			why = "触发动态删除阈值，" + why
		}
		if e = p.deleteNotice(ctx, t, r, why); e != nil {
			return nil, e
		}
		p.h.Log(ctx, "info", "刷流任务删除种子："+text(r["title"])+"，原因："+why)
	}
	return out, nil
}
func (p *Core) dynamicPreDelete(ctx context.Context, t Task, ds []DownloadState, rs *RecordSet) ([]string, error) {
	out := []string{}
	for _, d := range ds {
		hash := torrentHash(d)
		r := rs.Values[hash]
		if r == nil || truth(r["hit_and_run"]) {
			continue
		}
		info := p.torrentInfo(d)
		expired, why, e := p.promotionExpired(ctx, t, info, r)
		if e != nil {
			return nil, e
		}
		if !expired {
			why = downloadTimeoutReason(t, info)
			if why == "" {
				continue
			}
		}
		out = append(out, hash)
		if e = p.deleteNotice(ctx, t, r, why); e != nil {
			return nil, e
		}
	}
	return out, nil
}
func (p *Core) taskDynamicDelete(ctx context.Context, t Task, ds []DownloadState, rs *RecordSet) ([]string, error) {
	if !t.B("proxy_delete") || t.S("delete_size_range") == "" {
		return []string{}, nil
	}
	infos := map[string]Row{}
	for _, d := range ds {
		infos[torrentHash(d)] = p.torrentInfo(d)
	}
	size := seedingSize(rs)
	pre, e := p.dynamicPreDelete(ctx, t, ds, rs)
	if e != nil {
		return nil, e
	}
	for _, h := range pre {
		size -= number(infos[h]["total_size"])
	}
	remaining := []DownloadState{}
	for _, d := range ds {
		if !contains(pre, torrentHash(d)) {
			remaining = append(remaining, d)
		}
	}
	limits := ranges(t.S("delete_size_range"), 1024*1024*1024)
	min, max := limits[0], limits[0]
	if len(limits) > 1 {
		max = limits[1]
	}
	if size < max {
		return pre, nil
	}
	del := append([]string{}, pre...)
	conditional, e := p.conditionDeletes(ctx, t, remaining, rs, true)
	if e != nil {
		return nil, e
	}
	del = append(del, conditional...)
	for _, h := range conditional {
		size -= number(infos[h]["total_size"])
	}
	if size > min {
		hashes := []string{}
		for _, d := range remaining {
			h := torrentHash(d)
			if !contains(del, h) {
				hashes = append(hashes, h)
			}
		}
		done, e := p.h.Completed(ctx, t.S("downloader"), hashes)
		if e != nil {
			return nil, e
		}
		candidates := []struct {
			hash string
			info Row
		}{}
		for _, d := range done {
			hash := torrentHash(d)
			if truth(rs.Values[hash]["hit_and_run"]) {
				continue
			}
			info := infos[hash]
			if info == nil {
				info = p.torrentInfo(d)
			}
			candidates = append(candidates, struct {
				hash string
				info Row
			}{hash, info})
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			return number(candidates[i].info["seeding_time"]) > number(candidates[j].info["seeding_time"])
		})
		for _, c := range candidates {
			if size <= min {
				break
			}
			del = append(del, c.hash)
			size -= number(c.info["total_size"])
			if e = p.deleteNotice(ctx, t, rs.Values[c.hash], "触发动态删除阈值，系统按做种时间清理"); e != nil {
				return nil, e
			}
		}
	}
	if len(limits) > 1 && len(del) > 0 && t.B("notify") {
		e = p.h.Message(ctx, Notice{Title: "【刷流任务动态删除】", Text: fmt.Sprintf("任务：%s\n删除：%d 个种子\n当前做种：%.1f GB", t.Name(), len(del), BytesToGB(size))})
		if e != nil {
			return nil, e
		}
	}
	return del, nil
}
func (p *Core) archive(ctx context.Context, t Task, rs *RecordSet) (*RecordSet, error) {
	if t.N("auto_archive_days") <= 0 {
		return nil, nil
	}
	now := float64(p.h.Now().UnixNano()) / 1e9
	moving := []string{}
	for _, h := range rs.Order {
		r := rs.Values[h]
		if !truth(r["deleted"]) {
			continue
		}
		v := r["deleted_time"]
		numeric := false
		switch v.(type) {
		case int, int64, float64, json.Number:
			numeric = true
		}
		if v == nil || numeric && now-number(v) > t.N("auto_archive_days")*86400 {
			moving = append(moving, h)
		}
	}
	if len(moving) == 0 {
		return nil, nil
	}
	arch, e := p.records(ctx, t.ID(), "archived")
	if e != nil {
		return nil, e
	}
	for _, h := range moving {
		arch.Set(h, rs.Del(h))
	}
	if e = p.put(ctx, t.ID(), "archived", arch); e != nil {
		return nil, e
	}
	return arch, nil
}
func (p *Core) CleanupTaskTag(ctx context.Context, t Task, ds []DownloadState) error {
	name := t.S("downloader")
	if name == "" {
		return nil
	}
	d, e := p.h.Downloader(ctx, name)
	if e != nil {
		if boundary(e) {
			return e
		}
		p.h.Log(ctx, "warning", fmt.Sprintf("清理刷流任务 [%s] 标签失败：%s", t.Name(), e))
		return nil
	}
	if d == nil || d.Kind != "qbittorrent" {
		return nil
	}
	if ds == nil {
		ds, e = p.h.Torrents(ctx, name)
		if e != nil {
			if boundary(e) {
				return e
			}
			p.h.Log(ctx, "warning", fmt.Sprintf("清理刷流任务 [%s] 标签时获取下载器种子失败", t.Name()))
			return nil
		}
	}
	for _, d := range ds {
		if contains(torrentLabels(d), t.Tag()) {
			return nil
		}
	}
	ok, e := p.h.DeleteTags(ctx, name, []string{t.Tag()})
	if e != nil {
		if boundary(e) {
			return e
		}
		p.h.Log(ctx, "warning", fmt.Sprintf("清理刷流任务 [%s] 标签失败：%s", t.Name(), e))
		return nil
	}
	if ok {
		p.h.Log(ctx, "info", fmt.Sprintf("清理刷流任务 [%s] 未使用标签：%s", t.Name(), t.Tag()))
	}
	return nil
}
func (p *Core) CleanupTags(ctx context.Context) error {
	services, e := p.h.Downloaders(ctx)
	if e != nil {
		return e
	}
	for _, reference := range services {
		if reference.Kind != "qbittorrent" {
			continue
		}
		d, e := p.h.Downloader(ctx, reference.Name)
		if e != nil {
			if boundary(e) {
				return e
			}
			p.h.Log(ctx, "warning", "扫描清理历史刷流标签失败："+e.Error())
			return nil
		}
		if d == nil || d.Kind != "qbittorrent" {
			continue
		}
		tags, e := p.h.Tags(ctx, d.Name)
		if e != nil {
			if boundary(e) {
				return e
			}
			p.h.Log(ctx, "warning", "扫描清理历史刷流标签失败："+e.Error())
			return nil
		}
		candidates := []string{}
		for _, tag := range tags {
			tag = strings.TrimSpace(tag)
			if strings.HasPrefix(tag, "刷流-") {
				candidates = append(candidates, tag)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		ts, e := p.h.Torrents(ctx, d.Name)
		if e != nil {
			if boundary(e) {
				return e
			}
			p.h.Log(ctx, "warning", fmt.Sprintf("扫描下载器 [%s] 刷流标签时获取种子失败", d.Name))
			continue
		}
		used := []string{}
		for _, t := range ts {
			used = append(used, torrentLabels(t)...)
		}
		unused := []string{}
		for _, tag := range candidates {
			if !contains(used, tag) {
				unused = append(unused, tag)
			}
		}
		if len(unused) > 0 {
			ok, e := p.h.DeleteTags(ctx, d.Name, unused)
			if e != nil {
				if boundary(e) {
					return e
				}
				p.h.Log(ctx, "warning", "扫描清理历史刷流标签失败："+e.Error())
				return nil
			}
			if ok {
				p.h.Log(ctx, "info", fmt.Sprintf("清理下载器 [%s] 未使用刷流标签：%s", d.Name, strings.Join(unused, ",")))
			}
		}
	}
	return nil
}
