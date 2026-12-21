// Package decision evaluates a secret-free resource against an explicit media
// identity and authoritative episode sets. Calendar rules never create episodes.
package decision

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"light-media/internal/catalog"
	"light-media/internal/media"
	"light-media/internal/sites"
	"light-media/internal/torrentfilter"
)

type Policy struct {
	FilterParams         *torrentfilter.Parameters `json:"filter_params,omitempty"`
	FilterResource       *sites.Resource           `json:"-"`
	Source               string                    `json:"source"`
	HDR                  string                    `json:"hdr"`
	Languages            []string                  `json:"languages"`
	Subtitles            []string                  `json:"subtitles"`
	PreferredGroups      []string                  `json:"preferred_groups"`
	PreferredResolutions []string                  `json:"preferred_resolutions"`
	MinSeeders           int                       `json:"min_seeders"`
	FreeOnly             bool                      `json:"free_only"`
	Resolution           string                    `json:"resolution"`
	Codec                string                    `json:"codec"`
	MinBytes             int64                     `json:"min_bytes"`
	MaxBytes             int64                     `json:"max_bytes"`
	Include              string                    `json:"include"`
	Exclude              string                    `json:"exclude"`
}
type Target struct {
	// Provider identity stays in its own namespace. A title-only target
	// verifies a release without establishing an episode scope.
	ProviderSearchKey string              `json:"-"`
	ProviderUnscoped  bool                `json:"-"`
	Media             catalog.Media       `json:"media"`
	Season            int                 `json:"season"`
	SeasonYear        int                 `json:"season_year"`
	Episodes          []int               `json:"episodes"`
	KnownEpisodes     []int               `json:"known_episodes"`
	AllowEarly        []int               `json:"allow_early"`
	AiredEpisodes     []int               `json:"aired_episodes"`
	Mappings          []media.MappingRule `json:"mappings"`
	Auto              bool                `json:"auto"`
}
type Decision struct {
	Accepted          bool     `json:"accepted"`
	Reasons           []string `json:"reasons"`
	Season            int      `json:"season"`
	Episodes          []int    `json:"episodes"`
	NeedsConfirmation bool     `json:"needs_confirmation"`
}

const (
	epMarkerPattern      = `(?i)(?:S[0-9]{1,2}[ ._]*E[0-9]+(?:(?:E[0-9]+)+|-E?[0-9]+)?|EP\s*[0-9]+|第\s*[0-9一二三四五六七八九十百零〇两]+\s*[集话])`
	seasonPackPattern    = `(?i)(?:^|[ ._\-])S([0-9]{1,2})(?:$|[ ._\-])`
	qualityMarkerPattern = `(?i)(?:^|[^A-Za-z0-9])(?:4320p|2160p|1080p|1080i|720p|576p|480p|4k|8k|web[ ._-]?dl|webrip|blu[ ._-]?ray|bdrip|hdtv|remux|x26[45]|h[ ._-]?26[45]|hevc|avc|av1)(?:$|[^A-Za-z0-9])`
)

var (
	yearMarker    = regexp.MustCompile(`(?:19|20)[0-9]{2}`)
	epMarker      = regexp.MustCompile(epMarkerPattern)
	seasonPack    = regexp.MustCompile(seasonPackPattern)
	qualityMarker = regexp.MustCompile(qualityMarkerPattern)
	// titleMarkers finds the same earliest marker as scanning epMarker,
	// seasonPack and qualityMarker separately, in one leftmost scan.
	titleMarkers     = regexp.MustCompile(`(?:` + epMarkerPattern + `)|(?:` + seasonPackPattern + `)|(?:` + qualityMarkerPattern + `)`)
	resolutionMarker = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(4320p|2160p|1080p|1080i|720p|576p|480p|4k|8k)(?:$|[^A-Za-z0-9])`)
	codecMarker      = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(x265|h[ ._-]?265|hevc|x264|h[ ._-]?264|avc|av1|vc[ ._-]?1)(?:$|[^A-Za-z0-9])`)
	leadingGroup     = regexp.MustCompile(`^\s*(?:\[[^\]\r\n]{1,128}\]|【[^】\r\n]{1,128}】)\s*`)
	groupSuffix      = regexp.MustCompile(`-([A-Za-z][A-Za-z0-9_.]{1,63})$`)
)

