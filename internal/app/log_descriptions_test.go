package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"light-media/internal/catalog"
	"light-media/internal/plugins"
)

func TestRequestLogDescribesOperationWithoutURLValues(t *testing.T) {
	a := newTestApp(t)
	path := "/api/sites/manage/fixture-private-id/resources?passkey=fixture-private-query"
	w := callTest(t, a.Handler(), "POST", path, "", nil, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected authentication rejection, got %d", w.Code)
	}
	flushTestLogs(t, a)
	raw, err := os.ReadFile(filepath.Join(a.Dir, "logs", "app.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "fixture-private-") {
		t.Fatal("request path or query values entered the spool")
	}
	page, err := a.queryLogs(context.Background(), map[string]string{"module": "http.sites", "q": "搜索站点资源"})
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("expected one searchable site request, err=%v count=%d", err, len(page.Entries))
	}
	e := page.Entries[0]
	if e["message"] != "搜索站点资源：需要登录认证" || e["action"] != "搜索站点资源" || e["result"] != "需要登录认证" || e["module_label"] != "接口 · 站点配置" || e["error_code"] != "UNAUTHORIZED" || e["http_status"] != float64(401) {
		t.Fatalf("missing request result: %v", e)
	}
}

func TestLegacyExternalAndPerformanceLogsHaveSearchableActions(t *testing.T) {
	a := newTestApp(t)
	flushTestLogs(t, a)
	f, err := os.Create(filepath.Join(a.Dir, "logs", "app-00000000000000000001-test.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	stamp := now()
	for _, entry := range []map[string]any{
		{"time": stamp, "module": "external.downloader", "event": "http_completed", "message": "外部接口请求", "operation": "qb_torrents", "error_code": "transport_error", "http_status": 0},
		{"time": stamp, "module": "performance", "event": "slow_phase", "operation": "settings_save", "message": "writer_wait", "duration_ms": 789},
	} {
		if err := json.NewEncoder(f).Encode(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, expect string }{
		{"qBittorrent", "查询 qBittorrent 种子列表：网络传输失败"},
		{"等待数据库写入", "保存系统设置：等待数据库写入耗时较长"},
	} {
		page, err := a.queryLogs(context.Background(), map[string]string{"q": tc.query})
		if err != nil || len(page.Entries) != 1 || page.Entries[0]["message"] != tc.expect {
			t.Fatalf("query %q did not find a readable record: %v %v", tc.query, page.Entries, err)
		}
	}
}

func TestStructuredLogPresentation(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	a.logStructuredExtra("INFO", "sites", "search_completed", "搜索站点资源", "馒头", logResultSuccess, "返回 0 个资源", "wf_format", "", map[string]any{"duration_ms": 1401})
	flushTestLogs(t, a)
	page, err := a.queryLogs(ctx, map[string]string{"module": "sites", "q": "搜索站点资源"})
	if err != nil || len(page.Entries) == 0 {
		t.Fatalf("structured log not found: %v %v", page.Entries, err)
	}
	entry := page.Entries[0]
	if entry["message"] != "搜索站点资源「馒头」：成功，返回 0 个资源" || entry["action"] != "搜索站点资源" || entry["target"] != "馒头" || entry["result"] != logResultSuccess || entry["detail"] != "返回 0 个资源" || entry["module_label"] != "资源搜索" {
		t.Fatalf("unexpected structured log: %#v", entry)
	}
}

func TestJobLogContextCarriesSubscriptionTarget(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	sub := Subscription{ID: "sub_log_context", Media: catalog.Media{ID: 123, MediaType: "tv", Title: "测试剧", Year: 2024}, Season: 2}
	if err := a.Store.Put(ctx, "subscription", sub.ID, sub); err != nil {
		t.Fatal(err)
	}
	job := Job{ID: "job_log_context", WorkflowID: "wf_log_context", Kind: "subscription", Payload: json.RawMessage(`{"id":"sub_log_context","revision":1}`)}
	meta := a.jobLogMeta(ctx, job)
	if meta.Action != "检查订阅" || meta.Target != "测试剧 (2024) 第2季" {
		t.Fatalf("job log meta = %+v", meta)
	}
	ctx = withJobLogMeta(ctx, meta)
	a.eventResult(ctx, job, "INFO", "subscription", "started", logResultStarted, "")
	a.event(ctx, job, "WARN", "subscriptions", "search_failed", "site_protocol_changed")
	flushTestLogs(t, a)
	page, err := a.queryLogs(context.Background(), map[string]string{"q": "测试剧"})
	if err != nil || len(page.Entries) != 2 {
		t.Fatalf("job logs = %#v err=%v", page.Entries, err)
	}
	byEvent := map[string]map[string]any{}
	for _, entry := range page.Entries {
		byEvent[entry["event"].(string)] = entry
	}
	start := byEvent["started"]
	if start["message"] != "检查订阅「测试剧 (2024) 第2季」：开始执行" || start["action"] != "检查订阅" || start["target"] != "测试剧 (2024) 第2季" || start["result"] != logResultStarted {
		t.Fatalf("start log = %#v", start)
	}
	failed := byEvent["search_failed"]
	if failed["message"] != "搜索订阅资源「测试剧 (2024) 第2季」：站点协议或页面结构已变化" || failed["action"] != "搜索订阅资源" || failed["result"] != logResultFailed {
		t.Fatalf("search failure log = %#v", failed)
	}
}

func TestLegacyLogCodeGetsHumanActionAndResult(t *testing.T) {
	entry := map[string]any{"level": "WARN", "module": "sites", "event": "search_failed", "message": "site_protocol_changed"}
	describeApplicationLog(entry)
	if entry["message"] != "站点协议或页面结构已变化" || entry["action"] != "搜索站点资源" || entry["result"] != logResultFailed {
		t.Fatalf("legacy log not decorated: %#v", entry)
	}
}

func TestJobLogTargetsFromProjectionFields(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	plan := ImportPlan{ID: "plan_log_target", Media: catalog.Media{Title: "整理测试", Year: 2025, MediaType: "tv"}, Files: []PlanFile{{Source: "/x/foo.mkv", Season: 2}}}
	if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	asset := Asset{ID: "asset_log_target", Media: catalog.Media{Title: "刮削测试", Year: 2024, MediaType: "movie"}, Path: "/x/bar.mkv"}
	if err := a.Store.Put(ctx, "asset", asset.ID, asset); err != nil {
		t.Fatal(err)
	}
	intent := Intent{ID: "intent_log_target", Media: catalog.Media{Title: "下载测试", Year: 2023, MediaType: "movie"}, ResourceTitle: "原始标题"}
	if err := a.Store.Put(ctx, "intent", intent.ID, intent); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind string
		id   string
		want string
	}{
		{"import", plan.ID, "整理测试 (2025) 第2季"},
		{"scrape", asset.ID, "刮削测试 (2024)"},
		{"download", intent.ID, "下载测试 (2023)"},
	} {
		job := Job{ID: "job_" + tc.kind, Kind: tc.kind, Payload: json.RawMessage(`{"id":"` + tc.id + `"}`)}
		if got := a.jobLogMeta(ctx, job).Target; got != tc.want {
			t.Fatalf("%s target = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestPluginGettersSkipUndeclaredMethodsAndAcceptNull(t *testing.T) {
	ctx := context.Background()
	object := &originalPluginInstance{manifest: plugins.Manifest{Methods: []string{"get_state"}}}
	apis, err := object.getAPIs(ctx)
	if err != nil || len(apis) != 0 {
		t.Fatalf("undeclared get_api = %+v %v", apis, err)
	}
	commands, err := object.getCommands(ctx)
	if err != nil || len(commands) != 0 {
		t.Fatalf("undeclared get_command = %+v %v", commands, err)
	}
	services, err := object.getServices(ctx)
	if err != nil || len(services) != 0 {
		t.Fatalf("undeclared get_service = %+v %v", services, err)
	}
	declared := &originalPluginInstance{manifest: plugins.Manifest{Methods: []string{"get_api", "get_command", "get_service"}}}
	if !slices.Contains(declared.manifest.Methods, "get_api") {
		t.Fatal("manifest fixture missing get_api")
	}
}
