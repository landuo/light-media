package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/decision"
	"light-media/internal/download"
	"light-media/internal/media"
	"light-media/internal/metainfo"
	"light-media/internal/sites"
)

type SearchRequest struct {
	chatProvider         *originalChatMediaProvider
	chatUnscoped         bool
	chatMediaSeasons     []originalChatMediaSeason
	resourceBatch        *originalResourceBatchSearch
	mediaModuleSearch    *originalMediaResourceSearch
	originalSearchInfo   *sourceMediaInformation
	originalSubscription *Subscription
	priorityMedia        *catalog.Media
	priorityTarget       *decision.Target
	prioritySubscription bool
	VerifiedSeasonPack   bool                `json:"verified_season_pack,omitempty"`
	WorkflowID           string              `json:"workflow_id"`
	Query                string              `json:"query,omitempty"`
	MediaType            string              `json:"media_type"`
	TMDBID               int64               `json:"tmdb_id"`
	Season               int                 `json:"season"`
	Episodes             []int               `json:"episodes"`
	Policy               Policy              `json:"policy"`
	SiteIDs              []string            `json:"site_ids"`
	Page                 int                 `json:"page"`
	Mappings             []media.MappingRule `json:"mappings"`
	AllowEarly           []int               `json:"allow_early"`
	EpisodeDates         map[int]string      `json:"episode_dates"`
}
type PreviewRequest struct {
	chatOrigin        *originalChatDownloadOrigin
	chatWholeUnscoped bool
	chatEpisodeBatch  *originalChatEpisodeBatch
	sourceContext     json.RawMessage
	sourceSeasons     []SearchRequest
	sourceSeasonBasis json.RawMessage
	sourceMaterial    string
	sourceMeta        json.RawMessage
	selectedEpisodes  []int  // Native batch selection, never a public JSON claim.
	DirectoryID       string `json:"directory_id"`
	DownloadPath      string `json:"download_path"`
	SearchRequest
	qualitySelection    bool
	automaticSeasonPack bool
	SiteID              string `json:"site_id"`
	ResourceID          string `json:"resource_id"`
	DownloaderID        string `json:"downloader_id"`
	RootID              string `json:"root_id"`
	SubscriptionID      string `json:"subscription_id"`
	Revision            int    `json:"revision"`

	subscriptionFailureFingerprint string
	// knownResource is the candidate returned by the check's own search batch.
	// Reusing it avoids re-running the whole site page for every candidate.
	knownResource *sites.Resource
}

func (a *App) site(key string) (SiteConfig, error) {
	return a.siteForRequest(context.Background(), key)
}

type manualSiteRequestKey struct{}

func allowDisabledSiteRequests(ctx context.Context) context.Context {
	return context.WithValue(ctx, manualSiteRequestKey{}, true)
}

func (a *App) siteForRequest(ctx context.Context, key string) (SiteConfig, error) {
	manual, _ := ctx.Value(manualSiteRequestKey{}).(bool)
	for _, s := range a.Settings().Sites {
		if s.ID == key && (s.Enabled || manual) {
			return s, nil
		}
	}
	return SiteConfig{}, bad("SITE_NOT_CONFIGURED", "站点尚未配置或未启用")
}
func (a *App) downloader(key string) (DownloaderConfig, error) {
	if key == "" {
		c := a.Settings()
		for _, d := range c.Downloaders {
			if d.ID == c.DefaultDownloader && downloaderEnabled(d) {
				return d, nil
			}
		}
		for _, d := range c.Downloaders {
			if downloaderEnabled(d) {
				return d, nil
			}
		}
	}
	d, err := a.configuredDownloader(key)
	if err != nil {
		return d, err
	}
	if !downloaderEnabled(d) {
		return d, bad("DOWNLOADER_DISABLED", "此下载器已停用，启用后继续处理")
	}
	return d, nil
}
func (a *App) configuredDownloader(key string) (DownloaderConfig, error) {
	c := a.Settings()
	if key == "" {
		key = c.DefaultDownloader
	}
	for _, d := range c.Downloaders {
		if d.ID == key {
			return d, nil
		}
	}
	return DownloaderConfig{}, bad("DOWNLOADER_NOT_CONFIGURED", "请选择已配置的下载器实例")
}
func (a *App) root(key, kind string) (Root, error) {
	c := a.Settings()
	if key == "" {
		key = c.DefaultRoot
	}
	for _, r := range c.Roots {
		if r.ID == key && (r.Kind == kind || r.Kind == "mixed") {
			return r, nil
		}
	}
	return Root{}, bad("ROOT_NOT_CONFIGURED", "请选择匹配类型的媒体目录")
}
func (a *App) withSite(ctx context.Context, s SiteConfig, auto bool, fn func(*sites.Client) error) error {
	return a.withSiteCooldown(ctx, s, auto, true, fn)
}

// MoviePilot's synchronous userdata refresh has no search/connection cooldown.
// Only the host-owned SourceResult collector selects false; identity, request
// guards, locks and configured request spacing still apply.
func (a *App) withSiteCooldown(ctx context.Context, s SiteConfig, auto, ordinaryCooldown bool, fn func(*sites.Client) error) error {
	if e := a.guardSubscriptionContext(ctx); e != nil {
		return e
	}
	val, _ := a.siteLocks.LoadOrStore(s.ID, make(chan struct{}, 1))
	lock := val.(chan struct{})
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-lock }()
	if e := a.guardSubscriptionContext(ctx); e != nil {
		return e
	}
	if auto && a.paused() {
		return &APIError{"AUTOMATION_PAUSED", "自动化已暂停", 409}
	}
	var cooldown struct {
		Until int64 `json:"until"`
	}
	if ordinaryCooldown && a.Store.Get(ctx, "site_cooldown", s.ID, &cooldown) == nil && cooldown.Until > time.Now().Unix() {
		return bad("SITE_COOLDOWN", "站点因限流或认证异常正在冷却，请稍后重试")
	}
	proxySnapshot := a.Settings().ProxyHost
	siteConfig := s.Config
	siteConfig.MessageToken = s.Token
	client, e := sites.New(siteConfig)
	if e == nil && s.Proxy {
		proxy, proxyErr := resolveProxyConfig(proxySnapshot)
		if proxyErr != nil {
			return bad("SITE_PROXY", "全局代理配置无效")
		}
		client, e = sites.NewWithProxy(siteConfig, proxy)
	}
	if e != nil {
		return bad("SITE_CONFIG", e.Error())
	}
	defer client.CloseIdleConnections()
	client.SetRequestGuard(func(requestCtx context.Context) error {
		if e := a.guardSubscriptionContext(requestCtx); e != nil {
			return e
		}
		if auto && a.paused() {
			return &APIError{"AUTOMATION_PAUSED", "自动化已暂停", 409}
		}
		current, e := a.siteForRequest(requestCtx, s.ID)
		if e != nil {
			return e
		}
		if a.managedSiteKey(current) != a.managedSiteKey(s) {
			return bad("SITE_CHANGED", "站点设置已变化，请重新发起请求")
		}
		if s.Proxy && a.Settings().ProxyHost != proxySnapshot {
			return bad("SITE_CHANGED", "代理设置已变化，请重新发起请求")
		}
		if e := a.waitSiteRequestLimits(requestCtx, current); e != nil {
			return e
		}
		if e := a.guardSubscriptionContext(requestCtx); e != nil {
			return e
		}
		if auto && a.paused() {
			return &APIError{"AUTOMATION_PAUSED", "自动化已暂停", 409}
		}
		current, e = a.siteForRequest(requestCtx, s.ID)
		if e != nil {
			return e
		}
		if a.managedSiteKey(current) != a.managedSiteKey(s) {
			return bad("SITE_CHANGED", "站点设置已变化，请重新发起请求")
		}
		return a.Store.recordSiteRequest(requestCtx, s.ID)
	})
	e = fn(client)
	if ordinaryCooldown && e != nil && (strings.Contains(e.Error(), "site_rate_limited") || strings.Contains(e.Error(), "site_authentication_failed") || strings.Contains(e.Error(), "site_forbidden_or_challenge")) {
		_ = a.Store.Put(context.Background(), "site_cooldown", s.ID, map[string]int64{"until": time.Now().Add(15 * time.Minute).Unix()})
	}
	return e
}

func (a *App) target(ctx context.Context, in SearchRequest, auto bool) (decision.Target, error) {
	m, e := a.media(ctx, in.MediaType, in.TMDBID)
	if e != nil {
		return decision.Target{}, e
	}
	return a.targetMedia(ctx, in, auto, m)
}