// User include/exclude patterns run for every candidate resource in a
// subscription pass. Reuse compiled programs for the same expression, bounded
// because a long-lived process can observe many policies.
const maxPolicyPatterns = 64

var policyPatterns = struct {
	sync.RWMutex
	compiled map[string]*regexp.Regexp
}{}

func compiledPolicyPattern(expression string) (*regexp.Regexp, error) {
	policyPatterns.RLock()
	re := policyPatterns.compiled[expression]
	policyPatterns.RUnlock()
	if re != nil {
		return re, nil
	}
	re, err := regexp.Compile(expression)
	if err != nil {
		return nil, err
	}
	policyPatterns.Lock()
	if policyPatterns.compiled == nil {
		policyPatterns.compiled = make(map[string]*regexp.Regexp)
	}
	if len(policyPatterns.compiled) < maxPolicyPatterns || policyPatterns.compiled[expression] != nil {
		policyPatterns.compiled[expression] = re
	}
	policyPatterns.Unlock()
	return re, nil
}

// Evaluate distinguishes hard rejection from an explicit manual confirmation.
// A confirmation item can be previewed manually, but is never auto accepted.
func Evaluate(resource sites.Resource, target Target, policy Policy) Decision {
	return EvaluateContext(context.Background(), resource, target, policy)
}
func EvaluateContext(ctx context.Context, resource sites.Resource, target Target, policy Policy) Decision {
	out := Decision{Accepted: true, Reasons: []string{}, Season: target.Season, Episodes: []int{}}
	hard := false
	reason := func(value string) {
		for _, old := range out.Reasons {
			if old == value {
				return
			}
		}
		out.Reasons = append(out.Reasons, value)
	}
	reject := func(value string) { hard = true; reason(value) }
	review := func(value string) { out.NeedsConfirmation = true; reason(value) }
	finish := func() Decision { out.Accepted = !hard && (!target.Auto || !out.NeedsConfirmation); return out }
	providerSearch := target.ProviderSearchKey != "" && target.Media.ID == 0
	if (target.Media.ID <= 0 && !providerSearch) || (target.Media.MediaType != "movie" && target.Media.MediaType != "tv") || (normalizeTitle(target.Media.Title) == "" && normalizeTitle(target.Media.OriginalTitle) == "") {
		reject("invalid_media_identity")
		return finish()
	}
	if !checkResourcePolicy(ctx, resource, policy, reject) {
		return finish()
	}
	matched, year := titleIdentity(resource.Title, target.Media)
	if !matched {
		reject("title_mismatch")
		return finish()
	}
	if target.Media.MediaType == "movie" {
		out.Season = 0
		if epMarker.MatchString(resource.Title) || seasonPack.MatchString(resource.Title) {
			reject("series_numbering_on_movie")
		}
		if year == 0 || target.Media.Year == 0 {
			review("movie_year_unconfirmed")
		} else if year != target.Media.Year {
			review("movie_year_conflict")
		}
		return finish()
	}
	if target.ProviderUnscoped {
		if year != 0 && target.Media.Year != 0 && year != target.Media.Year && year != target.SeasonYear {
			review("series_year_conflict")
		}
		if !providerSearch || target.Auto || target.Season < 0 || target.Season > 99 || len(target.Episodes) != 0 || len(target.KnownEpisodes) != 0 {
			reject("invalid_target_season")
		} else if target.Season != 0 {
			parsed := media.Parse(resourceFilename(resource.Title))
			if parsed.Original != nil && parsed.Original.Season != nil {
				if *parsed.Original.Season != target.Season {
					reject("resource_season_outside_target")
				}
			} else if m := seasonPack.FindStringSubmatch(resource.Title); len(m) > 1 {
				if season, _ := strconv.Atoi(m[1]); season != target.Season {
					reject("resource_season_outside_target")
				}
			}
		}
		return finish()
	}
	if target.Season <= 0 || target.Season > 99 || len(target.Mappings) > 128 {
		reject("invalid_target_season")
		return finish()
	}
	var known, wanted, aired, early episodeMembership
	if !known.load(target.KnownEpisodes) {
		reject("invalid_known_episodes")
		return finish()
	}
	if !wanted.load(target.Episodes) {
		reject("invalid_target_episodes")
		return finish()
	}
	if !aired.load(target.AiredEpisodes) {
		reject("invalid_aired_episodes")
		return finish()
	}
	if !early.load(target.AllowEarly) {
		reject("invalid_early_episodes")
		return finish()
	}
	for _, set := range [][]int{target.Episodes, target.AiredEpisodes, target.AllowEarly} {
		for _, ep := range set {
			if !known.contains(ep) {
				reject("episode_not_in_authoritative_metadata")
			}
		}
	}
	if hard {
		return finish()
	}
	if len(target.KnownEpisodes) == 0 {
		review("episode_metadata_unavailable")
		return finish()
	}
	if target.Auto && len(target.Episodes) == 0 {
		reject("automatic_target_episodes_required")
		return finish()
	}
	if year != 0 && target.Media.Year != 0 && year != target.Media.Year && year != target.SeasonYear {
		// A franchise entry is told apart from its predecessors by year: "Soul
		// Land" (2018) shares a base name with "Soul Land 2" (2023), and only the
		// release year separates them. A one-year slack absorbs season-year
		// labelling; anything wider is a different work.
		diff := year - target.Media.Year
		if diff < 0 {
			diff = -diff
		}
		seasonDiff := 0
		if target.SeasonYear != 0 {
			seasonDiff = year - target.SeasonYear
			if seasonDiff < 0 {
				seasonDiff = -seasonDiff
			}
		}
		if diff >= 2 && seasonDiff >= 2 {
			reject("series_year_conflict")
			return finish()
		}
		review("series_year_conflict")
	}
	filename := resourceFilename(resource.Title)
	parsed := media.Parse(filename)
	if parsed.Status != media.Parsed || parsed.Type != "episode" || parsed.Original == nil {
		if m := seasonPack.FindStringSubmatch(resource.Title); len(m) > 1 {
			season, _ := strconv.Atoi(m[1])
			out.Season = season
			if season != target.Season {
				review("resource_season_outside_target")
			}
			review("season_pack_requires_confirmation")
		} else {
			review("episode_numbering_unresolved")
		}
		return finish()
	}
	source := media.Source{Site: resource.SiteID}
	if m := groupSuffix.FindStringSubmatch(strings.TrimSuffix(filename, ".mkv")); len(m) > 1 {
		source.Group = m[1]
	}
	mediaID := fmt.Sprintf("tv:%d", target.Media.ID)
	if providerSearch {
		mediaID = target.ProviderSearchKey
	}
	original := AliasSeasonNumbering(target.Media, target.Season, *parsed.Original)
	mapping := media.ResolveWithMembership(mediaID, original, source, target.Mappings, func(ep media.Episode) bool {
		return ep.Season == target.Season && known.contains(ep.Episode)
	}, nil)
	if mapping.Status != media.Parsed {
		review("numbering_" + mapping.Reason)
		return finish()
	}
	// Sites number a show's episodes inconsistently: the same series is posted
	// as "S01E180" on one site and "S02E180" on another. A release year that
	// matches the series is the stronger identity evidence, so a season label
	// that disagrees with it is accepted; a release from a different year is
	// rejected above, which is what keeps a predecessor series out.
	yearConfirms := year != 0 && (year == target.Media.Year || year == target.SeasonYear)
	for _, ep := range mapping.Standard {
		if ep.Season != target.Season && !yearConfirms {
			review("resource_season_outside_target")
		}
		out.Season = ep.Season
		out.Episodes = append(out.Episodes, ep.Episode)
		if len(target.Episodes) > 0 && !wanted.contains(ep.Episode) {
			review("resource_episode_outside_target")
		}
		if !aired.contains(ep.Episode) && !early.contains(ep.Episode) {
			review("episode_not_confirmed_aired")
		}
	}
	sort.Ints(out.Episodes)
	return finish()
}

