package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/download"
	"light-media/internal/fnos"
	"light-media/internal/integrations"
	"light-media/internal/priorityrules"
)

func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeBodyWithLimit(w, r, v, 2<<20)
}

// A local word list may occupy 16 MiB after JSON escaping. Keep the existing
// 2 MiB allowance for the rest of the subscription form, without increasing
// the body limit of any other endpoint.
const subscriptionBodyLimit = pluginDataValueLimit + (2 << 20)

func decodeSubscriptionBody(w http.ResponseWriter, r *http.Request, in *SubscriptionRequest) error {
	return decodeBodyWithLimit(w, r, in, subscriptionBodyLimit)
}

func decodeBodyWithLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	if e := d.Decode(v); e != nil {
		return bad("INVALID_JSON", "请求内容无效或过大")
	}
	if d.Decode(new(any)) != io.EOF {
		return bad("INVALID_JSON", "请求只能包含一个JSON对象")
	}
	return nil
}
func writeJSON(w http.ResponseWriter, r *http.Request, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	result := map[string]any{"data": data, "request_id": w.Header().Get("X-Request-ID")}
	if audit, _ := r.Context().Value(organizeAuditKey{}).(*organizeRequestAudit); audit != nil && audit.displayPreview {
		// Let a browser show the complete read-only result while the request
		// handler finishes its audit. Submissions still commit before replying.
		body, err := json.Marshal(result)
		if err != nil {
			http.Error(w, "无法编码预览结果", http.StatusInternalServerError)
			return
		}
		body = append(body, '\n')
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
		_ = http.NewResponseController(w).Flush()
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}
func (a *App) writeError(w http.ResponseWriter, r *http.Request, e error) {
	out := &APIError{Code: "INTERNAL_ERROR", Message: "操作失败，请查看关联日志", Status: 500}
	var api *APIError
	var cat *catalog.Error
	var fn *fnos.ServiceError
	var dl *download.Error
	if errors.As(e, &api) {
		out = api
	} else if errors.As(e, &cat) {
		out = &APIError{Code: strings.ToUpper(cat.Code), Message: cat.Error(), Status: 502}
	} else if errors.As(e, &fn) {
		out = &APIError{Code: "FNOS_" + strings.ToUpper(fn.Code), Message: fn.Error(), Status: 502}
	} else if errors.As(e, &dl) {
		out = &APIError{Code: "DOWNLOADER_" + strings.ToUpper(dl.Code), Message: dl.Error(), Status: 502}
	} else if r.Method == http.MethodGet && errors.Is(e, context.DeadlineExceeded) {
		out = &APIError{"REQUEST_TIMEOUT", "读取超时，请稍后重试或查看服务日志", http.StatusGatewayTimeout}
	} else if errors.Is(e, sql.ErrNoRows) {
		out = &APIError{"NOT_FOUND", "记录不存在", 404}
	}
	if capture, ok := w.(*statusWriter); ok {
		capture.errorCode = out.Code
	}
	if out.Status >= 500 {
		_, action := requestLogAction(r.URL.Path, r.Method)
		a.writeLog(map[string]any{"time": now(), "id": id("log_"), "level": "ERROR", "module": "api", "event": "request_failed", "message": action + "失败：" + e.Error(), "error_code": out.Code, "http_status": out.Status, "request_id": w.Header().Get("X-Request-ID"), "app_version": appVersion})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(out.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": out, "request_id": w.Header().Get("X-Request-ID")})
}

// updateStatus exposes the last startup self-update attempt. The updater runs
// before any log sink exists and may re-exec the process, so this file is the
// only place an operator can read what happened on the device.
func (a *App) updateStatus() map[string]any {
	raw, err := os.ReadFile(filepath.Join(a.Dir, "update-status.json"))
	if err != nil {
		return nil
	}
	var record struct {
		Time      string `json:"time"`
		Current   string `json:"current_version"`
		Tag       string `json:"tag"`
		Installed string `json:"installed"`
		Checked   bool   `json:"checked"`
		Execed    bool   `json:"execed"`
		Reason    string `json:"reason"`
		Error     string `json:"error"`
		Proxy     string `json:"proxy"`
	}
	if json.Unmarshal(raw, &record) != nil {
		return nil
	}
	out := map[string]any{"time": record.Time, "checked": record.Checked, "current_version": record.Current}
	for key, value := range map[string]string{"tag": record.Tag, "reason": record.Reason, "installed": record.Installed, "proxy": record.Proxy} {
		if value != "" {
			out[key] = value
		}
	}
	if record.Execed {
		out["execed"] = true
	}
	if record.Error != "" {
		if len(record.Error) > 160 {
			record.Error = record.Error[:160]
		}
		out["error"] = record.Error
	}
	return out
}

func (a *App) Handler() http.Handler {
	return mountEntrypoints(a.requestLogged(nativeDisplayDeadline(a.handler(), 30*time.Second)))
}
func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if e := a.Store.reader().PingContext(r.Context()); e != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		payload := map[string]any{"status": "ok", "version": appVersion, "build": buildID}
		// Heap numbers separate "the process is holding memory" from "the Go
		// runtime has not returned it to the OS yet": RSS alone cannot tell them
		// apart and GOMEMLIMIT is a heap target, not an RSS cap.
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		if kernel := processMemory(); kernel != nil {
			payload["process_memory"] = kernel
		}
		// HeapAlloc includes garbage awaiting collection. Use the live heap from
		// the last mark cycle to distinguish retained objects from allocation churn.
		samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/gc/gomemlimit:bytes"}, {Name: "/gc/gogc:percent"}}
		metrics.Read(samples)
		payload["memory"] = map[string]any{
			"heap_live":       samples[0].Value.Uint64(),
			"go_memory_limit": samples[1].Value.Uint64(),
			"gogc":            samples[2].Value.Uint64(),
			"heap_alloc":      mem.HeapAlloc,
			"heap_inuse":      mem.HeapInuse,
			"heap_idle":       mem.HeapIdle,
			"heap_released":   mem.HeapReleased,
			"stack_inuse":     mem.StackInuse,
			"sys":             mem.Sys,
			"num_gc":          mem.NumGC,
			"num_forced_gc":   mem.NumForcedGC,
			"total_alloc":     mem.TotalAlloc,
			"next_gc":         mem.NextGC,
			"goroutines":      runtime.NumGoroutine(),
		}
		// Trend sampling must not cause the directory/queue workload being measured.
		if r.URL.Query().Get("view") == "memory" {
			writeJSON(w, r, payload)
			return
		}
		if failure := a.pluginLoadFailure.Load(); failure != nil {
			payload["plugin_load_failure"] = *failure
		}
		if probe := a.pluginIdleProbe(); probe != nil {
			payload["plugin_idle"] = probe
		}
		// Loaded-versus-declared is the one number an operator needs when a
		// plugin page looks empty: it separates "no objects" from "objects
		// present but a getter is slow".
		a.pluginOriginalRunningMu.Lock()
		loaded := len(a.pluginOriginalRunningOrder)
		a.pluginOriginalRunningMu.Unlock()
		payload["plugins_loaded"] = loaded
		// The scheduled jobs are the only place a plugin's real cadence is visible:
		// a declaration can say ten minutes while the dispatch loop runs it every
		// fifteen seconds, and nothing else in the probe would show that.
		payload["plugin_jobs"] = a.pluginJobSnapshot()
		if stats := a.startupReconcileSnapshot(); stats != nil {
			payload["startup_reconcile"] = stats
		}
		// Directory/recent-job/subscription diagnostics can open several
		// historical tables on a cold HDD. Keep the default probe fast and make
		// the full diagnosis opt-in.
		if r.URL.Query().Get("view") == "full" {
			// Per-rule observation states: the difference between "still
			// observing", "needs review" and "error" tells an operator whether
			// the pipeline is stuck on time, identity or a hard failure.
			stuck := map[string]any{}
			for _, rule := range a.Settings().Directories {
				if !rule.Enabled {
					continue
				}
				summary, err := a.directoryHealth(r.Context(), rule.ID)
				if err == nil {
					stuck[rule.Name] = summary
				}
			}
			if len(stuck) > 0 {
				payload["directory_states"] = stuck
			}
			// Recent import/organize jobs: their stored error text is what the
			// observation reason is copied from, so it reveals the real verdict.
			jobRows := []map[string]any{}
			if rows, err := a.Store.DB.QueryContext(r.Context(), `SELECT id,kind,state,error_message,created_at FROM (
 SELECT id,kind,state,COALESCE(error_message,'') error_message,created_at FROM jobs WHERE kind='import' ORDER BY created_at DESC LIMIT 12
 UNION ALL
 SELECT id,kind,state,COALESCE(error_message,'') error_message,created_at FROM jobs WHERE kind='organize_file' ORDER BY created_at DESC LIMIT 12
) ORDER BY created_at DESC LIMIT 12`); err == nil {
				for rows.Next() {
					var id, kind, state, msg, created string
					if rows.Scan(&id, &kind, &state, &msg, &created) == nil {
						if len([]rune(msg)) > 100 {
							msg = string([]rune(msg)[:100])
						}
						jobRows = append(jobRows, map[string]any{"id": id, "kind": kind, "state": state, "error": msg, "created": created})
					}
				}
				rows.Close()
			}
			if len(jobRows) > 0 {
				payload["recent_jobs"] = jobRows
			}
		}
		// enabled counts objects whose event state is on: a plugin that is
		// builtin and loaded but disabled still does nothing, which looks like
		// a broken feature rather than a disabled toggle.
		enabled := 0
		for _, object := range a.originalLoadedPluginSnapshot() {
			object.configMu.RLock()
			on := object.eventsEnabled
			object.configMu.RUnlock()
			if on {
				enabled++
			}
		}
		payload["plugins_enabled"] = enabled
		// Automation state and the subscription queue are what decide whether a
		// scheduled check ever runs; both are invisible from the UI when a
		// subscription silently stops finding resources.
		a.controlMu.Lock()
		automation := a.control
		a.controlMu.Unlock()
		payload["automation"] = automation
		if r.URL.Query().Get("view") == "full" {
			if raw, err := a.activeSubscriptionRecords(r.Context(), 500); err == nil {
				active, due := 0, 0
				earliest := ""
				now := time.Now()
				reasons := []map[string]any{}
				for _, item := range raw {
					var sub struct {
						ID         string `json:"id"`
						State      string `json:"state"`
						NextCheck  string `json:"next_check"`
						LastReason string `json:"last_reason"`
					}
					if json.Unmarshal(item, &sub) != nil || sub.State != "active" {
						continue
					}
					active++
					next, err := time.Parse(time.RFC3339Nano, sub.NextCheck)
					if err != nil || !next.After(now) {
						due++
					} else if formatted := next.Format(time.RFC3339); earliest == "" || formatted < earliest {
						earliest = formatted
					}
					if sub.LastReason != "" {
						reason := []rune(sub.LastReason)
						if len(reason) > 90 {
							reason = reason[:90]
						}
						id := sub.ID
						if len(id) > 8 {
							id = id[:8]
						}
						reasons = append(reasons, map[string]any{"id": id, "reason": string(reason)})
					}
				}
				payload["subscriptions"] = map[string]any{"active": active, "due": due, "next_check": earliest, "reasons": reasons}
			}
		}
		if update := a.updateStatus(); update != nil {
			payload["update"] = update
		}
		writeJSON(w, r, payload)
	})
	mux.HandleFunc("/api/", a.api)
	mux.HandleFunc("/cookiecloud", a.cookieCloudHTTP)
	mux.HandleFunc("/cookiecloud/", a.cookieCloudHTTP)
	if a.web != nil {
		mux.Handle("/", a.web)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if w.Header().Get("X-Request-ID") == "" {
			w.Header().Set("X-Request-ID", id("req_"))
		}
		setSecurityHeaders(w)
		if a.servePluginOrganizationCompatAPI(w, r) || a.servePluginCustomAPI(w, r) || a.serveOriginalSchedulerTokenAPI(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Method != "GET" && r.Method != "HEAD" {
				if !sameRequestOrigin(r) {
					a.writeError(w, r, &APIError{"ORIGIN_REJECTED", "请求来源不匹配", 403})
					return
				}
				if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
					a.writeError(w, r, &APIError{"ORIGIN_REJECTED", "禁止跨站写入请求", 403})
					return
				}
			}
			if r.URL.Path != "/api/auth/status" && r.URL.Path != "/api/auth/login" && r.URL.Path != "/api/auth/setup" && r.URL.Path != "/api/auth/providers" && r.URL.Path != "/api/auth/exchange" && !a.authenticated(r) {
				// A display budget can expire while the session query waits for a
				// reader. Do not misreport that timeout as an invalid session or
				// attempt anonymous plugin discovery with an expired context.
				if nativeDisplayRequest(r) && errors.Is(r.Context().Err(), context.DeadlineExceeded) {
					a.writeError(w, r, context.DeadlineExceeded)
					return
				}
				if a.serveOriginalPluginFrontend(w, r, false) || a.serveOriginalAuthFrontendDescriptor(w, r) {
					return
				}
				a.writeError(w, r, &APIError{"UNAUTHORIZED", "请先登录", 401})
				return
			}
		}
		if a.serveOriginalPluginFrontend(w, r, true) {
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func (a *App) api(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := strings.TrimPrefix(r.URL.Path, "/api/")
	if a.serveOriginalCatalogSources(w, r, p) || a.serveOriginalCatalogMedia(w, r, p) {
		return
	}
	if a.standardWebCommandHTTP(w, r, p) {
		return
	}
	if a.pluginServicesHTTP(w, r, p) {
		return
	}
	if strings.HasPrefix(p, "plugins/") && a.pluginLogHTTP(w, r, strings.TrimPrefix(p, "plugins/")) {
		return
	}
	if p == "system/message" && r.Method == http.MethodGet {
		a.systemMessageHTTP(w, r)
		return
	}
	method := r.Method
	res := a.apiCoreRoutes(w, r, ctx, p, method)
	if !res.handled {
		res = a.apiSearchDownloadRoutes(w, r, ctx, p, method)
	}
	if !res.handled {
		res = a.apiWorkflowRoutes(w, r, ctx, p, method)
	}
	if !res.handled {
		res = apiRouteResult{err: &APIError{"NOT_FOUND", "接口不存在", 404}, handled: true}
	}
	if res.written {
		return
	}
	if res.err != nil {
		a.writeError(w, r, res.err)
		return
	}
	writeJSON(w, r, res.out)
}

type apiRouteResult struct {
	out     any
	err     error
	handled bool
	written bool
}

func (a *App) apiCoreRoutes(w http.ResponseWriter, r *http.Request, ctx context.Context, p, method string) apiRouteResult {
	var out any
	var e error
	switch {
	case p == "system/nettest/targets" && method == http.MethodGet:
		out = map[string]any{"targets": systemNetTestTargets}
	case p == "system/nettest" && method == http.MethodGet:
		out, e = a.testNetworkTarget(ctx, r.URL.Query().Get("target_id"), w.Header().Get("X-Request-ID"))
	case p == "settings/api-token/reveal" && method == "POST":
		out = map[string]string{"token": a.Settings().APIToken}
	case p == "plugins" || strings.HasPrefix(p, "plugins/"):
		out, e = a.originalManagerHTTP(w, r, strings.TrimPrefix(strings.TrimPrefix(p, "plugins"), "/"))
	case p == "auth/status" && method == "GET":
		var hasAdmin bool
		hasAdmin, e = a.hasAdminContext(ctx)
		if e == nil {
			authenticated := a.authenticated(r)
			status := map[string]any{"setup_required": !hasAdmin, "authenticated": authenticated}
			if authenticated {
				status["starting"] = a.startupPending.Load()
			}
			out = status
			e = ctx.Err()
		}
	case p == "auth/providers" && method == http.MethodGet:
		out, e = a.originalAuthProviders(ctx)
	case p == "auth/exchange" && method == http.MethodPost:
		out, e = a.originalAuthExchange(w, r)
	case (p == "auth/login" || p == "auth/setup") && method == "POST":
		_, e = a.auth(w, r)
		out = map[string]bool{"authenticated": e == nil}
	case p == "auth/logout" && method == "POST":
		if c, err := r.Cookie(sessionCookie(r, "", -1).Name); err == nil {
			_, e = a.Store.DB.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash=?`, tokenHash(c.Value))
		}
		http.SetCookie(w, sessionCookie(r, "", -1))
		out = map[string]bool{"authenticated": false}
	case p == "ready" && method == "GET":
		// Readiness is independent of full statistics and settings. The normal
		// session gate still runs before this endpoint, including during startup.
		out = map[string]any{"starting": a.startupPending.Load()}
	case p == "status" && method == "GET" && r.URL.Query().Get("view") == "navigation":
		out, e = a.navigationStatus(ctx)
	case p == "status" && method == "GET":
		out = a.status(ctx)
		e = ctx.Err()
	case p == "control" && method == "POST":
		var in struct {
			Paused bool `json:"paused"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			e = a.setControl(ctx, in.Paused)
		}
		out = a.status(ctx)
	case p == "settings" && method == "GET":
		out, e = a.publicSettingsContext(ctx)
	case p == "settings/rules" || strings.HasPrefix(p, "settings/rules/"):
		out, e = a.priorityRulesAPI(w, r, strings.TrimPrefix(strings.TrimPrefix(p, "settings/rules"), "/"))
	case p == "settings/resource-metadata":
		out, e = a.resourceMetadataSettingsAPI(w, r)
	case p == "settings" && method == "PUT":
		var c Settings
		e = decodeBody(w, r, &c)
		if e == nil {
			a.settingsMu.Lock()
			e = validateFNOSCredentialChange(c.FNOS, a.Settings().FNOS)
			if e == nil {
				a.preserveSecrets(&c)
				e = a.saveSettings(ctx, c)
			}
			a.settingsMu.Unlock()
		}
		out = a.publicSettings()
	case p == "settings/test" && method == "POST":
		var in struct {
			Target string `json:"target"`
			ID     string `json:"id"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.testConnection(ctx, in.Target, in.ID)
		}
	case strings.HasPrefix(p, "directories/"):
		out, e = a.directoryAPI(r, strings.TrimPrefix(p, "directories/"))
	case p == "files/content" && method == "GET":
		e = a.serveBrowserContent(w, r)
		if e == nil {
			return apiRouteResult{handled: true, written: true}
		}
	case p == "files/organize" && method == "POST" && strings.Contains(r.Header.Get("Accept"), "text/event-stream"):
		a.streamOrganize(w, r)
		return apiRouteResult{handled: true, written: true}
	case strings.HasPrefix(p, "files/"):
		out, e = a.fileManagerAPI(r, strings.TrimPrefix(p, "files/"))
	case strings.HasPrefix(p, "history/"):
		out, e = a.transferHistoryAPI(r, strings.TrimPrefix(p, "history/"))
	case p == "sites/export" && method == "GET":
		a.exportManagedSites(w, r)
		return apiRouteResult{handled: true, written: true}
	case p == "sites/import" && method == "POST":
		var in json.RawMessage
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.importManagedSites(ctx, in)
		}
	case p == "sites/cookiecloud/sync" && method == http.MethodPost:
		out, e = a.startCookieCloudSync(ctx)
	case p == "sites/priorities" && method == "POST":
		var in []sitePriority
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.saveSitePriorities(ctx, in)
		}
	case p == "sites/manage" && method == "GET":
		out, e = a.managedSites(ctx)
	case p == "sites/manage" && method == "POST":
		var in SiteConfig
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.saveManagedSiteWithResponse(ctx, in, r.URL.Query().Get("response") == "configuration")
		}
	case strings.HasPrefix(p, "sites/manage/"):
		parts := strings.Split(strings.TrimPrefix(p, "sites/manage/"), "/")
		if len(parts) == 1 && method == "DELETE" {
			out, e = a.deleteManagedSite(ctx, parts[0])
		} else if len(parts) == 2 && parts[1] == "refresh" && method == "POST" {
			out, e = a.refreshManagedSite(ctx, parts[0])
		} else if len(parts) == 2 && parts[1] == "icon" && method == "GET" {
			a.serveManagedSiteIcon(w, r, parts[0])
			return apiRouteResult{handled: true, written: true}
		} else if len(parts) == 2 && parts[1] == "history" && method == "GET" {
			out, e = a.managedSiteHistory(ctx, parts[0])
		} else if len(parts) == 2 && parts[1] == "resources" && method == "POST" {
			var in struct {
				Query string `json:"query"`
				Page  int    `json:"page"`
			}
			if e = decodeBody(w, r, &in); e == nil {
				out, e = a.browseManagedSiteResources(ctx, parts[0], in.Query, in.Page)
			}
		} else {
			e = &APIError{"NOT_FOUND", "接口不存在", 404}
		}
	case p == "downloaders/manage" && method == "GET":
		out, e = a.managedDownloaders(ctx)
	case p == "downloaders/manage" && method == "POST":
		var in ManagedDownloaderRequest
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.saveManagedDownloader(ctx, in)
		}
	case strings.HasPrefix(p, "downloaders/manage/"):
		parts := strings.Split(strings.TrimPrefix(p, "downloaders/manage/"), "/")
		if len(parts) == 1 && method == "DELETE" {
			out, e = a.deleteManagedDownloader(ctx, parts[0])
		} else if len(parts) == 2 && parts[1] == "test" && method == "POST" {
			out, e = a.testManagedDownloader(ctx, parts[0])
		} else {
			e = &APIError{"NOT_FOUND", "接口不存在", 404}
		}
	case p == "catalog/recommend/sources" && method == "GET":
		var extra []map[string]any
		extra, e = a.originalCatalogSources(ctx, "recommend")
		out = map[string]any{"sources": catalog.RecommendSources(), "extra_sources": extra}
	case p == "catalog/explore/sources" && method == "GET":
		var extra []map[string]any
		extra, e = a.originalCatalogSources(ctx, "discover")
		out = map[string]any{"extra_sources": extra}
	case p == "catalog/recommend" && method == "GET":
		out, e = a.catalogRecommendAPI(r)
	case p == "catalog/recommend/preferences" && method == "GET":
		out, e = a.catalogRecommendPreferences(ctx)
	case p == "catalog/recommend/preferences" && method == "PUT":
		var in RecommendPreferences
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.saveCatalogRecommendPreferences(ctx, in)
		}
	case p == "catalog/explore/preferences" && method == "GET":
		out, e = a.catalogExplorePreferences(ctx)
	case p == "catalog/explore/preferences" && method == "PUT":
		var in ExplorePreferences
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.saveCatalogExplorePreferences(ctx, in)
		}
	case strings.HasPrefix(p, "catalog/") && method == "GET":
		if p == "catalog/explore/image" {
			if err := a.catalogExploreImage(w, r); err != nil {
				a.writeError(w, r, err)
			}
			return apiRouteResult{handled: true, written: true}
		}
		if p == "catalog/image" {
			if err := a.catalogImage(w, r); err != nil {
				a.writeError(w, r, err)
			}
			return apiRouteResult{handled: true, written: true}
		}
		if p == "catalog/explore" || p == "catalog/explore/detail" || p == "catalog/explore/resolve" {
			out, e = a.catalogExploreAPI(r, strings.TrimPrefix(p, "catalog/"))
		} else {
			out, e = a.catalogAPI(r, strings.TrimPrefix(p, "catalog/"))
		}
	default:
		return apiRouteResult{}
	}
	return apiRouteResult{out: out, err: e, handled: true}
}

func (a *App) apiSearchDownloadRoutes(w http.ResponseWriter, r *http.Request, ctx context.Context, p, method string) apiRouteResult {
	var out any
	var e error
	switch {
	case p == "debug/heap" && method == "GET":
		// The container maps no port for the standalone pprof listener, so expose
		// one read-only heap snapshot through the authenticated API instead: a
		// growth question cannot be answered from MemStats alone. ?rate=1 samples
		// every allocation, which is the only way to see objects below the 512 KB
		// default; it is expensive and meant for a single diagnostic request.
		// The legacy text envelope can be much larger than the live heap after
		// JSON escaping. Stream Go's compressed profile directly for routine
		// comparisons; leave sampling and collection policy untouched.
		if r.URL.Query().Get("format") == "resident" {
			out, e = residentClasses()
			break
		}
		if r.URL.Query().Get("format") == "pprof" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Disposition", `attachment; filename="heap.pb.gz"`)
			_ = pprof.Lookup("heap").WriteTo(w, 0)
			return apiRouteResult{handled: true, written: true}
		}
		previous := runtime.MemProfileRate
		if raw := r.URL.Query().Get("rate"); raw != "" {
			if rate, err := strconv.Atoi(raw); err == nil && rate > 0 {
				runtime.MemProfileRate = rate
				runtime.GC()
				defer func() { runtime.MemProfileRate = previous }()
			}
		}
		var buf bytes.Buffer
		if profile := pprof.Lookup("heap"); profile != nil {
			_ = profile.WriteTo(&buf, 1)
		}
		out = map[string]any{"heap": buf.String(), "mem_profile_rate": runtime.MemProfileRate}
	case p == "search/resources" && method == "POST":
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			a.streamSearch(w, r)
			return apiRouteResult{handled: true, written: true}
		}
		var in SearchRequest
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.searchResources(ctx, in)
		}
	case p == "search" && method == "POST":
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			a.streamSearch(w, r)
			return apiRouteResult{handled: true, written: true}
		}
		var in SearchRequest
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.search(ctx, in, false)
		}
	case p == "downloads/add" && method == "POST":
		var in NativeDownloadRequest
		if e = decodeBody(w, r, &in); e == nil {
			out, e = a.addNativeDownload(ctx, in)
		}
	case p == "downloads/task-action" && method == "POST":
		var in struct {
			DownloaderID string `json:"downloader_id"`
			Hash         string `json:"hash"`
			Action       string `json:"action"`
		}
		if e = decodeBody(w, r, &in); e == nil {
			e = a.downloaderTaskAction(ctx, in.DownloaderID, in.Hash, in.Action)
			out = map[string]bool{"ok": e == nil}
		}
	case p == "downloads/preview" && method == "POST":
		var in PreviewRequest
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.previewDownload(ctx, in, false)
		}
	case p == "downloads/confirm" && method == "POST":
		var in struct {
			PreviewID   string `json:"preview_id"`
			AcceptExtra bool   `json:"accept_extra_files"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.confirmDownload(ctx, in.PreviewID, in.AcceptExtra)
		}
	case p == "downloads/annotations" && method == "GET":
		out, e = a.downloadAnnotations(ctx)
	case p == "downloads" && method == "GET" && r.URL.Query().Get("view") == "cards":
		out, e = a.downloadCards(ctx, r.URL.Query().Get("downloader_id"))
	case p == "downloads" && method == "GET" && r.URL.Query().Get("view") == "compact":
		out, e = a.downloadListCompact(ctx, r.URL.Query().Get("downloader_id"), listLimit(r, 200), atoi(r.URL.Query().Get("offset")))
	case p == "downloads" && method == "GET":
		out, e = a.downloadList(ctx, r.URL.Query().Get("downloader_id"), listLimit(r, 200), atoi(r.URL.Query().Get("offset")))
	case strings.HasPrefix(p, "downloads/native/") && method == "GET":
		var record NativeDownload
		e = a.Store.Get(ctx, "native_download", strings.TrimPrefix(p, "downloads/native/"), &record)
		out = record
	case strings.HasPrefix(p, "downloads/") && strings.HasSuffix(p, "/files") && method == "GET":
		out, e = a.downloadFiles(ctx, strings.TrimSuffix(strings.TrimPrefix(p, "downloads/"), "/files"))
	case strings.HasPrefix(p, "downloads/") && strings.HasSuffix(p, "/import-preview") && method == "POST":
		var in DownloadReviewRequest
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.previewDownloadReview(ctx, strings.TrimSuffix(strings.TrimPrefix(p, "downloads/"), "/import-preview"), in)
		}
	case strings.HasPrefix(p, "downloads/") && strings.HasSuffix(p, "/import-confirm") && method == "POST":
		var in struct {
			PlanID              string `json:"plan_id"`
			ConfirmTargetChange bool   `json:"confirm_target_change"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.confirmDownloadReview(ctx, strings.TrimSuffix(strings.TrimPrefix(p, "downloads/"), "/import-confirm"), in.PlanID, in.ConfirmTargetChange)
		}
	case strings.HasPrefix(p, "downloads/") && strings.HasSuffix(p, "/action") && method == "POST":
		var in struct {
			Action string `json:"action"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			e = a.downloadAction(ctx, strings.TrimSuffix(strings.TrimPrefix(p, "downloads/"), "/action"), in.Action)
		}
		out = map[string]bool{"accepted": e == nil}
	case p == "subscriptions" && method == "GET":
		out, e = a.subscriptionList(ctx)
	case p == "subscriptions/matching" && method == "GET":
		id, _ := strconv.ParseInt(r.URL.Query().Get("tmdb_id"), 10, 64)
		out, e = a.matchingSubscriptions(ctx, r.URL.Query().Get("media_type"), id)
	case p == "subscriptions" && method == "POST":
		var in SubscriptionRequest
		e = decodeSubscriptionBody(w, r, &in)
		if e == nil {
			var saved Subscription
			var username string
			e = a.Store.reader().QueryRowContext(ctx, `SELECT username FROM admin WHERE id=1`).Scan(&username)
			if e == nil {
				if r.Header.Get("Prefer") == "respond-async" {
					saved, e = a.submitWebSubscription(ctx, in, username, true)
					if e == nil {
						w.Header().Set("Preference-Applied", "respond-async")
					}
				} else {
					saved, e = a.createUISubscription(ctx, in, username)
				}
			}
			if e == nil {
				out, e = a.subscriptionEditorValue(ctx, saved)
			}
		}
	case p == "subscriptions/history" && method == "GET":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		count, _ := strconv.Atoi(r.URL.Query().Get("count"))
		out, e = a.subscriptionHistory(ctx, r.URL.Query().Get("type"), page, count)
	case strings.HasPrefix(p, "subscriptions/history/") && method == "DELETE":
		out, e = a.deleteSubscriptionHistory(ctx, strings.TrimPrefix(p, "subscriptions/history/"))
	case strings.HasPrefix(p, "subscriptions/"):
		key := strings.TrimPrefix(p, "subscriptions/")
		if strings.HasSuffix(key, "/check") && method == "POST" {
			key = strings.TrimSuffix(key, "/check")
			var s Subscription
			e = a.Store.Get(ctx, "subscription", key, &s)
			if e == nil {
				// An explicit check is the operator asking for fresh data: drop
				// the cached season snapshot so a stale or partial one (for
				// example taken while the proxy was down) cannot answer again.
				a.dropSubscriptionSeasonCache(ctx, s)
				out, e = a.enqueueSubscriptionCheck(ctx, s)
			}
		} else if strings.HasSuffix(key, "/reset") && method == "POST" {
			key = strings.TrimSuffix(key, "/reset")
			var saved Subscription
			saved, e = a.resetSubscription(ctx, key)
			if e == nil {
				out, e = a.subscriptionEditorValue(ctx, saved)
			}
		} else if strings.HasSuffix(key, "/status") && method == "PUT" {
			key = strings.TrimSuffix(key, "/status")
			var in struct {
				State    string `json:"state"`
				Revision int    `json:"revision"`
			}
			e = decodeBody(w, r, &in)
			if e == nil {
				var saved Subscription
				saved, e = a.saveSubscriptionStatus(ctx, key, in.State, in.Revision)
				if e == nil {
					out, e = a.subscriptionEditorValue(ctx, saved)
				}
			}
		} else if strings.HasSuffix(key, "/files") && method == "GET" {
			key = strings.TrimSuffix(key, "/files")
			season, _ := strconv.Atoi(r.URL.Query().Get("season"))
			out, e = a.subscriptionFiles(ctx, key, season)
		} else if strings.HasSuffix(key, "/seasons") && method == "GET" {
			key = strings.TrimSuffix(key, "/seasons")
			out, e = a.subscriptionSeasons(ctx, key)
		} else if method == "PUT" {
			var in SubscriptionRequest
			e = decodeSubscriptionBody(w, r, &in)
			if e == nil {
				var saved Subscription
				saved, e = a.saveSubscription(ctx, key, in)
				if e == nil {
					out, e = a.subscriptionEditorValue(ctx, saved)
				}
			}
		} else if method == "DELETE" {
			e = a.cancelSubscription(ctx, key)
			out = map[string]bool{"cancelled": e == nil}
		} else {
			e = &APIError{"NOT_FOUND", "接口不存在", 404}
		}
	default:
		return apiRouteResult{}
	}
	return apiRouteResult{out: out, err: e, handled: true}
}

func (a *App) apiWorkflowRoutes(w http.ResponseWriter, r *http.Request, ctx context.Context, p, method string) apiRouteResult {
	var out any
	var e error
	switch {
	case p == "calendar" && method == "GET":
		out, e = a.calendar(ctx, r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	case p == "schedule/preview" && method == "POST":
		var in struct {
			Schedule Schedule `json:"schedule"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = previewSchedule(in.Schedule)
		}
	case p == "import/scan" && method == "POST":
		var in struct {
			Path      string `json:"path"`
			Recursive bool   `json:"recursive"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.scanFiles(ctx, in.Path, in.Recursive)
		}
	case p == "import/preview" && method == "POST":
		var in ImportRequest
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.previewImport(ctx, in)
		}
	case p == "import/repair" && method == "POST":
		// Releases a source file the monitor pipeline stranded: the observation
		// row is dropped and reservations held by an already-downloaded intent
		// are freed, so the next scan treats the file as new work again.
		var in struct {
			Path string `json:"path"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.repairStrandedSource(ctx, in.Path)
		}
	case p == "import/execute" && method == "POST":
		var in struct {
			PlanID  string   `json:"plan_id"`
			FileIDs []string `json:"file_ids"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.executeImport(ctx, in.PlanID, in.FileIDs)
		}
	case p == "import/plans" && method == "GET":
		// The page reads the newest plans first and appends on demand. Reading all
		// 100 payloads at once scanned 0.9 MB across the HDD and took seconds.
		out, e = a.importPlanRecords(ctx, listLimit(r, 100), atoi(r.URL.Query().Get("offset")))
	case p == "assets" && method == "GET":
		out, e = a.libraryAssetRecords(ctx, listLimit(r, 500), atoi(r.URL.Query().Get("offset")))
	case p == "assets/candidates" && method == "GET":
		out, e = a.libraryCandidates(ctx, r.URL.Query().Get("root_id"), atoi(r.URL.Query().Get("limit")), r.URL.Query().Get("cursor"))
	case p == "assets/register" && method == "POST":
		var in LibraryRegisterRequest
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.registerLibraryAsset(ctx, in)
		}
	case p == "assets/scan" && method == "POST":
		var in struct {
			RootID string `json:"root_id"`
		}
		e = decodeBody(w, r, &in)
		if e == nil {
			out, e = a.enqueue(ctx, "library_scan", map[string]string{"root_id": in.RootID}, id("wf_"))
		}
	case strings.HasPrefix(p, "assets/"):
		out, e = a.assetAPI(w, r, strings.TrimPrefix(p, "assets/"))
	case p == "jobs" && method == "GET":
		out, e = a.jobQueueForDisplay(ctx)
	case strings.HasPrefix(p, "jobs/"):
		out, e = a.jobAPI(w, r, strings.TrimPrefix(p, "jobs/"))
	case p == "notifications" && method == "GET":
		out, e = a.notifications(ctx)
	case strings.HasPrefix(p, "notifications/"):
		out, e = a.notificationAPI(r, strings.TrimPrefix(p, "notifications/"))
	case p == "audit" && method == "GET":
		out, e = a.auditRecords(ctx, 100)
	case p == "logs" && method == "GET":
		out, e = a.queryLogs(ctx, logQuery(r))
	case p == "logs/health" && method == "GET":
		out = a.logs.health()
	case p == "settings/logging" && (method == "GET" || method == "PATCH"):
		out, e = a.loggingAPI(w, r)
	case p == "frontend-errors" && method == "POST":
		out, e = a.frontendErrorAPI(w, r)
	case p == "logs/stream" && method == "GET":
		a.streamLogs(w, r)
		return apiRouteResult{handled: true, written: true}
	case p == "logs/export" && method == "GET":
		a.exportLogs(w, r)
		return apiRouteResult{handled: true, written: true}
	case p == "fnos/libraries" && method == "GET":
		c := a.Settings().FNOS
		var client *fnos.Service
		client, e = fnos.NewService(fnos.Config{Host: c.Host, Username: c.Username, Password: c.Password})
		if e == nil {
			out, e = client.Libraries(ctx)
		}
	default:
		return apiRouteResult{}
	}
	return apiRouteResult{out: out, err: e, handled: true}
}

