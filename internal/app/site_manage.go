package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"light-media/internal/download"
	"light-media/internal/sites"
)

type managedConnection struct {
	Status     string `json:"status"`
	CheckedAt  string `json:"checked_at"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}
type siteSnapshot struct {
	SourceStoredTime *string               `json:"source_updated_time,omitempty"`
	SiteID           string                `json:"site_id"`
	Name             string                `json:"name,omitempty"`
	Domain           string                `json:"domain,omitempty"`
	Day              string                `json:"updated_day,omitempty"`
	ConfigKey        string                `json:"config_key,omitempty"`
	Connection       managedConnection     `json:"connection"`
	Stats            *sites.UserStats      `json:"stats"`
	SourceData       *sites.SourceUserData `json:"source_data,omitempty"`
	SourceOutcome    string                `json:"source_outcome,omitempty"`
}
type SiteTemplate struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	BaseURL  string `json:"base_url"`
	Homepage string `json:"homepage"`
}

var nativeSiteTemplates = []SiteTemplate{
	{"mteam", "馒头", "https://api.m-team.cc", "https://kp.m-team.cc"},
	{"hhanclub", "憨憨", "https://hhanclub.net", "https://hhanclub.net"},
	{"ubits", "UBits", "https://ubits.club", "https://ubits.club"},
	{"jiayuan", "家园", "https://hdhome.org", "https://hdhome.org"},
	{"1ptba", "1PTBA", "https://1ptba.com", "https://1ptba.com"},
	{"nexusphp", "NexusPHP", "", ""},
	{"rousi", "肉丝", "https://rousi.pro", "https://rousi.pro"},
}

func (a *App) managedConnectionKey(namespace string, fields ...string) string {
	// These values only invalidate read-only connection/statistics caches.
	// A keyed digest avoids placing an offline password verifier in the public
	// records table. It is deliberately separate from intent destination IDs.
	mac := hmac.New(sha256.New, a.Store.key)
	_, _ = mac.Write([]byte("light-media/connection-cache/v1/" + namespace))
	for _, field := range fields {
		_, _ = mac.Write([]byte{0})
		_, _ = mac.Write([]byte(field))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *App) managedSiteKey(s SiteConfig) string {
	return a.managedConnectionKey("site", s.Kind, s.BaseURL, s.Cookie, s.APIKey, s.UserAgent, s.Token)
}

func normalizeManagedSite(s *SiteConfig) error {
	s.Name = strings.TrimSpace(s.Name)
	s.BaseURL = strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	u, e := url.Parse(s.BaseURL)
	if e != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return bad("INVALID_SITE", "站点地址无效")
	}
	host := strings.ToLower(u.Hostname())
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		// Existing protocol fixtures use explicit legacy adapters on loopback.
		if s.Kind != "mteam" && s.Kind != "hhanclub" && s.Kind != "ubits" && s.Kind != "jiayuan" && s.Kind != "1ptba" && s.Kind != "rousi" {
			return bad("INVALID_SITE_URL", "站点地址须为公网域名的 HTTPS 根地址")
		}
	} else {
		kind, origin, domain, err := siteImportOrigin(s.BaseURL)
		if err != nil {
			return err
		}
		s.Kind, s.BaseURL = kind, origin
		configuredDomain := strings.ToLower(strings.TrimSpace(s.Domain))
		if configuredDomain == "" || (configuredDomain != domain && configuredDomain != host && !(kind == "nexusphp" && strings.HasSuffix(host, "."+configuredDomain))) {
			s.Domain = domain
		}
	}
	if s.Name == "" {
		s.Name = siteImportName(s.Kind)
		if s.Kind == "nexusphp" || s.Name == "" {
			s.Name = host
		}
	}
	if len([]rune(s.Name)) > 64 || invalidSiteImportText(s.Name, 256) {
		return bad("INVALID_SITE_NAME", "站点名称最长64字且不能包含控制字符")
	}
	if invalidSiteImportText(s.Cookie, 64<<10) || invalidSiteImportText(s.APIKey, 8192) || invalidSiteImportText(s.Token, 8192) || invalidSiteImportText(s.UserAgent, 8192) || invalidSiteImportText(s.RSS, 64<<10) {
		return bad("INVALID_SITE_CREDENTIAL", "站点登录信息格式无效或过长")
	}
	if s.Priority < 0 || s.Priority > 10000 || s.LimitInterval < 0 || s.LimitInterval > 86400 || s.LimitCount < 0 || s.LimitCount > 10000 || s.LimitSeconds < 0 || s.LimitSeconds > 86400 || s.Timeout < 0 || s.Timeout > 120 {
		return bad("INVALID_SITE_OPTIONS", "站点优先级、超时或访问频率超出支持范围")
	}
	if e = validateManagedSiteConfig(s.Config); e != nil {
		return bad("INVALID_SITE", e.Error())
	}
	return nil
}

func validateManagedSiteConfig(config sites.Config) error {
	// Saving a connection is separate from authenticating it. Placeholders are
	// used only for structural validation and are never stored or requested.
	if config.Cookie == "" {
		config.Cookie = "configuration-validation-only"
	}
	if config.APIKey == "" {
		config.APIKey = "configuration-validation-only"
	}
	_, err := sites.New(config)
	return err
}

func (a *App) managedSites(ctx context.Context) (any, error) {
	settings := a.settingsSnapshot()
	c := *settings
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	version, err := siteDisplayVersion(ctx, tx)
	if err != nil {
		return nil, err
	}
	if cached := a.managedSitesCache.Load(); cached != nil && cached.settings == settings && cached.version == version {
		return cached.data, nil
	}
	c.Sites = slices.Clone(c.Sites)
	sort.SliceStable(c.Sites, func(i, j int) bool { return c.Sites[i].Priority < c.Sites[j].Priority })
	view, err := a.readSiteAccountViewTx(ctx, tx, c.Sites, siteAccountViewScope{latestOnly: true})
	if err != nil {
		return nil, err
	}
	icons := map[string]bool{}
	iconRows, err := tx.QueryContext(ctx, "SELECT uid FROM siteicon WHERE record_kind='site_icon'")
	if err != nil {
		return nil, err
	}
	for iconRows.Next() {
		var id string
		if err = iconRows.Scan(&id); err != nil {
			iconRows.Close()
			return nil, err
		}
		icons[id] = true
	}
	err = iconRows.Err()
	iconRows.Close()
	if err != nil {
		return nil, err
	}
	rows := []map[string]any{}
	for _, s := range c.Sites {
		key := a.managedSiteKey(s)
		var latest siteSnapshot
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT payload FROM site_state WHERE id=?`, s.ID).Scan(&raw)
		if err == nil {
			if err = a.Store.openSiteAccountSnapshot("site_connection", s.ID, raw, &latest); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if latest.ConfigKey != key {
			latest = siteSnapshot{}
		}
		var stats any
		if current := view.latest(s.ID); len(current) > 0 {
			last, err := a.managedSiteAccountTx(ctx, tx, view, current[0])
			if err != nil {
				return nil, err
			}
			stats = last.Stats
		}
		configured := siteCredentialConfigured(s)
		credentials := siteSecretState(s)
		rows = append(rows, map[string]any{"config": s, "has_cached_icon": icons[s.ID], "credential_configured": configured, "credential_state": credentials, "connection": latest.Connection, "stats": stats, "stale": stats != nil && latest.Connection.Status != "ok"})
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	result := map[string]any{"sites": rows, "supported": nativeSiteTemplates, "capabilities": map[string]bool{"rss": false, "token": true, "proxy": false, "render": false, "downloader": false, "filter": false, "limit": true, "timeout": true, "user_agent": true}}
	if encoded, e := json.Marshal(result); e == nil && len(encoded) <= 512<<10 {
		a.managedSitesCache.Store(&managedSiteDisplay{version: version, settings: settings, data: result})
	}
	return result, nil
}

