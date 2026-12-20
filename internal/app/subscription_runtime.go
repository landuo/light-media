package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/media"
	"light-media/internal/sites"
	"light-media/internal/subscriptiondefaults"
	"light-media/internal/torrentfilter"
)

type SubscriptionRequest struct {
	SourceName         json.RawMessage `json:"name,omitempty"`
	SourceYear         json.RawMessage `json:"year,omitempty"`
	MediaSource        string          `json:"media_source,omitempty"`
	MediaID            string          `json:"media_id,omitempty"`
	MediaKey           string          `json:"mediaid,omitempty"`
	source             *sourceSubscriptionOrigin
	BestVersion        *bool `json:"best_version"`
	BestVersionFull    *bool `json:"best_version_full"`
	SearchIMDbID       *bool `json:"search_imdbid"`
	ManualTotalEpisode *bool `json:"manual_total_episode"`
	qualityDefaults    subscriptiondefaults.Object
	CustomWords        json.RawMessage     `json:"custom_words,omitempty"`
	Keyword            string              `json:"keyword"`
	SiteIDs            []string            `json:"site_ids"`
	TotalEpisodes      int                 `json:"total_episodes"`
	DirectoryID        string              `json:"directory_id"`
	DownloadPath       string              `json:"download_path"`
	TargetScope        string              `json:"target_scope"`
	StartEpisode       int                 `json:"start_episode"`
	MediaType          string              `json:"media_type"`
	TMDBID             int64               `json:"tmdb_id"`
	Media              catalog.Media       `json:"media"`
	Season             int                 `json:"season"`
	Episodes           []int               `json:"episodes"`
	Excluded           []int               `json:"excluded"`
	Policy             Policy              `json:"policy"`
	Schedule           Schedule            `json:"schedule"`
	Mappings           []media.MappingRule `json:"mappings"`
	DownloaderID       string              `json:"downloader_id"`
	RootID             string              `json:"root_id"`
	State              string              `json:"state"`
	EpisodeDates       map[int]string      `json:"episode_dates"`
	AllowEarly         []int               `json:"allow_early"`
	Revision           int                 `json:"revision"`
}
type subscriptionGuardKey struct{}
type subscriptionIdentity struct {
	ID       string
	Revision int
}

func subscriptionContext(ctx context.Context, key string, revision int) context.Context {
	return context.WithValue(ctx, subscriptionGuardKey{}, subscriptionIdentity{key, revision})
}
func (a *App) guardSubscriptionContext(ctx context.Context) error {
	if identity, ok := ctx.Value(subscriptionGuardKey{}).(subscriptionIdentity); ok {
		return a.guardSubscription(ctx, identity.ID, identity.Revision)
	}
	return nil
}
func (a *App) guardSubscription(ctx context.Context, key string, revision int) error {
	return a.guardSubscriptionState(ctx, key, revision, "")
}

