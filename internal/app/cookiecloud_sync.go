package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"light-media/internal/cookiecloud"
	"light-media/internal/sites"
	"light-media/internal/sourceindexer"
)

// cookieCloudSyncOutcome is the original SiteChain.sync_cookies return value:
// the summary text only counts updated/added/failed, while skipped domains are
// kept as warnings for the settings dialog.
type cookieCloudSyncOutcome struct {
	Updated  int      `json:"updated"`
	Added    int      `json:"added"`
	Failed   int      `json:"failed"`
	Skipped  int      `json:"skipped"`
	Warnings []string `json:"warnings"`
	Message  string   `json:"message"`
}

var errCookieCloudSiteNotInCatalog = errors.New("site_not_in_catalog")

type cookieCloudPlan struct {
	domain    string
	cookie    string
	existing  SiteConfig
	candidate SiteConfig
	add       bool
	testedKey string
	warning   string
}

func (a *App) syncCookieCloud(ctx context.Context, report func(index, total int, domain string)) (cookieCloudSyncOutcome, error) {
	var out cookieCloudSyncOutcome
	config := a.Settings()
	if !cookieCloudConfigured(config) {
		return out, errors.New("CookieCloud参数不正确")
	}
	if report != nil {
		report(0, 0, "")
	}
	cookies, err := cookiecloud.Download(ctx, cookiecloud.Config{
		Host:        config.CookieCloudHost,
		Key:         config.CookieCloudKey,
		Password:    config.CookieCloudPassword,
		EnableLocal: config.CookieCloudEnableLocal,
		DataDir:     a.Dir,
	})
	if err != nil {
		return out, err
	}
	domains := make([]string, 0, len(cookies))
	for domain := range cookies {
		domains = append(domains, domain)
	}
	sort.Strings(domains)
	total := len(domains)
	if total == 0 {
		return out, errors.New("未获取到可同步的站点Cookie")
	}

	plans := make([]cookieCloudPlan, 0, total)
	unknown := 0
	for index, domain := range domains {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if report != nil {
			report(index, total, domain)
		}
		cookie := cookies[domain]
		if strings.TrimSpace(cookie) == "" {
			continue
		}
		if existing, ok := cookieCloudFindSite(config.Sites, domain); ok {
			if !existing.Enabled {
				plans = append(plans, cookieCloudPlan{
					domain:    domain,
					cookie:    cookie,
					existing:  existing,
					testedKey: a.managedSiteKey(existing),
					warning:   fmt.Sprintf("%s 已停用，已更新 Cookie 并保持停用", domain),
				})
				continue
			}
			// A reachable site keeps its known-good cookie, matching the
			// original order. Only a failed test replaces the cookie.
			if err := a.probeCookieCloudSite(ctx, existing, existing.Public); err == nil {
				continue
			}
			plans = append(plans, cookieCloudPlan{
				domain:    domain,
				cookie:    cookie,
				existing:  existing,
				testedKey: a.managedSiteKey(existing),
			})
			continue
		}

		if cookiecloud.Blacklisted(config.CookieCloudBlacklist, domain) {
			out.Skipped++
			out.Warnings = append(out.Warnings, domain+" 在黑名单中，未新增")
			continue
		}
		candidate, apiOnly, err := cookieCloudCandidate(domain, cookie)
		if err != nil {
			out.Skipped++
			if errors.Is(err, errCookieCloudSiteNotInCatalog) {
				unknown++
			} else {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s 未新增：%s", domain, err.Error()))
			}
			continue
		}
		if apiOnly {
			out.Skipped++
			out.Warnings = append(out.Warnings, domain+" 需要 API Key，CookieCloud 未提供，未新增")
			continue
		}
		if err := a.probeCookieCloudSite(ctx, candidate, false); err != nil {
			out.Failed++
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s 验证未通过（%s），未新增", domain, cookieCloudProbeText(err)))
			continue
		}
		plans = append(plans, cookieCloudPlan{domain: domain, cookie: cookie, candidate: candidate, add: true})
	}

	if unknown > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d 个域名没有受支持的站点适配，已跳过", unknown))
	}
	if len(plans) == 0 {
		out.Message = cookieCloudSyncMessage(0, 0, out.Failed)
		return out, nil
	}

	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	current := a.Settings()
	current.Sites = append([]SiteConfig(nil), current.Sites...)
	appliedWarnings := make([]string, 0)
	changed := make([]string, 0)
	updated, added := 0, 0
	for _, plan := range plans {
		if plan.add {
			if _, exists := cookieCloudFindSite(current.Sites, plan.domain); exists {
				appliedWarnings = append(appliedWarnings, plan.domain+" 已在同步期间存在，未重复新增")
				continue
			}
			if len(current.Sites) >= 128 {
				appliedWarnings = append(appliedWarnings, plan.domain+" 未新增：已达到 128 个站点的配置上限")
				continue
			}
			current.Sites = append(current.Sites, plan.candidate)
			added++
			changed = append(changed, plan.domain)
			continue
		}
		index := -1
		for i := range current.Sites {
			if current.Sites[i].ID == plan.existing.ID {
				index = i
				break
			}
		}
		if index < 0 {
			appliedWarnings = append(appliedWarnings, plan.domain+" 已在同步期间删除，未更新")
			continue
		}
		if plan.testedKey != "" && a.managedSiteKey(current.Sites[index]) != plan.testedKey {
			appliedWarnings = append(appliedWarnings, plan.domain+" 的配置已在同步期间修改，未覆盖 Cookie")
			continue
		}
		current.Sites[index].Cookie = plan.cookie
		updated++
		changed = append(changed, plan.domain)
		if plan.warning != "" {
			appliedWarnings = append(appliedWarnings, plan.warning)
		}
	}
	if updated+added == 0 {
		out.Message = cookieCloudSyncMessage(0, 0, out.Failed)
		out.Warnings = append(out.Warnings, appliedWarnings...)
		return out, nil
	}
	if err := a.saveSettings(ctx, current); err != nil {
		return out, err
	}
	for _, domain := range changed {
		// SiteChain.sync_cookies publishes only the domain for CookieCloud
		// updates, including sites the synchronizer just created.
		a.emitStandardBusinessEvent(ctx, "site.updated", map[string]any{"domain": domain})
	}
	out.Updated, out.Added = updated, added
	out.Warnings = append(out.Warnings, appliedWarnings...)
	out.Message = cookieCloudSyncMessage(updated, added, out.Failed)
	a.log("INFO", "site", "cookiecloud_sync", fmt.Sprintf("CookieCloud站点同步完成：%s", out.Message), "", "")
	return out, nil
}