// EvaluateResource applies release filters without inventing a media identity.
// Acceptance here only describes resource policy; it never authorizes automatic
// media matching or file organization.
func EvaluateResource(resource sites.Resource, policy Policy) Decision {
	return EvaluateResourceContext(context.Background(), resource, policy)
}
func EvaluateResourceContext(ctx context.Context, resource sites.Resource, policy Policy) Decision {
	out := Decision{Accepted: true, Reasons: []string{}, Episodes: []int{}}
	reject := func(reason string) {
		out.Accepted = false
		for _, old := range out.Reasons {
			if old == reason {
				return
			}
		}
		out.Reasons = append(out.Reasons, reason)
	}
	checkResourcePolicy(ctx, resource, policy, reject)
	return out
}

// NativePolicy masks only native fields explicitly replaced by an original
// parameter, leaving independent size/codec/language requirements intact.
// The search collector applies the original parameters to raw rows itself.
func NativePolicy(policy Policy) Policy {
	if p := policy.FilterParams; p != nil {
		if p.Include != nil {
			policy.Include = ""
		}
		if p.Exclude != nil {
			policy.Exclude = ""
		}
		if p.Quality != nil {
			policy.Source = ""
		}
		if p.Resolution != nil {
			policy.Resolution = ""
		}
		if p.Effect != nil {
			policy.HDR = ""
		}
		if p.Size != nil {
			policy.MinBytes, policy.MaxBytes = 0, 0
		}
	}
	policy.FilterParams, policy.FilterResource = nil, nil
	return policy
}

