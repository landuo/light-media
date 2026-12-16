package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The log format is intentionally a small, flat vocabulary: an operation, a
// target and an outcome. These fields are added once while encoding so the
// JSONL file, the in-memory stream and the history reader all show the same
// human-readable facts. Older records are upgraded on read.
const (
	logResultStarted   = "开始执行"
	logResultSuccess   = "成功"
	logResultFailed    = "失败"
	logResultPartial   = "部分成功"
	logResultQueued    = "等待执行"
	logResultCancelled = "已取消"
	logResultSkipped   = "跳过"
	logResultTimeout   = "超时"
	logResultCached    = "使用历史缓存"
	logResultSlow      = "耗时较长"
	logResultInfo      = "已记录"
	logResultWarning   = "需注意"
)

var logModuleLabels = map[string]string{
	"runtime":       "运行状态",
	"auth":          "登录认证",
	"settings":      "系统设置",
	"control":       "自动化",
	"subscription":  "检查订阅",
	"subscriptions": "订阅",
	"site":          "站点",
	"sites":         "资源搜索",
	"directory":     "目录规则",
	"directories":   "目录规则",
	"import":        "文件整理",
	"imports":       "文件整理",
	"organize":      "整理队列",
	"download":      "下载任务",
	"downloads":     "下载任务",
	"files":         "文件管理",
	"assets":        "媒体资产",
	"history":       "整理历史",
	"catalog":       "影视资料",
	"metadata":      "元数据",
	"jobs":          "后台任务",
	"plugins":       "插件",
	"decision":      "资源筛选",
	"rules":         "识别规则",
	"category":      "分类策略",
	"backup":        "备份恢复",
	"logging":       "日志设置",
	"notifications": "任务通知",
	"fnos":          "飞牛影视",
	"performance":   "性能诊断",
	"memory":        "内存回收",
	"external":      "外部服务",
}

var logExternalModuleLabels = map[string]string{
	"external":                 "外部服务",
	"external.metadata":        "外部服务 · TMDB",
	"external.site":            "外部服务 · 资源站点",
	"external.downloader":      "外部服务 · 下载器",
	"external.material":        "外部服务 · 种子来源",
	"external.fnos":            "外部服务 · 飞牛影视",
	"external.fnos_experiment": "外部服务 · 飞牛测试库",
}

var logModuleFallbackActions = map[string]string{
	"runtime":       "更新运行状态",
	"auth":          "登录认证",
	"settings":      "保存系统设置",
	"control":       "更新自动化状态",
	"subscription":  "检查订阅",
	"subscriptions": "处理订阅",
	"site":          "处理站点数据",
	"sites":         "搜索站点资源",
	"directory":     "检查目录规则",
	"directories":   "检查目录规则",
	"import":        "整理文件",
	"imports":       "整理文件",
	"organize":      "处理整理请求",
	"download":      "处理下载任务",
	"downloads":     "处理下载任务",
	"files":         "管理文件",
	"assets":        "管理媒体资产",
	"history":       "处理整理历史",
	"catalog":       "读取影视资料",
	"metadata":      "读取元数据",
	"jobs":          "调度后台任务",
	"plugins":       "处理插件",
	"decision":      "筛选资源",
	"rules":         "应用识别规则",
	"category":      "加载分类策略",
	"backup":        "处理备份恢复",
	"logging":       "更新日志设置",
	"notifications": "处理任务通知",
	"fnos":          "访问飞牛影视",
	"performance":   "诊断性能",
	"memory":        "回收内存",
	"external":      "调用外部服务",
}