func (a *App) targetMedia(ctx context.Context, in SearchRequest, auto bool, m catalog.Media) (decision.Target, error) {
	t := decision.Target{Media: m, Season: in.Season, Episodes: in.Episodes, Mappings: in.Mappings, Auto: auto, AllowEarly: in.AllowEarly}
	if m.MediaType == "tv" {
		if in.Season < 1 {
			return t, bad("INVALID_SEASON", "请先选择标准季号")
		}
		season, e := a.season(ctx, m.ID, in.Season)
		if e != nil {
			return t, e
		}
		seasonStart := season.AirDate
		if seasonStart == "" {
			for _, episode := range season.Episodes {
				if episode.AirDate != "" && (seasonStart == "" || episode.AirDate < seasonStart) {
					seasonStart = episode.AirDate
				}
			}
		}
		if date, err := time.Parse("2006-01-02", seasonStart); err == nil {
			t.SeasonYear = date.Year()
		}
		today := time.Now().In(shanghai()).Format("2006-01-02")
		for _, ep := range season.Episodes {
			t.KnownEpisodes = append(t.KnownEpisodes, ep.EpisodeNumber)
			date := ep.AirDate
			if in.EpisodeDates[ep.EpisodeNumber] != "" {
				date = in.EpisodeDates[ep.EpisodeNumber]
			}
			if date != "" && date <= today {
				t.AiredEpisodes = append(t.AiredEpisodes, ep.EpisodeNumber)
			}
		}
		if len(t.Episodes) == 0 {
			t.Episodes = append([]int{}, t.KnownEpisodes...)
		}
		known := map[int]bool{}
		for _, n := range t.KnownEpisodes {
			known[n] = true
		}
		for _, n := range in.Episodes {
			if !known[n] {
				return t, bad("UNKNOWN_EPISODE", "选择的剧集尚未被元数据确认")
			}
		}
	}
	return t, nil
}
func decisionPolicy(p Policy) decision.Policy {
	return decision.Policy{FilterParams: p.FilterParams, Source: p.Source, HDR: p.HDR, Languages: p.Languages, Subtitles: p.Subtitles, PreferredGroups: p.PreferredGroups, PreferredResolutions: p.PreferredResolutions, MinSeeders: p.MinSeeders, FreeOnly: p.FreeOnly, Resolution: p.Resolution, Codec: p.Codec, MinBytes: p.MinBytes, MaxBytes: p.MaxBytes, Include: p.Include, Exclude: p.Exclude}
}
func (a *App) search(ctx context.Context, in SearchRequest, auto bool) (SearchOutput, error) {
	ctx, e := a.ensureResourceRecognition(ctx)
	if e != nil {
		return SearchOutput{}, e
	}
	in.Policy.FilterParams = snapshotAdditionalFilter(in.Policy.FilterParams).params
	moduleSearch, e := a.prepareOriginalMediaResourceSearch(ctx, in, auto)
	if e != nil {
		return SearchOutput{}, e
	}
	if moduleSearch != nil && moduleSearch.originalInformation != nil {
		defer func() { *moduleSearch.originalInformation = moduleSearch.information }()
	}
	var t decision.Target
	if moduleSearch == nil {
		t, e = a.target(ctx, in, auto)
	} else {
		if in.originalSubscription != nil && providerNativeMedia(in.originalSubscription.Media) {
			t, e = providerSubscriptionSearchTarget(in, moduleSearch.information)
		} else if in.chatProvider.sourceOnly() {
			t, e = a.originalChatProviderSearchTarget(ctx, in, auto, moduleSearch.information)
		} else {
			t, e = a.targetMedia(ctx, in, auto, moduleSearch.information.Media)
		}
		in.mediaModuleSearch = moduleSearch
		in.originalSearchInfo = &moduleSearch.information
		in.Page = 1 // Source media process uses the ordinary default page0.
	}
	if e != nil {
		return SearchOutput{}, e
	}
	in.priorityMedia = &t.Media
	in.priorityTarget = &t
	in.prioritySubscription = auto
	out := SearchOutput{Candidates: []Candidate{}, Sites: []SiteStatus{}, CachedAt: now()}
	if t.ProviderSearchKey == "" {
		out.WorkflowID = a.workflow(ctx, in.WorkflowID, t.Media)
	}
	out, e = a.searchSites(ctx, in, out, auto, func(siteCtx context.Context, s SiteConfig) siteSearchOutput {
		if moduleSearch != nil {
			return a.originalMediaResourceSiteOutput(siteCtx, s, in, t, out.WorkflowID, moduleSearch)
		}
		var result sites.SearchResult
		queries := map[string]string{}
		type resourceDecisionKey struct{ id, title string }
		decisions := map[resourceDecisionKey]decision.Decision{}
		successfulQueries := 0
		start := time.Now()
		err := a.withSite(siteCtx, s, auto, func(client *sites.Client) error {
			seen := map[string]bool{}
			for _, query := range fallbackSearchQueries(t.Media, in.Query) {
				page, err := client.Search(siteCtx, query, in.Page)
				accepted := false
				for _, resource := range page.Resources {
					if !seen[resource.ID] {
						result.Resources = append(result.Resources, resource)
						queries[resource.ID] = query
						seen[resource.ID] = true
					}
					if resource.ID != "" {
						key := resourceDecisionKey{resource.ID, resource.Title}
						if existing, ok := decisions[key]; ok {
							if existing.Accepted {
								accepted = true
							}
							continue
						}
						choice := a.evaluateResourceContext(siteCtx, resource, t, decision.NativePolicy(decisionPolicy(in.Policy)))
						decisions[key] = choice
						if choice.Accepted {
							accepted = true
						}
					} else if a.evaluateResourceContext(siteCtx, resource, t, decision.NativePolicy(decisionPolicy(in.Policy))).Accepted {
						accepted = true
					}
				}
				if err != nil {
					return err
				}
				successfulQueries++
				if accepted {
					break
				}
			}
			return nil
		})
		status := a.searchStatus(siteCtx, s.ID, len(result.Resources), err, successfulQueries)
		found := siteSearchOutput{status: status, candidates: []Candidate{}}
		if err != nil {
			result := logResultFailed
			if status.Status == "timeout" || strings.Contains(status.Message, "超时") {
				result = logResultTimeout
			}
			detail := logHumanizeMessage(status.Message)
			a.logStructured("WARN", "sites", "search_failed", "搜索站点资源", logTargetName(s.Name), result, detail, out.WorkflowID, "")
		}
		if successfulQueries > 0 || len(result.Resources) > 0 {
			for _, r := range result.Resources {
				d, ok := decisions[resourceDecisionKey{r.ID, r.Title}]
				if r.ID == "" || !ok {
					d = a.evaluateResourceContext(siteCtx, r, t, decision.NativePolicy(decisionPolicy(in.Policy)))
				}
				found.candidates = append(found.candidates, Candidate{Resource: r, Accepted: d.Accepted, Reasons: d.Reasons, Season: d.Season, Episodes: d.Episodes, NeedsConfirmation: d.NeedsConfirmation})
			}
			if err := a.cacheSearchResources(ctx, result.Resources, queries, in.Page, mediaKey(t.Media)); err != nil && ctx.Err() == nil {
				a.logStructured("WARN", "sites", "search_cache_failed", "保存搜索缓存", logTargetName(s.Name), logResultFailed, "搜索结果已返回，但预览检索记录保存失败", out.WorkflowID, "")
			}
			a.logStructuredExtra("INFO", "sites", "search_completed", "搜索站点资源", logTargetName(s.Name), logResultSuccess, fmt.Sprintf("返回 %d 个资源", len(result.Resources)), out.WorkflowID, "", map[string]any{"duration_ms": time.Since(start).Milliseconds()})
		}
		return found
	})
	if e != nil {
		return out, e
	}
	if moduleSearch != nil && len(out.Candidates) > 0 {
		moduleSearch.information.MediaInfo, e = originalClearMediaSearchInformation(moduleSearch.information.MediaInfo)
		if e != nil {
			return out, e
		}
	}
	if t.ProviderSearchKey == "" {
		a.logSearchDecision(out, t.Media)
	}
	return out, nil
}
func (a *App) previewDownload(ctx context.Context, in PreviewRequest, auto bool) (DownloadPreview, error) {
	if in.chatUnscoped != in.chatWholeUnscoped || in.chatWholeUnscoped &&
		(auto || in.chatOrigin == nil || !in.chatProvider.sourceOnly() || in.MediaType != "tv" || in.Season != 0 ||
			len(in.Episodes) != 0 || len(in.selectedEpisodes) != 0 || in.chatEpisodeBatch != nil || len(in.sourceSeasons) != 0 || in.qualitySelection) {
		return DownloadPreview{}, bad("INVALID_DOWNLOAD_CONTEXT", "下载预览无法核对无季集的手动选择")
	}
	if in.chatEpisodeBatch != nil && (in.chatOrigin == nil || in.MediaType != "tv") {
		return DownloadPreview{}, bad("PLUGIN_CAPABILITY_DENIED", "按集下载需要已验证的 Lark 选择")
	}
	if in.chatOrigin != nil {
		origin, err := a.originalChatDownloadOrigin(ctx)
		if err != nil || origin != *in.chatOrigin || auto || in.SubscriptionID != "" {
			return DownloadPreview{}, bad("PLUGIN_CAPABILITY_DENIED", "下载预览的 Lark 来源无法核对")
		}
	}
	if in.chatProvider != nil {
		provider := originalChatMediaProviderFrom(ctx)
		if in.chatOrigin == nil || provider == nil || *provider != *in.chatProvider ||
			!(provider.valid(in.TMDBID) || provider.sourceOnly() && in.TMDBID == 0) {
			return DownloadPreview{}, bad("MEDIA_SOURCE_CHANGED", "下载预览无法核对已选择的媒体来源")
		}
	}
	var e error
	if _, scoped := ctx.Value(resourceRecognitionKey{}).(resourceRecognition); !scoped && auto && in.SubscriptionID != "" {
		ctx, e = a.subscriptionRecognitionContext(ctx, in.SubscriptionID, in.Revision)
	} else {
		ctx, e = a.ensureResourceRecognition(ctx)
	}
	if e != nil {
		return DownloadPreview{}, e
	}
	in.VerifiedSeasonPack = false // Never accept a client assertion of material validation.
	if in.qualitySelection {
		var owner Subscription
		if !auto || in.SubscriptionID == "" {
			return DownloadPreview{}, bad("QUALITY_CONTEXT_MISSING", "洗版选集缺少实际订阅")
		}
		if e = a.Store.Get(ctx, "subscription", in.SubscriptionID, &owner); e != nil {
			return DownloadPreview{}, e
		}
		if !owner.BestVersion || owner.Revision != in.Revision || !a.subscriptionSearchState(ctx, owner) {
			return DownloadPreview{}, bad("QUALITY_CONTEXT_CHANGED", "洗版订阅已变化")
		}
	}
	var selectedContext *originalDownloadContext
	var providerModel json.RawMessage
	var t decision.Target
	if len(in.sourceContext) > 0 {
		selectedContext = &originalDownloadContext{}
		if e = json.Unmarshal(in.sourceContext, selectedContext); e != nil {
			return DownloadPreview{}, e
		}
	}
	var providerSubscription *subscriptionIdentity
	if in.originalSubscription != nil && providerNativeMedia(in.originalSubscription.Media) {
		providerModel, e = a.providerSubscriptionDownloadModel(ctx, in, auto, selectedContext)
		if e != nil {
			return DownloadPreview{}, e
		}
		t, e = providerDownloadTarget(in.SearchRequest, in.originalSubscription.Media, providerModel, true)
		providerSubscription = &subscriptionIdentity{ID: in.SubscriptionID, Revision: in.Revision}
	} else if in.chatProvider != nil {
		if in.originalSearchInfo == nil || in.originalSearchInfo.Media.ID != in.TMDBID || in.originalSearchInfo.Media.MediaType != in.MediaType {
			return DownloadPreview{}, bad("MEDIA_SOURCE_CHANGED", "下载预览无法核对已选择的媒体来源")
		}
		primary := in.originalSearchInfo.MediaInfo
		if selectedContext != nil {
			primary = selectedContext.Media
		}
		native, err := originalChatProviderTargetMedia(primary, in.chatProvider, in.originalSearchInfo.Media)
		if err != nil {
			return DownloadPreview{}, err
		}
		if providerNativeMedia(native) {
			t, e = providerDownloadTarget(in.SearchRequest, native, primary, auto)
			providerModel = primary
		} else {
			t, e = a.targetMedia(ctx, in.SearchRequest, auto, native)
		}
	} else if selectedContext != nil {
		// batch_download already resolved this private, identity-checked source
		// Context. Reusing its media avoids a second provider call before the
		// actual material/path checks, including after durable batch recovery.
		info, err := a.originalRecognitionProjection(catalog.Media{ID: in.TMDBID, MediaType: in.MediaType}, selectedContext.Media)
		if err != nil {
			return DownloadPreview{}, err
		}
		t, e = a.targetMedia(ctx, in.SearchRequest, auto, info.Media)
	} else {
		t, e = a.target(ctx, in.SearchRequest, auto)
	}
	if e != nil {
		return DownloadPreview{}, e
	}
	if t.Media.MediaType == "tv" && len(in.Episodes) == 0 && !in.chatWholeUnscoped {
		return DownloadPreview{}, bad("REVIEW_EPISODES", "请选择此资源的目标集数；整季下载也须先明确确认本季集数")
	}
	in.Episodes = append([]int{}, t.Episodes...)
	if len(in.selectedEpisodes) > 0 {
		if t.Media.MediaType != "tv" {
			return DownloadPreview{}, bad("INVALID_EPISODE_SELECTION", "仅电视剧支持按集选择种子文件")
		}
		for _, episode := range in.selectedEpisodes {
			if !containsInt(t.Episodes, episode) {
				return DownloadPreview{}, bad("INVALID_EPISODE_SELECTION", "种子文件选择超出目标集数范围")
			}
		}
	}
	site, e := a.site(in.SiteID)
	if e != nil {
		return DownloadPreview{}, e
	}
	d, sourceChoice, e := a.originalDownloadSelection(in.DownloaderID, site)
	if e != nil {
		return DownloadPreview{}, e
	}
	destination, e := a.resolveDownloadDestinationContext(ctx, d, in.DirectoryID, in.DownloadPath, in.RootID, t.Media.MediaType)
	if e != nil {
		return DownloadPreview{}, e
	}
	var fresh sites.Resource
	var torrent []byte
	var magnet string
	latest := originalChatLatestFromContext(ctx)
	var latestProof *originalChatLatestDownloadProof
	if latest != nil {
		if !auto || in.SubscriptionID == "" {
			return DownloadPreview{}, bad("REVIEW_RESOURCE_CHANGED", "最新资源必须绑定实际订阅")
		}
		latestProof, e = a.originalChatLatestSelect(latest, site, in.ResourceID)
		if e != nil {
			return DownloadPreview{}, e
		}
		fresh, e = a.originalChatLatestProofResource(latestProof, site, in.ResourceID)
		if e != nil {
			return DownloadPreview{}, e
		}
		if providerSubscription != nil && !originalChatLatestMediaMatches(fresh.ModuleMediaFields, originalChatLatestMediaFields(providerModel), t) {
			return DownloadPreview{}, bad("MEDIA_SOURCE_CHANGED", "最新资源的来源影视已变化")
		}
	}
	if latest == nil && in.Query == "" {
		var prior struct {
			Query    string `json:"query"`
			Page     int    `json:"page"`
			MediaKey string `json:"media_key"`
		}
		if a.Store.Get(ctx, "resource", in.SiteID+":"+in.ResourceID, &prior) == nil && prior.MediaKey == mediaKey(t.Media) {
			in.Query = prior.Query
			in.Page = prior.Page
		}
	}
	if latest == nil && in.Query == "" {
		in.Query = t.Media.Title
	}
	ordinarySubscription := auto && in.SubscriptionID != "" && !in.qualitySelection
	e = a.withSite(ctx, site, auto, func(client *sites.Client) error {
		if latestProof != nil {
			var err error
			if latestProof.Mode == "rss" && in.qualitySelection && in.sourceMaterial != "" {
				grant, _ := ctx.Value(subscriptionAcquisitionKey{}).(*subscriptionAcquisitionGrant)
				if grant == nil || grant.a != a || grant.root == nil || grant.ordinal < 0 || grant.ordinal >= len(grant.root.Steps) {
					return acquisitionEvidence()
				}
				input := grant.root.Steps[grant.ordinal].Input
				if input.Material != in.sourceMaterial || input.Candidate.Resource.SiteID != in.SiteID || input.Candidate.Resource.ID != in.ResourceID {
					return acquisitionEvidence()
				}
				torrent, err = a.resolveMaterial(ctx, in.sourceMaterial, materialPurpose)
			} else if ordinarySubscription && latestProof.Mode == "spider" {
				torrent, err = client.SubscriptionTorrent(ctx, in.ResourceID)
			} else {
				var content sites.SubscriptionRSSContent
				content, err = a.originalChatLatestMaterial(ctx, latestProof, site, client)
				torrent, magnet = content.Torrent, content.Magnet
			}
			return err
		}
		if in.knownResource != nil && in.knownResource.ID == in.ResourceID && in.knownResource.SiteID == site.ID {
			known := *in.knownResource
			var materialErr error
			if ordinarySubscription {
				torrent, materialErr = client.SubscriptionTorrent(ctx, in.ResourceID)
			} else {
				torrent, materialErr = client.Torrent(ctx, in.ResourceID)
			}
			if materialErr == nil {
				fresh = known
				return nil
			}
			// A stale candidate ID falls back to the existing page
			// re-confirmation instead of failing the check.
		}
		resources, err := client.Search(ctx, in.Query, in.Page)
		for _, r := range resources.Resources {
			if r.ID == in.ResourceID {
				fresh = r
				break
			}
		}
		if fresh.ID == "" {
			if err != nil {
				return err
			}
			return bad("RESOURCE_CHANGED", "当前搜索未能重新确认该资源，请刷新结果")
		}
		if err != nil {
			a.log("WARN", "sites", "partial_preview", "同页其他资源解析不完整；当前所选资源已逐项重新确认", in.WorkflowID, "")
		}
		var err2 error
		if in.sourceMaterial != "" {
			torrent, err2 = a.resolveMaterial(ctx, in.sourceMaterial, materialPurpose)
		} else if in.chatOrigin != nil {
			var content sites.DownloadMaterial
			content, err2 = client.ChatDownloadMaterial(ctx, in.ResourceID)
			torrent, magnet = content.Torrent, content.Magnet
			if sites.IsSubscriptionMaterialFailure(err2) {
				return bad(originalChatTorrentFailedCode, a.clean(err2.Error()))
			}
		} else if ordinarySubscription {
			torrent, err2 = client.SubscriptionTorrent(ctx, in.ResourceID)
		} else {
			torrent, err2 = client.Torrent(ctx, in.ResourceID)
		}
		return err2
	})
	if e != nil {
		return DownloadPreview{}, e
	}
	var material metainfo.Material
	if in.chatEpisodeBatch != nil {
		if magnet != "" {
			return DownloadPreview{}, bad("REVIEW_MAGNET_FILES_REQUIRED", "此下载需要种子文件清单，无法使用磁力链接")
		}
		material, e = metainfo.ParseMaterial(torrent)
		if e != nil {
			return DownloadPreview{}, bad("INVALID_TORRENT", e.Error())
		}
		if e = a.planOriginalChatEpisodeBatch(ctx, &in, &t, fresh, material); e != nil {
			return DownloadPreview{}, e
		}
		if selectedContext != nil && in.chatEpisodeBatch.mode == "whole_pack" {
			selectedContext.Meta, e = originalChatEpisodeContextMeta(in.sourceMeta)
			if e != nil {
				return DownloadPreview{}, e
			}
		}
	}
	evaluationTarget := t
	if in.qualitySelection || in.chatOrigin != nil && len(in.selectedEpisodes) != 0 {
		evaluationTarget = qualityEvaluationTarget(t)
	}
	choice := a.evaluateResourceContext(ctx, fresh, evaluationTarget, decisionPolicy(in.Policy))
	verifiedPack := auto && in.automaticSeasonPack && a.eligibleAutomaticSeasonPackContext(ctx, fresh, evaluationTarget, in.Policy)
	if !choice.Accepted && !verifiedPack {
		return DownloadPreview{}, bad("RESOURCE_REJECTED", strings.Join(choice.Reasons, "；"))
	}
	materialHash, materialSize := "", int64(0)
	var rssQualityListing *subscriptionAcquisitionRSSListing
	if magnet != "" {
		if in.chatOrigin != nil {
			if !in.chatWholeUnscoped {
				e = verifyChatMagnetListing(in.SearchRequest, choice, len(in.sourceSeasons) != 0)
			}
			if e == nil {
				materialHash, e = downloadMagnetHash(magnet)
			}
		} else {
			rssQualityListing, e = a.rssQualityMagnetPreview(ctx, in, latestProof)
			if e == nil {
				materialHash, e = rssMagnetPreviewIdentity(in, latestProof, choice, magnet, rssQualityListing)
			}
		}
	} else if in.chatEpisodeBatch == nil {
		material, e = metainfo.ParseMaterial(torrent)
	}
	if e != nil {
		if magnet != "" {
			return DownloadPreview{}, e
		}
		return DownloadPreview{}, bad("INVALID_TORRENT", e.Error())
	}
	if magnet == "" {
		materialHash, materialSize = material.Hash, material.TotalBytes
	}
	policySize := materialSize
	if magnet != "" {
		policySize = fresh.Size
	}
	if e = actualSizePolicy(policySize, in.Policy); e != nil {
		return DownloadPreview{}, e
	}
	if t.Media.MediaType == "tv" && len(in.Episodes) == 0 && !in.chatWholeUnscoped {
		return DownloadPreview{}, bad("REVIEW_EPISODES", "请先选择明确的目标集，再确认资源覆盖")
	}
	if t.Media.MediaType == "movie" && t.Media.ReleaseDate != "" && t.Media.ReleaseDate > time.Now().In(shanghai()).Format("2006-01-02") {
		return DownloadPreview{}, bad("REVIEW_UNRELEASED", "该电影尚未到元数据上映日期，请核实后再获取")
	}
	p := DownloadPreview{WorkflowID: a.workflow(ctx, in.WorkflowID, t.Media), Request: in.SearchRequest, ID: id("preview_"), Media: t.Media, Season: in.Season, Episodes: in.Episodes, SiteID: site.ID, ResourceID: in.ResourceID, ResourceTitle: fresh.Title, DownloaderID: d.ID, RootID: destination.Root, DirectoryID: destination.Rule.ID, DownloadPath: destination.Path, DirectorySnapshot: destination.Snapshot, Hash: materialHash, Files: []string{}, TotalBytes: materialSize, CreatedAt: now(), ExpiresAt: time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339Nano), Policy: in.Policy, SubscriptionID: in.SubscriptionID, Revision: in.Revision, Auto: auto, Warnings: choice.Reasons, NeedsConfirmation: choice.NeedsConfirmation}
	p.LatestResource = latestProof != nil
	p.ChatDownload = in.chatOrigin != nil
	p.ChatWholeUnscoped = in.chatWholeUnscoped
	p.ChatMagnet = magnet != "" && p.ChatDownload
	p.RSSMagnet = magnet != "" && !p.ChatDownload
	p.DownloaderSnapshot = downloaderSnapshot(d)
	p.SourceDownloader = sourceChoice
	p.SelectedEpisodes = append([]int(nil), in.selectedEpisodes...)
	seasonProof, e := a.prepareDownloadSeasonProof(ctx, &p, in.sourceSeasons, material, fresh, in.sourceSeasonBasis, providerModel)
	if e != nil {
		return p, e
	}
	if seasonProof != nil {
		in.Season, in.Episodes = p.Season, qualityCopyNote(p.Episodes)
		p.Warnings = originalChatPackListingWarnings(p.Warnings)
		p.NeedsConfirmation = len(p.Warnings) != 0
	}
	coverage := map[int]bool{}
	p.ImportMode = destination.Mode
	if p.ImportMode == "" {
		p.ImportMode = "hardlink"
	}
	videos := 0
	unknownFile := false
	for _, f := range material.Files {
		if !isVideo(f.Path) {
			continue
		}
		videos++
		p.Files = append(p.Files, f.Path)
		if seasonProof != nil || p.ChatWholeUnscoped {
			continue // Scoped packs were checked separately; unscoped files need later organization review.
		}
		fileResource := fresh
		fileResource.Title = filepath.Base(f.Path)
		fileResource.Subtitle = ""
		fileResource.Size = f.Size
		fileTarget := evaluationTarget
		if verifiedPack && !in.qualitySelection {
			fileTarget.AllowEarly = nil
		}
		// A long-running series ships season packs that still contain episodes
		// before the subscription's start point. Those files are not part of the
		// target and must not fail the whole resource's identity check.
		if t.Media.MediaType == "tv" {
			if parsed := a.parseMediaNameContext(ctx, filepath.Base(f.Path)); parsed.Status == media.Parsed && parsed.Original != nil && parsed.Original.Season != nil && *parsed.Original.Season == in.Season {
				covered := false
				for _, ep := range parsed.Original.Episodes {
					if containsInt(in.Episodes, ep) {
						covered = true
						break
					}
				}
				if !covered {
					p.ExtraFiles = true
					continue
				}
			}
		}
		fileChoice := a.evaluateResourceContext(ctx, fileResource, fileTarget, decision.Policy{})
		if !fileChoice.Accepted || fileChoice.NeedsConfirmation {
			if auto {
				a.logStructured("WARN", "download", "file_identity_rejected", "核对种子视频文件", logTargetName(filepath.Base(f.Path)), logResultFailed, "无法确认文件身份："+logHumanizeMessage(strings.Join(fileChoice.Reasons, ",")), "", "")
				return p, bad("REVIEW_FILE_IDENTITY", "种子实际视频文件名不能确认目标身份，请手动核对")
			}
			unknownFile = true
			p.Warnings = append(p.Warnings, "需要核对实际文件身份："+filepath.Base(f.Path))
			p.NeedsConfirmation = true
		}
		if t.Media.MediaType == "tv" {
			parsed := a.parseMediaNameContext(ctx, filepath.Base(f.Path))
			if parsed.Status != media.Parsed || parsed.Original == nil {
				p.ExtraFiles = true
				continue
			}
			known := []media.Episode{}
			for _, ep := range t.KnownEpisodes {
				known = append(known, media.Episode{Season: in.Season, Episode: ep})
			}
			original := decision.AliasSeasonNumbering(t.Media, in.Season, *parsed.Original)
			resolved := media.Resolve(mediaKey(t.Media), original, media.Source{Site: site.ID}, in.Mappings, known, nil)
			if resolved.Status != media.Parsed {
				p.ExtraFiles = true
				continue
			}
			for _, ep := range resolved.Standard {
				if ep.Season != in.Season || !containsInt(in.Episodes, ep.Episode) {
					p.ExtraFiles = true
				} else {
					if (verifiedPack || in.qualitySelection) && coverage[ep.Episode] {
						return p, bad("REVIEW_SEASON_PACK", "整季包同一集包含多个视频版本，请人工核对")
					}
					coverage[ep.Episode] = true
				}
			}
		}
	}
	if videos == 0 && magnet == "" && !p.ChatWholeUnscoped {
		return p, bad("NO_MEDIA_FILES", "种子未包含支持的视频文件")
	}
	if verifiedPack && !in.qualitySelection {
		if unknownFile || len(coverage) == 0 {
			return p, bad("REVIEW_SEASON_PACK", "整季包包含目标缺集之外或无法确认的文件，请人工核对")
		}
		// Every actual video already passed the normal strict automatic identity,
		// season, known/aired and target checks above. Freeze exactly that subset.
		p.Episodes = []int{}
		for ep := range coverage {
			p.Episodes = append(p.Episodes, ep)
		}
		sort.Ints(p.Episodes)
		in.Episodes = append([]int{}, p.Episodes...)
		p.Request.Episodes = append([]int{}, p.Episodes...)
		p.Request.VerifiedSeasonPack = true
		p.Warnings, p.NeedsConfirmation = []string{}, false
	}
	if t.Media.MediaType == "tv" && seasonProof == nil && magnet == "" {
		for _, ep := range in.Episodes {
			if !coverage[ep] {
				return p, bad("REVIEW_TORRENT_COVERAGE", "种子文件无法证明覆盖所选目标集，请修正集号映射或更换资源")
			}
		}
	}
	if videos > 1 && t.Media.MediaType == "movie" {
		p.ExtraFiles = true
	}
	if in.qualitySelection && t.Media.MediaType == "tv" {
		p.SelectedEpisodes = qualityCopyNote(p.Episodes)
		if grant, ok := ctx.Value(subscriptionAcquisitionKey{}).(*subscriptionAcquisitionGrant); ok && grant != nil {
			if grant.a != a || grant.ordinal < 0 || grant.ordinal >= len(grant.root.Steps) {
				return p, acquisitionEvidence()
			}
			p.SelectedEpisodes = qualityCopyNote(grant.root.Steps[grant.ordinal].Input.Selected)
		}
		p.Warnings, p.NeedsConfirmation = []string{}, false
	}
	if p.ExtraFiles && !in.qualitySelection {
		p.Warnings = append(p.Warnings, "此资源还包含额外视频，确认后仅整理所选目标")
		p.NeedsConfirmation = true
	}
	if auto && p.NeedsConfirmation {
		return p, bad("REVIEW_RESOURCE", "自动获取需人工确认该资源包")
	}
	qualitySnapshot, e := a.prepareQualityPreview(ctx, p, fresh, providerModel)
	if e != nil {
		return p, e
	}
	if rssQualityListing != nil && (qualitySnapshot == nil || !qualitySnapshot.BestVersion || qualitySnapshot.Resource.Priority != rssQualityListing.Priority) {
		return p, acquisitionEvidence()
	}
	raw := torrent
	if magnet != "" {
		raw = []byte(magnet)
	}
	p.MaterialRef, e = a.persistDownloadMaterial(ctx, raw, p.Hash, magnet != "")
	if e != nil {
		return p, e
	}
	p.MaterialState = "archived"
	sourceContext, e := a.prepareDownloadContext(ctx, "download_preview", p.ID, p.Hash, fresh)
	if e != nil {
		return p, e
	}
	sourceContext.LatestResource = latestProof
	sourceContext.RSSMagnet = p.RSSMagnet
	sourceContext.RSSQualityListing = rssQualityListing
	sourceContext.ChatMagnet = p.ChatMagnet
	if in.subscriptionFailureFingerprint != "" {
		if !ordinarySubscription || !validOrdinarySubscriptionFailureFingerprint(in.subscriptionFailureFingerprint) {
			return p, acquisitionEvidence()
		}
		sourceContext.OrdinaryFailureFingerprint = in.subscriptionFailureFingerprint
	}
	sourceContext.ChatOrigin = in.chatOrigin
	sourceContext.ChatProvider = in.chatProvider
	sourceContext.ChatWholeUnscoped = p.ChatWholeUnscoped
	sourceContext.ProviderSubscription = providerSubscription
	if len(in.sourceMeta) > 0 {
		if !json.Valid(in.sourceMeta) {
			return p, bad("INVALID_SOURCE_METADATA", "原资源识别上下文无法核对")
		}
		sourceContext.SourceMeta = append(json.RawMessage(nil), in.sourceMeta...)
	}
	if selectedContext != nil {
		sourceContext.Original = selectedContext
	} else {
		contextResource := fresh
		var originalMedia json.RawMessage
		matchSource, recognized := "unknown", false
		if latest == nil {
			var contextErr error
			contextResource, originalMedia, contextErr = a.originalCachedDownloadInputs(ctx, fresh, p.Media)
			if contextErr != nil {
				return p, contextErr
			}
		} else {
			originalMedia, matchSource = originalChatLatestDownloadMedia(fresh.ModuleMediaFields, p.Media)
			recognized = len(originalMedia) != 0
		}
		if providerSubscription != nil && !bytes.Equal(originalMedia, providerModel) {
			originalMedia, recognized = providerModel, false
		}
		if in.originalSearchInfo != nil && (!recognized || in.chatProvider != nil) {
			originalMedia = in.originalSearchInfo.MediaInfo
		}
		buildContext := a.completeOriginalDownloadContext
		if p.ChatDownload || providerSubscription != nil {
			buildContext = a.buildOriginalDownloadContext
		}
		if e = buildContext(ctx, &sourceContext, Candidate{Resource: contextResource}, p.Media, originalMedia); e != nil {
			return p, e
		}
		if p.ChatDownload {
			sourceContext.Original.ResourceSource = "search"
			sourceContext.Original.MediaIsTarget = true
		}
		if latest != nil && sourceContext.Original != nil {
			sourceContext.Original.ResourceSource = latest.Mode
			sourceContext.Original.MatchSource = matchSource
			sourceContext.Original.CandidateRecognized = recognized
			sourceContext.Original.MediaIsTarget = !recognized
		}
	}
	previewTx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return p, e
	}
	defer previewTx.Rollback()
	if e = txPut(ctx, previewTx, "download_preview", p.ID, p); e != nil {
		return p, e
	}
	if e = a.saveDownloadContextTx(ctx, previewTx, sourceContext); e != nil {
		return p, e
	}
	if seasonProof != nil {
		if e = a.saveDownloadSeasonProofTx(ctx, previewTx, *seasonProof); e != nil {
			return p, e
		}
	}
	if e = a.saveQualitySnapshotTx(ctx, previewTx, qualitySnapshot); e != nil {
		return p, e
	}
	if e = previewTx.Commit(); e != nil {
		return p, e
	}
	a.materialMu.Lock()
	if torrent != nil && len(torrent) <= 16<<20 {
		total := 0
		for _, b := range a.materials {
			total += len(b)
		}
		for k, b := range a.materials {
			if total+len(torrent) <= 16<<20 && len(a.materials) < 8 {
				break
			}
			total -= len(b)
			delete(a.materials, k)
		}
		a.materials[p.ID] = torrent
	}
	a.materialMu.Unlock()
	return p, nil
}
func (a *App) confirmDownload(ctx context.Context, key string, acceptExtra bool) (confirmed Intent, resultErr error) {
	release, e := a.beginWrite()
	if e != nil {
		return Intent{}, e
	}
	defer release()
	var p DownloadPreview
	if e = a.Store.Get(ctx, "download_preview", key, &p); e != nil {
		return Intent{}, e
	}
	expires, e := time.Parse(time.RFC3339Nano, p.ExpiresAt)
	if e != nil || time.Now().After(expires) {
		return Intent{}, bad("PREVIEW_EXPIRED", "下载预览已过期，请重新预览")
	}
	if p.NeedsConfirmation && !acceptExtra {
		return Intent{}, bad("CONFIRM_REQUIRED", "请确认预览中的额外内容和复核提示")
	}
	if p.SubscriptionID != "" {
		var s Subscription
		if e = a.Store.Get(ctx, "subscription", p.SubscriptionID, &s); e != nil {
			return Intent{}, e
		}
		if !a.subscriptionSearchState(ctx, s) || s.Revision != p.Revision {
			return Intent{}, bad("SUBSCRIPTION_CHANGED", "订阅已修改或暂停，请重新检查")
		}
		for _, ep := range p.Episodes {
			if containsInt(s.Excluded, ep) {
				return Intent{}, bad("EXCLUDED_EPISODE", "目标集已被排除")
			}
		}
	}
	if !p.ChatWholeUnscoped {
		if e = a.ensureNotExcluded(ctx, p.Media, p.Season, p.Episodes); e != nil {
			return Intent{}, e
		}
	}
	intent := Intent{Request: p.Request, ID: id("dl_"), WorkflowID: p.WorkflowID, Media: p.Media, Season: p.Season, Episodes: p.Episodes, SiteID: p.SiteID, ResourceID: p.ResourceID, ResourceTitle: p.ResourceTitle, DownloaderID: p.DownloaderID, RootID: p.RootID, Hash: p.Hash, State: "planned", SubscriptionID: p.SubscriptionID, SubscriptionRevision: p.Revision, Auto: p.Auto, CreatedAt: now(), UpdatedAt: now(), PreviewID: p.ID}
	intent.LatestResource = p.LatestResource
	intent.RSSMagnet = p.RSSMagnet
	intent.ChatMagnet = p.ChatMagnet
	intent.ChatDownload = p.ChatDownload
	intent.ChatWholeUnscoped = p.ChatWholeUnscoped
	intent.SeasonScopeSHA = p.SeasonScopeSHA
	intent.ImportMode = p.ImportMode
	intent.SourcePostAddVersion = 1
	intent.SourceDownloader = append(json.RawMessage(nil), p.SourceDownloader...)
	intent.SelectedEpisodes = append([]int(nil), p.SelectedEpisodes...)
	intent.DirectoryID, intent.DownloadPath, intent.DirectorySnapshot = p.DirectoryID, p.DownloadPath, p.DirectorySnapshot
	intent.DownloaderSnapshot = p.DownloaderSnapshot
	intent.MaterialRef, intent.MaterialState, intent.Purpose = p.MaterialRef, p.MaterialState, materialPurpose
	jobKind := "download"
	if grant, ok := ctx.Value(subscriptionAcquisitionKey{}).(*subscriptionAcquisitionGrant); ok {
		if grant == nil || grant.a != a || grant.root == nil || intent.LarkInbox != "" {
			return intent, acquisitionEvidence()
		}
		intent.SubscriptionAcquisition, jobKind = grant.root.ID, "subscription_download"
	}
	sourceContext, e := a.loadDownloadContext(ctx, "download_preview", p.ID, p.Hash)
	if e != nil {
		return intent, e
	}
	if p.LatestResource != (sourceContext != nil && sourceContext.LatestResource != nil) {
		return intent, bad("REVIEW_RESOURCE_CHANGED", "最新资源下载凭据无法核对，请重新刷新")
	}
	if err := verifyRSSMagnetContext(intent, sourceContext); err != nil {
		return intent, err
	}
	if err := verifyChatDownloadContext(intent, sourceContext); err != nil {
		return intent, err
	}
	if sourceContext != nil && sourceContext.ProviderSubscription != nil {
		guard, _ := ctx.Value(subscriptionGuardKey{}).(subscriptionIdentity)
		if guard != *sourceContext.ProviderSubscription {
			return intent, bad("INVALID_DOWNLOAD_CONTEXT", "下载确认无法核对来源订阅")
		}
	}
	if p.ChatDownload {
		origin, err := a.originalChatDownloadOrigin(ctx)
		if err != nil || origin != *sourceContext.ChatOrigin {
			return intent, bad("PLUGIN_CAPABILITY_DENIED", "下载确认的 Lark 来源无法核对")
		}
	}
	if p.ChatDownload {
		provider := originalChatMediaProviderFrom(ctx)
		stored := sourceContext.ChatProvider
		if (provider == nil) != (stored == nil) || provider != nil && *provider != *stored {
			return intent, bad("MEDIA_SOURCE_CHANGED", "下载确认无法核对已选择的媒体来源")
		}
	}
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return intent, e
	}
	defer tx.Rollback()
	childPayload := map[string]string{"id": intent.ID}
	if p.SubscriptionID != "" {
		childPayload["subscription_id"] = p.SubscriptionID
	}
	if scope, _ := ctx.Value(ordinarySearchDownloadKey{}).(ordinarySearchDownloadScope); scope.app != nil && p.SubscriptionID == "" {
		return intent, ordinarySearchDownloadReview()
	}
	if p.SubscriptionID != "" {
		// A plugin fill or user edit can commit after the preliminary read but
		// before this transaction. Never create an obsolete selected intent or
		// leave its reservation outside the subscription revision boundary.
		var raw []byte
		if e = tx.QueryRowContext(ctx, `SELECT payload FROM subscribe WHERE uid=?`, p.SubscriptionID).Scan(&raw); e != nil {
			return intent, e
		}
		var current Subscription
		if json.Unmarshal(raw, &current) != nil || current.ID != p.SubscriptionID || !a.subscriptionSearchState(ctx, current) || current.Revision != p.Revision {
			return intent, bad("SUBSCRIPTION_CHANGED", "订阅已修改或暂停，请重新检查")
		}
		if providerNativeMedia(p.Media) && (mediaKey(current.Media) != mediaKey(p.Media) || current.Season != p.Season) {
			return intent, bad("SUBSCRIPTION_CHANGED", "订阅身份或季号已变化，请重新检查")
		}
		ordinaryRoot, err := a.ordinarySearchChildMarker(ctx, tx, current, intent, sourceContext)
		if err != nil {
			return intent, err
		}
		if ordinaryRoot != "" {
			childPayload["_ordinary_search_attempt"] = ordinaryRoot
		}
		if pausedRoot := originalChatPausedSearchJob(ctx, current); pausedRoot != "" {
			trace, _ := ctx.Value(jobTraceKey{}).(jobTrace)
			if trace.Job != pausedRoot {
				return intent, bad("SUBSCRIPTION_CHANGED", "暂停订阅的下载来源无法核对")
			}
			childPayload["_chat_paused_search_job"] = pausedRoot
		}
	}
	if e = pinMaterialTx(ctx, tx, p.MaterialRef, p.Hash); e != nil {
		return intent, e
	}
	if !intent.ChatWholeUnscoped {
		if e = a.reserveQualityDownloadTx(ctx, tx, p, intent); e != nil {
			return intent, bad("ALREADY_ACQUIRED", e.Error())
		}
	}
	if e = txPut(ctx, tx, "intent", intent.ID, intent); e != nil {
		return intent, e
	}
	if sourceContext != nil {
		sourceContext.DownloadKind, sourceContext.DownloadID = "intent", intent.ID
		if e = a.saveDownloadContextTx(ctx, tx, *sourceContext); e != nil {
			return intent, e
		}
	}
	child, e := a.enqueueTx(ctx, tx, jobKind, childPayload, intent.WorkflowID)
	if e != nil {
		return intent, e
	}
	if e = a.acquisitionConfirmTx(ctx, tx, p, intent, child); e != nil {
		return intent, e
	}
	return intent, tx.Commit()
}
func (a *App) runDownload(ctx context.Context, j Job, key string) error {
	var probe Intent
	if e := a.Store.Get(ctx, "intent", key, &probe); e != nil {
		return e
	}
	unlock := a.lockDownloader(probe.DownloaderID)
	defer unlock()
	var in Intent
	if e := a.Store.Get(ctx, "intent", key, &in); e != nil {
		return e
	}
	if e := a.guardOrdinarySearchDownload(ctx, j, in); e != nil {
		return e
	}
	ctx, err := a.originalChatPausedSearchForDownload(ctx, j, in)
	if err != nil {
		return err
	}
	if e := a.guardAcquisitionChild(ctx, j, in); e != nil {
		return e
	}
	if j.Kind == "lark_download" || in.LarkInbox != "" {
		return bad("PLUGIN_ADAPTER_UNAVAILABLE", "旧插件下载任务尚未适配标准模块")
	}
	if in.State == "accepted" || in.State == "downloading" || in.State == "downloaded" || in.State == "imported" || in.State == "cancelled" {
		// Acceptance and its event commit with the intent. A retried submission
		// job must not recheck a later subscription revision or replay the event.
		if in.State == "cancelled" {
			return nil
		}
		return a.guardSourceEpisodeReceipt(ctx, in)
	}
	if in.SourceModuleStarted {
		return bad("REVIEW_PLUGIN_DOWNLOAD_UNCONFIRMED", "下载插件已调用，结果尚未提交，请核对原任务后重新添加")
	}
	if in.SourcePostAddVersion == 1 && in.State == "post_add" {
		if in.ChatDownload || providerNativeMedia(in.Media) {
			frozen, err := a.loadDownloadContext(ctx, "intent", in.ID, in.Hash)
			if err != nil {
				return err
			}
			if err = verifyChatDownloadContext(in, frozen); err != nil {
				return err
			}
		}
		return a.resumeSourcePostAdd(ctx, in, j)
	}
	if len(in.SelectedEpisodes) > 0 && in.State != "planned" {
		// A prior Add/selection may have crossed an external write boundary.
		// Reading that hash back is not evidence that file priorities and Start
		// completed. Preserve the original receipt instead of silently skipping
		// or repeating its post-Add operations after a cold restart.
		return bad("REVIEW_FILE_SELECTION_UNCONFIRMED", "按集下载的添加或文件选择结果尚未确认，请核对原任务记录")
	}
	if in.SourcePostAddVersion != 0 && (in.SourcePostAddVersion != 1 || in.State != "planned") {
		return bad("REVIEW_POST_ADD_UNCONFIRMED", "下载后的原操作结果尚未确认，请核对原任务记录")
	}
	ctx, recognitionErr := a.intentRecognitionContext(ctx, in)
	if recognitionErr != nil {
		return recognitionErr
	}
	if in.SubscriptionID != "" {
		ctx = subscriptionContext(ctx, in.SubscriptionID, in.SubscriptionRevision)
	}
	if e := a.guardSubscriptionContext(ctx); e != nil {
		return e
	}
	if e := a.jobCancelled(ctx, j); e != nil {
		return e
	}
	if in.SubscriptionID != "" {
		var s Subscription
		if e := a.Store.Get(ctx, "subscription", in.SubscriptionID, &s); e != nil {
			return e
		}
		if !a.subscriptionSearchState(ctx, s) || s.Revision != in.SubscriptionRevision {
			return bad("REVIEW_SUBSCRIPTION_CHANGED", "订阅状态或规则变化，请人工核对未提交的下载意图")
		}
		if providerNativeMedia(in.Media) && (mediaKey(s.Media) != mediaKey(in.Media) || s.Season != in.Season) {
			return bad("REVIEW_SUBSCRIPTION_CHANGED", "订阅身份或季号已变化，请重新检查")
		}
	}
	if e := a.guardIntentSeasonExclusions(ctx, in); e != nil {
		return e
	}
	d, e := a.downloader(in.DownloaderID)
	if e != nil {
		return e
	}
	if e = a.guardDownloaderSnapshot(ctx, in); e != nil {
		return e
	}
	if in.DownloaderSnapshot != downloaderSnapshot(d) {
		return bad("REVIEW_DOWNLOADER_CHANGED", "下载器配置已变化，请重新核对预览")
	}
	if e = a.guardIntentDirectory(ctx, in, false); e != nil {
		return e
	}
	frozen, e := a.loadDownloadContext(ctx, "intent", in.ID, in.Hash)
	if e != nil {
		return e
	}
	if err := verifyChatDownloadContext(in, frozen); err != nil {
		return err
	}
	if err := verifyRSSMagnetContext(in, frozen); err != nil {
		return err
	}
	var providerModel json.RawMessage
	if providerNativeMedia(in.Media) {
		providerModel = frozen.Original.Media
	}
	var magnet string
	if in.RSSMagnet || in.ChatMagnet {
		raw, err := a.resolveDownloadMaterial(ctx, in.MaterialRef, materialPurpose, true)
		if err != nil {
			return err
		}
		identity, err := metainfo.MagnetHash(string(raw))
		if err != nil || !sameHash(identity, in.Hash) {
			return bad("REVIEW_MATERIAL_CHANGED", "磁力材料与确认预览不一致")
		}
		magnet = string(raw)
	}
	var latest *originalChatLatestDownloadProof
	if frozen != nil {
		latest = frozen.LatestResource
	}
	if in.LatestResource != (latest != nil) {
		return bad("REVIEW_RESOURCE_CHANGED", "最新资源下载凭据无法核对，请重新刷新")
	}
	var latestResource sites.Resource
	if latest != nil {
		latestResource, e = a.originalChatLatestIntentResource(ctx, in, latest)
		if e != nil {
			return e
		}
	}
	client, e := a.downloadClient(d)
	if e != nil {
		return e
	}
	qualityProof, e := a.qualitySnapshot(ctx, a.Store.DB, "intent", in.ID, in.Hash)
	if e != nil {
		return e
	}
	if qualityProof == nil && in.SubscriptionID != "" {
		var owner Subscription
		if e = a.Store.Get(ctx, "subscription", in.SubscriptionID, &owner); e != nil {
			return e
		}
		if owner.BestVersion {
			return bad("QUALITY_SNAPSHOT_CHANGED", "洗版下载缺少原始授权快照")
		}
	}
	if frozen != nil && frozen.RSSQualityListing != nil {
		if e = a.verifyRSSQualityMagnetAdd(ctx, in, frozen, qualityProof); e != nil {
			return e
		}
	}
	tasks, e := client.List(ctx)
	if e != nil {
		return jobErr("DOWNLOADER_UNAVAILABLE", e)
	}
	for _, task := range tasks {
		if sameHash(task.Hash, in.Hash) && (qualityProof == nil || !qualityProof.BestVersion) {
			if latest != nil {
				if _, e = a.originalChatLatestIntentResource(ctx, in, latest); e != nil {
					return e
				}
				if e = a.guardOrdinarySearchDownloadWrite(ctx, j, in); e != nil {
					return e
				}
			}
			in.Hash = task.Hash
			in.State = "accepted"
			in.UpdatedAt = now()
			a.event(ctx, j, "INFO", "downloads", "reconciled", "下载器已有对应种子，已关联而未重复添加")
			return a.acceptDownload(withSourcePostAddExistingHash(ctx, in), in, j)
		}
	}
	var torrent []byte
	a.materialMu.Lock()
	torrent = a.materials[in.PreviewID]
	a.materialMu.Unlock()
	materialRef := in.MaterialRef
	if materialRef == "" && frozen != nil {
		materialRef = frozen.OriginalMaterialRef
	}
	if magnet == "" && materialRef != "" && (torrent == nil || in.MaterialRef == "") {
		torrent, e = a.resolveMaterial(ctx, materialRef, materialPurpose)
		if e != nil {
			return e
		}
	}
	var preview DownloadPreview
	if e = a.Store.Get(ctx, "download_preview", in.PreviewID, &preview); e != nil {
		return e
	}
	if preview.LatestResource != in.LatestResource || preview.RSSMagnet != in.RSSMagnet {
		return bad("REVIEW_RESOURCE_CHANGED", "最新资源下载凭据无法核对，请重新刷新")
	}
	if preview.ChatDownload != in.ChatDownload || preview.ChatMagnet != in.ChatMagnet || preview.ChatWholeUnscoped != in.ChatWholeUnscoped || in.ChatDownload && !slices.Equal(preview.SelectedEpisodes, in.SelectedEpisodes) {
		return bad("INVALID_DOWNLOAD_CONTEXT", "下载上下文的 Lark 选集无法核对")
	}
	if mediaKey(preview.Media) != mediaKey(in.Media) {
		return bad("INVALID_DOWNLOAD_CONTEXT", "下载预览的媒体身份已变化")
	}
	request := in.Request
	if request.MediaType == "" {
		request = preview.Request
	}
	request.MediaType = in.Media.MediaType
	request.TMDBID = in.Media.ID
	request.Season = in.Season
	request.Episodes = in.Episodes
	request.chatUnscoped = in.ChatWholeUnscoped
	if in.Auto && in.Media.MediaType == "tv" {
		// The check's effective dates were a snapshot. Reapply the unchanged
		// subscription's explicit overrides to current provider data before Add.
		var current Subscription
		if in.SubscriptionID == "" {
			return bad("REVIEW_EPISODE_DATE", "自动剧集下载缺少订阅来源，请人工核对")
		}
		if e = a.Store.Get(ctx, "subscription", in.SubscriptionID, &current); e != nil {
			return e
		}
		season, err := a.importSeason(ctx, in.Media, providerModel, in.Season)
		if err != nil {
			return err
		}
		request.EpisodeDates = map[int]string{}
		for _, episode := range season.Episodes {
			date, skip := effectiveEpisodeDate(current, episode.EpisodeNumber, episode.AirDate)
			if skip && containsInt(in.Episodes, episode.EpisodeNumber) {
				return bad("REVIEW_EPISODE_DATE", "剧集目标已被更新例外跳过，请人工核对")
			}
			request.EpisodeDates[episode.EpisodeNumber] = date
		}
	}
	var target decision.Target
	if providerNativeMedia(in.Media) {
		target, e = providerDownloadTarget(request, in.Media, providerModel, in.Auto)
	} else if frozen != nil && frozen.Original != nil && len(frozen.Original.Media) > 0 && string(frozen.Original.Media) != "null" {
		native, err := a.originalChatFrozenDownloadTarget(in.Media, frozen.Original.Media, frozen.ChatProvider)
		if err != nil {
			return err
		}
		target, e = a.targetMedia(ctx, request, in.Auto, native)
	} else {
		target, e = a.target(ctx, request, in.Auto)
	}
	if e != nil {
		return e
	}
	site, e := a.site(in.SiteID)
	if e != nil {
		return e
	}
	if qualityProof != nil && qualityProof.BestVersion {
		target = qualityEvaluationTarget(target)
	}
	if in.ChatDownload && len(in.SelectedEpisodes) != 0 {
		for _, ep := range in.SelectedEpisodes {
			if !slices.Contains(target.AiredEpisodes, ep) && !slices.Contains(target.AllowEarly, ep) {
				return bad("REVIEW_EPISODE_DATE", "已选剧集的播出日期无法核对")
			}
		}
		target = qualityEvaluationTarget(target)
	}
	seasonProof, e := a.intentSeasonProof(ctx, a.Store.DB, in)
	if e != nil {
		return e
	}
	var sourceResource sites.Resource
	e = a.withSite(ctx, site, in.Auto, func(c *sites.Client) error {
		fresh := latestResource
		if latest == nil {
			query := request.Query
			if query == "" {
				query = in.Media.Title
			}
			result, err := c.Search(ctx, query, request.Page)
			for _, resource := range result.Resources {
				if resource.ID == in.ResourceID {
					fresh = resource
					break
				}
			}
			if fresh.ID == "" {
				if err != nil {
					return err
				}
				return bad("REVIEW_RESOURCE_CHANGED", "提交前未能重新确认资源，请重新预览")
			}
			if err != nil {
				a.log("WARN", "sites", "partial_recheck", "同页其他资源解析不完整；当前资源已独立重新确认", in.WorkflowID, j.ID)
			}
		}
		sourceResource = fresh
		if seasonProof != nil && seasonProof.ChatOrigin != nil {
			if err := validateOriginalChatSeasonListing(ctx, fresh, seasonProof.Requested); err != nil {
				return err
			}
		}
		choice := a.evaluateResourceContext(ctx, fresh, target, decisionPolicy(preview.Policy))
		if seasonProof != nil && seasonProof.ChatOrigin != nil {
			choice.Reasons = originalChatPackListingWarnings(choice.Reasons)
			choice.NeedsConfirmation = len(choice.Reasons) != 0
		}
		if magnet == "" && in.Auto && (request.VerifiedSeasonPack || qualityProof != nil && qualityProof.BestVersion) && a.eligibleAutomaticSeasonPackContext(ctx, fresh, target, preview.Policy) {
			choice.Accepted, choice.NeedsConfirmation, choice.Reasons = true, false, []string{}
		}
		newReason := false
		for _, reason := range choice.Reasons {
			found := false
			for _, old := range preview.Warnings {
				if old == reason {
					found = true
					break
				}
			}
			if !found {
				newReason = true
			}
		}
		if !choice.Accepted || (choice.NeedsConfirmation && (!preview.NeedsConfirmation || newReason)) {
			return bad("REVIEW_POLICY_CHANGED", "资源促销或筛选条件已变化，请重新预览确认")
		}
		if in.ChatMagnet {
			if !in.ChatWholeUnscoped {
				if err := verifyChatMagnetListing(request, choice, seasonProof != nil); err != nil {
					return err
				}
			}
			return actualSizePolicy(fresh.Size, preview.Policy)
		}
		if frozen != nil && frozen.RSSQualityListing != nil {
			if !choice.Accepted || choice.NeedsConfirmation || choice.Season != in.Season || !slices.Equal(choice.Episodes, in.Episodes) {
				return acquisitionEvidence()
			}
			return actualSizePolicy(fresh.Size, preview.Policy)
		}
		if torrent == nil && magnet == "" {
			var err error
			switch {
			case latest != nil && latest.Mode == "rss":
				torrent, err = a.originalChatLatestTorrent(ctx, latest, site, c)
			case in.ChatDownload:
				torrent, err = legacyChatDownloadTorrent(ctx, c, in.ResourceID)
			case in.Auto && in.SubscriptionID != "" && (qualityProof == nil || !qualityProof.BestVersion):
				torrent, err = c.SubscriptionTorrent(ctx, in.ResourceID)
			default:
				torrent, err = c.Torrent(ctx, in.ResourceID)
			}
			return err
		}
		return nil
	})
	if e != nil {
		return e
	}
	if qualityProof != nil && qualityProof.BestVersion {
		var owner Subscription
		if e = a.Store.Get(ctx, "subscription", qualityProof.SubscriptionID, &owner); e != nil {
			return e
		}
		owner.Policy = qualityProof.Policy
		priority, err := a.subscriptionResourcePriority(ctx, owner, sourceResource, providerModel)
		if err != nil {
			return err
		}
		if priority != qualityProof.Resource.Priority {
			return bad("QUALITY_PRIORITY_CHANGED", "实际资源优先级在确认后已变化")
		}
	}
	if magnet == "" {
		material, e := metainfo.ParseMaterial(torrent)
		if e != nil || !sameHash(material.Hash, in.Hash) {
			return bad("REVIEW_MATERIAL_CHANGED", "下载材料与确认预览不一致")
		}
		if e = a.guardSeasonMaterial(ctx, in, material); e != nil {
			return e
		}
		if e = actualSizePolicy(material.TotalBytes, preview.Policy); e != nil {
			return e
		}
		if in.Auto && (request.VerifiedSeasonPack || qualityProof != nil && qualityProof.BestVersion && in.Media.MediaType == "tv") {
			if qualityProof != nil && qualityProof.BestVersion {
				target.Episodes = in.Episodes
			}
			if e = a.validateQualityOrAutomaticFiles(ctx, qualityProof, material, target, in.SiteID); e != nil {
				return e
			}
		}
	}
	if e = a.jobCancelled(ctx, j); e != nil {
		return e
	}
	if e = a.guardSubscriptionContext(ctx); e != nil {
		return e
	}
	if e = a.guardIntentSeasonExclusions(ctx, in); e != nil {
		return e
	}
	a.importMu.Lock()
	defer a.importMu.Unlock()
	if e = a.guardAcquisitionSlots(ctx, in); e != nil {
		return e
	}
	if e = a.guardDownloaderSnapshot(ctx, in); e != nil {
		return e
	}
	sourceContext, e := a.prepareDownloadContext(ctx, "intent", in.ID, in.Hash, sourceResource)
	if e != nil {
		return e
	}
	if frozen != nil {
		sourceContext.RSSMagnet = frozen.RSSMagnet
		sourceContext.RSSQualityListing = frozen.RSSQualityListing
		sourceContext.ChatMagnet = frozen.ChatMagnet
		sourceContext.ChatOrigin = frozen.ChatOrigin
		sourceContext.ChatProvider = frozen.ChatProvider
		sourceContext.ChatWholeUnscoped = frozen.ChatWholeUnscoped
		sourceContext.ProviderSubscription = frozen.ProviderSubscription
		sourceContext.LatestResource = frozen.LatestResource
		sourceContext.SourceMeta = append(json.RawMessage(nil), frozen.SourceMeta...)
		sourceContext.OrdinaryFailureFingerprint = frozen.OrdinaryFailureFingerprint
		sourceContext.Original = frozen.Original
	}
	if sourceContext.Original == nil {
		if e = a.completeOriginalDownloadContext(ctx, &sourceContext, Candidate{Resource: sourceResource}, in.Media, nil); e != nil {
			return e
		}
	}
	origin := "Manual"
	if sourceContext.ChatOrigin != nil {
		origin = sourceContext.ChatOrigin.Source
		// Freeze the known native result before Add. A verified post-Add receipt
		// can recover this context without claiming a plugin module succeeded.
		sourceContext.OriginalDownloader, e = json.Marshal(d.Name)
		if e != nil {
			return e
		}
		sourceContext.OriginalLayout = json.RawMessage(`"Original"`)
	} else if in.SubscriptionAcquisition != "" {
		acquisition, err := a.readAcquisition(ctx, a.Store.DB, in.SubscriptionAcquisition)
		if err != nil {
			return err
		}
		origin = acquisition.Source
	} else if in.SubscriptionID != "" {
		var subscription Subscription
		if e = a.Store.Get(ctx, "subscription", in.SubscriptionID, &subscription); e != nil {
			return e
		}
		raw, err := a.subscriptionSourceProjection(ctx, subscription)
		if err != nil {
			return err
		}
		origin, e = subscriptionAcquisitionSource(raw)
		if e != nil {
			return e
		}
	}
	var eventSelection []int
	if len(in.SelectedEpisodes) > 0 {
		eventSelection = in.SelectedEpisodes
	}
	in.DownloadPath, e = a.originalResourceDownload(ctx, &sourceContext, effectiveIntentDownloadPath(in, d), eventSelection, origin, in.SourceDownloader, client)
	if e != nil {
		return e
	}
	if grant, _ := ctx.Value(originalChatPausedSearchKey{}).(originalChatPausedSearchGrant); grant.app == a {
		// A mutable resource hook may have outlived this paused revision.
		if e = a.guardSubscriptionContext(ctx); e != nil {
			return e
		}
	}
	if latest != nil {
		if _, e = a.originalChatLatestIntentResource(ctx, in, latest); e != nil {
			return e
		}
	}
	if e = a.guardIntentDirectory(ctx, in, false); e != nil {
		return e
	}
	release, e := a.beginWrite()
	if e != nil {
		return e
	}
	defer release()
	if in.LarkInbox != "" {
		return bad("PLUGIN_ADAPTER_UNAVAILABLE", "旧插件下载任务尚未适配标准模块")
	}
	ordinaryRejection := j.Kind == "download" && j.ParentJobID != "" && in.Auto && in.SubscriptionAcquisition == "" && qualityProof != nil && !qualityProof.BestVersion
	if ordinaryRejection && sourceContext.OrdinaryFailureFingerprint == "" {
		// Legacy contexts may predate the selected fingerprint. Resolve that
		// older source only now, before invoking the downloader.
		sourceContext.OrdinaryFailureFingerprint, e = a.legacyOrdinarySubscriptionRejectionFingerprint(ctx, in, site)
		if e != nil {
			return e
		}
	}
	in.State = "submitting"
	in.UpdatedAt = now()
	sourceContext.OriginalDownloadDir, sourceContext.OriginalMaterialRef = effectiveIntentDownloadPath(in, d), materialRef
	if e = a.stageIntentDownload(ctx, in, &sourceContext, torrent); e != nil {
		return e
	}
	if e := a.guardAcquisitionChild(ctx, j, in); e != nil {
		return e
	}
	requestAdd := download.AddRequest{Torrent: torrent, Magnet: magnet, SavePath: effectiveIntentDownloadPath(in, d), Paused: len(in.SelectedEpisodes) > 0, Tags: []string{"light-media"}}
	var episodes any
	if len(in.SelectedEpisodes) > 0 {
		episodes = in.SelectedEpisodes
	}
	var postAddErr error
	category, categorySet := originalDownloadContextCategory(&sourceContext)
	module, e := a.originalDownload(ctx, d, requestAdd, originalDownloadOptions{Category: category, CategorySet: categorySet, Cookie: site.Cookie, Episodes: episodes, Downloader: in.SourceDownloader, Media: &in.Media, BeforeInvoke: func() error {
		if e := a.guardOrdinarySearchDownloadWrite(ctx, j, in); e != nil {
			return e
		}
		in.SourceModuleStarted = true
		return a.Store.Put(ctx, "intent", in.ID, in)
	}}, func(options originalDownloadOptions) (download.AddResult, error) {
		if e := a.guardOrdinarySearchDownloadWrite(ctx, j, in); e != nil {
			return download.AddResult{}, e
		}
		if in.SourceModuleStarted || options.CategorySet {
			requestAdd.SourceCategorySet = true
			if category, ok := options.Category.(string); ok {
				requestAdd.SourceCategory = &category
			}
		}
		result, addErr := client.Add(ctx, requestAdd)
		if addErr != nil {
			return result, addErr
		}
		in.Hash = result.Hash
		in.State, in.UpdatedAt = "post_add", now()
		if postAddErr = a.Store.Put(ctx, "intent", in.ID, in); postAddErr == nil {
			ctx, postAddErr = a.applySourceIntentPostAdd(ctx, client, result, in)
		}
		return result, postAddErr
	})
	if postAddErr != nil {
		return postAddErr
	}
	if e != nil {
		if module.Declared {
			in.State, in.Error, in.UpdatedAt = "failed", a.clean(e.Error()), now()
			if saveErr := a.Store.Put(ctx, "intent", in.ID, in); saveErr != nil {
				return saveErr
			}
			return jobErr("REVIEW_PLUGIN_DOWNLOAD_FAILED", e)
		}
		if download.MutationRejected(e) && ordinaryRejection {
			return a.rejectOrdinarySubscriptionDownload(ctx, j, in, origin, e)
		}
		if in.ChatDownload && download.MutationRejected(e) {
			return jobErr(originalChatAddRejectedCode, e)
		}
		if download.MutationNotStarted(e) || download.MutationRejected(e) {
			in.State, in.Error, in.UpdatedAt = "planned", a.clean(e.Error()), now()
			if saveErr := a.Store.Put(ctx, "intent", in.ID, in); saveErr != nil {
				return saveErr
			}
			return jobErr("REVIEW_DOWNLOAD_REJECTED", e)
		}
		in.State = "reconcile_pending"
		in.Error = a.clean(e.Error())
		_ = a.Store.Put(ctx, "intent", in.ID, in)
		if in.ChatDownload {
			return jobErr(originalChatAddUnknownCode, e)
		}
		return jobErr("DOWNLOAD_RECONCILE_PENDING", e)
	}
	result := module.Added
	if module.Override {
		if e = verifyOriginalDownloadTask(ctx, client, in.Hash, result.Hash, requestAdd.SavePath); e != nil {
			return e
		}
		if !module.CoreAccepted {
			// The module owns its post-Add work. Observe its real task just as
			// the pre-existing-hash branch does; never synthesize an Add receipt.
			ctx = withSourcePostAddExistingHash(ctx, in)
		}
	}
	in.State = "accepted"
	in.Hash = result.Hash
	in.Error = ""
	in.UpdatedAt = now()
	a.materialMu.Lock()
	delete(a.materials, in.PreviewID)
	a.materialMu.Unlock()
	a.event(ctx, j, "INFO", "downloads", "accepted", "下载器已接收，后续按稳定Hash跟踪")
	sourceContext.OriginalDownloader = module.Downloader
	sourceContext.OriginalLayout = module.Layout
	a.invalidateDownloadInstances()
	return a.acceptDownloadWithContext(ctx, in, j, &sourceContext)
}
func sameHash(a, b string) bool {
	a = strings.ToLower(a)
	b = strings.ToLower(b)
	return a == b || (len(a) == 40 && len(b) == 64 && a == b[:40]) || (len(b) == 40 && len(a) == 64 && b == a[:40])
}