// False preserves the early returns used by identity-aware Evaluate.
func checkResourcePolicy(ctx context.Context, resource sites.Resource, policy Policy, reject func(string)) bool {
	if p := policy.FilterParams; p != nil {
		original := resource
		if policy.FilterResource != nil {
			original = *policy.FilterResource
		}
		description := original.SourceSubtitle
		if description == nil {
			description = &original.Subtitle
		}
		matched, err := torrentfilter.Match(ctx, *p, torrentfilter.Torrent{Title: original.Title, Description: description, Labels: original.Labels, Size: original.Size, UploadFactor: &original.UploadFactor, DownloadFactor: &original.DownloadFactor})
		if err != nil {
			reject("invalid_original_filter")
			return false
		}
		if !matched {
			reject("original_filter_not_matched")
			return false
		}
	}
	policy = NativePolicy(policy)
	if len(resource.Title) == 0 || len(resource.Title) > 4096 || len(resource.Subtitle) > 4096 || strings.ContainsAny(resource.Title+resource.Subtitle, "\x00\r\n") {
		reject("invalid_resource_title")
		return false
	}
	if policy.MinSeeders < 0 || policy.MinBytes < 0 || policy.MaxBytes < 0 || (policy.MaxBytes > 0 && policy.MinBytes > policy.MaxBytes) {
		reject("invalid_policy")
	}
	if len(policy.Resolution) > 32 || len(policy.Codec) > 32 {
		reject("invalid_policy_quality")
		return false
	}
	// Zero is an explicit useful minimum. Unknown counts use the adapter's -1.
	if resource.Seeders < 0 {
		reject("seeders_unknown")
	} else if resource.Seeders < policy.MinSeeders {
		reject("insufficient_seeders")
	}
	if resource.Size <= 0 {
		reject("resource_size_unknown")
	} else {
		if policy.MinBytes > 0 && resource.Size < policy.MinBytes {
			reject("below_minimum_size")
		}
		if policy.MaxBytes > 0 && resource.Size > policy.MaxBytes {
			reject("above_maximum_size")
		}
	}
	if policy.FreeOnly {
		if !resource.Free || resource.DownloadFactor != 0 {
			reject("free_promotion_not_confirmed")
		}
		if resource.PromotionEnd != "" {
			expires, err := time.Parse(time.RFC3339, resource.PromotionEnd)
			if err != nil {
				reject("promotion_expiry_unknown")
			} else if !expires.After(time.Now()) {
				reject("free_promotion_expired")
			}
		}
	}
	text := resource.Title + " " + resource.Subtitle
	for _, filter := range []struct {
		name, expression string
		include          bool
	}{{"include", policy.Include, true}, {"exclude", policy.Exclude, false}} {
		if filter.expression == "" {
			continue
		}
		if len(filter.expression) > 512 {
			reject("invalid_" + filter.name + "_regex")
			continue
		}
		r, err := compiledPolicyPattern(filter.expression)
		if err != nil {
			reject("invalid_" + filter.name + "_regex")
			continue
		}
		if filter.include && !r.MatchString(text) {
			reject("include_not_matched")
		}
		if !filter.include && r.MatchString(text) {
			reject("excluded_by_pattern")
		}
	}
	checkQuality(resource, policy, text, reject)
	checkTags(resource, policy, reject)
	return true
}