// Stable event names are mapped to the human operation shown next to the
// message. New producers may also supply an explicit action.
var logEventActions = map[string]string{
	"runtime/started":                          "启动服务",
	"runtime/stopped":                          "停止服务",
	"runtime/recovery_checked":                 "核对启动恢复",
	"runtime/safe_mode":                        "启动安全模式",
	"runtime/memory_reclaimed":                 "回收空闲内存",
	"runtime/memory_reclaim_disabled":          "关闭内存回收",
	"runtime/memory_limit_gc_clamped":          "限制内存回收频率",
	"runtime/memory_limit_gc_recovered":        "恢复内存回收",
	"auth/login":                               "管理员登录",
	"auth/plugin_login":                        "插件认证登录",
	"settings/updated":                         "保存系统设置",
	"logging/debug_scope_updated":              "更新临时调试范围",
	"control/paused":                           "暂停自动化",
	"control/running":                          "恢复自动化",
	"control/pausing":                          "暂停自动化",
	"subscription/started":                     "检查订阅",
	"subscription/completed":                   "检查订阅",
	"subscription/TASK_FAILED":                 "检查订阅",
	"subscriptions/saved":                      "保存订阅",
	"subscriptions/search_failed":              "搜索订阅资源",
	"subscriptions/candidate_cooldown":         "筛选订阅候选",
	"subscriptions/candidate_rejected":         "筛选订阅候选",
	"subscriptions/confirm_failed":             "确认订阅下载",
	"subscriptions/pack_misses_cached":         "筛选整季资源",
	"subscriptions/check_timing":               "统计订阅检查耗时",
	"site/userdata_refreshed":                  "刷新站点用户数据",
	"site/userdata_native_fallback":            "读取站点账户数据",
	"sites/search_completed":                   "搜索站点资源",
	"sites/search_failed":                      "搜索站点资源",
	"sites/search_result":                      "搜索站点资源",
	"sites/search_cache_failed":                "保存搜索缓存",
	"sites/keyword_search_completed":           "搜索资源",
	"sites/partial_preview":                    "解析搜索结果",
	"sites/partial_recheck":                    "重新确认资源",
	"catalog/cache_stale":                      "读取影视资料",
	"decision/evaluated":                       "筛选资源候选",
	"performance/slow_phase":                   "性能诊断",
	"plugins/plugin_message":                   "记录插件日志",
	"plugins/command_registration_unavailable": "处理插件命令菜单",
	"plugins/command_registration_failed":      "处理插件命令菜单",
	"plugins/register_apis_failed":             "加载插件 API",
	"plugins/register_services_failed":         "加载插件定时服务",
	"plugins/register_service_failed":          "加载插件定时服务",
	"plugins/commands_failed":                  "加载插件命令",
	"plugins/submitted_method_failed":          "执行插件后台方法",
	"plugins/stop_method_failed":               "停止插件",
	"plugins/code_backup_failed":               "备份插件代码",
	"plugins/sync_failed":                      "同步插件",
	"plugins/initialize_failed":                "初始化插件",
	"plugins/load_failed":                      "加载插件",
	"import/published":                         "整理文件",
	"import/preparation_failed":                "准备整理任务",
	"imports/torrent_completion_check_failed":  "核对种子整理状态",
	"imports/source_repaired":                  "修复整理源文件",
	"import/source_repaired":                   "修复整理源文件",
	"history/deleted":                          "删除整理历史",
	"download/file_identity_rejected":          "核对种子视频文件",
	"downloads/file_identity_rejected":         "核对种子视频文件",
	"directories/monitor_failed":               "检查受监控目录",
	"downloads/acceptance_reconcile_failed":    "核对下载完成状态",
	"downloads/material_cleanup_failed":        "清理下载种子材料",
	"downloads/poll_failed":                    "轮询下载任务",
}

// A few wire codes previously reached the log as the whole message. Keep the
// code in its original fields, but show the Chinese explanation to the reader.
var logMessageTranslations = map[string]string{
	"site_protocol_changed":           "站点协议或页面结构已变化",
	"site_http_error":                 "站点请求失败",
	"site_search_timeout":             "站点搜索超时",
	"transport_error":                 "网络传输失败",
	"resource_episode_outside_target": "资源集数不在目标范围内",
	"resource_episode_missing":        "资源缺少可用集数信息",
	"resource_duplicate":              "资源重复，已跳过",
}

func logHumanizeMessage(message string) string {
	trimmed := strings.TrimSpace(message)
	if translated := logMessageTranslations[trimmed]; translated != "" {
		return translated
	}
	// Wire codes are underscore-separated ASCII. Avoid scanning ordinary
	// Chinese sentences against every map entry on the logging hot path.
	if !strings.Contains(message, "_") {
		return message
	}
	for code, translated := range logMessageTranslations {
		if strings.Contains(message, code) {
			message = strings.ReplaceAll(message, code, translated)
		}
	}
	return message
}

// composeLogMessage is the single sentence format for new records.
func composeLogMessage(action, target, result, detail string) string {
	action = strings.TrimSpace(action)
	target = strings.TrimSpace(target)
	result = strings.TrimSpace(result)
	detail = strings.TrimSpace(detail)
	if action == "" && target == "" && result == "" && detail == "" {
		return ""
	}
	var b strings.Builder
	if action != "" {
		b.WriteString(action)
	}
	if target != "" {
		b.WriteString("「")
		b.WriteString(target)
		b.WriteString("」")
	}
	if result != "" {
		if b.Len() > 0 {
			b.WriteString("：")
		}
		b.WriteString(result)
	}
	if detail != "" {
		if b.Len() > 0 {
			b.WriteString("，")
		}
		b.WriteString(detail)
	}
	return b.String()
}