func (a *App) guardSubscriptionState(ctx context.Context, key string, revision int, expected string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if a.paused() {
		return &APIError{"AUTOMATION_PAUSED", "自动化已暂停", 409}
	}
	// The guard runs before every candidate download and only needs the state
	// and revision. Decoding the whole subscription (episode lists, dates,
	// mappings) for that check dominated the search window's Store.Get cost.
	var raw string
	if e := a.Store.reader().QueryRowContext(ctx, `SELECT json_extract(payload,'$.state','$.revision') FROM subscribe WHERE uid=?`, key).Scan(&raw); e != nil {
		return fmt.Errorf("record subscription/%s: %w", key, e)
	}
	var pair []json.RawMessage
	if e := json.Unmarshal([]byte(raw), &pair); e != nil || len(pair) != 2 {
		return fmt.Errorf("record subscription/%s: invalid state projection", key)
	}
	var state string
	var current int
	if e := json.Unmarshal(pair[0], &state); e != nil {
		return fmt.Errorf("record subscription/%s: %w", key, e)
	}
	if e := json.Unmarshal(pair[1], &current); e != nil {
		return fmt.Errorf("record subscription/%s: %w", key, e)
	}
	s := Subscription{ID: key, State: state, Revision: current}
	allowed := a.subscriptionSearchState(ctx, s)
	if expected != "" {
		allowed = s.State == expected
	}
	if !allowed || s.Revision != revision {
		return bad("REVIEW_SUBSCRIPTION_CHANGED", "订阅已修改、暂停或取消，本轮检查已失效")
	}
	return nil
}
func subscriptionNumbers(values []int) ([]int, error) {
	if len(values) > 10000 {
		return nil, bad("INVALID_EPISODES", "集号数量过多")
	}
	out := append([]int{}, values...)
	sort.Ints(out)
	for i, n := range out {
		if n < 1 || n > 9999 || (i > 0 && out[i-1] == n) {
			return nil, bad("INVALID_EPISODES", "集号须为1至9999且不重复")
		}
	}
	return out, nil
}
func validateSubscriptionPolicy(p Policy) error {
	if p.FilterParams != nil {
		if err := torrentfilter.Validate(*p.FilterParams); err != nil {
			return bad("INVALID_POLICY", "质量、分辨率、特效或附加筛选规则无效")
		}
	}
	if len(p.FilterGroups) > 1000 {
		return bad("INVALID_POLICY", "优先级规则组数量超出上限")
	}
	for _, name := range p.FilterGroups {
		if len(name) > 512 || strings.ContainsAny(name, "\x00\r\n") {
			return bad("INVALID_POLICY", "优先级规则组名称无效")
		}
	}
	if p.MinSeeders < 0 || p.MinBytes < 0 || p.MaxBytes < 0 || (p.MaxBytes > 0 && p.MinBytes > p.MaxBytes) {
		return bad("INVALID_POLICY", "做种人数或体积范围无效")
	}
	legacy := []string{}
	if p.FilterParams == nil || p.FilterParams.Include == nil {
		legacy = append(legacy, p.Include)
	}
	if p.FilterParams == nil || p.FilterParams.Exclude == nil {
		legacy = append(legacy, p.Exclude)
	}
	for _, v := range legacy {
		if len(v) > 512 {
			return bad("INVALID_POLICY", "筛选正则过长")
		}
		if _, e := regexp.Compile(v); e != nil {
			return bad("INVALID_POLICY", "筛选正则无效")
		}
	}
	return nil
}
func (a *App) saveSubscription(ctx context.Context, key string, in SubscriptionRequest) (saved Subscription, resultErr error) {
	sourceInputSHA := tokenHash(string(mustCleanSeedJSON(larkSourceSubscriptionInput(in))))
	customWords, wordsErr := subscriptionWordsInput(in.CustomWords)
	if wordsErr != nil {
		return Subscription{}, wordsErr
	}
	var snapshot Subscription
	if key != "" {
		if e := a.Store.Get(ctx, "subscription", key, &snapshot); e != nil {
			return Subscription{}, e
		}
	}
	if in.MediaType == "" {
		in.MediaType = in.Media.MediaType
	}
	if in.TMDBID == 0 {
		in.TMDBID = in.Media.ID
	}
	providerSource, providerID, e := subscriptionProviderIdentity(in)
	if e != nil {
		return Subscription{}, e
	}
	if providerSource == "themoviedb" {
		tmdbID, _ := strconv.ParseInt(providerID, 10, 64)
		if in.TMDBID != 0 && in.TMDBID != tmdbID {
			return Subscription{}, invalidSubscriptionProvider()
		}
		in.TMDBID, providerSource, providerID = tmdbID, "", ""
	}
	if snapshot.ID == "" && in.source == nil && in.TMDBID == 0 && providerSource != "" {
		// A source identity that resolves to exactly one TMDB media becomes a
		// normal TMDB subscription; ambiguous results keep the provider path.
		if resolved, ok := a.resolveSubscriptionAltIdentity(ctx, providerSource, in.MediaType, providerID); ok {
			in.TMDBID, in.Media = resolved.ID, resolved
			in.MediaSource, in.MediaID, in.MediaKey = "", "", ""
			providerSource, providerID = "", ""
		}
	}
	if snapshot.ID != "" {
		if in.MediaType == "" {
			in.MediaType = snapshot.Media.MediaType
		}
		if in.TMDBID == 0 {
			in.TMDBID = snapshot.Media.ID
		}
		if providerSource == "" {
			providerSource, providerID = snapshot.Media.ProviderSource, snapshot.Media.ProviderID
		}
		if in.MediaType != snapshot.Media.MediaType || in.TMDBID != snapshot.Media.ID ||
			providerSource != snapshot.Media.ProviderSource || providerID != snapshot.Media.ProviderID {
			return Subscription{}, bad("SUBSCRIPTION_IDENTITY_CHANGED", "请为另一部作品创建新订阅")
		}
		if in.State == "" {
			in.State = snapshot.State
		}
	}
	identity := catalog.Media{MediaType: in.MediaType, ID: in.TMDBID, ProviderSource: providerSource, ProviderID: providerID}
	var m catalog.Media
	var providerEpisodes []int
	if providerSource != "" {
		if !providerNativeMedia(identity) {
			return Subscription{}, invalidSubscriptionProvider()
		}
		if snapshot.ID != "" && snapshot.Season == in.Season && in.source == nil {
			// Editing keeps the identity and season already stored. MoviePilot's
			// update path is local: it never re-reads the provider for a save.
			m = snapshot.Media
			providerEpisodes = slices.Clone(snapshot.ProviderEpisodes)
		} else {
			var info sourceMediaInformation
			if in.source != nil {
				if mediaKey(in.Media) != mediaKey(identity) {
					return Subscription{}, larkEvidenceError()
				}
				info.MediaInfo = in.source.MediaInfo
			} else {
				info, e = a.recognizeProviderSubscriptionMedia(ctx, identity, nil)
				if e != nil {
					return Subscription{}, e
				}
			}
			m, e = subscriptionProviderMedia(info, providerSource, providerID, in.MediaType)
			if e != nil {
				return Subscription{}, e
			}
			providerEpisodes = subscriptionProviderEpisodes(info.MediaInfo, in.Season)
			if len(providerEpisodes) == 0 && snapshot.Season == in.Season {
				providerEpisodes = slices.Clone(snapshot.ProviderEpisodes)
			}
		}
	} else if in.source != nil && len(in.source.MediaInfo) > 0 {
		if in.Media.ID != in.TMDBID || in.Media.MediaType != in.MediaType {
			return Subscription{}, larkEvidenceError()
		}
		m = in.Media
	} else if snapshot.ID != "" {
		// The stored identity was already authenticated above; an edit must not
		// depend on a fresh provider request. A still-fresh cached detail keeps
		// the displayed metadata current without making the save wait on TMDB.
		m = snapshot.Media
		if cached, ok := a.freshCachedMedia(ctx, in.MediaType, in.TMDBID); ok {
			m = cached
		}
	} else {
		m, e = a.media(ctx, in.MediaType, in.TMDBID)
		if e != nil {
			return Subscription{}, e
		}
	}
	if e = normalizeSubscriptionScope(&in, snapshot, m.MediaType); e != nil {
		return Subscription{}, e
	}
	if snapshot.ID == "" {
		if e = validateSubscriptionPolicy(in.Policy); e != nil {
			return Subscription{}, e
		}
		if in.source != nil {
			in.qualityDefaults = in.source.Defaults
		}
		if e = a.applySubscriptionQualityDefaults(ctx, &in, m.MediaType); e != nil {
			return Subscription{}, e
		}
	}
	if in.TotalEpisodes < 0 || in.TotalEpisodes > 9999 || in.TotalEpisodes > 0 && in.TotalEpisodes < in.StartEpisode {
		return Subscription{}, bad("INVALID_TOTAL_EPISODES", "总集数须大于等于开始集数，且不超过9999")
	}
	if len(in.SiteIDs) > 128 {
		return Subscription{}, bad("INVALID_SITES", "订阅站点数量超限")
	}
	in.Keyword = strings.TrimSpace(in.Keyword)
	if len([]rune(in.Keyword)) > 200 || strings.ContainsAny(in.Keyword, "\x00\r\n") {
		return Subscription{}, bad("INVALID_KEYWORD", "搜索关键词须在200字以内")
	}
	seenSites := map[string]bool{}
	for _, key := range in.SiteIDs {
		if seenSites[key] {
			return Subscription{}, bad("INVALID_SITES", "订阅站点不能重复")
		}
		seenSites[key] = true
		found := false
		for _, site := range a.Settings().Sites {
			if site.ID == key {
				found = true
				break
			}
		}
		if !found && !(snapshot.ID != "" && in.State == "paused" && slices.Contains(snapshot.SiteIDs, key)) {
			return Subscription{}, bad("INVALID_SITES", "订阅选择的站点不存在")
		}
	}
	schedule, e := normalizeSchedule(in.Schedule)
	if e != nil {
		return Subscription{}, e
	}
	if e = validateSubscriptionPolicy(in.Policy); e != nil {
		return Subscription{}, e
	}
	episodes, e := subscriptionNumbers(in.Episodes)
	if e != nil {
		return Subscription{}, e
	}
	excluded, e := subscriptionNumbers(in.Excluded)
	if e != nil {
		return Subscription{}, e
	}
	early, e := subscriptionNumbers(in.AllowEarly)
	if e != nil {
		return Subscription{}, e
	}
	known := map[int]bool{}
	initialEpisodeDates := map[int]string{}
	if m.MediaType == "movie" {
		if in.Season != 0 || len(episodes)+len(excluded)+len(early) > 0 || len(in.Mappings) > 0 || len(in.EpisodeDates) > 0 {
			return Subscription{}, bad("INVALID_MOVIE_SUBSCRIPTION", "电影订阅不能设置季集或剧集映射")
		}
	} else {
		if in.Season < 1 || in.Season > 99 {
			return Subscription{}, bad("INVALID_SEASON", "请选择标准季号")
		}
		// MoviePilot's update path only writes the submitted fields. Editing the
		// same season therefore never resolves the season again, so a cold or
		// failing provider cannot turn "保存" into a slow, canceled request.
		skipEpisodeCheck := snapshot.ID != "" && snapshot.Season == in.Season
		if !skipEpisodeCheck {
			if providerNativeMedia(m) {
				for _, ep := range providerEpisodes {
					known[ep] = true
				}
			} else {
				season, e := a.season(ctx, m.ID, in.Season)
				if e != nil {
					return Subscription{}, e
				}
				for _, ep := range season.Episodes {
					known[ep.EpisodeNumber] = true
					initialEpisodeDates[ep.EpisodeNumber] = ep.AirDate
				}
			}
			for _, values := range [][]int{episodes, excluded, early} {
				for _, ep := range values {
					if !known[ep] {
						return Subscription{}, bad("UNKNOWN_EPISODE", "订阅集号必须已被元数据确认")
					}
				}
			}
			for ep := range in.EpisodeDates {
				if !known[ep] {
					return Subscription{}, bad("UNKNOWN_EPISODE", "自定义播出日期不能创造元数据之外的集")
				}
			}
			for _, x := range schedule.Exceptions {
				if x.Episode > 0 && !known[x.Episode] {
					return Subscription{}, bad("UNKNOWN_EPISODE", "例外集号尚未被元数据确认")
				}
			}
		}
		for _, date := range in.EpisodeDates {
			if _, e := parseDay(date, shanghai()); e != nil {
				return Subscription{}, e
			}
		}
	}
	if len(in.Mappings) > 128 {
		return Subscription{}, bad("INVALID_MAPPING", "映射规则过多")
	}
	for _, r := range in.Mappings {
		if e := r.Validate(); e != nil || r.MediaID != mediaKey(m) || r.TargetSeason != in.Season {
			return Subscription{}, bad("INVALID_MAPPING", "映射规则须匹配此作品及标准季")
		}
	}
	destination := directoryDestination{}
	preservePausedDestination := snapshot.ID != "" && in.State == "paused" && in.DownloaderID == snapshot.DownloaderID && in.DownloadPath == snapshot.DownloadPath && in.DirectoryID == snapshot.DirectoryID && in.RootID == snapshot.RootID
	if preservePausedDestination {
		// Pausing an existing subscription is local even after a referenced
		// connection/rule has been disabled or removed. Activation revalidates it.
		destination = directoryDestination{Path: snapshot.DownloadPath, Root: snapshot.RootID, Rule: DirectoryRule{ID: snapshot.DirectoryID}}
	} else {
		d, connectionErr := a.downloader(in.DownloaderID)
		if connectionErr != nil && (in.DownloaderID != "" || len(a.Settings().Downloaders) > 0) {
			return Subscription{}, connectionErr
		}
		if in.DownloadPath != "" || in.DirectoryID != "" || in.RootID != "" {
			// Subscription defaults are preferences, not a current daemon snapshot.
			// Resolve/freeze the actual default only when a download is submitted.
			if in.RootID == "" {
				d.SharedPaths = true
			}
			destination, e = a.resolveDownloadDestinationContext(ctx, d, in.DirectoryID, in.DownloadPath, in.RootID, m.MediaType)
			if e != nil {
				return Subscription{}, e
			}
		}
	}
	state := in.State
	if state == "" {
		state = "active"
	}
	if state != "active" && state != "paused" {
		return Subscription{}, bad("INVALID_SUBSCRIPTION_STATE", "订阅状态须为active或paused")
	}
	a.subMu.Lock()
	defer a.subMu.Unlock()
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return Subscription{}, e
	}
	defer tx.Rollback()
	var old Subscription
	if key != "" {
		var b []byte
		if e = tx.QueryRowContext(ctx, `SELECT payload FROM subscribe WHERE uid=?`, key).Scan(&b); e != nil {
			return old, e
		}
		if e = json.Unmarshal(b, &old); e != nil {
			return old, e
		}
		if in.Revision > 0 && in.Revision != old.Revision {
			return old, bad("SUBSCRIPTION_CONFLICT", "订阅已被其他操作修改，请刷新后重试")
		}
		if mediaKey(old.Media) != mediaKey(m) {
			return old, bad("SUBSCRIPTION_IDENTITY_CHANGED", "请为另一部作品创建新订阅")
		}
	} else {
		key = id("sub_")
	}
	var oldEventInfo json.RawMessage
	var eventSnapshotErr error
	if old.ID != "" {
		oldEventInfo, eventSnapshotErr = a.subscriptionSourceProjectionReferences(ctx, tx, old, true)
	}
	rows, e := tx.QueryContext(ctx, `SELECT payload FROM subscribe WHERE 1=1`)
	if e != nil {
		return old, e
	}
	duplicate := false
	var duplicateSubscription Subscription
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			rows.Close()
			return old, e
		}
		var other Subscription
		if json.Unmarshal(b, &other) == nil && other.ID != key && !subscriptionStateCancelled(other.State) && mediaKey(other.Media) == mediaKey(m) && other.Season == in.Season {
			duplicate = true
			duplicateSubscription = other
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return old, e
	}
	if duplicate {
		if in.source != nil {
			if e = a.commitUISubscriptionSaveTx(ctx, tx, in.source, sourceInputSHA, duplicateSubscription, true); e != nil {
				return old, e
			}
			return duplicateSubscription, tx.Commit()
		}
		return old, bad("DUPLICATE_SUBSCRIPTION", "该作品及季已有订阅，请编辑现有订阅")
	}
	s := Subscription{ID: key, TargetScope: in.TargetScope, StartEpisode: in.StartEpisode, Media: m, Season: in.Season, Episodes: episodes, Excluded: excluded, EpisodeDates: in.EpisodeDates, AllowEarly: early, Policy: in.Policy, Schedule: schedule, Mappings: in.Mappings, DownloaderID: in.DownloaderID, RootID: destination.Root, DirectoryID: destination.Rule.ID, DownloadPath: destination.Path, State: state, Revision: old.Revision + 1, CreatedAt: old.CreatedAt}
	s.ProviderEpisodes = providerEpisodes
	s.SiteIDs, s.TotalEpisodes = append([]string{}, in.SiteIDs...), in.TotalEpisodes
	applySubscriptionQualityState(&s, old, in)
	s.Keyword = in.Keyword
	if in.source != nil {
		s.SourceContextSHA = tokenHash(string(mustCleanSeedJSON(in.source)))
		s.SourceState, s.SourceNote = in.source.State, sourceSubscriptionNoteClone(in.source.Note)
		s.SourceSearchIMDb = sourceSubscriptionTruth(in.source.Defaults["search_imdbid"])
		if old.ID == "" && s.Media.MediaType == "tv" {
			// Fixed async_add defaults missing lack_episode to total_episode.
			lack := s.TotalEpisodes
			s.LackEpisode = &lack
		}
	}
	if in.DownloadPath == "" && in.DirectoryID == "" && destination.Rule.ID == "" && destination.Root != "" {
		s.DownloadPath = ""
	}
	if s.CreatedAt == "" {
		s.CreatedAt = now()
	}
	if s.EpisodeDates == nil {
		s.EpisodeDates = map[int]string{}
	}
	if s.Mappings == nil {
		s.Mappings = []media.MappingRule{}
	}
	s.LastCheck = old.LastCheck
	if state == "active" && schedule.Mode != "manual" {
		s.NextCheck = now()
		if old.ID == "" {
			// Creation is not an implicit check. Start at the next normal
			// cadence using metadata already loaded for validation, without
			// searching resources or making another provider request.
			dates := []string{}
			for ep := range known {
				if ep < subscriptionStartEpisode(s) || s.TotalEpisodes > 0 && ep > s.TotalEpisodes {
					continue
				}
				if date, skip := effectiveEpisodeDate(s, ep, initialEpisodeDates[ep]); !skip && date != "" {
					dates = append(dates, date)
				}
			}
			s.NextCheck = nextScheduleCheck(schedule, time.Now(), dates).UTC().Format(time.RFC3339Nano)
		}
		s.LastReason = "已安排检查；窗口外仍会补漏旧缺集"
	} else {
		s.LastReason = "已暂停自动检查"
		if schedule.Mode == "manual" {
			s.LastReason = "仅手动检查"
		}
	}
	if e = a.commitUISubscriptionSaveTx(ctx, tx, in.source, sourceInputSHA, s, false); e != nil {
		return s, e
	}
	if e = a.saveSourceSubscriptionOriginTx(ctx, tx, s, in.source); e != nil {
		return s, e
	}
	if e = txPut(ctx, tx, "subscription", key, s); e != nil {
		return s, e
	}
	if e = a.saveSubscriptionWordsTx(ctx, tx, key, customWords); e != nil {
		return s, e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE jobs SET state='cancelled',generation=generation+1,updated_at=? WHERE kind='subscription' AND json_extract(payload,'$.id')=? AND state IN ('queued','running')`, now(), key); e != nil {
		return s, e
	}
	if old.ID == "" && in.source == nil {
		if e = a.recordSubscriptionAddedTx(ctx, tx, s); e != nil {
			return s, e
		}
	}
	var modifiedEvent json.RawMessage
	if old.ID != "" && eventSnapshotErr == nil {
		var currentEventInfo json.RawMessage
		currentEventInfo, eventSnapshotErr = a.subscriptionSourceProjectionReferences(ctx, tx, s, true)
		if eventSnapshotErr == nil {
			modifiedEvent, eventSnapshotErr = standardSubscriptionModifiedPayload(s.ID, oldEventInfo, currentEventInfo, standardSubscriptionEventScene(ctx))
		}
	}
	if e = tx.Commit(); e != nil {
		return s, e
	}
	if old.ID != "" {
		if eventSnapshotErr == nil {
			a.emitStandardBusinessEvent(ctx, "subscribe.modified", modifiedEvent)
		} else {
			a.log("ERROR", "plugins", "subscription_event_snapshot_failed", "订阅已保存，但插件事件快照无法核对", "", "")
		}
	}
	a.logStructured("INFO", "subscriptions", "saved", "保存订阅", logTargetName(jobMediaSubject(s.Media, s.Season, nil)), logResultSuccess, "订阅与更新周期已保存", "", "")
	return s, nil
}

// freshCachedMedia answers from the metadata cache without starting a provider
// request. Subscription edits use it so a refreshed title still appears while
// the save itself remains a local write.
func (a *App) freshCachedMedia(ctx context.Context, kind string, tmdb int64) (catalog.Media, bool) {
	var cached struct {
		At   time.Time     `json:"at"`
		Data catalog.Media `json:"data"`
	}
	if a.Store.Get(ctx, "cache", "media:"+kind+":"+strconv.FormatInt(tmdb, 10), &cached) != nil {
		return catalog.Media{}, false
	}
	if time.Since(cached.At) >= 24*time.Hour || cached.Data.MediaType != kind || cached.Data.ID != tmdb {
		return catalog.Media{}, false
	}
	return cached.Data, true
}

func (a *App) cancelSubscription(ctx context.Context, key string) error {
	return a.cancelSubscriptionWithEvent(ctx, key, true)
}

// The chat command calls SubscribeOper.delete directly in MoviePilot, so it
// shares native cancellation and queue fencing without the Web deletion event.
func (a *App) cancelSubscriptionWithEvent(ctx context.Context, key string, announce bool) error {
	a.subMu.Lock()
	defer a.subMu.Unlock()
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var b []byte
	if e = tx.QueryRowContext(ctx, `SELECT payload FROM subscribe WHERE uid=?`, key).Scan(&b); e != nil {
		return e
	}
	var s Subscription
	if e = json.Unmarshal(b, &s); e != nil {
		return e
	}
	if !announce && s.State != "active" && s.State != "paused" {
		return sql.ErrNoRows
	}
	wasCancelled := subscriptionStateCancelled(s.State)
	var deletedInfo json.RawMessage
	var snapshotErr error
	if announce && !wasCancelled {
		deletedInfo, snapshotErr = a.subscriptionSourceProjectionReferences(ctx, tx, s, true)
	}
	s.State = "cancelled"
	s.Revision++
	s.NextCheck = ""
	s.LastReason = "订阅已取消；已在途下载与做种源保留"
	if e = txPut(ctx, tx, "subscription", key, s); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE jobs SET state='cancelled',generation=generation+1,updated_at=? WHERE kind='subscription' AND json_extract(payload,'$.id')=? AND state IN ('queued','running')`, now(), key); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if announce && !wasCancelled {
		if snapshotErr == nil {
			a.emitStandardBusinessEvent(ctx, "subscribe.deleted", map[string]any{"subscribe_id": key, "subscribe_info": deletedInfo})
		} else {
			a.log("ERROR", "plugins", "subscription_event_snapshot_failed", "订阅已取消，但插件删除事件快照无法核对", "", "")
		}
	}
	return nil
}