func actualSizePolicy(size int64, p Policy) error {
	if (p.MinBytes > 0 && size < p.MinBytes) || (p.MaxBytes > 0 && size > p.MaxBytes) {
		return bad("REVIEW_ACTUAL_SIZE", "种子实际文件总大小不符合大小筛选规则，请重新选择资源")
	}
	return nil
}
func (a *App) downloadList(ctx context.Context, selector string, limit, offset int) (any, error) {
	intents, e := a.downloadIntentRecords(ctx, limit, offset)
	if e != nil {
		return nil, e
	}
	instances, e := a.downloadInstances(ctx, selector)
	if e != nil {
		return nil, e
	}
	native, e := a.nativeDownloadRecords(ctx, limit, offset)
	if e != nil {
		return nil, e
	}
	return map[string]any{"intents": intents, "instances": instances, "native_downloads": native}, nil
}

// downloadListCompact returns only the fields used by the operations table and
// omits the large plugin source_torrent documents. The legacy full listing
// remains for callers that need the complete intent and native records.
// downloadAnnotations returns the minimal fields the resource pages use to
// mark an already requested resource. It avoids sending full intents and
// plugin task documents just to build a site/resource state map.
func (a *App) downloadAnnotations(ctx context.Context) (any, error) {
	items := []map[string]any{}
	for _, kind := range []string{"intent", "native_download"} {
		rows, err := a.Store.reader().QueryContext(ctx, `SELECT json_object(
			'site_id',json_extract(payload,'$.site_id'),
			'resource_id',json_extract(payload,'$.resource_id'),
			'state',state
		) FROM downloadhistory INDEXED BY download_list
		WHERE record_kind=? ORDER BY updated_at DESC,uid LIMIT 200`, kind)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw []byte
			var item map[string]any
			if err = rows.Scan(&raw); err != nil {
				rows.Close()
				return nil, err
			}
			if err = json.Unmarshal(raw, &item); err != nil {
				rows.Close()
				return nil, err
			}
			items = append(items, item)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return map[string]any{"items": items}, nil
}

func (a *App) downloadListCompact(ctx context.Context, selector string, limit, offset int) (any, error) {
	if offset < 0 {
		offset = 0
	}
	rows, e := a.Store.reader().QueryContext(ctx, `SELECT json_object(
		'id',uid,
		'hash',json_extract(payload,'$.hash'),
		'downloader_id',json_extract(payload,'$.downloader_id'),
		'state',state,
		'progress',json_extract(payload,'$.progress'),
		'resource_title',json_extract(payload,'$.resource_title'),
		'download_path',json_extract(payload,'$.download_path'),
		'error',json_extract(payload,'$.error'),
		'material_state',json_extract(payload,'$.material_state'),
		'material_ref',json_extract(payload,'$.material_ref'),
		'media',json_object('title',json_extract(payload,'$.media.title'))
	) FROM downloadhistory INDEXED BY download_list
	WHERE record_kind='intent' ORDER BY updated_at DESC,uid LIMIT ? OFFSET ?`, boundedListLimit(limit, 200), offset)
	if e != nil {
		return nil, e
	}
	intents, e := scanPayloadRows(rows)
	if e != nil {
		return nil, e
	}
	instances, e := a.downloadInstancesCompact(ctx, selector)
	if e != nil {
		return nil, e
	}
	return map[string]any{"intents": intents, "instances": instances}, nil
}

// The cards describe only visible downloading tasks. The legacy listing still
// exposes complete intents for callers that use its download review workflow.
func compactDownloadSourceTorrent(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return raw
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return raw
	}
	keep := map[string]bool{"name": true, "title": true, "media": true, "season_episode": true, "left_time": true, "size": true, "upspeed": true, "dlspeed": true}
	out := make(map[string]json.RawMessage, len(keep))
	for key, value := range fields {
		if keep[key] {
			out[key] = value
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return encoded
}

func (a *App) downloadCards(ctx context.Context, selector string) (any, error) {
	instances, err := a.downloadInstances(ctx, selector)
	if err != nil {
		return nil, err
	}
	hashes := []string{}
	for _, instance := range instances {
		tasks, _ := instance["tasks"].([]download.Task)
		for i := range tasks {
			// The card view only reads these source fields. Do not ship the full
			// plugin torrent document for every task on every page poll.
			tasks[i].SourceTorrent = compactDownloadSourceTorrent(tasks[i].SourceTorrent)
			hashes = append(hashes, strings.ToLower(tasks[i].Hash))
		}
		instance["tasks"] = tasks
	}
	records := []json.RawMessage{}
	if len(hashes) > 0 {
		keys, _ := json.Marshal(hashes)
		records, err = a.Store.listRecordPayloads(ctx, `SELECT json_object('downloader_id',downloader,'hash',download_hash,'state',state,'media',json_extract(payload,'$.media'),'season',json_extract(payload,'$.season'),'episodes',json_extract(payload,'$.episodes')) FROM downloadhistory WHERE downloader=? AND lower(download_hash) IN (SELECT value FROM json_each(?)) AND record_kind IN ('intent','native_download') AND state IS NOT 'cancelled' ORDER BY CASE record_kind WHEN 'intent' THEN 0 ELSE 1 END,updated_at DESC,uid`, selector, string(keys))
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"instances": instances, "intents": records}, nil
}

func (a *App) downloadInstances(ctx context.Context, selector string) ([]map[string]any, error) {
	return a.downloadInstancesMode(ctx, selector, false)
}

// downloadInstancesMode polls the plugin modules and core downloader clients
// for the tasks visible on the download page. Enabled downloaders are polled
// concurrently so one slow daemon does not add its latency to every other tab.
func (a *App) downloadInstancesMode(ctx context.Context, selector string, compact bool) ([]map[string]any, error) {
	moduleRows, useCore, e := a.originalDownloadingTorrents(ctx, selector)
	if e != nil {
		return nil, e
	}
	downloaders := []DownloaderConfig{}
	for _, d := range a.Settings().Downloaders {
		if selector != "" && d.ID != selector {
			continue
		}
		if !downloaderEnabled(d) {
			continue
		}
		downloaders = append(downloaders, d)
	}
	entries := make([]map[string]any, len(downloaders))
	errs := make([]error, len(downloaders))
	var wg sync.WaitGroup
	for i := range downloaders {
		wg.Add(1)
		go func(i int, d DownloaderConfig) {
			defer wg.Done()
			entries[i], errs[i] = a.downloadInstanceEntry(ctx, d, selector, moduleRows, useCore, compact)
		}(i, downloaders[i])
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func (a *App) downloadInstanceEntry(ctx context.Context, d DownloaderConfig, selector string, moduleRows []json.RawMessage, useCore, compact bool) (map[string]any, error) {
	owned, e := a.downloaderTaskOwnership(ctx, d.ID)
	entry := map[string]any{"id": d.ID, "name": d.Name, "tasks": []download.Task{}}
	if e == nil {
		visible := []download.Task{}
		for _, row := range moduleRows {
			task, match, err := originalDownloadingTask(row, d, selector != "")
			if err != nil {
				return nil, err
			}
			if match && owned.contains(task) {
				visible = append(visible, task)
			}
		}
		if useCore {
			var c *download.Client
			c, e = a.downloadClient(d)
			var tasks []download.Task
			if e == nil {
				tasks, e = c.ListDownloading(ctx)
			}
			if e == nil {
				for _, task := range tasks {
					if owned.contains(task) {
						visible = append(visible, task)
					}
				}
			}
		}
		if compact {
			for i := range visible {
				visible[i].SourceTorrent = nil
			}
		}
		entry["tasks"] = visible
	}
	if e != nil {
		entry["error"] = a.clean(e.Error())
	}
	return entry, nil
}

const (
	// downloadInstancesFreshFor bounds how long a compact operations poll is
	// reused without refreshing in the background.
	downloadInstancesFreshFor      = 2 * time.Second
	downloadInstancesRetryAfter    = 2 * time.Second
	downloadInstancesRefreshBudget = 15 * time.Second
	downloadInstancesCacheLimit    = 8
)

// downloadInstanceCacheEntry holds the last successful poll for one effective
// downloader configuration. Only the compact operations view uses the cache;
// other callers always poll synchronously and receive their own copy.
type downloadInstanceCacheEntry struct {
	instances  []map[string]any
	fetchedAt  time.Time
	retryAfter time.Time
	loading    bool
	done       chan struct{}
	err        error
}

// downloadInstancesCacheKey fingerprints the effective downloader selection so
// edited or disabled downloaders never reuse an older poll. Only the digest is
// retained; credentials are never stored in the cache key.
func (a *App) downloadInstancesCacheKey(selector string) string {
	settings := a.Settings()
	downloaders := []DownloaderConfig{}
	for _, d := range settings.Downloaders {
		if selector != "" && d.ID != selector {
			continue
		}
		if !downloaderEnabled(d) {
			continue
		}
		downloaders = append(downloaders, d)
	}
	raw, _ := json.Marshal(struct {
		Selector    string
		Downloaders []DownloaderConfig
		PluginEpoch uint64
	}{selector, downloaders, a.Store.pluginInstallationEpoch.Load()})
	return tokenHash(string(raw))
}

// downloadInstancesCompact serves the operations table's instance strip. A
// cached poll is returned immediately; stale entries are refreshed in the
// background without delaying the response. A cold key loads synchronously
// (sharing one in-flight poll between concurrent callers) so the page never
// reports a fabricated "0 connected instances" state; the downloader clients
// themselves apply their request deadlines.
func (a *App) downloadInstancesCompact(ctx context.Context, selector string) ([]map[string]any, error) {
	key := a.downloadInstancesCacheKey(selector)
	a.Store.downloadInstanceCacheMu.Lock()
	if a.Store.downloadInstanceCache == nil {
		a.Store.downloadInstanceCache = map[string]*downloadInstanceCacheEntry{}
	}
	entry := a.Store.downloadInstanceCache[key]
	now := time.Now()
	if entry != nil && entry.instances != nil {
		result := entry.instances
		if now.Sub(entry.fetchedAt) >= downloadInstancesFreshFor && !entry.loading && !now.Before(entry.retryAfter) {
			a.startDownloadInstancesRefreshLocked(selector, entry)
		}
		a.Store.downloadInstanceCacheMu.Unlock()
		return result, nil
	}
	if entry == nil {
		a.pruneDownloadInstanceCacheLocked()
		entry = &downloadInstanceCacheEntry{}
		a.Store.downloadInstanceCache[key] = entry
	}
	if !entry.loading && !now.Before(entry.retryAfter) {
		a.startDownloadInstancesRefreshLocked(selector, entry)
	}
	done := entry.done
	a.Store.downloadInstanceCacheMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	a.Store.downloadInstanceCacheMu.Lock()
	defer a.Store.downloadInstanceCacheMu.Unlock()
	if entry.instances != nil {
		return entry.instances, nil
	}
	if entry.err != nil {
		return nil, entry.err
	}
	return []map[string]any{}, nil
}

// startDownloadInstancesRefreshLocked starts one background poll for entry.
// The caller holds downloadInstanceCacheMu; the network calls themselves run
// outside the lock and only the result write re-acquires it.
func (a *App) startDownloadInstancesRefreshLocked(selector string, entry *downloadInstanceCacheEntry) {
	entry.loading = true
	entry.done = make(chan struct{})
	done := entry.done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), downloadInstancesRefreshBudget)
		defer cancel()
		instances, err := a.downloadInstancesMode(ctx, selector, true)
		a.Store.downloadInstanceCacheMu.Lock()
		entry.loading = false
		entry.done = nil
		if err == nil {
			entry.instances = instances
			entry.fetchedAt = time.Now()
			entry.retryAfter = time.Time{}
			entry.err = nil
		} else {
			// Keep a stale successful poll for reads; back off before retrying.
			entry.err = err
			entry.retryAfter = time.Now().Add(downloadInstancesRetryAfter)
		}
		close(done)
		a.Store.downloadInstanceCacheMu.Unlock()
	}()
}

func (a *App) pruneDownloadInstanceCacheLocked() {
	if len(a.Store.downloadInstanceCache) < downloadInstancesCacheLimit {
		return
	}
	oldestKey := ""
	var oldest time.Time
	for key, entry := range a.Store.downloadInstanceCache {
		if entry.loading {
			continue
		}
		if oldestKey == "" || entry.fetchedAt.Before(oldest) {
			oldestKey, oldest = key, entry.fetchedAt
		}
	}
	if oldestKey != "" {
		delete(a.Store.downloadInstanceCache, oldestKey)
	}
}

// invalidateDownloadInstances forces the next compact read to poll again after
// a mutation this process performed (task actions, accepted downloads).
func (a *App) invalidateDownloadInstances() {
	a.Store.downloadInstanceCacheMu.Lock()
	a.Store.downloadInstanceCache = nil
	a.Store.downloadInstanceCacheMu.Unlock()
}
func (a *App) downloadAction(ctx context.Context, key, action string) error {
	var probe Intent
	if e := a.Store.Get(ctx, "intent", key, &probe); e != nil {
		return e
	}
	unlock := a.lockDownloader(probe.DownloaderID)
	defer unlock()
	var in Intent
	if e := a.Store.Get(ctx, "intent", key, &in); e != nil {
		return e
	}
	d, e := a.downloader(in.DownloaderID)
	if e != nil {
		return e
	}
	c, e := a.downloadClient(d)
	if e != nil {
		return e
	}
	switch action {
	case "start", "pause", "verify", "remove_keep_data":
	default:
		return bad("INVALID_ACTION", "未知下载操作")
	}
	// The operations page reloads immediately after an action; never serve the
	// pre-action task snapshot as a cache hit.
	a.invalidateDownloadInstances()
	var moduleErr error
	if action == "remove_keep_data" {
		tasks, err := c.List(ctx)
		if err != nil {
			return err
		}
		found := false
		for _, t := range tasks {
			if sameHash(t.Hash, in.Hash) {
				found = true
				in.Hash = t.Hash
				break
			}
		}
		if found {
			var applied bool
			applied, moduleErr = a.originalDownloaderControl(ctx, d, in.Hash, action, func() error {
				return c.Control(ctx, in.Hash, action)
			})
			if moduleErr != nil && !applied {
				return moduleErr
			}
		}
	} else {
		_, moduleErr = a.originalDownloaderControl(ctx, d, in.Hash, action, func() error {
			return c.Control(ctx, in.Hash, action)
		})
		if moduleErr != nil {
			return moduleErr
		}
	}
	if action == "remove_keep_data" {
		in.State = "cancelled"
		in.UpdatedAt = now()
		tx, e := a.Store.DB.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if e = txPut(ctx, tx, "intent", in.ID, in); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM reservations WHERE intent_id=?`, in.ID); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE jobs SET state='cancelled',generation=generation+1,updated_at=? WHERE kind IN ('download','lark_download') AND json_extract(payload,'$.id')=? AND state='queued'`, now(), in.ID); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		return moduleErr
	}
	a.log("INFO", "downloads", action, "管理员操作下载任务", in.WorkflowID, "")
	return moduleErr
}