// prefixLogTarget inserts the job's operation and target into an existing
// event message without repeating the operation when a producer already
// started its sentence with it.
func prefixLogTarget(action, target, message string) string {
	label := strings.TrimSpace(action)
	if target != "" {
		label += "「" + target + "」"
	}
	label = strings.TrimSpace(label)
	if label == "" || message == "" {
		return message
	}
	if strings.HasPrefix(message, action) && action != "" {
		rest := strings.TrimPrefix(message, action)
		if rest == "" {
			return label
		}
		if strings.HasPrefix(rest, "：") || strings.HasPrefix(rest, "失败") || strings.HasPrefix(rest, "成功") || strings.HasPrefix(rest, "完成") || strings.HasPrefix(rest, "取消") {
			return label + rest
		}
		return label + "：" + message
	}
	return label + "：" + message
}

func pluginLogTarget(name, pluginID, instance string) string {
	if value := strings.TrimSpace(name); value != "" {
		return boundedLogString(value, 180)
	}
	if value := strings.TrimSpace(pluginID); value != "" {
		return boundedLogString(value, 180)
	}
	return boundedLogString(instance, 180)
}

func logModuleLabel(module string) string {
	if label := logModuleLabels[module]; label != "" {
		return label
	}
	if strings.HasPrefix(module, "http.") {
		if label := requestLogModules[strings.TrimPrefix(module, "http.")]; label != "" {
			return "接口 · " + label
		}
		return "接口请求"
	}
	if strings.HasPrefix(module, "external") {
		if label := logExternalModuleLabels[module]; label != "" {
			return label
		}
		return "外部服务"
	}
	if label := jobTypeLabels[module]; label != "" {
		return label
	}
	return module
}

func logStringField(entry map[string]any, key string) string {
	value, _ := entry[key].(string)
	return strings.TrimSpace(value)
}

func logStatusCode(entry map[string]any) int {
	for _, key := range []string{"http_status", "status_code"} {
		switch v := entry[key].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		case json.Number:
			n, _ := v.Int64()
			return int(n)
		}
	}
	return 0
}

func logHTTPResult(status int) string {
	switch {
	case status >= 500:
		return "服务处理失败"
	case status == 401:
		return "需要登录认证"
	case status == 403:
		return "请求被拒绝"
	case status == 404:
		return "未找到资源"
	case status >= 400:
		return "请求失败"
	case status == 304:
		return "未修改"
	case status >= 300:
		return "已重定向"
	case status >= 200:
		return logResultSuccess
	default:
		return ""
	}
}

func logMessageAction(message string) string {
	idx := strings.IndexAny(message, "：:")
	if idx <= 0 {
		return ""
	}
	prefix := strings.TrimSpace(message[:idx])
	if prefix == "" || utf8.RuneCountInString(prefix) > 28 {
		return ""
	}
	for _, suffix := range []string{"失败", "成功", "完成", "异常", "超时", "已取消"} {
		if strings.HasSuffix(prefix, suffix) {
			prefix = strings.TrimSpace(strings.TrimSuffix(prefix, suffix))
			break
		}
	}
	return prefix
}

func logEventAction(module, event, fallback string) string {
	if action := logEventActions[module+"/"+event]; action != "" {
		return action
	}
	if action := jobTypeLabels[module]; action != "" {
		switch event {
		case "started", "completed", "queued", "cancelled", "retry_wait", "waiting_paused", "TASK_FAILED":
			return action
		}
	}
	return fallback
}

func inferLogAction(entry map[string]any, module, event, message string) string {
	if action := logEventActions[module+"/"+event]; action != "" {
		return action
	}
	if module == "external" || strings.HasPrefix(module, "external.") {
		operation := logStringField(entry, "operation")
		if action := externalActionLabels[operation]; action != "" {
			return action
		}
		if action := logMessageAction(message); action != "" {
			return action
		}
		return "调用外部服务"
	}
	if event == "request_completed" {
		if action := logMessageAction(message); action != "" {
			return action
		}
		return "处理接口请求"
	}
	if strings.HasPrefix(module, "external.") {
		if action := logMessageAction(message); action != "" {
			return action
		}
	}
	if module == "runtime" || module == "auth" || module == "settings" || module == "control" {
		if action := logModuleFallbackActions[module]; action != "" {
			return action
		}
	}
	if action := logMessageAction(message); action != "" {
		return action
	}
	if action := logModuleFallbackActions[module]; action != "" {
		return action
	}
	return logModuleLabel(module)
}