type subscriptionCoverage struct {
	Known         []int `json:"known_episodes"`
	Missing       []int `json:"missing_episodes"`
	Library       []int `json:"in_library_episodes"`
	Reserved      []int `json:"reserved_episodes"`
	Excluded      []int `json:"excluded_episodes"`
	Unreleased    []int `json:"unreleased_episodes"`
	UnknownDate   []int `json:"unknown_airdate_episodes"`
	PendingImport []int `json:"pending_import_episodes"`
}

func (a *App) subscriptionCoverage(ctx context.Context, s Subscription, known []int) (subscriptionCoverage, error) {
	return a.subscriptionCoverageWithExistence(ctx, s, known, nil)
}

func (a *App) subscriptionCoverageWithExistence(ctx context.Context, s Subscription, known []int, existence *originalSubscriptionExistence) (subscriptionCoverage, error) {
	return a.subscriptionCoverageLoaded(ctx, s, known, existence, nil)
}

func (a *App) subscriptionCoverageLoaded(ctx context.Context, s Subscription, known []int, existence *originalSubscriptionExistence, snapshot *subscriptionDisplayCoverage) (subscriptionCoverage, error) {
	return a.subscriptionCoverageLoadedAt(ctx, s, known, existence, snapshot, time.Now().In(shanghai()))
}