// pollActiveIntentStates mirrors the intent states that are still in flight and
// must always be loaded by the download poll.
const pollActiveIntentStates = "'accepted','downloading','downloaded','reconcile_pending'"

func (a *App) pollDownloads(ctx context.Context) error {
	// Discover the polled downloaders with ids only; pollDownloaderInstance
	// loads its own intent set. Candidates come from intents alone: any
	// downloader with an in-flight or imported intent. Imported history is not
	// bounded to recent rows because TransferChain's all-history-hit fallback
	// must still find an old intent after newer imports pushed it out of any
	// LIMIT window. Directory rules are deliberately not a source here:
	// pollDirectoryFilesFor lists every referenced downloader itself and
	// records directory status, so a rule without any intent no longer pays for
	// a second, empty List RPC.
	rows, e := a.Store.DB.QueryContext(ctx, `SELECT DISTINCT downloader FROM downloadhistory
		WHERE record_kind='intent' AND downloader IS NOT NULL
		AND (state IN (`+pollActiveIntentStates+`) OR state='imported')`)
	if e != nil {
		return e
	}
	instances := map[string]struct{}{}
	for rows.Next() {
		var instance string
		if e = rows.Scan(&instance); e != nil {
			rows.Close()
			return e
		}
		instances[instance] = struct{}{}
	}
	if e = rows.Err(); e != nil {
		rows.Close()
		return e
	}
	rows.Close()
	for instance := range instances {
		if e := a.pollDownloaderInstance(ctx, instance); e != nil {
			return e
		}
	}
	return nil
}