func inferLogTarget(entry map[string]any, message string) string {
	for _, key := range []string{"target", "site_name", "media_title", "file_name"} {
		if value := logStringField(entry, key); value != "" {
			return boundedLogString(value, 180)
		}
	}
	if start := strings.Index(message, "「"); start >= 0 {
		rest := message[start+len("「"):]
		if end := strings.Index(rest, "」"); end > 0 && end <= 180 {
			return boundedLogString(strings.TrimSpace(rest[:end]), 180)
		}
	}
	if module := logStringField(entry, "module"); module == "plugins" || strings.HasPrefix(module, "plugins.") {
		if plugin := logStringField(entry, "plugin_instance_id"); plugin != "" {
			return boundedLogString(plugin, 180)
		}
	}
	return ""
}

func inferLogResult(entry map[string]any, module, event, message, level string) string {
	if status := logStatusCode(entry); status > 0 {
		if result := logHTTPResult(status); result != "" {
			return result
		}
	}
	if (module == "external" || strings.HasPrefix(module, "external.")) && event == "http_completed" {
		if code := logStringField(entry, "error_code"); code != "" && code != "none" {
			return logResultFailed
		}
	}
	switch {
	case strings.Contains(message, "部分成功") || strings.Contains(message, "部分结果") || strings.Contains(message, "返回部分") || strings.Contains(message, "部分完成"):
		return logResultPartial
	case strings.Contains(message, "超时"):
		return logResultTimeout
	case strings.Contains(message, "使用历史缓存"):
		return logResultCached
	case strings.Contains(message, "耗时较长"):
		return logResultSlow
	case strings.Contains(message, "跳过") || strings.Contains(message, "忽略"):
		return logResultSkipped
	case strings.Contains(message, "取消"):
		return logResultCancelled
	case strings.Contains(message, "暂停"):
		return "已暂停"
	case strings.Contains(message, "失败") || strings.Contains(message, "错误") || strings.Contains(message, "异常") || strings.Contains(message, "不可用") || strings.Contains(message, "无法") || strings.Contains(message, "中断") || strings.Contains(message, "无效"):
		return logResultFailed
	case strings.Contains(message, "等待") || strings.Contains(message, "稍后") || strings.Contains(message, "重新排队") || strings.Contains(message, "下次"):
		return logResultQueued
	case strings.Contains(message, "完成") || strings.Contains(message, "成功") || strings.Contains(message, "已启动") || strings.Contains(message, "已停止") || strings.Contains(message, "已保存") || strings.Contains(message, "已更新") || strings.Contains(message, "已删除") || strings.Contains(message, "已登记") || strings.Contains(message, "已加入") || strings.Contains(message, "已响应") || strings.Contains(message, "已清理") || strings.Contains(message, "已恢复") || strings.Contains(message, "已登录") || strings.Contains(message, "已创建") || strings.Contains(message, "已加载") || strings.Contains(message, "已跳过") || strings.Contains(message, "已运行"):
		if strings.Contains(message, "已跳过") {
			return logResultSkipped
		}
		return logResultSuccess
	case strings.Contains(message, "开始") || strings.Contains(message, "正在"):
		return "进行中"
	}
	switch event {
	case "started":
		return logResultStarted
	case "completed", "succeeded", "done":
		return logResultSuccess
	case "queued", "retry_wait":
		return logResultQueued
	case "cancelled":
		return logResultCancelled
	case "failed", "TASK_FAILED":
		return logResultFailed
	case "cache_stale":
		return logResultCached
	case "evaluated":
		return logResultSuccess
	case "slow_phase":
		return logResultSlow
	}
	lowerEvent := strings.ToLower(event)
	switch {
	case strings.HasSuffix(lowerEvent, "_completed") || lowerEvent == "completed" || strings.HasSuffix(lowerEvent, "_succeeded") || lowerEvent == "succeeded":
		return logResultSuccess
	case strings.HasSuffix(lowerEvent, "_started") || lowerEvent == "started":
		return logResultStarted
	case strings.HasSuffix(lowerEvent, "_failed") || strings.HasSuffix(lowerEvent, "_fail") || strings.HasSuffix(lowerEvent, "_error") || strings.HasSuffix(lowerEvent, "_rejected") || strings.Contains(lowerEvent, "failure"):
		return logResultFailed
	}
	switch strings.ToUpper(level) {
	case "ERROR", "CRITICAL":
		return logResultFailed
	case "WARN", "WARNING":
		return logResultWarning
	case "DEBUG":
		return "调试记录"
	default:
		return logResultInfo
	}
}

