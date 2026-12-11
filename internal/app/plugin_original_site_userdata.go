package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"light-media/internal/sites"
)

// SiteChain.refresh_userdata asks the module dispatcher before the native
// indexer. The source DTO stays distinct from the site's connection diagnostic.
// A list still reaches the core module, whose scalar DTO cannot replace it.
func (a *App) originalSiteUserData(ctx context.Context, site SiteConfig, native func() (sites.UserStats, *sites.SourceUserData, error)) (sites.UserStats, *sites.SourceUserData, error) {
	groups, err := a.originalPluginModules(ctx, "")
	if err != nil || !originalModuleGroupsHaveMethod(groups, "refresh_userdata") {
		if err != nil {
			return sites.UserStats{}, nil, err
		}
		return native()
	}
	fields, err := a.originalResourceSiteFields(ctx, site)
	if err != nil {
		return sites.UserStats{}, nil, err
	}
	kwargs, _ := json.Marshal(map[string]any{"site": fields})
	result, err := a.invokeOriginalPluginModuleGroups(ctx, "refresh_userdata", nil, json.RawMessage(`[]`), kwargs, nil, groups)
	if err != nil {
		return sites.UserStats{}, nil, err
	}
	if originalModuleResultEmpty(result) {
		return native()
	}
	var list []json.RawMessage
	if json.Unmarshal(result, &list) == nil && list != nil {
		_, _, _ = native()
		if len(list) == 0 {
			return sites.UserStats{}, nil, nil
		}
		return sites.UserStats{}, nil, originalSiteUserDataInvalid()
	}
	if !originalModuleResultTruthy(result) {
		return sites.UserStats{}, nil, nil
	}
	var fieldsRaw map[string]json.RawMessage
	if json.Unmarshal(result, &fieldsRaw) != nil || fieldsRaw == nil {
		return sites.UserStats{}, nil, originalSiteUserDataInvalid()
	}
	dto := &sites.SourceUserData{SeedingInfo: [][2]int64{}, Messages: [][]any{}}
	for _, key := range []string{"seeding_info", "message_unread_contents"} {
		if _, exists := fieldsRaw[key]; !exists {
			fieldsRaw[key] = json.RawMessage(`[]`)
		}
	}
	for _, key := range []string{"domain", "updated_day"} {
		if _, exists := fieldsRaw[key]; !exists {
			fieldsRaw[key] = json.RawMessage(`null`)
		}
	}
	result, _ = json.Marshal(fieldsRaw)
	if json.Unmarshal(result, dto) != nil {
		return sites.UserStats{}, nil, originalSiteUserDataInvalid()
	}
	return originalSiteUserDataStats(dto), dto, nil
}

func originalSiteUserDataInvalid() error {
	return bad("PLUGIN_MODULE_RESULT_INVALID", "站点用户数据插件返回格式无效")
}

func (a *App) reportOriginalSiteModuleFailure(ctx context.Context, err error) {
	kind, stack, known := sites.SourceUserModuleFailureDiagnostic(err)
	if !known {
		return
	}
	title := siteSystemModuleName + "发生了错误"
	message := siteNativeModuleErrorText(kind)
	a.systemMessages.put("system", &title, message, nil, time.Now())
	raw, marshalErr := json.Marshal(SystemErrorEvent{Type: "module", ModuleID: "IndexerModule", ModuleName: siteSystemModuleName, ModuleMethod: "refresh_userdata", Error: message, Traceback: stack})
	if marshalErr == nil {
		a.broadcastOriginalPluginEvent(context.WithoutCancel(ctx), "system.error", raw)
	}
}