// Episode numbers accepted by the protocol are 1..9999. The fixed bitset
// stays local to a decision, including when many sites search concurrently.
type episodeMembership [1 + 9999/64]uint64

func (s *episodeMembership) contains(ep int) bool {
	return ep > 0 && ep <= 9999 && s[ep/64]&(uint64(1)<<uint(ep%64)) != 0
}

func (s *episodeMembership) load(values []int) bool {
	if len(values) > 9999 {
		return false
	}
	for _, ep := range values {
		if ep <= 0 || ep > 9999 || s.contains(ep) {
			return false
		}
		s[ep/64] |= uint64(1) << uint(ep%64)
	}
	return true
}

func normalizeTitle(value string) string {
	return media.NormalizeTitle(value)
}

// trailingSeasonMarker matches a normalized alias' trailing season numbering
// ("Soul Land 2" -> "2", "Soul Land S02" -> "s02", "Rocky II" -> "ii").
// Franchise releases often drop that suffix ("Soul Land" for "Soul Land 2"),
// so the base form is accepted as identity evidence too.
var trailingSeasonMarker = regexp.MustCompile(`(?:s\d{1,2}|\d{1,2}|iii|ii|iv)$`)

func aliasBase(normalized string) string {
	loc := trailingSeasonMarker.FindStringIndex(normalized)
	if loc == nil || loc[1] != len(normalized) {
		return ""
	}
	// A tail that continues a longer number (2049) is part of the title, not
	// season numbering; only strip a 1-2 digit token that stands alone.
	if loc[0] > 0 && normalized[loc[0]] >= '0' && normalized[loc[0]] <= '9' {
		prev := normalized[loc[0]-1]
		if prev >= '0' && prev <= '9' {
			return ""
		}
	}
	base := normalized[:loc[0]]
	if len([]rune(base)) < 2 {
		return ""
	}
	return base
}

var aliasSeasonSuffix = regexp.MustCompile(`(?:s(\d{1,2})|(\d{1,2})|(iii|ii|iv))$`)

// A media's normalized aliases, bases and declared season numbers are derived
// only from Title, OriginalTitle and the first 32 Aliases entries (the fields
// matchesTitle and aliasSeasonNumbers read), yet every candidate resource
// evaluated for the same series needs them. Cache derived values by the content
// of those fields so no stale entry can match a changed media, and bound the
// retained bytes.
const (
	maxMediaTitleEntries = 512
	maxMediaTitleBytes   = 2 << 20
)

type mediaTitleInfo struct {
	aliases []string
	bases   []string
	names   []string
	seasons map[int]bool
}

var mediaTitleCache = struct {
	sync.RWMutex
	items map[string]*mediaTitleInfo
	bytes int
}{}