func cookieCloudSyncMessage(updated, added, failed int) string {
	message := fmt.Sprintf("更新了%d个站点，新增了%d个站点", updated, added)
	if failed > 0 {
		message += fmt.Sprintf("，%d个站点添加失败，下次同步时将重试，也可以手动添加", failed)
	}
	return message
}

func cookieCloudFindSite(sitesList []SiteConfig, domain string) (SiteConfig, bool) {
	want := cookiecloud.NormalizeDomain(domain)
	if want == "" {
		return SiteConfig{}, false
	}
	for _, site := range sitesList {
		if cookiecloud.NormalizeDomain(site.Domain) == want || cookiecloud.NormalizeDomain(site.BaseURL) == want {
			return site, true
		}
	}
	return SiteConfig{}, false
}

func cookieCloudCandidate(domain, cookie string) (SiteConfig, bool, error) {
	_, registered, ok := sourceindexer.ResolveHost(domain)
	if !ok || registered == "" {
		return SiteConfig{}, false, errCookieCloudSiteNotInCatalog
	}
	host := sourceindexer.PreferredHost(registered)
	if host == "" {
		host = registered
	}
	kind, canonical, actualDomain, err := siteImportOrigin("https://" + host)
	if err != nil {
		return SiteConfig{}, false, err
	}
	if kind == "mteam" || kind == "rousi" {
		return SiteConfig{}, true, nil
	}
	name := siteImportName(kind)
	if name == "" || kind == "nexusphp" {
		name = registered
	}
	site := SiteConfig{
		Config: sites.Config{
			ID:      id("site"),
			Kind:    kind,
			Name:    name,
			BaseURL: canonical,
			Cookie:  cookie,
			Timeout: 15,
		},
		SiteOptions: SiteOptions{Domain: actualDomain},
		Enabled:     true,
	}
	if err := normalizeManagedSite(&site); err != nil {
		return SiteConfig{}, false, err
	}
	return site, false, nil
}

func (a *App) probeCookieCloudSite(ctx context.Context, site SiteConfig, public bool) error {
	if a.cookieCloudProbe != nil {
		return a.cookieCloudProbe(ctx, site, public)
	}
	config := site.Config
	config.MessageToken = site.Token
	client, err := sites.New(config)
	if err != nil {
		return err
	}
	if site.Proxy {
		proxy, proxyErr := resolveProxyConfig(a.Settings().ProxyHost)
		if proxyErr != nil {
			return proxyErr
		}
		client, err = sites.NewWithProxy(config, proxy)
		if err != nil {
			return err
		}
	}
	defer client.CloseIdleConnections()
	probeCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	return client.Probe(probeCtx, public)
}