func atoi(s string) int { v, _ := strconv.Atoi(s); return v }

// listLimit bounds a paged list request. An absent or invalid value keeps the
// endpoint default, so existing callers see the old response size.
func listLimit(r *http.Request, fallback int) int {
	if v := atoi(r.URL.Query().Get("limit")); v > 0 {
		return v
	}
	return fallback
}
func (a *App) navigationStatus(ctx context.Context) (map[string]any, error) {
	var active int
	var hasUnread bool
	err := a.Store.reader().QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running')),
 EXISTS(SELECT 1 FROM message INDEXED BY notification_read_time_uid WHERE record_kind='notification' AND read=0 AND id > `+notificationReadThroughSQL+`)`).Scan(&active, &hasUnread)
	if err != nil {
		return nil, err
	}
	return map[string]any{"starting": a.startupPending.Load(), "counts": map[string]int{"active_jobs": active}, "has_unread": hasUnread, "logging": a.loggingStatus()}, nil
}
func (a *App) loggingStatus() map[string]string {
	a.logMu.Lock()
	logErr := a.logError
	a.logMu.Unlock()
	logStatus := "ok"
	if logErr != "" {
		logStatus = "failed"
	}
	return map[string]string{"status": logStatus, "error": logErr}
}
func (a *App) status(ctx context.Context) map[string]any {
	counts := map[string]int{}
	for _, k := range []string{"subscription", "intent", "asset", "import_plan"} {
		table, ok := recordTableFor(k)
		if !ok {
			continue
		}
		var n int
		_ = a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table.name+` WHERE record_kind=?`, k).Scan(&n)
		counts[k] = n
	}
	var active, failed int
	_ = a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running')`).Scan(&active)
	_ = a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE state='failed'`).Scan(&failed)
	counts["active_jobs"] = active
	counts["failed_jobs"] = failed
	a.controlMu.Lock()
	state, n := a.control, a.activeWrites
	a.controlMu.Unlock()
	return map[string]any{"logging": a.loggingStatus(), "control": state, "active_writes": n, "counts": counts, "version": appVersion, "time": now(), "starting": a.startupPending.Load()}
}
func (a *App) publicSettings() map[string]any {
	out, _ := a.publicSettingsContext(context.Background())
	return out
}
func (a *App) publicSettingsContext(ctx context.Context) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := a.Settings()
	c.Sites = slices.Clone(c.Sites)
	c.Downloaders = slices.Clone(c.Downloaders)
	secretState := map[string]any{"tmdb": c.TMDB.APIKey != "" || c.TMDB.AccessToken != "", "fnos": c.FNOS.Password != "", "api_token": c.APIToken != ""}
	secretState["proxy_host"] = c.ProxyHost != ""
	secretState["github_token"], secretState["repo_github_token"] = c.GitHubToken != "", c.RepoGitHubToken != ""
	secretState["cookiecloud"] = cookieCloudConfigured(c)
	// Every stored value (API keys, access tokens, cookies, proxy address and
	// passwords) is returned verbatim so the user can read and edit what is
	// actually saved. Nothing is masked in the settings form.
	proxyEndpoint := c.ProxyHost
	c.ClearProxyHost = false
	siteState := map[string]bool{}
	for i := range c.Sites {
		siteState[c.Sites[i].ID] = c.Sites[i].Cookie != "" || c.Sites[i].APIKey != ""
	}
	downState := map[string]bool{}
	for i := range c.Downloaders {
		downState[c.Downloaders[i].ID] = c.Downloaders[i].Password != "" || c.Downloaders[i].APIKey != ""
		c.Downloaders[i].ClearAPIKey = false
	}
	secretState["sites"], secretState["downloaders"] = siteState, downState
	b, _ := json.Marshal(c)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	publicDirectories := []map[string]any{}
	for _, rule := range c.Directories {
		publicDirectories = append(publicDirectories, publicDirectory(c, rule))
	}
	m["directories"] = publicDirectories
	if downloaders, ok := m["downloaders"].([]any); ok {
		for _, entry := range downloaders {
			if d, ok := entry.(map[string]any); ok {
				for _, configured := range c.Downloaders {
					if configured.ID == d["id"] {
						d["enabled"] = downloaderEnabled(configured)
						break
					}
				}
				delete(d, "mappings")
				delete(d, "download_path")
				delete(d, "shared_paths")
			}
		}
	}
	if fn, ok := m["fnos"].(map[string]any); ok {
		delete(fn, "mappings")
		delete(fn, "library_guid")
	}
	m["secret_state"] = secretState
	// Plugin network tokens are write-only and edited only through
	// /api/plugins/markets; secret_state reports their presence without values.
	delete(m, "github_token")
	delete(m, "repo_github_token")
	m["proxy_endpoint"] = proxyEndpoint
	m["effective_recognition_source"] = a.effectiveRecognitionSource()
	// Keep the stored nullable preference distinct from the effective value.
	// Unrelated settings saves must not turn an inherited source flag into an
	// explicit user choice merely because the UI displayed it.
	policy, err := a.readSourceSiteMessagePolicy(ctx, c, a.Store.bootstrapReader())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		m["effective_read_site_messages"] = nil
		m["read_site_messages_error"] = "站点消息设置无法确认，请检查迁移数据；站点刷新已停止读取消息"
	} else {
		m["effective_read_site_messages"] = policy.enabled
	}
	return m, nil
}

func sameFNOSCredentialEndpoint(incoming, previous string) bool {
	if incoming == previous {
		return true
	}
	next, nextErr := fnos.NormalizeHost(incoming)
	old, oldErr := fnos.NormalizeHost(previous)
	if nextErr != nil || oldErr != nil {
		return false
	}
	if next == old {
		return true
	}
	nextURL, _ := url.Parse(next)
	oldURL, _ := url.Parse(old)
	nextIP, nextIPErr := netip.ParseAddr(nextURL.Hostname())
	oldIP, oldIPErr := netip.ParseAddr(oldURL.Hostname())
	if nextIPErr != nil || oldIPErr != nil || nextIP.Zone() != "" || oldIP.Zone() != "" || !nextIP.Unmap().IsPrivate() || nextIP.Unmap() != oldIP.Unmap() {
		return false
	}
	// fnOS exposes the same NAS account through these default local entries.
	// Keep arbitrary ports and public/hostname destinations behind the existing
	// explicit-password requirement rather than treating every same-host URL alike.
	defaultEntry := func(endpoint *url.URL) bool {
		switch endpoint.Scheme + ":" + endpoint.Port() {
		case "http:8005", "http:5666", "https:5667":
			return true
		}
		return false
	}
	return defaultEntry(nextURL) && defaultEntry(oldURL)
}

func validateFNOSCredentialChange(incoming, previous FNConfig) error {
	if incoming.Password == "" && previous.Password != "" &&
		(incoming.Username != previous.Username || !sameFNOSCredentialEndpoint(incoming.Host, previous.Host)) {
		return bad("FNOS_CREDENTIALS_REQUIRED", "飞牛影视地址或账号已修改，请重新输入密码；原配置已保留")
	}
	return nil
}

func (a *App) preserveSecrets(c *Settings) {
	c.PluginMarkets = a.Settings().PluginMarkets
	c.PluginLocalRepoPaths = a.Settings().PluginLocalRepoPaths
	c.PluginAutoReload = a.Settings().PluginAutoReload
	c.PluginServerURL = a.Settings().PluginServerURL
	c.PluginStatisticShare = a.Settings().PluginStatisticShare
	c.GitHubProxy, c.GitHubToken, c.RepoGitHubToken = a.Settings().GitHubProxy, a.Settings().GitHubToken, a.Settings().RepoGitHubToken
	// The system settings form does not edit these controls. Its cached full
	// snapshot must not overwrite newer changes made in the plugin/site flow.
	c.IndexerSites = a.Settings().IndexerSites
	c.RSSSites = a.Settings().RSSSites
	old := a.Settings()
	if c.RecognitionSource == nil {
		c.RecognitionSource = old.RecognitionSource
	}
	if c.ClearProxyHost {
		c.ProxyHost = ""
	} else if strings.TrimSpace(c.ProxyHost) == "" {
		c.ProxyHost = old.ProxyHost
	}
	c.ClearProxyHost = false
	// Rules have independent section revisions. A cached system/directory form
	// is never an authority to overwrite a more recently saved rule section.
	c.PriorityRules = old.PriorityRules
	if c.APIToken == "" {
		c.APIToken = old.APIToken
	}
	if c.Roots == nil {
		c.Roots = old.Roots
	}
	if c.AllowedRoots == nil {
		c.AllowedRoots = old.AllowedRoots
	}
	unchangedDirectories := len(c.Directories) == len(old.Directories)
	if unchangedDirectories {
		for i, rule := range c.Directories {
			incoming, _ := json.Marshal(publicDirectory(*c, rule))
			previous, _ := json.Marshal(publicDirectory(old, old.Directories[i]))
			if string(incoming) != string(previous) {
				unchangedDirectories = false
				break
			}
		}
	}
	if c.Directories == nil || unchangedDirectories {
		// Editing another settings section must not reinterpret legacy directory
		// records from their clean public projection or invalidate pending plans.
		c.Directories = old.Directories
	} else {
		for i := range c.Directories {
			if c.Directories[i].SourcePath != "" {
				_ = preparePhysicalDirectory(c, &c.Directories[i])
			}
		}
	}
	if c.TMDB.APIKey == "" && c.TMDB.AccessToken == "" {
		c.TMDB = old.TMDB
	}
	if c.FNOS.Password == "" && sameFNOSCredentialEndpoint(c.FNOS.Host, old.FNOS.Host) && c.FNOS.Username == old.FNOS.Username {
		c.FNOS.Password = old.FNOS.Password
		if c.FNOS.Mappings == nil {
			c.FNOS.Mappings = old.FNOS.Mappings
		}
		if c.FNOS.LibraryGUID == "" {
			c.FNOS.LibraryGUID = old.FNOS.LibraryGUID
		}
	}
	for i := range c.Sites {
		for _, v := range old.Sites {
			if c.Sites[i].ID == v.ID && c.Sites[i].BaseURL == v.BaseURL && c.Sites[i].Kind == v.Kind {
				preserveSiteSecrets(&c.Sites[i], v)
			}
		}
	}
	for i := range c.Downloaders {
		c.Downloaders[i].SharedPaths = true
		for _, v := range old.Downloaders {
			if c.Downloaders[i].ID == v.ID && c.Downloaders[i].BaseURL == v.BaseURL && c.Downloaders[i].Kind == v.Kind {
				if c.Downloaders[i].Mappings == nil {
					c.Downloaders[i].Mappings = v.Mappings
				}
				if c.Downloaders[i].DownloadPath == "" {
					c.Downloaders[i].DownloadPath = v.DownloadPath
				}
			}
			preserveDownloaderCredentials(&c.Downloaders[i], v)
		}
		if c.Downloaders[i].ClearAPIKey {
			c.Downloaders[i].APIKey = ""
		}
		c.Downloaders[i].ClearAPIKey = false
	}
}
func validateSettings(c Settings) error {
	if err := validateHostMediaRecognizeShareAPI(c.MediaRecognizeShareAPI); err != nil {
		return err
	}
	if c.PriorityRules != nil {
		if err := priorityrules.ValidateConfiguration(*c.PriorityRules); err != nil {
			return bad("INVALID_PRIORITY_RULES", "优先级规则配置无效或超过资源上限")
		}
	}
	if c.APIToken != "" && (len(c.APIToken) < 16 || len(c.APIToken) > 512 || invalidSiteImportText(c.APIToken, 512)) {
		return bad("INVALID_API_TOKEN", "API令牌长度须为16到512字节，不能包含控制字符")
	}
	if _, e := trustedProxyPrefixes(c.TrustedProxies); e != nil {
		return bad("INVALID_TRUSTED_PROXIES", "可信反向代理配置无效："+e.Error())
	}
	if c.SiteDataRefreshHours != nil && (*c.SiteDataRefreshHours < 0 || *c.SiteDataRefreshHours > 8760) {
		return bad("INVALID_SITE_INTERVAL", "站点数据刷新间隔须为0到8760小时")
	}
	for _, list := range [][]string{c.IndexerSites, c.RSSSites} {
		if len(list) > 1024 {
			return bad("CONFIG_LIMIT", "站点选择数量超出上限")
		}
		for _, id := range list {
			if id == "" || len(id) > 256 || strings.ContainsAny(id, "\x00\r\n") {
				return bad("INVALID_SITES", "站点引用无效")
			}
		}
	}
	if e := validateDirectoryRules(c); e != nil {
		return e
	}
	if e := validateCookieCloudSettings(c); e != nil {
		return e
	}
	if c.MaterialMaxMiB != 0 && (c.MaterialMaxMiB < 32 || c.MaterialMaxMiB > 2048) {
		return bad("INVALID_MATERIAL_BUDGET", "种子材料归档上限必须为32至2048MiB")
	}
	if c.AutoImportMode != "" && c.AutoImportMode != "hardlink" && c.AutoImportMode != "copy" && c.AutoImportMode != "auto" {
		return bad("INVALID_IMPORT_MODE", "自动整理方式无效")
	}
	if c.LogLevel != "" && c.LogLevel != "DEBUG" && c.LogLevel != "INFO" && c.LogLevel != "WARN" && c.LogLevel != "ERROR" {
		return bad("INVALID_LOG_LEVEL", "日志级别无效")
	}
	if c.LogMaxMiB < 0 || c.LogMaxMiB > 20 || c.LogRetainFiles < 0 || c.LogRetainFiles > 20 || c.LogRetainDays < 0 || c.LogRetainDays > 90 || c.LogTotalMiB < 0 || c.LogTotalMiB > 1024 || (c.LogTotalMiB > 0 && c.LogMaxMiB > c.LogTotalMiB) {
		return bad("INVALID_LOG_BUDGET", "日志文件上限无效")
	}
	if c.DebugUntil != "" {
		t, e := time.Parse(time.RFC3339, c.DebugUntil)
		if e != nil || t.After(time.Now().Add(2*time.Hour+time.Minute)) {
			return bad("INVALID_DEBUG_EXPIRY", "临时DEBUG期限最长2小时")
		}
	}
	if len(c.Sites) > 128 || len(c.Downloaders) > 8 || len(c.Roots) > 128 || len(c.AllowedRoots) > 128 {
		return bad("CONFIG_LIMIT", "配置数量超出上限")
	}
	if c.TMDB.APIKey != "" && c.TMDB.AccessToken != "" {
		return bad("INVALID_TMDB", "API Key与Access Token只需填写一种")
	}
	seen := map[string]bool{}
	for _, s := range c.Sites {
		if seen["s"+s.ID] || s.ID == "" {
			return bad("DUPLICATE_ID", "站点ID重复或为空")
		}
		seen["s"+s.ID] = true
		if s.Enabled {
			if e := validateManagedSiteConfig(s.Config); e != nil {
				return bad("INVALID_SITE", e.Error())
			}
		}
	}
	for _, d := range c.Downloaders {
		if seen["d"+d.ID] || d.ID == "" {
			return bad("DUPLICATE_ID", "下载器ID重复或为空")
		}
		seen["d"+d.ID] = true
		if _, e := download.New(d.Config); downloaderEnabled(d) && e != nil {
			return bad("INVALID_DOWNLOADER", e.Error())
		}
		if d.DownloadPath != "" && !filepath.IsAbs(d.DownloadPath) {
			return bad("INVALID_DOWNLOAD_PATH", "下载器保存目录必须是绝对路径")
		}
		for _, m := range d.Mappings {
			if !filepath.IsAbs(m.From) || !filepath.IsAbs(m.To) {
				return bad("INVALID_MAPPING", "路径映射必须是绝对路径")
			}
		}
	}
	for _, root := range c.Roots {
		if root.ID == "" || seen["r"+root.ID] {
			return bad("DUPLICATE_ID", "媒体库ID重复或为空")
		}
		seen["r"+root.ID] = true
		if root.Kind != "movie" && root.Kind != "tv" && root.Kind != "mixed" {
			return bad("INVALID_ROOT", "媒体目录类型无效")
		}
		if e := safeRoot(root.Path); e != nil {
			return e
		}
	}
	for _, p := range c.AllowedRoots {
		if e := safeRoot(p); e != nil {
			return e
		}
	}
	return nil
}
func safeRoot(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00\r\n") {
		return bad("INVALID_ROOT", "请选择具体的绝对媒体目录")
	}
	for _, blocked := range []string{"/etc", "/proc", "/sys", "/dev", "/var/run"} {
		if within(blocked, p) {
			return bad("INVALID_ROOT", "系统目录不能作为媒体目录")
		}
	}
	return nil
}
func (a *App) testConnection(ctx context.Context, target, key string) (any, error) {
	c := a.Settings()
	switch target {
	case "tmdb":
		v, e := a.catalog().Browse(ctx, "movie", "popular", 1)
		if e != nil {
			return nil, e
		}
		return map[string]any{"status": "ok", "samples": len(v.Results)}, nil
	case "site":
		s, e := a.site(key)
		if e != nil {
			return nil, e
		}
		result := integrations.ProbeSite(ctx, integrations.Site{ID: s.ID, Kind: s.Kind, BaseURL: s.BaseURL, Cookie: s.Cookie, APIKey: s.APIKey, Query: ""})
		return result, nil
	case "downloader":
		d, e := a.configuredDownloader(key)
		if e != nil {
			return nil, e
		}
		return integrations.ProbeDownloader(ctx, integrations.Downloader{ID: d.ID, Kind: d.Kind, BaseURL: d.BaseURL, Username: d.Username, Password: d.Password}), nil
	case "fnos":
		return fnos.Probe(ctx, fnos.Config{Host: c.FNOS.Host, Username: c.FNOS.Username, Password: c.FNOS.Password}), nil
	}
	return nil, bad("INVALID_TARGET", "未知的检测目标")
}
func (a *App) catalogAPI(r *http.Request, action string) (any, error) {
	q := r.URL.Query()
	ctx := r.Context()
	page := atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	kind := q.Get("kind")
	if kind == "" {
		kind = q.Get("media_type")
	}
	query := q.Get("q")
	if query == "" {
		query = q.Get("query")
	}
	var result any
	var cachedAt time.Time
	var e error
	switch action {
	case "browse", "search":
		if action == "search" {
			result, e = a.originalCatalogSearch(ctx, query, kind, q.Get("source"), page, 20)
			break
		}
		var p catalog.Page
		key := action + ":" + kind + ":" + q.Get("list") + ":" + query + ":" + strconv.Itoa(page)
		ttl := time.Hour
		if q.Get("list") == "top_rated" {
			ttl = 6 * time.Hour
		}
		cachedAt, e = a.cached(ctx, key, ttl, &p, func() (any, error) {
			if action == "search" {
				return a.catalog().Search(ctx, query, kind, page)
			}
			return a.catalog().Browse(ctx, kind, q.Get("list"), page)
		})
		if e == nil {
			e = a.decorateMedia(ctx, p.Results)
		}
		result = map[string]any{"results": p.Results, "page": p.Page, "total_pages": p.TotalPages, "total_results": p.TotalResults, "has_more": p.Page < p.TotalPages, "cached_at": cachedAt}
	case "detail/credits", "detail/recommendations":
		result, e = a.originalCatalogRelated(ctx, q.Get("source"), kind, q.Get("source_id"), strings.TrimPrefix(action, "detail/"))
	case "detail":
		result, e = a.originalCatalogTMDBDetail(ctx, kind, int64(atoi(q.Get("id"))))
	case "seasons":
		result, e = a.originalCatalogSeasons(ctx, int64(atoi(q.Get("id"))))
	case "episode-groups":
		result, e = a.organizeEpisodeGroupOptions(ctx, int64(atoi(q.Get("id"))))
	case "episode-group":
		id, err := strconv.ParseInt(q.Get("id"), 10, 32)
		if err != nil {
			return nil, bad("INVALID_MEDIA", "请选择明确的电视剧身份")
		}
		result, e = a.catalogEpisodeGroup(ctx, id, q.Get("group"))
	case "season":
		var s catalog.Season
		var group any
		if q.Has("episode_group") {
			group = q.Get("episode_group")
		}
		if q.Get("view") == "display" && group == nil {
			s, e = a.catalogSeasonDisplay(ctx, int64(atoi(q.Get("id"))), atoi(q.Get("season")))
		} else {
			s, e = a.originalCatalogSeason(ctx, int64(atoi(q.Get("id"))), atoi(q.Get("season")), group)
		}
		result = s
	case "person":
		var p json.RawMessage
		result, e = a.originalCatalogPerson(ctx, int64(atoi(q.Get("id"))), func() (json.RawMessage, error) {
			_, err := a.cached(ctx, "source-person:"+q.Get("id"), 7*24*time.Hour, &p, func() (any, error) { return a.catalog().SourcePersonInformation(ctx, int64(atoi(q.Get("id")))) })
			return p, err
		})
	case "person/credits":
		result, e = a.originalCatalogPersonCredits(ctx, int64(atoi(q.Get("id"))), page, func() (catalog.Page, error) {
			var p catalog.Page
			_, err := a.cached(ctx, "source-credits:"+q.Get("id")+":"+strconv.Itoa(page), 24*time.Hour, &p, func() (any, error) { return a.catalog().SourcePersonCredits(ctx, int64(atoi(q.Get("id"))), page) })
			if err != nil {
				a.log("WARN", "catalog", "source_person_credits_failed", "人物参演作品读取失败", "", "")
				return catalog.Page{Results: []catalog.Media{}, Page: page, TotalPages: page}, nil
			}
			return p, nil
		})
	default:
		e = &APIError{"NOT_FOUND", "接口不存在", 404}
	}
	return result, e
}
func (a *App) media(ctx context.Context, kind string, tmdb int64) (catalog.Media, error) {
	var m catalog.Media
	if !validMedia(kind, tmdb) {
		return m, bad("INVALID_MEDIA", "请选择明确的电影或剧集身份")
	}
	_, e := a.cached(ctx, "media:"+kind+":"+strconv.FormatInt(tmdb, 10), 24*time.Hour, &m, func() (any, error) { return a.catalog().Detail(ctx, kind, tmdb) })
	return m, e
}

// dropSubscriptionSeasonCache forgets the season snapshot a subscription reads,
// so a manual check refetches it instead of replaying a cached copy for up to
// twelve hours.
func (a *App) dropSubscriptionSeasonCache(ctx context.Context, s Subscription) {
	if s.Media.ID == 0 {
		return
	}
	for _, prefix := range []string{"season", "display-season"} {
		key := fmt.Sprintf("%s:%d:%d", prefix, s.Media.ID, s.Season)
		if err := a.Store.Delete(ctx, "cache", key); err != nil && !errors.Is(err, sql.ErrNoRows) {
			a.log("WARN", "catalog", "season_cache_drop_failed", "清理季缓存失败："+key, "", "")
		}
	}
}

func (a *App) season(ctx context.Context, tmdb int64, n int) (catalog.Season, error) {
	groups, err := a.originalPluginModulesForMethod(ctx, "", "tmdb_episodes")
	if err != nil {
		return catalog.Season{}, err
	}
	if !originalModuleGroupsHaveMethod(groups, "tmdb_episodes") {
		return a.nativeSeason(ctx, tmdb, n)
	}
	view := catalog.Season{SeriesID: tmdb, SeasonNumber: n}
	rows, err := a.originalCatalogEpisodesMethod(ctx, "tmdb_episodes", tmdb, n, nil, func() (json.RawMessage, error) {
		return a.originalCatalogNativeEpisodeRows(ctx, tmdb, n, nil, &view)
	}, groups)
	if err != nil {
		return catalog.Season{}, err
	}
	return originalCatalogSeasonProjection(view, rows)
}

type manualPreviewSeasonKey struct{}
type manualPreviewSeason struct {
	series         int64
	number         int
	season         catalog.Season
	moduleEpisodes json.RawMessage
	namingEpisodes []map[string]any
}

func (a *App) nativeSeason(ctx context.Context, tmdb int64, n int) (catalog.Season, error) {
	// Directory previews validate and name each episode separately. Keep the
	// last native season within this selection; even a large mixed folder
	// retains one season. Module hooks still run independently for each file.
	cache, _ := ctx.Value(manualPreviewSeasonKey{}).(*manualPreviewSeason)
	if cache != nil && tmdb > 0 && cache.series == tmdb && cache.number == n {
		return cache.season, nil
	}
	var s catalog.Season
	_, e := a.cached(ctx, fmt.Sprintf("season:%d:%d", tmdb, n), 12*time.Hour, &s, func() (any, error) { return a.catalog().Season(ctx, tmdb, n) })
	if e == nil && cache != nil {
		*cache = manualPreviewSeason{series: tmdb, number: n, season: s}
	}
	return s, e
}