func decorateApplicationLog(entry map[string]any) {
	module := logStringField(entry, "module")
	event := logStringField(entry, "event")
	level := logStringField(entry, "level")
	message := logStringField(entry, "message")
	if translated := logHumanizeMessage(message); translated != message {
		message = translated
		entry["message"] = translated
	}
	entry["module_label"] = logModuleLabel(module)
	action := logStringField(entry, "action")
	if action == "" {
		action = inferLogAction(entry, module, event, message)
		if action != "" {
			entry["action"] = action
		}
	}
	if logStringField(entry, "target") == "" {
		if target := inferLogTarget(entry, message); target != "" {
			entry["target"] = target
		}
	}
	if logStringField(entry, "result") == "" {
		if result := inferLogResult(entry, module, event, message, level); result != "" {
			entry["result"] = result
		}
	}
}

// jobLogMeta carries the job-level operation/target into every event emitted
// while that job runs, so generic events do not need to repeat names.
type jobLogMeta struct {
	Action string
	Target string
}
type jobLogMetaKey struct{}

func withJobLogMeta(ctx context.Context, meta jobLogMeta) context.Context {
	if meta.Action == "" && meta.Target == "" {
		return ctx
	}
	return context.WithValue(ctx, jobLogMetaKey{}, meta)
}

func jobLogMetaFromContext(ctx context.Context) jobLogMeta {
	if ctx == nil {
		return jobLogMeta{}
	}
	meta, _ := ctx.Value(jobLogMetaKey{}).(jobLogMeta)
	return meta
}

func jobLogAction(module, event, fallback string) string {
	if action := logEventActions[module+"/"+event]; action != "" {
		return action
	}
	if fallback != "" {
		return fallback
	}
	return jobActionLabel(module)
}

func logTargetName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return boundedLogString(value, 180)
}

// logMediaTarget builds the same compact subject as job summaries without
// loading the full encrypted job subject row into memory twice.
func logMediaTarget(title, mediaType string, year, season int, fallback string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = strings.TrimSpace(fallback)
	}
	if title == "" {
		return ""
	}
	if year > 0 {
		title += " (" + strconv.Itoa(year) + ")"
	}
	if mediaType == "tv" && season > 0 {
		title += " 第" + strconv.Itoa(season) + "季"
	}
	return logTargetName(title)
}

func (a *App) mediaTargetQuery(ctx context.Context, fallbackBase bool, query string, args ...any) string {
	var title, mediaType, fallback string
	var year, season int
	if err := a.Store.reader().QueryRowContext(ctx, query, args...).Scan(&title, &mediaType, &year, &season, &fallback); err != nil {
		return ""
	}
	if strings.TrimSpace(title) == "" && strings.TrimSpace(fallback) != "" {
		if fallbackBase {
			fallback = filepath.Base(fallback)
		}
		title = fallback
	}
	return logMediaTarget(title, mediaType, year, season, "")
}

func (a *App) subscriptionLogTarget(ctx context.Context, id string) string {
	var title, mediaType, keyword string
	var year, season int
	err := a.Store.reader().QueryRowContext(ctx, `SELECT
		COALESCE(json_extract(payload,'$.media.title'),''),
		COALESCE(json_extract(payload,'$.media.media_type'),''),
		COALESCE(json_extract(payload,'$.media.year'),0),
		COALESCE(json_extract(payload,'$.season'),0),
		COALESCE(json_extract(payload,'$.keyword'),'')
		FROM subscribe WHERE uid=?`, id).Scan(&title, &mediaType, &year, &season, &keyword)
	if err != nil {
		return ""
	}
	return logMediaTarget(title, mediaType, year, season, keyword)
}