// pollDownloaderIntents loads the intents that still apply to one downloader:
// every in-flight intent plus imported intents that can still need the 已整理
// tag for a task currently listed by the downloader. The imported lookup is
// not bounded to recent history: an old intent must still be found after newer
// imports pushed it out of any LIMIT window (TransferChain's all-history-hit
// fallback). SQL narrows candidates by downloader/state and the 40/64 hash
// prefix rule; the downloadTaskIndex check below stays the authoritative
// matcher. pendingTag carries only untagged, complete tasks, so imported
// intents for already-tagged torrents are never decoded.
func (a *App) pollDownloaderIntents(ctx context.Context, instance string, tasks downloadTaskIndex, pendingTag []download.Task) ([]Intent, error) {
	query := `SELECT payload FROM downloadhistory WHERE record_kind='intent' AND downloader=?
		AND (state IN (` + pollActiveIntentStates + `)`
	args := []any{instance}
	if predicate, candidates := downloadTaskImportedFilter(pendingTag); predicate != "" {
		query += ` OR (state='imported' AND ` + predicate + `)`
		args = append(args, candidates...)
	}
	query += `) ORDER BY updated_at DESC,uid`
	raw, e := a.Store.listRecordPayloads(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	out := []Intent{}
	for _, b := range raw {
		var in Intent
		if json.Unmarshal(b, &in) != nil {
			continue
		}
		// The SQL predicate only selects hash candidates; confirm with the same
		// 40/64 prefix rule the poll has always used before acting on a row.
		if in.State == "imported" && len(tasks.matches(in.Hash)) == 0 {
			continue
		}
		out = append(out, in)
	}
	return out, nil
}

// downloadTaskTagged reports whether the task already carries the 已整理 tag
// that marks its files as organized.
func downloadTaskTagged(task download.Task) bool {
	for _, tag := range task.Tags {
		if strings.TrimSpace(tag) == "已整理" {
			return true
		}
	}
	return false
}

// downloadTaskImportedFilter builds the SQL candidate predicate for imported
// intents whose hash can match one of tasks under sameHash's 40/64 prefix rule.
// It is a superset: callers confirm each candidate with
// downloadTaskIndex.matches. Exact keys cover full hashes and the 40-character
// intent hashes that prefix a 64-character task hash; the prefix predicate
// covers 64-character intent hashes that prefix a 40-character task hash.
func downloadTaskImportedFilter(tasks []download.Task) (string, []any) {
	if len(tasks) == 0 {
		return "", nil
	}
	exact := map[string]struct{}{}
	prefixed := map[string]struct{}{}
	for _, task := range tasks {
		hash := strings.ToLower(task.Hash)
		switch len(hash) {
		case 0:
			continue
		case 64:
			exact[hash] = struct{}{}
			exact[hash[:40]] = struct{}{}
		case 40:
			exact[hash] = struct{}{}
			prefixed[hash] = struct{}{}
		default:
			exact[hash] = struct{}{}
		}
	}
	if len(exact) == 0 && len(prefixed) == 0 {
		return "", nil
	}
	// Pass each set through json_each instead of one placeholder per hash: a
	// downloader with thousands of untagged seeds would otherwise exceed
	// SQLite's variable limit and fail the whole poll.
	parts := []string{}
	args := []any{}
	if len(exact) > 0 {
		keys := make([]string, 0, len(exact))
		for key := range exact {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		raw, _ := json.Marshal(keys)
		parts = append(parts, "lower(download_hash) IN (SELECT value FROM json_each(?))")
		args = append(args, string(raw))
	}
	if len(prefixed) > 0 {
		keys := make([]string, 0, len(prefixed))
		for key := range prefixed {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		raw, _ := json.Marshal(keys)
		parts = append(parts, "(length(download_hash)=64 AND substr(lower(download_hash),1,40) IN (SELECT value FROM json_each(?)))")
		args = append(args, string(raw))
	}
	return strings.Join(parts, " OR "), args
}

func (a *App) pollDownloaderInstance(ctx context.Context, instance string) error {
	unlock := a.lockDownloader(instance)
	defer unlock()

	d, e := a.downloader(instance)
	if e != nil {
		return nil
	}
	client, e := a.downloadClient(d)
	if e != nil {
		return nil
	}
	tasks, e := client.List(ctx)
	a.recordDirectoryDownloaderStatus(ctx, instance, e)
	if e != nil {
		// Imported intents are terminal history; a failed List must not write
		// poll errors into them. The failure path loads in-flight intents only,
		// so they keep the old saveIntentError behavior.
		active, listErr := a.pollDownloaderIntents(ctx, instance, downloadTaskIndex{}, nil)
		if listErr != nil {
			return listErr
		}
		for _, in := range active {
			_ = a.saveIntentError(ctx, in.ID, a.clean(e.Error()))
		}
		return nil
	}
	taskIndex := newDownloadTaskIndex(tasks)
	// Imported intents can only change anything while a matching task is still
	// untagged and complete; already-tagged seeds must not be decoded each poll.
	// A nil pendingTag keeps the steady state (all seeds tagged) allocation-free.
	var pendingTag []download.Task
	for _, task := range tasks {
		if task.Progress >= 1 && !downloadTaskTagged(task) {
			pendingTag = append(pendingTag, task)
		}
	}
	intents, e := a.pollDownloaderIntents(ctx, instance, taskIndex, pendingTag)
	if e != nil {
		return e
	}
	if len(intents) == 0 {
		return nil
	}
	for _, in := range intents {
		for _, t := range taskIndex.matches(in.Hash) {
			if in.State == "imported" {
				// Pinned TransferChain's all-history-hit fallback retries an
				// untagged completed torrent without republishing its files.
				if !downloadTaskTagged(t) && t.Progress >= 1 && !a.paused() {
					if err := a.markOriginalTorrentCompleted(ctx, in); err != nil {
						a.log("WARN", "imports", "torrent_completion_check_failed", a.clean(err.Error()), in.WorkflowID, "")
					}
				}
				break
			}
			// A pending reconciliation whose receipt never arrived is
			// recovered from downloader evidence before progress is read:
			// otherwise the guard below rejects every observation and the
			// finished torrent is never adopted.
			if advanced, e := a.confirmReconciledAcceptance(ctx, in, t); e != nil {
				a.log("WARN", "downloads", "acceptance_reconcile_failed", a.clean(e.Error()), in.WorkflowID, "")
			} else if advanced {
				if err := a.Store.Get(ctx, "intent", in.ID, &in); err != nil {
					break
				}
			}
			latest, terminal, err := a.saveIntentProgress(ctx, in.ID, t)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				message := a.clean(err.Error())
				_ = a.saveIntentError(ctx, in.ID, message)
				a.recordDirectoryIntentError(ctx, in, err)
				a.log("WARN", "downloads", "intent_poll_failed", message, in.WorkflowID, "")
				break
			}
			if terminal {
				break
			}
			in = latest
			if in.State == "downloaded" && in.DownloaderID != "" {
				if err = a.guardDownloaderSnapshot(ctx, in); err != nil {
					_ = a.saveIntentError(ctx, in.ID, a.clean(err.Error()))
					a.recordDirectoryIntentError(ctx, in, err)
					continue
				}
			}
			if in.State == "downloaded" {
				stepCtx := ctx
				if parent, err := scanJob(a.Store.DB.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE kind IN ('download','lark_download') AND json_extract(payload,'$.id')=? ORDER BY created_at DESC LIMIT 1`, in.ID)); err == nil {
					stepCtx = a.traceContext(ctx, in.WorkflowID, parent.ID, parent.RequestID)
				}
				if err = a.bindCompletedDirectory(stepCtx, &in, t, d); err != nil {
					if missingDownloadRule(err) {
						// No directory rule was selected for this download: leave
						// the completed source in its download directory. A later
						// rule or an explicit manual organize can still claim it.
						if in.Error != "" {
							_ = a.saveIntentError(ctx, in.ID, "")
						}
						continue
					}
					a.recordDirectoryIntentError(ctx, in, err)
					_ = a.saveIntentError(ctx, in.ID, a.clean(err.Error()))
					continue
				}
				if in.ImportPlanID != "" && !a.paused() {
					if e = a.resumeCompletedPlan(stepCtx, &in); e != nil {
						a.log("WARN", "imports", "plan_waiting", e.Error(), in.WorkflowID, "")
					}
				}
				if in.ImportPlanID == "" && !a.paused() {
					if e = a.planCompletedDownload(stepCtx, client, d, &in, t); e != nil {
						in.Error = a.clean(e.Error())
						_ = a.saveIntentError(ctx, in.ID, in.Error)
						a.recordDirectoryIntentError(ctx, in, e)
						a.log("WARN", "imports", "download_needs_review", in.Error, in.WorkflowID, "")
					}
				}
			}
			break
		}
	}
	return nil
}

func (a *App) planCompletedDownload(ctx context.Context, c *download.Client, d DownloaderConfig, in *Intent, task download.Task) (resultErr error) {
	if e := a.guardDownloaderSnapshot(ctx, *in); e != nil {
		return e
	}
	if in.DownloaderSnapshot != downloaderSnapshot(d) {
		return bad("REVIEW_DOWNLOADER_CHANGED", "下载器配置已变化，请重新核对预览")
	}
	if e := a.bindCompletedDirectory(ctx, in, task, d); e != nil {
		return e
	}
	if in.ImportPlanID != "" {
		return a.resumeCompletedPlan(ctx, in)
	}
	files, e := c.Files(ctx, in.Hash)
	if e != nil {
		return e
	}
	// Establish the entire local source set before recording preparation
	// failures. A partial listing/file or a disconnected downloader is not a
	// failed file transfer, even if an earlier file has bad numbering.
	known, sourceErr := a.completedDownloadSourcePlan(ctx, d, *in, task, files)
	// Quality selection may intentionally leave other package files absent or
	// incomplete. Preserve that path's per-selected-file readiness checks; an
	// incomplete source set simply does not authorize synthetic failure rows.
	preparing := sourceErr == nil
	defer func() {
		if preparing && completedDownloadPreparationFailure(resultErr) && ctx.Err() == nil {
			if err := a.recordCompletedDownloadPreparationFailure(ctx, in, known, resultErr); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	ctx, e = a.intentRecognitionContext(ctx, *in)
	if e != nil {
		return e
	}
	category, e := a.completedDownloadCategory(ctx, *in)
	if e != nil {
		return e
	}
	known.Category = category
	var providerMedia json.RawMessage
	var recoveredEpisodes []media.Episode
	if in.ChatWholeUnscoped {
		providerMedia, recoveredEpisodes, e = a.recoverCompletedUnscopedMedia(ctx, *in)
	} else {
		providerMedia, e = a.completedProviderDownloadMedia(ctx, *in)
	}
	if e != nil {
		return e
	}
	if len(providerMedia) > 0 {
		var classified struct {
			Category string `json:"category"`
		}
		_ = json.Unmarshal(providerMedia, &classified)
		known.Category = classified.Category
	}
	seasonProof, e := a.intentSeasonProof(ctx, a.Store.DB, *in)
	if e != nil {
		return e
	}
	var recoveredFiles map[string]downloadScopedFile
	if in.ChatWholeUnscoped {
		recoveredFiles, e = a.completedUnscopedFiles(ctx, *in, providerMedia, recoveredEpisodes, files)
		if e != nil {
			return e
		}
	} else if in.RSSMagnet || in.ChatMagnet {
		if e = a.verifyCompletedDownloadMagnet(ctx, *in, files, seasonProof); e != nil {
			return e
		}
		if seasonProof != nil {
			seasonProof.Files, e = a.measureCompletedSeasonMagnet(ctx, *in, seasonProof, files)
			if e != nil {
				return e
			}
		}
	}
	mode := in.ImportMode
	if mode == "" {
		mode = "hardlink"
	}
	request := ImportRequest{MediaType: in.Media.MediaType, TMDBID: in.Media.ID, RootID: in.RootID, Mode: mode, IntentID: in.ID, WorkflowID: in.WorkflowID}
	request.originalDownloadCategory = category
	request.originalRecoveredWhole = in.ChatWholeUnscoped
	if len(providerMedia) > 0 {
		request.providerIdentity, request.originalResolvedMedia = in.Media, providerMedia
	}
	qualityProof, e := a.qualitySnapshot(ctx, a.Store.DB, "intent", in.ID, in.Hash)
	if e != nil {
		return e
	}
	request.qualityReplacement = qualityProof != nil && qualityProof.BestVersion
	if in.DirectoryID != "" {
		rule, ruleErr := a.getDirectory(in.DirectoryID)
		if ruleErr != nil {
			return ruleErr
		}
		request.Renaming, request.Scraping, request.LibraryTypeFolder = rule.Renaming, rule.Scraping, rule.LibraryTypeFolder
	}
	rules := in.Request.Mappings
	request.Mappings = rules
	var completedScope []downloadScopedFile
	for _, f := range files {
		if !isVideo(f.Path) {
			continue
		}
		if qualityProof != nil && in.Media.MediaType == "tv" {
			selected, err := a.qualityCompletedFileSelected(ctx, *in, f.Path, providerMedia)
			if err != nil {
				return err
			}
			if !selected {
				full, _ := mapDownloaderPath(a.Settings(), d, filepath.Join(task.DownloadDir, filepath.FromSlash(f.Path)))
				for i := range known.Files {
					if known.Files[i].Source == full {
						known.Files = append(known.Files[:i], known.Files[i+1:]...)
						break
					}
				}
				continue
			}
		}
		if sourceErr != nil {
			if _, err := a.completedDownloadSourcePlan(ctx, d, *in, task, []download.File{f}); err != nil {
				return err
			}
		}
		full, e := mapDownloaderPath(a.Settings(), d, filepath.Join(task.DownloadDir, filepath.FromSlash(f.Path)))
		if e != nil {
			return e
		}
		parsed := a.parseMediaNameContext(ctx, filepath.Base(f.Path))
		entry := ImportFileRequest{Path: full}
		if in.ChatWholeUnscoped {
			scoped := recoveredFiles[f.Path]
			entry.Season, entry.SeasonExplicit, entry.Episodes = scoped.Season, true, scoped.Episodes
			scoped.Path = full
			completedScope = append(completedScope, scoped)
		} else if seasonProof != nil {
			scoped, ok := seasonScopeForFile(seasonProof, f.Path)
			if !ok || scoped.Size != f.Size {
				return seasonScopeError()
			}
			entry.Season, entry.Episodes = scoped.Season, qualityCopyNote(scoped.Episodes)
		} else if in.Media.MediaType == "tv" {
			if parsed.Original == nil {
				continue
			}
			season, e := a.importSeason(ctx, in.Media, providerMedia, in.Season)
			if e != nil {
				return e
			}
			known := []media.Episode{}
			for _, ep := range season.Episodes {
				known = append(known, media.Episode{Season: in.Season, Episode: ep.EpisodeNumber})
			}
			resolved := media.Resolve(mediaKey(in.Media), decision.AliasSeasonNumbering(in.Media, in.Season, *parsed.Original), media.Source{Site: in.SiteID}, rules, known, nil)
			if resolved.Status != media.Parsed {
				continue
			}
			valid := true
			for _, ep := range resolved.Standard {
				if ep.Season != in.Season || !containsInt(in.Episodes, ep.Episode) {
					valid = false
				}
				entry.Episodes = append(entry.Episodes, ep.Episode)
			}
			if !valid {
				continue
			}
			entry.Season = in.Season
		}
		request.Files = append(request.Files, entry)
		for i := range known.Files {
			if known.Files[i].Source == entry.Path {
				known.Files[i].Season, known.Files[i].Episodes = entry.Season, append([]int{}, entry.Episodes...)
			}
		}
	}
	covered := map[media.Episode]bool{}
	for _, f := range request.Files {
		for _, ep := range f.Episodes {
			covered[media.Episode{Season: f.Season, Episode: ep}] = true
		}
	}
	scopes := []downloadSeasonScope{{in.Season, in.Episodes}}
	if seasonProof != nil {
		scopes = seasonProof.Scopes
	}
	if in.Media.MediaType == "tv" {
		for _, scope := range scopes {
			for _, ep := range scope.Episodes {
				if !covered[media.Episode{Season: scope.Season, Episode: ep}] {
					return bad("REVIEW_DOWNLOAD_COVERAGE", "下载完成文件未覆盖所有目标，请手动整理核对")
				}
			}
		}
	}
	if len(request.Files) == 0 {
		return bad("REVIEW_DOWNLOAD_FILES", "下载文件需要手动识别或集号修正")
	}
	plan, e := a.previewImport(ctx, request)
	if e != nil {
		if plan.Media.Title != "" {
			known.Media = plan.Media
		}
		if plan.Category != "" {
			known.Category = plan.Category
		}
		return e
	}
	// A formed plan uses the existing blocked/admission failure path.
	preparing = false
	if seasonProof != nil && seasonProof.Magnet {
		if e = a.saveCompletedSeasonMagnet(ctx, *in, seasonProof.Files); e != nil {
			return e
		}
	}
	if in.ChatWholeUnscoped {
		e = a.saveCompletedUnscopedPlan(ctx, in, plan, completedScope)
	} else {
		in.ImportPlanID = plan.ID
		e = a.Store.Put(ctx, "intent", in.ID, *in)
	}
	if e != nil {
		return e
	}
	return a.enqueueCompletedImportFiles(ctx, plan)
}
func mapPath(p string, mappings []PathMapping) (string, error) {
	p = filepath.Clean(p)
	best := -1
	dest := ""
	for _, m := range mappings {
		if within(m.From, p) && len(m.From) > best {
			rel, e := filepath.Rel(m.From, p)
			if e != nil {
				return "", e
			}
			dest = filepath.Join(m.To, rel)
			best = len(m.From)
		}
	}
	if best < 0 {
		return "", bad("PATH_MAPPING_REQUIRED", "下载器目录尚未映射到应用可见目录")
	}
	return dest, nil
}
func containsInt(xs []int, n int) bool {
	for _, x := range xs {
		if x == n {
			return true
		}
	}
	return false
}
func (a *App) ensureNotExcluded(ctx context.Context, m catalog.Media, season int, episodes []int) error {
	keys := episodes
	if len(keys) == 0 {
		keys = []int{0}
	}
	for _, n := range keys {
		var rule struct {
			Blocked bool `json:"blocked"`
		}
		e := a.Store.Get(ctx, "exclusion", fmt.Sprintf("%s:%d:%d", mediaKey(m), season, n), &rule)
		if e == nil && rule.Blocked {
			return bad("EXCLUDED_CONTENT", "该内容已被排除自动获取和整理，请先显式解除")
		}
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
	}
	return nil
}

func (a *App) resumeCompletedPlan(ctx context.Context, in *Intent) error {
	var plan ImportPlan
	if e := a.Store.Get(ctx, "import_plan", in.ImportPlanID, &plan); e != nil {
		return e
	}
	return a.enqueueCompletedImportFiles(ctx, plan)
}

func (a *App) saveIntentProgress(ctx context.Context, key string, t download.Task) (Intent, bool, error) {
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return Intent{}, false, e
	}
	defer tx.Rollback()
	var b []byte
	if e = tx.QueryRowContext(ctx, `SELECT payload FROM downloadhistory WHERE uid=?`, key).Scan(&b); e != nil {
		return Intent{}, false, e
	}
	var in Intent
	if e = json.Unmarshal(b, &in); e != nil {
		return in, false, e
	}
	if in.State == "imported" || in.State == "cancelled" {
		return in, true, nil
	}
	previousState := in.State
	nextState := "downloading"
	if t.Progress >= 1 && t.TotalSize > 0 && t.Completed >= t.TotalSize {
		nextState = "downloaded"
	}
	if in.Hash == t.Hash && in.Progress == t.Progress && in.State == nextState {
		return in, false, nil
	}
	in.Hash = t.Hash
	in.Progress = t.Progress
	in.State = nextState
	in.UpdatedAt = now()
	if e = txPut(ctx, tx, "intent", key, in); e != nil {
		return in, false, e
	}
	if in.State == "downloaded" && previousState != "downloaded" {
		if e = recordDomainEventTx(ctx, tx, DomainEvent{SchemaVersion: 1, EventID: domainEventID("download.completed", in.ID), Type: "download.completed", OccurredAt: now(), WorkflowID: in.WorkflowID, MediaID: mediaKey(in.Media), IntentID: in.ID, Purpose: in.Purpose}); e != nil {
			return in, false, e
		}
	}
	return in, false, tx.Commit()
}

func (a *App) saveIntentError(ctx context.Context, key, message string) error {
	_, e := a.Store.DB.ExecContext(ctx, `UPDATE downloadhistory SET payload=json_set(payload,'$.error',?,'$.updated_at',?),updated_at=? WHERE uid=? AND state NOT IN ('imported','cancelled')`, message, now(), now(), key)
	return e
}
