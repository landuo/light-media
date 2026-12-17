package app

import (
	"context"
	"fmt"
	"light-media/internal/catalog"
)

type workflowKey struct{}

func (a *App) workflow(ctx context.Context, provided string, m catalog.Media) string {
	if value, ok := ctx.Value(workflowKey{}).(string); ok && value != "" {
		return value
	}
	if provided != "" {
		var v struct {
			MediaKey string `json:"media_key"`
		}
		if a.Store.Get(ctx, "workflow", provided, &v) == nil && v.MediaKey == mediaKey(m) {
			return provided
		}
	}
	key := id("wf_")
	_ = a.Store.Put(ctx, "workflow", key, map[string]string{"media_key": mediaKey(m), "created_at": now()})
	return key
}
func (a *App) logSite(s SiteStatus, wf string) {
	level := "INFO"
	if s.Status == "failed" || s.Status == "partial" || s.Status == "timeout" {
		level = "WARN"
	}
	name := s.ID
	for _, site := range a.settingsSnapshot().Sites {
		if site.ID == s.ID && site.Name != "" {
			name = site.Name
			break
		}
	}
	result := map[string]string{"ok": logResultSuccess, "empty": "无结果", "failed": logResultFailed, "timeout": logResultTimeout, "cancelled": logResultCancelled, "partial": logResultPartial}[s.Status]
	if result == "" {
		result = s.Status
	}
	detail := fmt.Sprintf("找到 %d 个候选资源", s.Count)
	if s.Message != "" {
		detail += "，" + logHumanizeMessage(s.Message)
	}
	a.logStructuredExtra(level, "sites", "search_result", "搜索站点资源", logTargetName(name), result, detail, wf, "", map[string]any{"duration_ms": s.ElapsedMS, "site_id": s.ID})
}

func (a *App) logSearchDecision(out SearchOutput, m catalog.Media) {
	candidates := out.Candidates
	if len(candidates) > 500 {
		candidates = candidates[:500]
	}
	accepted := 0
	for _, c := range candidates {
		if c.Accepted {
			accepted++
		}
	}
	// MoviePilot logs per-candidate filter decisions; it does not persist the
	// candidate list. Keep only this bounded summary line, not a per-workflow
	// database document.
	a.logStructured("INFO", "decision", "evaluated", "筛选资源候选", logTargetName(m.Title), logResultSuccess, fmt.Sprintf("筛选 %d 个候选，%d 个可选", len(candidates), accepted), out.WorkflowID, "")
}