func cookieCloudProbeText(err error) string {
	switch err.Error() {
	case "site_login_challenge":
		return "站点要求浏览器验证"
	case "site_authentication_failed":
		return "Cookie已失效"
	case "site_authentication_or_template_changed":
		return "未检测到登录状态"
	case "site_transport_error":
		return "无法连接站点"
	case "site_timeout":
		return "连接站点超时"
	case "site_http_error":
		return "站点返回 HTTP 错误"
	case "site_body_limit":
		return "站点响应过大"
	case "site_public_https_origin_required":
		return "站点必须使用公网 HTTPS 地址"
	case "site_redirect_blocked":
		return "站点跳转到了其他地址"
	}
	return err.Error()
}

// runCookieCloudSync executes the queued synchronizer job. Manual runs add the
// same transient system messages as SiteChain.sync_cookies.
func (a *App) runCookieCloudSync(ctx context.Context, job Job) error {
	var payload struct {
		Manual bool `json:"manual"`
	}
	_ = json.Unmarshal(job.Payload, &payload)
	a.event(ctx, job, "INFO", "site_cookiecloud", "download", "开始下载 CookieCloud 数据 ...")
	outcome, err := a.syncCookieCloud(ctx, func(index, total int, domain string) {
		if total > 0 && index >= 0 {
			a.event(ctx, job, "INFO", "site_cookiecloud", "progress", fmt.Sprintf("正在同步 CookieCloud 站点（%d/%d）%s ...", index+1, total, domain))
		}
	})
	if err != nil {
		if payload.Manual {
			title := "CookieCloud同步失败"
			a.systemMessages.put("system", &title, a.clean(err.Error()), nil, time.Now())
		}
		return bad("COOKIECLOUD_SYNC_FAILED", err.Error())
	}
	a.event(ctx, job, "INFO", "site_cookiecloud", "result", outcome.Message)
	for _, warning := range outcome.Warnings {
		a.event(ctx, job, "WARN", "site_cookiecloud", "skipped", warning)
	}
	if payload.Manual {
		title := "CookieCloud同步成功"
		a.systemMessages.put("system", &title, outcome.Message, nil, time.Now())
	}
	return nil
}

func (a *App) enqueueCookieCloudSyncTx(ctx context.Context, tx *sql.Tx, manual bool) (Job, bool, error) {
	job, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE kind='site_cookiecloud_sync' AND state IN ('queued','running') ORDER BY created_at LIMIT 1`))
	if err == nil {
		return job, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return job, false, err
	}
	job, err = a.enqueueTx(ctx, tx, "site_cookiecloud_sync", map[string]any{"id": "site_cookiecloud_sync", "manual": manual}, "")
	return job, false, err
}

// startCookieCloudSync is the manual API entry point. Running the existing job
// is idempotent so a second click attaches to the in-flight sync instead of
// creating a duplicate CookieCloud download.
func (a *App) startCookieCloudSync(ctx context.Context) (any, error) {
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	job, already, err := a.enqueueCookieCloudSyncTx(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if !already {
		a.wakeQueuedJob(job.Kind)
	}
	return map[string]any{"job_id": job.ID, "state": job.State, "already_running": already}, nil
}

// scheduleCookieCloudSync registers the periodic sync only when credentials
// exist. Like the original interval job, the first run is one interval after
// the setting is first seen, while a manual run remains available immediately.
func (a *App) scheduleCookieCloudSync(ctx context.Context, at time.Time) error {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	config := a.Settings()
	interval := cookieCloudInterval(config)
	if interval <= 0 || !cookieCloudConfigured(config) {
		return nil
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	var clock struct {
		Interval int       `json:"interval"`
		Next     time.Time `json:"next"`
	}
	err = tx.QueryRowContext(ctx, `SELECT payload FROM scheduler_state WHERE id='main'`).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && json.Unmarshal(raw, &clock) != nil {
		return bad("COOKIECLOUD_CLOCK_CORRUPT", "CookieCloud同步时间无法读取")
	}
	previous := clock
	step := time.Duration(interval) * time.Minute
	if clock.Interval != interval || clock.Next.IsZero() {
		clock.Interval, clock.Next = interval, at.Add(step)
	} else if !clock.Next.After(at) {
		if _, _, err = a.enqueueCookieCloudSyncTx(ctx, tx, false); err != nil {
			return err
		}
		for !clock.Next.After(at) {
			clock.Next = clock.Next.Add(step)
		}
	} else {
		return tx.Commit()
	}
	if clock == previous {
		return tx.Commit()
	}
	if err = txPut(ctx, tx, "cookiecloud_clock", "main", clock); err != nil {
		return err
	}
	return tx.Commit()
}