func (a *App) saveManagedSite(ctx context.Context, in SiteConfig) (any, error) {
	return a.saveManagedSiteWithResponse(ctx, in, false)
}

func (a *App) saveManagedSiteWithResponse(ctx context.Context, in SiteConfig, configurationOnly bool) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sourceInput := in
	if err := lockSettingsContext(ctx, &a.settingsMu); err != nil {
		return nil, err
	}
	defer a.settingsMu.Unlock()
	c := a.Settings()
	// Settings() shares the cached site slice; detach before staging an edit so
	// a failed save cannot leave the runtime snapshot changed.
	c.Sites = slices.Clone(c.Sites)
	if in.ID == "" {
		in.ID = id("site")
	}
	if e := normalizeManagedSite(&in); e != nil {
		return nil, e
	}
	found := -1
	for i, old := range c.Sites {
		oldOrigin := strings.TrimRight(old.BaseURL, "/")
		if _, canonical, _, err := siteImportOrigin(old.BaseURL); err == nil {
			oldOrigin = canonical
		}
		if old.ID != in.ID && in.BaseURL == oldOrigin {
			return nil, bad("DUPLICATE_SITE", "该站点地址已存在，请编辑已有站点")
		}
		if old.ID == in.ID {
			found = i
			// Adapter selection follows the URL, including legacy configurations.
			// Preserve redacted fields only when that normalized origin is equal.
			if in.BaseURL == oldOrigin {
				preserveSiteSecrets(&in, old)
			}
		}
	}
	if e := normalizeManagedSite(&in); e != nil {
		return nil, e
	}
	if found < 0 {
		c.Sites = append(c.Sites, in)
	} else {
		c.Sites[found] = in
	}
	sourceInput.ID = in.ID
	ctx = context.WithValue(ctx, nativeSourceSiteEditKey{}, &sourceInput)
	if e := a.saveManagedSiteSettings(ctx, c); e != nil {
		return nil, e
	}
	a.emitStandardSiteUpdated(ctx, in, found < 0)
	if configurationOnly {
		return a.managedSiteConfiguration(c), nil
	}
	return a.managedSites(ctx)
}