func (a *App) importPlanLogTarget(ctx context.Context, id string) string {
	var title, mediaType, source string
	var year, season int
	err := a.Store.reader().QueryRowContext(ctx, `SELECT
		COALESCE(json_extract(payload,'$.media.title'),''),
		COALESCE(json_extract(payload,'$.media.media_type'),''),
		COALESCE(json_extract(payload,'$.media.year'),0),
		COALESCE(json_extract(payload,'$.files[0].season'),0),
		COALESCE(json_extract(payload,'$.files[0].source'),'')
		FROM import_plan WHERE id=?`, id).Scan(&title, &mediaType, &year, &season, &source)
	if err != nil {
		return ""
	}
	if title == "" && source != "" {
		source = filepath.Base(source)
	}
	return logMediaTarget(title, mediaType, year, season, source)
}

func (a *App) jobLogMeta(ctx context.Context, j Job) jobLogMeta {
	meta := jobLogMeta{Action: jobActionLabel(j.Kind)}
	var payload struct {
		ID    string   `json:"id"`
		Title string   `json:"title"`
		Paths []string `json:"paths"`
		File  struct {
			Path string `json:"path"`
		} `json:"file"`
	}
	_ = json.Unmarshal(j.Payload, &payload)
	target := ""
	switch j.Kind {
	case "subscription":
		if payload.ID != "" {
			target = a.subscriptionLogTarget(ctx, payload.ID)
		}
	case "import":
		if payload.ID != "" {
			target = a.importPlanLogTarget(ctx, payload.ID)
		}
	case "organize_file":
		var item organizeFilePayload
		if json.Unmarshal(j.Payload, &item) == nil {
			target = item.Title
			if target == "" && item.File.Path != "" {
				target = filepath.Base(item.File.Path)
			}
		}
	case "organize_prepare":
		var item organizePreparationPayload
		if json.Unmarshal(j.Payload, &item) == nil {
			if len(item.Request.Paths) > 0 {
				target = filepath.Base(item.Request.Paths[0])
				if len(item.Request.Paths) > 1 {
					target += " 等" + strconv.Itoa(len(item.Request.Paths)) + " 项"
				}
			} else if len(item.Request.HistoryIDs) > 0 {
				target = "整理记录 " + strconv.Itoa(len(item.Request.HistoryIDs)) + " 条"
			}
		}
	case "scrape", "fnos_sync", "asset_check":
		if payload.ID != "" {
			target = a.mediaTargetQuery(ctx, true, `SELECT
				COALESCE(json_extract(payload,'$.media.title'),''),
				COALESCE(json_extract(payload,'$.media.media_type'),''),
				COALESCE(json_extract(payload,'$.media.year'),0),
				COALESCE(json_extract(payload,'$.season'),0),
				COALESCE(json_extract(payload,'$.path'),'')
				FROM library_asset WHERE id=?`, payload.ID)
		}
	case "download", "lark_download", "subscription_download", "subscription_acquisition_receipt":
		if payload.ID != "" {
			target = a.mediaTargetQuery(ctx, false, `SELECT
				COALESCE(json_extract(payload,'$.media.title'),''),
				COALESCE(json_extract(payload,'$.media.media_type'),''),
				COALESCE(json_extract(payload,'$.media.year'),0),
				COALESCE(json_extract(payload,'$.season'),0),
				COALESCE(json_extract(payload,'$.resource_title'),'')
				FROM downloadhistory WHERE uid=?`, payload.ID)
		}
	case "native_download":
		if payload.ID != "" {
			target = a.mediaTargetQuery(ctx, false, `SELECT
				COALESCE(json_extract(payload,'$.media.title'),''),
				COALESCE(json_extract(payload,'$.media.media_type'),''),
				COALESCE(json_extract(payload,'$.media.year'),0),
				0,
				COALESCE(json_extract(payload,'$.resource_title'),'')
				FROM downloadhistory WHERE uid=?`, payload.ID)
		}
	case "site_refresh":
		target = "所有启用站点"
	case "site_cookiecloud_sync":
		target = "CookieCloud 站点"
	case "library_scan":
		if payload.ID != "" {
			for _, root := range a.Settings().Roots {
				if root.ID == payload.ID {
					target = root.Name
					if target == "" {
						target = filepath.Base(root.Path)
					}
					break
				}
			}
		}
	}
	if target == "" {
		target = payload.Title
	}
	if target == "" && payload.File.Path != "" {
		target = filepath.Base(payload.File.Path)
	}
	if target == "" && len(payload.Paths) > 0 {
		target = filepath.Base(payload.Paths[0])
	}
	meta.Target = logTargetName(target)
	return meta
}