func originalSiteUserDataStats(d *sites.SourceUserData) sites.UserStats {
	s := sites.UserStats{Uploaded: &d.Upload, Downloaded: &d.Download, Ratio: &d.Ratio, Bonus: &d.Bonus, Seeding: &d.Seeding, Leeching: &d.Leeching, SeedingBytes: &d.SeedingSize, LeechingBytes: &d.LeechingSize, SeedingInfo: d.SeedingInfo, MessageUnread: &d.MessageUnread, Error: d.Error, CapturedAt: time.Now().UTC().Format(time.RFC3339Nano), Sources: map[string]string{}, Warnings: []string{}}
	for key, field := range map[string]**int64{"upload": &s.Uploaded, "download": &s.Downloaded, "seeding": &s.Seeding, "leeching": &s.Leeching, "seeding_size": &s.SeedingBytes, "leeching_size": &s.LeechingBytes, "message_unread": &s.MessageUnread} {
		if d.SourceFieldNull(key) || !d.SourceIntegerRepresentable(key) {
			*field = nil
		}
	}
	if d.SourceFieldNull("ratio") {
		s.Ratio = nil
	}
	if d.SourceFieldNull("bonus") {
		s.Bonus = nil
	}
	if d.UserID != nil {
		s.UserID = fmt.Sprint(d.UserID)
	}
	if d.Username != nil {
		s.Username = *d.Username
	}
	if d.UserLevel != nil {
		s.Level = *d.UserLevel
	}
	if d.JoinAt != nil {
		s.JoinedAt = *d.JoinAt
	}
	return s
}

// The installed source parser reports this exact diagnostic when its index
// page has no session marker. Keep the detection narrow: other source errors
// must not silently switch the collection path.
func sourceUserDataAuthenticationFailure(dto *sites.SourceUserData, err error) bool {
	if err != nil && strings.Contains(err.Error(), "site_authentication_failed") {
		return true
	}
	return dto != nil && dto.Error != nil && strings.Contains(*dto.Error, "未检测到已登陆")
}

func nativeStatsHasAccount(stats sites.UserStats) bool {
	return stats.Uploaded != nil || stats.Downloaded != nil || stats.Bonus != nil || stats.Seeding != nil
}

// nativeStatsAfterSourceAuthFailure is the site-card collection path, used
// once when the source parser cannot recognize a session that the native
// account parser can still read. It runs without the ordinary cooldown because
// the failed source attempt is exactly what may have set it.
func (a *App) nativeStatsAfterSourceAuthFailure(ctx context.Context, site SiteConfig, readMessages, auto bool) (sites.UserStats, int64, error) {
	var stats sites.UserStats
	var elapsed int64
	err := a.withSiteCooldown(ctx, site, auto, false, func(client *sites.Client) error {
		started := time.Now()
		value, e := client.UserStatsWithOptions(ctx, sites.UserStatsOptions{ReadMessages: readMessages})
		elapsed = time.Since(started).Milliseconds()
		stats = value
		return e
	})
	return stats, elapsed, err
}

// sourceUserDataFromStats keeps the plugin refresh API's success DTO shape
// after a native fallback. The fallback path itself never stores source rows.
func sourceUserDataFromStats(site SiteConfig, stats sites.UserStats) *sites.SourceUserData {
	dto := &sites.SourceUserData{Domain: siteStatisticDomain(site), SeedingInfo: [][2]int64{}, Messages: [][]any{}}
	if stats.Uploaded != nil {
		dto.Upload = *stats.Uploaded
	}
	if stats.Downloaded != nil {
		dto.Download = *stats.Downloaded
	}
	if stats.Ratio != nil {
		dto.Ratio = *stats.Ratio
	}
	if stats.Bonus != nil {
		dto.Bonus = *stats.Bonus
	}
	if stats.Seeding != nil {
		dto.Seeding = *stats.Seeding
	}
	if stats.Leeching != nil {
		dto.Leeching = *stats.Leeching
	}
	if stats.SeedingBytes != nil {
		dto.SeedingSize = *stats.SeedingBytes
	}
	if stats.LeechingBytes != nil {
		dto.LeechingSize = *stats.LeechingBytes
	}
	if stats.MessageUnread != nil {
		dto.MessageUnread = *stats.MessageUnread
	}
	if stats.Username != "" {
		name := stats.Username
		dto.Username = &name
	}
	if stats.Level != "" {
		level := stats.Level
		dto.UserLevel = &level
	}
	if stats.UserID != "" {
		dto.UserID = stats.UserID
	}
	if stats.JoinedAt != "" {
		joined := stats.JoinedAt
		dto.JoinAt = &joined
	}
	return dto
}