type sitePriority struct {
	ID       string `json:"id"`
	Priority int    `json:"pri"`
}

func (a *App) saveSitePriorities(ctx context.Context, priorities []sitePriority) (any, error) {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	config := a.Settings()
	// Validate and stage on a detached slice; Settings() shares its cache.
	config.Sites = slices.Clone(config.Sites)
	seen := map[string]bool{}
	for _, entry := range priorities {
		if entry.Priority < 0 || entry.Priority > 10000 || seen[entry.ID] {
			return nil, bad("INVALID_SITE_PRIORITY", "站点排序值无效或站点重复")
		}
		seen[entry.ID] = true
		found := false
		for i := range config.Sites {
			if config.Sites[i].ID == entry.ID {
				config.Sites[i].Priority = entry.Priority
				found = true
				break
			}
		}
		if !found {
			return nil, &APIError{"SITE_NOT_FOUND", "排序站点不存在，请刷新后重试", 404}
		}
	}
	if err := a.saveSettings(ctx, config); err != nil {
		return nil, err
	}
	return a.managedSites(ctx)
}

func (a *App) deleteManagedSite(ctx context.Context, key string) (any, error) {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	c := a.Settings()
	found := false
	out := make([]SiteConfig, 0, len(c.Sites))
	for _, s := range c.Sites {
		if s.ID == key {
			found = true
		} else {
			out = append(out, s)
		}
	}
	if !found {
		return nil, &APIError{"SITE_NOT_FOUND", "站点不存在", 404}
	}
	c.Sites = out
	if e := a.saveSettings(ctx, c); e != nil {
		return nil, e
	}
	return a.managedSites(ctx)
}

func (a *App) refreshManagedSite(ctx context.Context, key string) (any, error) {
	ctx = allowDisabledSiteRequests(ctx)
	if _, err := a.collectManagedSite(ctx, key, "", nil); err != nil {
		return nil, err
	}
	return a.managedSites(ctx)
}