func mediaTitleInfoFor(m catalog.Media) *mediaTitleInfo {
	key := mediaTitleKey(m)
	mediaTitleCache.RLock()
	info := mediaTitleCache.items[key]
	mediaTitleCache.RUnlock()
	if info != nil {
		return info
	}
	info = buildMediaTitleInfo(m)
	mediaTitleCache.Lock()
	if existing := mediaTitleCache.items[key]; existing != nil {
		mediaTitleCache.Unlock()
		return existing
	}
	size := len(key)
	for _, s := range info.aliases {
		size += len(s)
	}
	for _, s := range info.bases {
		size += len(s)
	}
	if len(mediaTitleCache.items) < maxMediaTitleEntries && mediaTitleCache.bytes+size <= maxMediaTitleBytes {
		if mediaTitleCache.items == nil {
			mediaTitleCache.items = map[string]*mediaTitleInfo{}
		}
		mediaTitleCache.items[key] = info
		mediaTitleCache.bytes += size
	}
	mediaTitleCache.Unlock()
	return info
}

// mediaTitleKey encodes the fields used by matchesTitle and
// aliasSeasonNumbers. Length prefixes keep arbitrary title text unambiguous.
func mediaTitleKey(m catalog.Media) string {
	limit := min(len(m.Aliases), 32)
	capacity := 24 + len(m.Title) + len(m.OriginalTitle)
	for i := range limit {
		capacity += 24 + len(m.Aliases[i])
	}
	var stack [384]byte
	buf := stack[:0]
	if capacity > len(stack) {
		buf = make([]byte, 0, capacity)
	}
	buf = appendTitleKeyPart(buf, m.Title)
	buf = appendTitleKeyPart(buf, m.OriginalTitle)
	for i := range limit {
		buf = appendTitleKeyPart(buf, m.Aliases[i])
	}
	return string(buf)
}

func appendTitleKeyPart(buf []byte, value string) []byte {
	buf = strconv.AppendInt(buf, int64(len(value)), 10)
	buf = append(buf, ':')
	return append(buf, value...)
}

func buildMediaTitleInfo(m catalog.Media) *mediaTitleInfo {
	info := &mediaTitleInfo{
		aliases: make([]string, 0, 34),
		seasons: map[int]bool{},
	}
	info.aliases = append(info.aliases, normalizeTitle(m.Title), normalizeTitle(m.OriginalTitle))
	seasonOpen := len(m.Title) <= 512
	if seasonOpen {
		addAliasSeason(info.seasons, info.aliases[0])
		if len(m.OriginalTitle) <= 512 {
			addAliasSeason(info.seasons, info.aliases[1])
		} else {
			seasonOpen = false
		}
	}
	for i, alias := range m.Aliases {
		if i >= 32 {
			break
		}
		if len(alias) > 512 {
			seasonOpen = false
			continue
		}
		normalized := normalizeTitle(alias)
		info.aliases = append(info.aliases, normalized)
		if seasonOpen {
			addAliasSeason(info.seasons, normalized)
		}
	}
	for _, alias := range info.aliases {
		if base := aliasBase(alias); base != "" {
			info.bases = append(info.bases, base)
		}
	}
	info.names = append(append(make([]string, 0, len(info.aliases)+len(info.bases)), info.aliases...), info.bases...)
	return info
}

func addAliasSeason(out map[int]bool, n string) {
	loc := aliasSeasonSuffix.FindStringSubmatchIndex(n)
	if loc == nil || loc[1] != len(n) {
		return
	}
	season := 0
	switch {
	case loc[2] >= 0:
		season, _ = strconv.Atoi(n[loc[2]:loc[3]])
	case loc[4] >= 0:
		if loc[4] == 0 || n[loc[4]-1] < '0' || n[loc[4]-1] > '9' {
			season, _ = strconv.Atoi(n[loc[4]:loc[5]])
		}
	case loc[6] >= 0:
		switch n[loc[6]:loc[7]] {
		case "ii":
			season = 2
		case "iii":
			season = 3
		case "iv":
			season = 4
		}
	}
	if season > 0 && season < 100 {
		out[season] = true
	}
}