// A list uses one Shanghai calendar date, and individual checks load the location
// once rather than once per missing episode. Acquisition and schedule rules are unchanged.
func (a *App) subscriptionCoverageLoadedAt(ctx context.Context, s Subscription, known []int, existence *originalSubscriptionExistence, snapshot *subscriptionDisplayCoverage, at time.Time) (subscriptionCoverage, error) {
	known = subscriptionTargetEpisodes(s, known)
	out := subscriptionCoverage{Known: append([]int{}, known...), Missing: []int{}, Library: []int{}, Reserved: []int{}, Excluded: append([]int{}, s.Excluded...), Unreleased: []int{}, UnknownDate: []int{}, PendingImport: []int{}}
	wanted := subscriptionTargetEpisodes(s, s.Episodes)
	if len(s.Episodes) == 0 {
		wanted = known
	}
	if s.Media.MediaType == "movie" {
		wanted = []int{0}
		out.Known = []int{}
	}
	occupied := map[int]bool{}
	reservedSet := map[int]bool{}
	pendingImport := map[int]bool{}
	excludedSet := map[int]bool{}
	dateByEpisode := map[int]string{}
	if snapshot != nil {
		occupied, reservedSet, pendingImport, excludedSet = snapshot.library, snapshot.reserved, snapshot.pending, snapshot.excluded
		dateByEpisode = snapshot.dates
	} else {
		if !existence.replacesLocal() {
			for _, query := range []struct {
				sql  string
				dest map[int]bool
			}{{`SELECT episode FROM asset_slots WHERE media_key=? AND season=?`, occupied}} {
				rows, e := a.Store.reader().QueryContext(ctx, query.sql, mediaKey(s.Media), s.Season)
				if e != nil {
					return out, e
				}
				for rows.Next() {
					var ep int
					if e = rows.Scan(&ep); e != nil {
						rows.Close()
						return out, e
					}
					query.dest[ep] = true
				}
				e = rows.Err()
				rows.Close()
				if e != nil {
					return out, e
				}
			}
		}
		if existence != nil {
			episodes, err := existence.episodes(s)
			if err != nil {
				return out, err
			}
			for _, episode := range episodes {
				occupied[episode] = true
			}
		}
		// Reservations are also the ownership boundary for in-flight downloads. A
		// completed task remains reserved until its import commits an asset slot.
		// Read its persisted intent in the same query; viewing subscriptions never
		// polls downloaders or makes one metadata request per episode.
		rows, e := a.Store.reader().QueryContext(ctx, `SELECT r.episode,COALESCE(i.state,'') FROM reservations r LEFT JOIN downloadhistory i ON i.uid=r.intent_id WHERE r.media_key=? AND r.season=?`, mediaKey(s.Media), s.Season)
		if e != nil {
			return out, e
		}
		for rows.Next() {
			var ep int
			var state string
			if e = rows.Scan(&ep, &state); e != nil {
				rows.Close()
				return out, e
			}
			// A reservation whose intent is gone or terminal no longer describes an
			// in-flight acquisition. Counting it kept a subscribe at "目标已满足"
			// forever: the episode was wanted, reserved by a dead download, and
			// therefore never searched.
			// A finished-but-unorganized download still leaves the episode wanted,
			// but it remains visible as pending import until the transfer commits an
			// asset slot. Only an actually moving transfer holds the reserved slot.
			if state == "downloaded" {
				pendingImport[ep] = true
				continue
			}
			if state != "planned" && state != "accepted" && state != "downloading" && state != "reconcile_pending" {
				continue
			}
			reservedSet[ep] = true
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return out, e
		}
		prefix := fmt.Sprintf("%s:%d:", mediaKey(s.Media), s.Season)
		// Match the exact media/season prefix using the primary-key range, just
		// as the batch display path does; LIKE scans every exclusion of this kind.
		rows, e = a.Store.reader().QueryContext(ctx, `SELECT id,payload FROM media_exclusion WHERE id>=? AND id<?`, prefix, strings.TrimSuffix(prefix, ":")+";")
		if e != nil {
			return out, e
		}
		for rows.Next() {
			var key string
			var b []byte
			if e = rows.Scan(&key, &b); e != nil {
				rows.Close()
				return out, e
			}
			var rule struct {
				Blocked bool `json:"blocked"`
			}
			if e = json.Unmarshal(b, &rule); e != nil {
				rows.Close()
				return out, e
			}
			ep, parseError := strconv.Atoi(strings.TrimPrefix(key, prefix))
			if parseError == nil && rule.Blocked {
				excludedSet[ep] = true
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return out, e
		}
		if s.Media.MediaType == "tv" && !providerNativeMedia(s.Media) {
			var cache struct {
				Data catalog.Season `json:"data"`
			}
			_ = a.Store.Get(ctx, "cache", fmt.Sprintf("season:%d:%d", s.Media.ID, s.Season), &cache)
			for _, ep := range cache.Data.Episodes {
				dateByEpisode[ep.EpisodeNumber] = ep.AirDate
			}
		}
	}
	today := at.Format("2006-01-02")
	for _, ep := range wanted {
		if containsInt(s.Excluded, ep) {
			continue
		}
		if occupied[ep] {
			out.Library = append(out.Library, ep)
		} else if reservedSet[ep] {
			out.Reserved = append(out.Reserved, ep)
			if pendingImport[ep] {
				out.PendingImport = append(out.PendingImport, ep)
			}
		} else {
			if excludedSet[ep] {
				out.Excluded = append(out.Excluded, ep)
				continue
			}
			out.Missing = append(out.Missing, ep)
			if pendingImport[ep] {
				out.PendingImport = append(out.PendingImport, ep)
			}
			// Missing retains its physical-absence meaning for callers. These
			// subsets explain why an absent known episode is not yet available;
			// AllowEarly affects acquisition permission, not its actual air date.
			if s.Media.MediaType == "tv" {
				date, _ := effectiveEpisodeDate(s, ep, dateByEpisode[ep])
				if _, e := parseDay(date, at.Location()); e != nil {
					out.UnknownDate = append(out.UnknownDate, ep)
				} else if date > today {
					out.Unreleased = append(out.Unreleased, ep)
				}
			}
		}
	}
	return out, nil
}
func (a *App) cachedSeasonEpisodes(ctx context.Context, s Subscription) []int {
	if providerNativeMedia(s.Media) {
		return slices.Clone(s.ProviderEpisodes)
	}
	var cache struct {
		Data catalog.Season `json:"data"`
	}
	if a.Store.Get(ctx, "cache", fmt.Sprintf("season:%d:%d", s.Media.ID, s.Season), &cache) != nil {
		return []int{}
	}
	out := []int{}
	for _, ep := range cache.Data.Episodes {
		out = append(out, ep.EpisodeNumber)
	}
	sort.Ints(out)
	return out
}

type subscriptionListEntry struct {
	Subscription
	subscriptionCoverage
	CustomWords string `json:"custom_words"`
}

func (a *App) subscriptionList(ctx context.Context) (any, error) {
	snapshot, e := a.loadSubscriptionDisplay(ctx)
	if e != nil {
		return nil, e
	}
	items := make([]subscriptionListEntry, 0, len(snapshot.subscriptions))
	at := time.Now().In(shanghai())
	for _, sub := range snapshot.subscriptions {
		data := snapshot.coverage[subscriptionDisplayKey(sub)]
		known := data.known
		if providerNativeMedia(sub.Media) {
			known = sub.ProviderEpisodes
		}
		coverage, e := a.subscriptionCoverageLoadedAt(ctx, sub, known, nil, data, at)
		if e != nil {
			return nil, e
		}
		if lack, changed := inventorySubscriptionLack(sub, data.library); changed {
			sub.LackEpisode = &lack
		}
		items = append(items, subscriptionListEntry{Subscription: sub, subscriptionCoverage: coverage, CustomWords: snapshot.words[sub.ID]})
	}
	return map[string]any{"items": items, "total": len(items)}, nil
}

func (a *App) recordSubscriptionCheck(ctx context.Context, s Subscription, reason string, metadataDates []string) error {
	return a.recordSubscriptionCheckLack(ctx, s, reason, metadataDates, -1)
}

// recordSubscriptionCheckLack records the check result and, when lack is known,
// refreshes lack_episode. MoviePilot recomputes it from the library's actual
// missing list on every check (compute_lack_episode); writing it only once when
// the subscription was created left the number frozen — an episode imported later
// never moved it.
func (a *App) recordSubscriptionCheckLack(ctx context.Context, s Subscription, reason string, metadataDates []string, lack int) error {
	a.subMu.Lock()
	defer a.subMu.Unlock()
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT payload FROM subscribe WHERE uid=?", s.ID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var current Subscription
	if err = json.Unmarshal(raw, &current); err != nil {
		return err
	}
	if current.Revision != s.Revision || !a.subscriptionSearchState(ctx, current) {
		return nil
	}
	if lack >= 0 {
		current.LackEpisode = &lack
		if current.Media.MediaType == "tv" && !current.BestVersion {
			library, err := inventorySubscriptionEpisodes(ctx, tx, current)
			if err != nil {
				return err
			}
			if corrected, changed := inventorySubscriptionLack(current, library); changed {
				current.LackEpisode = &corrected
			}
		}
	}
	current.LastCheck = now()
	current.LastReason = reason
	if current.State != "paused" {
		next := nextScheduleCheck(current.Schedule, time.Now(), metadataDates)
		current.NextCheck = ""
		if !next.IsZero() {
			current.NextCheck = next.UTC().Format(time.RFC3339Nano)
		}
	}
	if err = txPut(ctx, tx, "subscription", s.ID, current); err != nil {
		return err
	}
	return tx.Commit()
}

// A failed check must not leave next_check due: the scheduler polls every
// 30 seconds and a provider outage would enqueue the same check forever while
// also filling notifications. Keep the specific failure record when one was
// already written; otherwise move only the scheduling fields forward.
func (a *App) rescheduleFailedSubscriptionCheck(ctx context.Context, s Subscription) {
	if ctx.Err() != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	a.subMu.Lock()
	defer a.subMu.Unlock()
	tx, err := a.Store.DB.BeginTx(writeCtx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	var raw []byte
	if err = tx.QueryRowContext(writeCtx, "SELECT payload FROM subscribe WHERE uid=?", s.ID).Scan(&raw); err != nil {
		return
	}
	var current Subscription
	if json.Unmarshal(raw, &current) != nil || current.Revision != s.Revision || current.State != "active" {
		return
	}
	if current.NextCheck != "" {
		if next, e := time.Parse(time.RFC3339Nano, current.NextCheck); e == nil && next.After(time.Now()) {
			return
		}
	}
	next := nextScheduleCheck(current.Schedule, time.Now(), nil)
	if next.IsZero() {
		return
	}
	current.LastCheck = now()
	current.LastReason = "检查失败，稍后重试"
	current.NextCheck = next.UTC().Format(time.RFC3339Nano)
	if txPut(writeCtx, tx, "subscription", s.ID, current) != nil {
		return
	}
	_ = tx.Commit()
}

func (a *App) checkSubscription(ctx context.Context, j Job, key string, revision int) (err error) {
	phase := "start"
	stageAt := time.Now()
	var seasonMS, scopeMS, coverageMS, searchMS, loopMS int64
	defer func() {
		if err != nil && strings.Contains(err.Error(), "no rows") {
			err = fmt.Errorf("chk[%s]: %w", phase, err)
		}
	}()
	ctx, err = a.originalChatPausedSearchFromJob(ctx, j, key, revision)
	if err != nil {
		return err
	}
	if e := a.guardSubscription(ctx, key, revision); e != nil {
		return e
	}
	if e := a.jobCancelled(ctx, j); e != nil {
		return e
	}
	ctx = subscriptionContext(ctx, key, revision)
	var s Subscription
	if e := a.Store.Get(ctx, "subscription", key, &s); e != nil {
		return e
	}
	defer func() {
		if err != nil {
			a.rescheduleFailedSubscriptionCheck(ctx, s)
		}
	}()
	ctx, recognitionErr := a.subscriptionRecognitionContext(ctx, key, revision)
	if recognitionErr != nil {
		return recognitionErr
	}
	ctx, recognitionErr = a.originalChatLatestContext(ctx, j)
	if recognitionErr != nil {
		return recognitionErr
	}
	if originalChatLatestFromContext(ctx) != nil && !originalChatLatestActive(s) {
		return bad("SUBSCRIPTION_CHANGED", "订阅状态已变化")
	}
	if s.BestVersion {
		return a.checkQualitySubscription(ctx, j, s)
	}
	phase = "rss-own"
	rssOrdinary, err := a.originalChatRSSOwnsSearch(ctx, a.Store.DB, j, s)
	if err != nil {
		return err
	}
	ownedOrdinary := rssOrdinary || originalChatManualSubscriptionJob(j)
	var recovered int
	var recoveredRejections map[string]bool
	if ownedOrdinary {
		// A pristine queued child owns reservations already. Resolve it before
		// coverage could otherwise make the parent skip it after a restart.
		phase = "resume-downloads"
		recovered, recoveredRejections, err = a.resumeOrdinarySearchDownloads(ctx, j, s)
		if err != nil {
			return err
		}
	}
	known := []int{}
	dates := map[int]string{}
	metadataDates := []string{}
	provider := providerNativeMedia(s.Media)
	var season catalog.Season
	if s.Media.MediaType == "tv" && !provider {
		if e := a.guardSubscriptionContext(ctx); e != nil {
			return e
		}
		phase = "season"
		season, err = a.season(ctx, s.Media.ID, s.Season)
		if err != nil {
			_ = a.recordSubscriptionCheck(ctx, s, "元数据暂不可用，下次继续检查", nil)
			return err
		}
	}
	seasonMS = time.Since(stageAt).Milliseconds()
	stageAt = time.Now()
	phase = "completion-scope"
	s, resolved, e := a.refreshOrdinaryCompletionScopeResolved(ctx, s)
	if e != nil {
		var apiErr *APIError
		if errors.As(e, &apiErr) && apiErr.Code == "SUBSCRIPTION_FNOS_INVENTORY_UNAVAILABLE" {
			_ = a.recordSubscriptionCheck(ctx, s, "飞牛影视库存暂不可用，稍后重新核对", nil)
		}
		return e
	}
	episodeScope := s
	scopeMS = time.Since(stageAt).Milliseconds()
	stageAt = time.Now()
	if provider && resolved == nil {
		resolved, e = a.resolveStandardSubscriptionRecognition(ctx, s, nil)
		if e != nil {
			return e
		}
	}
	var originalSearchInfo *sourceMediaInformation
	if resolved != nil {
		originalSearchInfo = &resolved.Information
	}
	if provider {
		if s.Media.MediaType == "tv" {
			season, e = a.importSeason(ctx, s.Media, originalSearchInfo.MediaInfo, s.Season)
			if e != nil {
				return e
			}
			episodeScope = s
		}
	}
	if s.Media.MediaType == "tv" {
		// Keep MoviePilot's start..total range for progress even when the season
		// metadata has not yet listed all episodes.
		start := subscriptionStartEpisode(episodeScope)
		total := episodeScope.TotalEpisodes
		if total <= 0 {
			total = len(season.Episodes)
		}
		for ep := start; ep <= total; ep++ {
			known = append(known, ep)
		}
		for _, ep := range season.Episodes {
			if ep.EpisodeNumber < subscriptionStartEpisode(episodeScope) || episodeScope.TotalEpisodes > 0 && ep.EpisodeNumber > episodeScope.TotalEpisodes {
				continue
			}
			date, skip := effectiveEpisodeDate(episodeScope, ep.EpisodeNumber, ep.AirDate)
			if skip {
				continue
			}
			dates[ep.EpisodeNumber] = date
			if date != "" {
				metadataDates = append(metadataDates, date)
			}
		}
	}
	coverage, e := a.subscriptionCoverageWithExistence(ctx, s, known, originalExistenceFromRecognition(resolved))
	if e != nil {
		return e
	}
	coverageMS = time.Since(stageAt).Milliseconds()
	stageAt = time.Now()
	missing := coverage.Missing
	if len(missing) == 0 {
		if len(coverage.Library) > 0 || len(coverage.Reserved) > 0 {
			return a.requestOrdinarySubscriptionCompletion(ctx, j, s)
		}
		return a.recordSubscriptionCheckLack(ctx, s, "当前没有已播缺集；继续等待元数据和更新窗口", metadataDates, 0)
	}
	allowEarly := s.AllowEarly
	if s.Media.MediaType == "tv" {
		// Keep the full subscription range for progress and completion. A search
		// target can only contain episodes on the current season, including
		// those without an air date. An empty target would request the whole season.
		unlisted := func(ep int) bool {
			_, listed := dates[ep]
			return !listed
		}
		missing = slices.DeleteFunc(slices.Clone(missing), unlisted)
		allowEarly = slices.DeleteFunc(slices.Clone(allowEarly), unlisted)
		if len(missing) == 0 {
			return a.recordSubscriptionCheckLack(ctx, s, "剩余缺集尚无可检查的元数据，等待下次更新", metadataDates, len(coverage.Missing))
		}
	}
	if _, e := a.downloader(s.DownloaderID); e != nil {
		return e
	}
	settings := a.Settings()
	selectedSiteIDs := subscriptionSiteControls(settings.RSSSites, s.SiteIDs)
	enabledSites := 0
	for _, site := range settings.Sites {
		if site.Enabled && (len(selectedSiteIDs) == 0 || slices.Contains(selectedSiteIDs, site.ID)) {
			enabledSites++
		}
	}
	if enabledSites == 0 {
		return a.recordSubscriptionCheck(ctx, s, "订阅选择的站点尚未启用，请在站点管理中启用站点", metadataDates)
	}
	created := recovered
	scheduled := map[int]bool{}
	checkedPacks := map[string]bool{}
	reason := "暂未找到符合筛选条件的资源，下次继续补漏"
	if recovered > 0 {
		reason = "已恢复 " + strconv.Itoa(recovered) + " 个实际下载接收记录"
	}
	if e := a.guardSubscriptionContext(ctx); e != nil {
		return e
	}
	if e := a.jobCancelled(ctx, j); e != nil {
		return e
	}
	query := s.Keyword
	if s.SourceSearchIMDb && s.Media.IMDbID != "" {
		query = s.Media.IMDbID
	}
	searchEpisodes := []int{}
	if s.Media.MediaType == "tv" {
		searchEpisodes = append(searchEpisodes, missing...)
	}
	// Fixed SubscribeChain.search calls SearchChain.process once with the
	// subscription's complete selected-site and missing-episode scope. Reuse
	// that snapshot below; per-episode download admission must not rerun plugin
	// recognition, batch search, filter mutations or MediaInfo.clear.
	sharedRequest := SearchRequest{originalSubscription: &s, originalSearchInfo: originalSearchInfo, Query: query, MediaType: s.Media.MediaType, TMDBID: s.Media.ID, Season: s.Season, Episodes: searchEpisodes, Policy: s.Policy, SiteIDs: selectedSiteIDs, Mappings: s.Mappings, AllowEarly: allowEarly, EpisodeDates: dates}
	phase = "search"
	// MoviePilot fans a subscription keyword search out to every site in
	// parallel; the bounded background pool made 16 sites wait in batches.
	ctx = withSubscribeSearchParallel(ctx)
	result, searchErr := a.originalSubscriptionCandidates(ctx, sharedRequest)
	if e := a.markSubscriptionSearchAttempt(ctx, s); e != nil {
		return e
	}
	if searchErr != nil {
		// A failed aggregate/filter result is diagnostic, not an admitted
		// candidate snapshot. Do not turn partial output into a download.
		result.Candidates = nil
		reason = "站点检查失败，详见任务日志"
		a.event(ctx, j, "WARN", "subscriptions", "search_failed", searchErr.Error())
	}
	searchMS = time.Since(stageAt).Milliseconds()
	stageAt = time.Now()
	for _, status := range result.Sites {
		if status.Status == "failed" {
			reason = "站点访问失败，详见任务日志，下次继续补漏"
		}
	}
	if searchErr == nil && len(result.Candidates) > 0 {
		result.Candidates, e = a.originalSubscriptionResourceSelection(ctx, s, sharedRequest, result.Candidates)
		if e != nil {
			return e
		}
	}
	// A selection callback hands the batch back to the fixed torrent sorter.
	// Keep the existing site loop for ordinary native searches; an actual
	// source Context batch must retain its sorted cross-site candidate order.
	type candidateSource struct {
		site  SiteConfig
		index int
	}
	sources := []candidateSource{}
	selectedBatch := slices.ContainsFunc(result.Candidates, func(candidate Candidate) bool { return len(candidate.originalSelectionContext) > 0 })
	if selectedBatch || ownedOrdinary {
		if ownedOrdinary {
			result.Candidates, e = a.originalChatSortMediaCandidates(ctx, s.Media, result.Candidates)
		} else {
			metas := make([]json.RawMessage, len(result.Candidates))
			for i, candidate := range result.Candidates {
				metas[i] = candidate.originalSelectionMeta
			}
			result.Candidates, _, e = a.larkSortCandidateMetas(ctx, result.Candidates, metas, s.Media)
		}
		if e != nil {
			return e
		}
		for i, candidate := range result.Candidates {
			for _, site := range settings.Sites {
				if site.ID == candidate.Resource.SiteID {
					sources = append(sources, candidateSource{site, i})
					break
				}
			}
		}
	} else {
		for _, site := range settings.Sites {
			sources = append(sources, candidateSource{site, -1})
		}
	}
	failures := newSubscriptionMaterialFailureRound()
	for fingerprint := range recoveredRejections {
		failures.active[fingerprint] = true
	}
	packMissScope := subscriptionPackMissScope(s, missing)
	if err := a.pruneSubscriptionPackMisses(ctx); err != nil {
		return err
	}
	cachedPackMisses := 0
	for _, ep := range missing {
		if scheduled[ep] {
			continue
		}
		episodes := []int{}
		if s.Media.MediaType == "tv" {
			episodes = []int{ep}
		}
		for _, source := range sources {
			site := source.site
			if !site.Enabled || len(selectedSiteIDs) > 0 && !slices.Contains(selectedSiteIDs, site.ID) {
				continue
			}
			if e := a.guardSubscriptionContext(ctx); e != nil {
				return e
			}
			if e := a.jobCancelled(ctx, j); e != nil {
				return e
			}
			request := sharedRequest
			request.Episodes = episodes
			acquired := false
			for candidateIndex, candidate := range result.Candidates {
				if source.index >= 0 && candidateIndex != source.index {
					continue
				}
				if candidate.Resource.SiteID != site.ID {
					continue
				}
				if s.Media.MediaType == "tv" && !originalSelectionAllows(candidate, ep) {
					continue
				}
				pack := s.Media.MediaType == "tv" && automaticPackCandidate(candidate, s.Season)
				if s.Media.MediaType == "tv" && !pack && !slices.Contains(candidate.Episodes, ep) {
					continue
				}
				if (!candidate.Accepted || candidate.NeedsConfirmation) && !pack {
					continue
				}
				previewRequest := request
				if s.Media.MediaType == "tv" && !pack {
					previewRequest.Episodes = []int{}
					for _, wanted := range missing {
						if !scheduled[wanted] && slices.Contains(candidate.Episodes, wanted) && originalSelectionAllows(candidate, wanted) {
							previewRequest.Episodes = append(previewRequest.Episodes, wanted)
						}
					}
				}
				if pack {
					packKey := site.ID + ":" + candidate.Resource.ID
					if checkedPacks[packKey] {
						continue
					}
					checkedPacks[packKey] = true
					previewRequest.Episodes = []int{}
					for _, wanted := range missing {
						if !scheduled[wanted] && originalSelectionAllows(candidate, wanted) {
							previewRequest.Episodes = append(previewRequest.Episodes, wanted)
						}
					}
				}
				if e := a.guardSubscriptionContext(ctx); e != nil {
					return e
				}
				if e := a.jobCancelled(ctx, j); e != nil {
					return e
				}
				fingerprint, e := failures.fingerprint(ctx, a, s, site, candidate, candidateIndex)
				if e != nil {
					return e
				}
				active, checked := failures.active[fingerprint]
				if !checked {
					active, e = a.subscriptionFailureActive(ctx, fingerprint, failures.lookupAt)
					if e != nil {
						return e
					}
					failures.active[fingerprint] = active
					if active {
						a.event(ctx, j, "INFO", "subscriptions", "candidate_cooldown", "订阅候选仍处于取种失败冷却期")
					}
				}
				if active {
					continue
				}
				if pack {
					cached, err := a.subscriptionPackMissCached(ctx, s.ID, packMissScope, site.ID, candidate.Resource.ID)
					if err != nil {
						return err
					}
					if cached {
						cachedPackMisses++
						continue
					}
				}
				phase = "preview"
				knownResource := candidate.Resource
				preview, e := a.previewDownload(ctx, PreviewRequest{SearchRequest: previewRequest, sourceContext: candidate.originalSelectionContext, sourceMeta: candidate.originalSelectionMeta, subscriptionFailureFingerprint: fingerprint, automaticSeasonPack: pack, SiteID: site.ID, ResourceID: candidate.Resource.ID, DownloaderID: s.DownloaderID, RootID: subscriptionLegacyRoot(s), DirectoryID: s.DirectoryID, DownloadPath: s.DownloadPath, SubscriptionID: s.ID, Revision: s.Revision, knownResource: &knownResource}, true)
				if e != nil {
					var rejected *APIError
					if pack && errors.As(e, &rejected) && rejected.Code == "REVIEW_SEASON_PACK" {
						if err := a.recordSubscriptionPackMiss(ctx, s.ID, packMissScope, site.ID, candidate.Resource.ID); err != nil {
							return err
						}
					}
					if sites.IsSubscriptionMaterialFailure(e) {
						if err := a.recordSubscriptionMaterialFailure(ctx, j, s, site, fingerprint); err != nil {
							return err
						}
						failures.active[fingerprint] = true
					}
					// A rejected candidate is routine decision detail: a whole-season pack
					// is rejected once per episode it could cover, so WARN here wrote
					// thousands of rows per check. MoviePilot logs this at debug.
					a.event(ctx, j, "DEBUG", "subscriptions", "candidate_rejected", candidate.Resource.Title+" | "+e.Error())
					if pack {
						reason = "整季包包含起始集、在库或未知范围，需要人工核对；继续寻找符合条件的资源"
					}
					continue
				}
				if e := a.guardSubscriptionContext(ctx); e != nil {
					return e
				}
				if e := a.jobCancelled(ctx, j); e != nil {
					return e
				}
				var intent Intent
				if ownedOrdinary {
					intent, e = a.confirmOrdinarySearchDownload(ctx, j, preview.ID)
				} else {
					phase = "confirm"
					intent, e = a.confirmDownload(ctx, preview.ID, false)
				}
				if e != nil {
					var api *APIError
					if errors.As(e, &api) && api.Code == "ALREADY_ACQUIRED" {
						acquired = true
						break
					}
					a.event(ctx, j, "WARN", "subscriptions", "confirm_failed", e.Error())
					if ownedOrdinary {
						return e
					}
					continue
				}
				if ownedOrdinary {
					accepted, err := a.runOrdinarySearchDownload(ctx, j, s, intent.ID)
					if err != nil {
						return err
					}
					if !accepted {
						failures.active[fingerprint] = true
						continue
					}
				}
				created++
				for _, covered := range preview.Episodes {
					scheduled[covered] = true
				}
				acquired = s.Media.MediaType == "movie" || scheduled[ep]
				reason = "已安排 " + strconv.Itoa(created) + " 个下载；在途目标不会重复获取"
				if ownedOrdinary {
					reason = "下载器已实际接收 " + strconv.Itoa(created) + " 个下载"
				}
				if acquired {
					break
				}
			}
			if acquired {
				break
			}
		}
	}
	if cachedPackMisses > 0 {
		a.event(ctx, j, "DEBUG", "subscriptions", "pack_misses_cached", fmt.Sprintf("跳过 %d 个已确认不覆盖目标集的整季包", cachedPackMisses))
	}
	// Refresh the wanted count from what the library actually lacks, the way
	// compute_lack_episode does; in-flight episodes are still wanted, so the
	// coverage list is the right measure here.
	loopMS = time.Since(stageAt).Milliseconds()
	a.event(ctx, j, "DEBUG", "subscriptions", "check_timing", fmt.Sprintf("识别 %dms，范围 %dms，对账 %dms，搜索 %dms（%d 个候选，%d 个站点），候选处理 %dms，共 %dms", seasonMS, scopeMS, coverageMS, searchMS, len(result.Candidates), len(result.Sites), loopMS, seasonMS+scopeMS+coverageMS+searchMS+loopMS))
	if err := a.recordSubscriptionCheckLack(ctx, s, reason, metadataDates, len(coverage.Missing)); err != nil {
		return err
	}
	if ownedOrdinary && created > 0 && len(missing) == len(coverage.Missing) && !slices.ContainsFunc(missing, func(ep int) bool { return !scheduled[ep] && s.Media.MediaType != "movie" }) {
		if err := a.jobCancelled(ctx, j); err != nil {
			return err
		}
		return a.requestOrdinarySubscriptionCompletion(ctx, j, s)
	}
	return nil
}

// enqueueSubscriptionCheck keeps an explicit check click from being rejected by
// an automatic pass that is already running. A queued follow-up is reused; a
// running one admits exactly one follow-up behind it.
func (a *App) enqueueSubscriptionCheck(ctx context.Context, s Subscription) (any, error) {
	revision := s.Revision
	payload := originalChatPausedSearchPayload{ID: s.ID, Revision: &revision, Paused: s.State == "paused", UIManual: true}
	running, queued := a.activeSubjectJob("subscription", s.ID)
	if queued != nil {
		return *queued, nil
	}
	if running != nil {
		return a.enqueueBehindSubject(ctx, "subscription", payload, id("wf_"))
	}
	return a.enqueue(ctx, "subscription", payload, id("wf_"))
}

// A rejected season pack stays rejected for the same subscription range: its
// file list is what preview downloads to inspect, and re-downloading the same
// unchanged pack every scheduled check is what made one check take minutes.
// Scope binds the cache to the media, season, revision and exact missing set.
const subscriptionPackMissTTL = 12 * time.Hour

func subscriptionPackMissScope(s Subscription, missing []int) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%d", s.Media.MediaType, mediaKey(s.Media), s.Season, s.Revision)
	episodes := append([]int(nil), missing...)
	sort.Ints(episodes)
	for _, ep := range episodes {
		fmt.Fprintf(h, "|%d", ep)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *App) pruneSubscriptionPackMisses(ctx context.Context) error {
	_, err := a.Store.DB.ExecContext(ctx, `DELETE FROM subscription_pack_misses WHERE checked_at < ?`, time.Now().Add(-subscriptionPackMissTTL).UTC().Format(time.RFC3339Nano))
	return err
}

func (a *App) subscriptionPackMissCached(ctx context.Context, subscriptionID, scope, siteID, resourceID string) (bool, error) {
	var checked string
	err := a.Store.DB.QueryRowContext(ctx, `SELECT checked_at FROM subscription_pack_misses WHERE subscription_id=? AND scope=? AND site_id=? AND resource_id=?`, subscriptionID, scope, siteID, resourceID).Scan(&checked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	at, err := time.Parse(time.RFC3339Nano, checked)
	if err != nil || time.Since(at) > subscriptionPackMissTTL {
		return false, nil
	}
	return true, nil
}

func (a *App) recordSubscriptionPackMiss(ctx context.Context, subscriptionID, scope, siteID, resourceID string) error {
	_, err := a.Store.DB.ExecContext(ctx, `INSERT INTO subscription_pack_misses(subscription_id,scope,site_id,resource_id,checked_at) VALUES(?,?,?,?,?) ON CONFLICT(subscription_id,scope,site_id,resource_id) DO UPDATE SET checked_at=excluded.checked_at`, subscriptionID, scope, siteID, resourceID, now())
	return err
}