// Site HTTP requests happen outside settings/plugin locks. The observation,
// daily history and outbox fact publish together after checking the current
// connection and optional owning job. A failed response never replaces an
// existing day; its first failure can create that day's error observation.
type siteCollectionHooks struct {
	SourceDomain          *string          // source SiteChain domain derived by the host from its selected indexer
	SourceResult          *json.RawMessage // current DTO before storage-only normalization; source resources only
	OrdinaryEvent         bool
	Origin                siteCollectionOrigin
	ExpectedMessagePolicy *siteMessagePolicy
	Auto                  bool
	RequestGuard          func(context.Context) error
	Guard                 func(*sql.Tx) error
	Commit                func(*sql.Tx, siteSnapshot) error
}

func (a *App) collectManagedSiteObserved(ctx context.Context, key, eventKey string, hooks *siteCollectionHooks) (siteSnapshot, error) {
	s, e := a.siteForRequest(ctx, key)
	if e != nil {
		return siteSnapshot{}, e
	}
	snapshot := siteSnapshot{SiteID: key, Name: s.Name, Domain: siteStatisticDomain(s), ConfigKey: a.managedSiteKey(s)}
	if hooks != nil && hooks.SourceDomain != nil {
		snapshot.Domain = *hooks.SourceDomain
	}
	if hooks != nil {
		snapshot.SourceOutcome = "none"
	}
	var observed sites.UserStats
	var nativeSourceData *sites.SourceUserData
	readPolicy := func(ctx context.Context) (siteMessagePolicy, error) {
		if hooks == nil {
			return siteMessagePolicy{enabled: siteMessagesEnabled(a.Settings())}, nil
		}
		return a.siteCollectionMessagePolicy(ctx, key)
	}
	messageOption, policyErr := readPolicy(ctx)
	if policyErr != nil {
		return siteSnapshot{}, policyErr
	}
	if hooks != nil && hooks.ExpectedMessagePolicy != nil && *hooks.ExpectedMessagePolicy != messageOption {
		return siteSnapshot{}, siteCollectionError()
	}
	// The existing site-card endpoint is a connection test. Only real refresh
	// jobs and the plugin refresh API may read/mark messages, as in MoviePilot.
	readMessages := messageOption.enabled && hooks != nil
	var probeElapsed int64
	collectNative := func() (sites.UserStats, *sites.SourceUserData, error) {
		var nativeStats sites.UserStats
		var nativeData *sites.SourceUserData
		ordinaryCooldown := hooks == nil || hooks.SourceResult == nil
		nativeErr := a.withSiteCooldown(ctx, s, hooks != nil && hooks.Auto, ordinaryCooldown, func(client *sites.Client) error {
			client.AddRequestGuard(func(requestCtx context.Context) error {
				currentPolicy, policyErr := readPolicy(requestCtx)
				if policyErr != nil {
					return policyErr
				}
				if messageOption != currentPolicy {
					return bad("SITE_MESSAGE_SETTINGS_CHANGED", "站点消息设置已变化，请重新刷新")
				}
				if hooks != nil && hooks.RequestGuard != nil {
					return hooks.RequestGuard(requestCtx)
				}
				return nil
			})
			var err error
			probeStarted := time.Now()
			if hooks != nil {
				snapshot.SourceOutcome = "none"
				nativeStats, nativeData, err = client.SourceUserStats(ctx, sites.UserStatsOptions{ReadMessages: readMessages, Location: shanghai()})
			} else {
				nativeStats, err = client.UserStatsWithOptions(ctx, sites.UserStatsOptions{ReadMessages: readMessages})
			}
			probeElapsed = time.Since(probeStarted).Milliseconds()
			return err
		})
		if hooks != nil && hooks.OrdinaryEvent && nativeData == nil {
			a.reportOriginalSiteModuleFailure(ctx, nativeErr)
		}
		nativeSourceData = nativeData
		return nativeStats, nativeData, nativeErr
	}
	// The card's latency is the account request itself, matching MoviePilot's
	// SiteChain.test. Site lock waits, cooldown checks, parsing, message marking
	// and persistence are deliberately excluded so "slow" means the tracker
	// answered slowly.
	// A site whose index page carries no NexusPHP session marker (UBits serves
	// its signed-in users a modern page without a logout/menu anchor) makes the
	// installed source parser report "未检测到已登陆" even though the cookie is
	// valid. The native collector reads the account panel directly; when it can
	// still identify the account, keep its observation instead of storing a
	// failed one. A genuinely expired cookie fails both paths, so no false
	// success is introduced.
	var fallbackResult json.RawMessage
	if hooks != nil {
		observed, snapshot.SourceData, e = a.originalSiteUserData(ctx, s, collectNative)
		if snapshot.SourceData != nil {
			snapshot.SourceOutcome = "data"
		}
		if sourceUserDataAuthenticationFailure(snapshot.SourceData, e) {
			if stats, elapsed, fallbackErr := a.nativeStatsAfterSourceAuthFailure(ctx, s, readMessages, hooks.Auto); fallbackErr == nil && nativeStatsHasAccount(stats) {
				observed, snapshot.SourceData = stats, nil
				// This is a successful native observation, not the source
				// module's swallowed-exception marker.
				snapshot.SourceOutcome = ""
				e = nil
				probeElapsed = elapsed
				fallbackResult, _ = json.Marshal(sourceUserDataFromStats(s, stats))
				a.logStructured("INFO", "site", "userdata_native_fallback", "读取站点账户数据", logTargetName(s.Name), logResultSuccess, "原版登录判定失败，已使用内置解析读取账户数据", "", "")
			}
		}
	} else {
		observed, snapshot.SourceData, e = collectNative()
	}
	if hooks != nil && hooks.SourceResult != nil && sites.SourceUserRequestRejected(e) {
		return siteSnapshot{}, e
	}
	var moduleFailure *APIError
	if errors.As(e, &moduleFailure) && moduleFailure.Code == "PLUGIN_MODULE_RESULT_INVALID" {
		return siteSnapshot{}, e
	}
	if err := ctx.Err(); err != nil {
		return siteSnapshot{}, err
	}
	// A host request guard's definite rejection remains terminal even if the
	// grant is restored before the final transaction guard. Do not turn it into
	// a connection failure/no-data success. Unmarked provider errors keep their
	// existing treatment and cannot claim this local authority evidence.
	if hooks != nil && siteMessageAdmissionFailureCode(e) != "" {
		return siteSnapshot{}, e
	}
	snapshot.Connection = managedConnection{Status: "ok", CheckedAt: now(), DurationMS: probeElapsed}
	if e != nil {
		snapshot.Connection.Status = "failed"
		snapshot.Connection.Error = a.clean(e.Error())
	}
	if e == nil || snapshot.SourceData != nil {
		snapshot.Stats = &observed
	}
	snapshot.Day = time.Now().In(shanghai()).Format("2006-01-02")
	if hooks != nil && hooks.SourceResult != nil {
		snapshot.Day, snapshot.SourceStoredTime = sourceSiteStorageClock(time.Now())
	}
	if hooks != nil && hooks.SourceResult != nil {
		current, err := json.Marshal(snapshot.SourceData)
		if snapshot.SourceData != nil && snapshot.SourceData == nativeSourceData {
			current, err = sites.MarshalNativeSourceUserData(snapshot.SourceData)
		}
		if fallbackResult != nil {
			current, err = fallbackResult, nil
		}
		if err != nil {
			return siteSnapshot{}, err
		}
		*hooks.SourceResult = current
	}
	if snapshot.SourceData != nil {
		snapshot.SourceData.Domain, snapshot.SourceData.Day = snapshot.Domain, snapshot.Day
	}
	if hooks != nil && hooks.SourceResult != nil && hooks.RequestGuard != nil {
		if err := hooks.RequestGuard(ctx); err != nil {
			return siteSnapshot{}, err
		}
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	a.pluginMu.Lock()
	defer a.pluginMu.Unlock()
	current, err := a.siteForRequest(ctx, key)
	currentPolicy, policyErr := readPolicy(ctx)
	if policyErr != nil {
		return siteSnapshot{}, policyErr
	}
	if err != nil || a.managedSiteKey(current) != snapshot.ConfigKey || messageOption != currentPolicy {
		changed := bad("SITE_CHANGED", "站点设置已变化，请重新刷新")
		if hooks != nil {
			return siteSnapshot{}, siteMessageDefiniteGuardError(changed)
		}
		return siteSnapshot{}, changed
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return siteSnapshot{}, err
	}
	defer tx.Rollback()
	if hooks != nil && hooks.Guard != nil {
		if err = hooks.Guard(tx); err != nil {
			return siteSnapshot{}, err
		}
	}
	if err = a.recordSiteAccountObservationTxMode(ctx, tx, current, snapshot, hooks != nil && hooks.SourceResult != nil); err != nil {
		return siteSnapshot{}, err
	}
	newStandardRefresh := false
	// This is a collected-data fact. MoviePilot emits it even when the DTO
	// carries err_msg; connection health is reported separately above.
	if snapshot.SourceData != nil || (e == nil && (hooks == nil || nativeStatsHasAccount(observed))) {
		if eventKey == "" {
			eventKey = id("site_refresh_")
		}
		newStandardRefresh, err = standardBusinessFactIsNewTx(ctx, tx, domainEventID("site.refreshed", eventKey))
		if err != nil {
			return siteSnapshot{}, err
		}
		if err = recordDomainEventTx(ctx, tx, DomainEvent{EventID: domainEventID("site.refreshed", eventKey), Type: "site.refreshed", SiteID: key}); err != nil {
			return siteSnapshot{}, err
		}
	}
	if hooks != nil && hooks.Commit != nil {
		if err = hooks.Commit(tx, snapshot); err != nil {
			return siteSnapshot{}, err
		}
	}
	var finishSystemError func(bool)
	if hooks != nil && !hooks.OrdinaryEvent {
		finishSystemError, err = a.stageSiteSystemErrorTx(ctx, tx, hooks.Origin, key, e)
		if err != nil {
			return siteSnapshot{}, err
		}
		if finishSystemError != nil {
			defer func() { finishSystemError(false) }()
		}
	}
	if err = tx.Commit(); err != nil {
		return siteSnapshot{}, err
	}
	if finishSystemError != nil {
		finishSystemError(true)
	}
	if newStandardRefresh {
		a.emitStandardSiteRefreshed(ctx, key)
	}
	level, result, detail := "INFO", logResultSuccess, ""
	if snapshot.Connection.Status == "failed" {
		level, result, detail = "WARN", logResultFailed, snapshot.Connection.Error
	} else if snapshot.Connection.Status != "" && snapshot.Connection.Status != "ok" {
		result = snapshot.Connection.Status
	}
	a.logStructuredExtra(level, "site", "userdata_refreshed", "刷新站点用户数据", logTargetName(s.Name), result, detail, "", "", map[string]any{"duration_ms": snapshot.Connection.DurationMS})
	return snapshot, nil
}

type managedSiteHistoryDisplay struct {
	version int64
	key     string
	items   []managedSiteAccount
}

func (a *App) managedSiteHistory(ctx context.Context, key string) (any, error) {
	var s SiteConfig
	for _, configured := range a.Settings().Sites {
		if configured.ID == key {
			s = configured
			break
		}
	}
	if s.ID == "" {
		return nil, &APIError{"SITE_NOT_FOUND", "站点不存在", 404}
	}
	settings := a.settingsSnapshot()
	siteKey := settings.siteAccountKeys[s.ID]
	if siteKey == "" {
		siteKey = tokenHash(string(mustCleanSeedJSON(s)))
	}
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	version, err := siteDisplayVersion(ctx, tx)
	if err != nil {
		return nil, err
	}
	if cached := a.managedSiteHistoryCache.Load(); cached != nil && cached.version == version && cached.key == siteKey {
		return map[string]any{"site_id": key, "items": append([]managedSiteAccount(nil), cached.items...)}, tx.Commit()
	}
	view, err := a.siteAccountViewTx(ctx, tx, []SiteConfig{s})
	if err != nil {
		return nil, err
	}
	selected := []accountObservation{}
	for _, o := range view.Rows {
		if o.SiteID == key {
			selected = append(selected, o)
		}
	}
	sort.SliceStable(selected, func(i, j int) bool {
		if selected[i].Header.Day != selected[j].Header.Day {
			return selected[i].Header.Day > selected[j].Header.Day
		}
		return accountObservationLess(selected[i], selected[j], view.Rank)
	})
	items := []managedSiteAccount{}
	for _, o := range selected {
		item, err := a.managedSiteAccountTx(ctx, tx, view, o)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	// Site history is opened repeatedly from the site dialog. Cache the
	// decrypted series bounded by count; site/stat writes invalidate it through
	// siteDisplayVersion and the site configuration key.
	if len(items) <= 2000 {
		a.managedSiteHistoryCache.Store(&managedSiteHistoryDisplay{version: version, key: siteKey, items: items})
	}
	return map[string]any{"site_id": key, "items": items}, tx.Commit()
}

type ManagedDownloaderRequest struct {
	DownloaderConfig
	Default bool `json:"default"`
}

type managedDownloaderConnection struct {
	managedConnection
	ConfigKey string `json:"config_key"`
}

func (a *App) managedDownloaderKey(d DownloaderConfig) string {
	if d.APIKey != "" {
		return a.managedConnectionKey("downloader", d.Kind, d.BaseURL, d.Username, d.Password, "api_key", d.APIKey)
	}
	return a.managedConnectionKey("downloader", d.Kind, d.BaseURL, d.Username, d.Password)
}

func (a *App) managedDownloaders(ctx context.Context) (any, error) {
	c := a.Settings()
	rows := []map[string]any{}
	for _, d := range c.Downloaders {
		var observed managedDownloaderConnection
		_ = a.Store.Get(ctx, "downloader_connection", d.ID, &observed)
		if observed.ConfigKey != a.managedDownloaderKey(d) {
			observed = managedDownloaderConnection{}
		}
		configured := d.Password != "" || d.APIKey != ""
		credentials := map[string]bool{"password": d.Password != "", "api_key": d.APIKey != ""}
		if !downloaderEnabled(d) {
			observed.Status = "disabled"
			observed.Error = ""
		}
		rows = append(rows, map[string]any{"config": map[string]any{"id": d.ID, "name": d.Name, "kind": d.Kind, "base_url": d.BaseURL, "username": d.Username, "password": d.Password, "api_key": d.APIKey, "enabled": downloaderEnabled(d), "auto_category": d.AutoCategory, "sequential": d.Sequential, "first_last_piece": d.FirstLast, "force_resume": d.ForceResume}, "credential_configured": configured, "credential_state": credentials, "default": d.ID == c.DefaultDownloader, "connection": observed.managedConnection})
	}
	return map[string]any{"downloaders": rows, "default_downloader": c.DefaultDownloader}, nil
}

func (a *App) saveManagedDownloader(ctx context.Context, in ManagedDownloaderRequest) (any, error) {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	c := a.Settings()
	// Settings() shares the cached downloader slice; detach before staging.
	c.Downloaders = slices.Clone(c.Downloaders)
	in.SharedPaths = true
	if in.ID == "" {
		in.ID = id("downloader")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > 64 {
		return nil, bad("INVALID_DOWNLOADER_NAME", "下载器名称不能为空且最长64字")
	}
	found := -1
	for i, old := range c.Downloaders {
		if old.ID == in.ID {
			found = i
			if in.Enabled == nil {
				in.Enabled = old.Enabled
			}
			// Legacy transport paths remain encrypted for already reviewed tasks.
			// They are never exposed as fields required by the new UI.
			if old.BaseURL == in.BaseURL && old.Kind == in.Kind {
				if in.Mappings == nil {
					in.Mappings = old.Mappings
				}
				if in.DownloadPath == "" {
					in.DownloadPath = old.DownloadPath
				}
			}
			preserveDownloaderCredentials(&in.DownloaderConfig, old)
		} else if strings.EqualFold(old.Name, in.Name) {
			return nil, bad("DUPLICATE_DOWNLOADER_NAME", "下载器名称已存在")
		}
	}
	if in.ClearAPIKey {
		in.APIKey = ""
	}
	in.ClearAPIKey = false
	if found < 0 {
		c.Downloaders = append(c.Downloaders, in.DownloaderConfig)
	} else {
		c.Downloaders[found] = in.DownloaderConfig
	}
	if in.Default || c.DefaultDownloader == "" {
		c.DefaultDownloader = in.ID
	}
	if e := a.saveSettings(ctx, c); e != nil {
		return nil, e
	}
	return a.managedDownloaders(ctx)
}

func (a *App) deleteManagedDownloader(ctx context.Context, key string) (any, error) {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	var references int
	e := a.Store.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM downloadhistory WHERE record_kind='intent' AND state NOT IN ('imported','cancelled') AND downloader=?)
	 + (SELECT COUNT(*) FROM subscribe WHERE downloader=?)`, key, key).Scan(&references)
	if e != nil {
		return nil, e
	}
	if references > 0 {
		return nil, &APIError{"DOWNLOADER_IN_USE", "下载器仍被订阅或未结束下载使用，请先修改关联订阅并处理下载任务", 409}
	}
	c := a.Settings()
	found := false
	out := make([]DownloaderConfig, 0, len(c.Downloaders))
	for _, d := range c.Downloaders {
		if d.ID == key {
			found = true
		} else {
			out = append(out, d)
		}
	}
	if !found {
		return nil, &APIError{"DOWNLOADER_NOT_FOUND", "下载器不存在", 404}
	}
	c.Downloaders = out
	if c.DefaultDownloader == key {
		c.DefaultDownloader = ""
		if len(out) > 0 {
			c.DefaultDownloader = out[0].ID
		}
	}
	if e = a.saveSettings(ctx, c); e != nil {
		return nil, e
	}
	_, _ = a.Store.DB.ExecContext(ctx, `DELETE FROM plugin_record WHERE kind='downloader_connection' AND id=?`, key)
	return a.managedDownloaders(ctx)
}

func (a *App) testManagedDownloader(ctx context.Context, key string) (any, error) {
	d, e := a.configuredDownloader(key)
	if e != nil {
		return nil, e
	}
	started := time.Now()
	status := managedConnection{Status: "ok", CheckedAt: now()}
	client, e := a.downloadClient(d)
	var tasks []download.Task
	if e == nil {
		tasks, e = client.List(ctx)
	}
	status.DurationMS = time.Since(started).Milliseconds()
	if e != nil {
		status.Status = "failed"
		status.Error = a.clean(e.Error())
	}
	current, err := a.configuredDownloader(key)
	if err != nil || a.managedDownloaderKey(current) != a.managedDownloaderKey(d) {
		return nil, bad("DOWNLOADER_CHANGED", "下载器设置已变化，请重新检测")
	}
	if err := a.Store.Put(ctx, "downloader_connection", key, managedDownloaderConnection{managedConnection: status, ConfigKey: a.managedDownloaderKey(d)}); err != nil {
		return nil, err
	}
	var uploadSpeed, downloadSpeed int64
	for _, task := range tasks {
		uploadSpeed += task.UploadSpeed
		downloadSpeed += task.DownloadSpeed
	}
	return map[string]any{"connection": status, "task_count": len(tasks), "upload_speed": uploadSpeed, "download_speed": downloadSpeed}, nil
}