// aliasSeasonNumbers reports the franchise season numbers the media aliases
// declare for release naming ("Soul Land 2" -> 2, "Soul Land S02" -> 2). A
// release using that season number describes this media even when the
// provider renumbers it as season 1. The returned map is shared cache state
// and must be read only.
func aliasSeasonNumbers(m catalog.Media) map[int]bool {
	return mediaTitleInfoFor(m).seasons
}

func startsDigit(value string) bool {
	for _, r := range value {
		return r >= '0' && r <= '9'
	}
	return false
}

func containsHan(value string) bool {
	for _, r := range value {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// bilingualTitleEvidence accepts releases that concatenate a CJK title with
// the provider title ("斗罗大陆.Soul.Land.S02E179"). Latin-only releases keep
// the strict equality rule so unrelated sequels cannot match by prefix.
func bilingualTitleEvidence(value, candidate string, names []string) bool {
	if !containsHan(value) {
		return false
	}
	for _, n := range names {
		if len([]rune(n)) < 4 || len(candidate) <= len(n) {
			continue
		}
		if strings.HasPrefix(candidate, n) && !startsDigit(candidate[len(n):]) {
			return true
		}
		if strings.HasSuffix(candidate, n) {
			return true
		}
	}
	return false
}

// AliasSeasonNumbering rebases provider season numbering onto the target
// season when the media aliases themselves declare that franchise season
// ("Soul Land S02E179" for a media stored as season 1).
func AliasSeasonNumbering(m catalog.Media, targetSeason int, n media.Numbering) media.Numbering {
	if n.Season == nil || *n.Season == targetSeason {
		return n
	}
	if aliasSeasonNumbers(m)[*n.Season] {
		season := targetSeason
		n.Season = &season
		return n
	}
	// A series with a single season has no other season to confuse. Sites label
	// "斗罗大陆Ⅱ" as S02 because it is the second series, while TMDB keeps one
	// season with 182 episodes; this build already imported S02E168 and S02E179
	// that way. The year check above is what keeps the 2018 predecessor out.
	if singleSeasonSeries(m, targetSeason) {
		season := targetSeason
		n.Season = &season
	}
	return n
}

// singleSeasonSeries reports whether the series has exactly one season and it is
// the one being requested.
func singleSeasonSeries(m catalog.Media, targetSeason int) bool {
	if len(m.Seasons) != 1 || targetSeason <= 0 {
		return false
	}
	return m.Seasons[0].SeasonNumber == targetSeason
}

func matchesTitle(value string, m catalog.Media) bool {
	info := mediaTitleInfoFor(m)
	aliases, bases := info.aliases, info.bases
	for n := 0; n < 3; n++ {
		candidate := normalizeTitle(value)
		for _, a := range aliases {
			if a != "" && candidate == a {
				return true
			}
		}
		for _, b := range bases {
			if candidate == b {
				return true
			}
		}
		if bilingualTitleEvidence(value, candidate, info.names) {
			return true
		}
		if aliases[0] != "" && aliases[1] != "" && (candidate == aliases[0]+aliases[1] || candidate == aliases[1]+aliases[0]) {
			return true
		}
		prefix := leadingGroup.FindStringIndex(value)
		if prefix == nil {
			return false
		}
		value = value[prefix[1]:]
	}
	return false
}
func markerCut(value string) int {
	if loc := titleMarkers.FindStringIndex(value); loc != nil {
		return loc[0]
	}
	return len(value)
}
func titleIdentity(title string, m catalog.Media) (bool, int) {
	stem := stripExtension(title)
	cut := markerCut(stem)
	prefix := strings.Trim(stem[:cut], " ._()-")
	if matchesTitle(prefix, m) {
		// The release year is evidence even when the title already matched: a
		// franchise entry and its predecessor share a base name, and the year is
		// the only thing telling "Soul Land" (2018) from "Soul Land 2" (2023).
		// Only a year after the title is a release year. A year inside the title
		// ("2012") belongs to the name and must not become identity evidence.
		tail := stem[len(prefix):]
		if loc := epMarker.FindStringIndex(tail); loc != nil && yearMarker.MatchString(tail[loc[0]:loc[1]]) {
			// A four-digit episode can look like a year. Keep a real release
			// year recognized by the filename parser, then ignore episode tokens.
			if parsed := media.Parse(resourceFilename(stem)); parsed.Type == "episode" && parsed.Year != 0 {
				return true, parsed.Year
			}
			tail = epMarker.ReplaceAllString(tail, " ")
		}
		if loc := yearMarker.FindStringIndex(tail); loc != nil {
			year, _ := strconv.Atoi(tail[loc[0]:loc[1]])
			return true, year
		}
		return true, 0
	}
	// A year is recognized as identity evidence only if its preceding title
	// matches. This preserves works whose actual title contains a year (2012).
	years := yearMarker.FindAllStringIndex(prefix, -1)
	for i := len(years) - 1; i >= 0; i-- {
		loc := years[i]
		if loc[1] != len(prefix) && strings.Trim(prefix[loc[1]:], " ._()-") != "" {
			continue
		}
		candidate := strings.Trim(prefix[:loc[0]], " ._()-")
		if matchesTitle(candidate, m) {
			year, _ := strconv.Atoi(prefix[loc[0]:loc[1]])
			return true, year
		}
	}
	return false, 0
}
func stripExtension(title string) string {
	ext := strings.ToLower(filepath.Ext(title))
	switch ext {
	case ".torrent", ".mkv", ".mp4", ".avi", ".m4v", ".ts", ".mov":
		return strings.TrimSuffix(title, filepath.Ext(title))
	default:
		return title
	}
}
func resourceFilename(title string) string {
	return stripExtension(title) + ".mkv"
}
func resolution(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "4k":
		return "2160p"
	case "8k":
		return "4320p"
	case "4320p", "2160p", "1080p", "1080i", "720p", "576p", "480p":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return ""
	}
}
func codec(value string) string {
	v := strings.ToLower(strings.NewReplacer(".", "", "_", "", "-", "", " ", "").Replace(value))
	switch v {
	case "x265", "h265", "hevc":
		return "hevc"
	case "x264", "h264", "avc":
		return "avc"
	case "av1":
		return "av1"
	case "vc1":
		return "vc1"
	default:
		return ""
	}
}
func checkQuality(resource sites.Resource, policy Policy, text string, reject func(string)) {
	for _, q := range []struct {
		name, wanted, supplied string
		marker                 *regexp.Regexp
		normalize              func(string) string
	}{{"resolution", policy.Resolution, resource.Resolution, resolutionMarker, resolution}, {"codec", policy.Codec, resource.Codec, codecMarker, codec}} {
		if q.wanted == "" {
			continue
		}
		wanted := q.normalize(q.wanted)
		if wanted == "" {
			reject("invalid_policy_" + q.name)
			continue
		}
		observed := q.normalize(q.supplied)
		if q.supplied != "" && observed == "" {
			reject(q.name + "_unknown")
			continue
		}
		seen := map[string]bool{}
		for _, match := range qualityValues(q.marker, text) {
			if v := q.normalize(match); v != "" {
				seen[v] = true
			}
		}
		if len(seen) > 1 {
			reject(q.name + "_conflict")
			continue
		}
		for v := range seen {
			if observed != "" && observed != v {
				reject(q.name + "_conflict")
			}
			observed = v
		}
		if observed == "" {
			reject(q.name + "_unknown")
		} else if observed != wanted {
			reject(q.name + "_mismatch")
		}
	}
}

// Keep the trailing delimiter available for the next token: RE2 lacks lookahead,
// and consuming the sole space in "1080p 2160p" would otherwise hide a conflict.
func qualityValues(pattern *regexp.Regexp, text string) []string {
	out := []string{}
	for offset := 0; offset < len(text); {
		m := pattern.FindStringSubmatchIndex(text[offset:])
		if len(m) < 4 {
			break
		}
		out = append(out, text[offset+m[2]:offset+m[3]])
		advance := m[1] - 1
		if advance < 1 {
			advance = 1
		}
		offset += advance
	}
	return out
}
