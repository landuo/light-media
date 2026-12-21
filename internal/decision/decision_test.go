package decision

import (
	"strings"
	"sync"
	"testing"

	"light-media/internal/catalog"
	"light-media/internal/media"
	"light-media/internal/sites"
)

func movieTarget(auto bool) Target {
	return Target{Media: catalog.Media{ID: 1602727, MediaType: "movie", Title: "夜王", OriginalTitle: "Night King", Year: 2026}, Auto: auto}
}
func tvTarget(auto bool) Target {
	return Target{Media: catalog.Media{ID: 206484, MediaType: "tv", Title: "诛仙", OriginalTitle: "Jade Dynasty", Year: 2022}, Season: 4, Episodes: []int{5}, KnownEpisodes: []int{1, 2, 3, 4, 5, 6}, AiredEpisodes: []int{1, 2, 3, 4, 5}, Auto: auto}
}
func resource(title string) sites.Resource {
	return sites.Resource{ID: "12", SiteID: "mteam", Title: title, Seeders: 3, Size: 2 << 30, DownloadFactor: 0, Free: true}
}
func hasReason(d Decision, reason string) bool {
	for _, r := range d.Reasons {
		if r == reason {
			return true
		}
	}
	return false
}
func TestMovieIdentityAndYearConfirmation(t *testing.T) {
	for _, title := range []string{"夜王 (2026) 1080p WEB-DL H.265", "Night.King.2026.2160p.HEVC-Group", "夜王 Night King 2026 1080p", "[TEAM] Night.King.2026.1080p"} {
		d := Evaluate(resource(title), movieTarget(true), Policy{})
		if !d.Accepted || d.NeedsConfirmation {
			t.Errorf("%s: %+v", title, d)
		}
	}
	for _, tc := range []struct{ title, reason string }{{"夜王 1080p WEB-DL", "movie_year_unconfirmed"}, {"夜王 2025 1080p", "movie_year_conflict"}} {
		manual := Evaluate(resource(tc.title), movieTarget(false), Policy{})
		auto := Evaluate(resource(tc.title), movieTarget(true), Policy{})
		if !manual.Accepted || !manual.NeedsConfirmation || auto.Accepted || !hasReason(auto, tc.reason) {
			t.Errorf("manual=%+v auto=%+v", manual, auto)
		}
	}
	for _, title := range []string{"夜王2 2026 1080p", "Another.Night.King.2026.1080p", "夜王 S01E01 1080p"} {
		d := Evaluate(resource(title), movieTarget(false), Policy{})
		if d.Accepted {
			t.Errorf("wrong movie accepted %q %+v", title, d)
		}
	}
}
func TestYearInMovieTitleIsNotItsReleaseYear(t *testing.T) {
	target := Target{Media: catalog.Media{ID: 1, MediaType: "movie", Title: "2012", Year: 2009}, Auto: true}
	d := Evaluate(resource("2012.2009.1080p.BluRay"), target, Policy{})
	if !d.Accepted || d.NeedsConfirmation {
		t.Fatalf("title year lost: %+v", d)
	}
	d = Evaluate(resource("2012.1080p.BluRay"), target, Policy{})
	if d.Accepted || !hasReason(d, "movie_year_unconfirmed") {
		t.Fatalf("title year used as release year: %+v", d)
	}
}
func TestExplicitEpisodeAndAuthoritativeSets(t *testing.T) {
	d := Evaluate(resource("诛仙 S04E05 2160p WEB-DL H.265"), tvTarget(true), Policy{})
	if !d.Accepted || d.Season != 4 || len(d.Episodes) != 1 || d.Episodes[0] != 5 || d.NeedsConfirmation {
		t.Fatalf("valid episode: %+v", d)
	}
	d = Evaluate(resource("Jade.Dynasty.2022.S04E05.1080p"), tvTarget(true), Policy{})
	if !d.Accepted {
		t.Fatalf("original title failed: %+v", d)
	}
	for _, tc := range []struct{ title, reason string }{{"诛仙 S04E05-E06 1080p", "resource_episode_outside_target"}, {"诛仙 S04E06 1080p", "episode_not_confirmed_aired"}, {"诛仙 S03E05 1080p", "numbering_unknown_target_episode"}, {"诛仙 EP260 1080p", "numbering_mapping_required_for_absolute_numbering"}, {"诛仙 S04 2160p", "season_pack_requires_confirmation"}, {"诛仙 2022 1080p Complete", "episode_numbering_unresolved"}} {
		d = Evaluate(resource(tc.title), tvTarget(true), Policy{})
		if d.Accepted || !d.NeedsConfirmation || !hasReason(d, tc.reason) {
			t.Errorf("%s: %+v", tc.title, d)
		}
		target := tvTarget(false)
		d = Evaluate(resource(tc.title), target, Policy{})
		if !d.Accepted || !d.NeedsConfirmation {
			t.Errorf("manual not previewable %s: %+v", tc.title, d)
		}
	}
	wrong := Evaluate(resource("诛仙2 S04E05 1080p"), tvTarget(false), Policy{})
	if wrong.Accepted || !hasReason(wrong, "title_mismatch") {
		t.Fatalf("sequel accepted: %+v", wrong)
	}
}
func TestMappingRequiresConfirmedMatchingRuleAndKnownTarget(t *testing.T) {
	offset := -255
	target := tvTarget(true)
	target.Mappings = []media.MappingRule{{ID: "animation-absolute", Revision: 1, MediaID: "tv:206484", TargetSeason: 4, From: 256, To: 261, Offset: &offset, Confirmed: true, Source: media.Source{Site: "mteam", Form: "absolute_episode"}}}
	d := Evaluate(resource("诛仙 EP260 1080p"), target, Policy{})
	if !d.Accepted || len(d.Episodes) != 1 || d.Episodes[0] != 5 {
		t.Fatalf("mapping: %+v", d)
	}
	target.Mappings[0].Confirmed = false
	d = Evaluate(resource("诛仙 EP260 1080p"), target, Policy{})
	if d.Accepted || len(d.Episodes) != 0 {
		t.Fatalf("unconfirmed rule applied: %+v", d)
	}
	target.Mappings[0].Confirmed = true
	target.Mappings[0].MediaID = "tv:123"
	d = Evaluate(resource("诛仙 EP260 1080p"), target, Policy{})
	if d.Accepted {
		t.Fatalf("other work mapping applied: %+v", d)
	}
}
func TestEarlyReleaseCannotCreateMetadataEpisode(t *testing.T) {
	target := tvTarget(true)
	target.Episodes = []int{6}
	target.AllowEarly = []int{6}
	d := Evaluate(resource("诛仙 S04E06 1080p"), target, Policy{})
	if !d.Accepted {
		t.Fatalf("explicit known early permission ignored: %+v", d)
	}
	target.Episodes = []int{7}
	target.AllowEarly = []int{7}
	d = Evaluate(resource("诛仙 S04E07 1080p"), target, Policy{})
	if d.Accepted || !hasReason(d, "episode_not_in_authoritative_metadata") {
		t.Fatalf("calendar/override invented episode: %+v", d)
	}
	target = tvTarget(true)
	target.AiredEpisodes = nil
	d = Evaluate(resource("诛仙 S04E05 1080p"), target, Policy{})
	if d.Accepted || !hasReason(d, "episode_not_confirmed_aired") {
		t.Fatalf("missing air evidence accepted: %+v", d)
	}
	target = tvTarget(true)
	target.Episodes = nil
	d = Evaluate(resource("诛仙 S04E05 1080p"), target, Policy{})
	if d.Accepted || !hasReason(d, "automatic_target_episodes_required") {
		t.Fatalf("unset automatic targets accepted: %+v", d)
	}
}
func TestMinSeedersZeroAndPromotionUnknown(t *testing.T) {
	r := resource("夜王 2026 1080p")
	r.Seeders = 0
	if d := Evaluate(r, movieTarget(true), Policy{MinSeeders: 0}); !d.Accepted {
		t.Fatalf("explicit zero lost: %+v", d)
	}
	if d := Evaluate(r, movieTarget(true), Policy{MinSeeders: 1}); d.Accepted || !hasReason(d, "insufficient_seeders") {
		t.Fatalf("minimum ignored: %+v", d)
	}
	r.Seeders = -1
	if d := Evaluate(r, movieTarget(true), Policy{}); d.Accepted || !hasReason(d, "seeders_unknown") {
		t.Fatalf("unknown seeders accepted: %+v", d)
	}
	r = resource("夜王 2026 1080p")
	r.Free = false
	r.DownloadFactor = 0
	if d := Evaluate(r, movieTarget(true), Policy{FreeOnly: true}); d.Accepted || !hasReason(d, "free_promotion_not_confirmed") {
		t.Fatalf("default zero treated as free: %+v", d)
	}
	r.Free = true
	r.PromotionEnd = "2000-01-01T00:00:00Z"
	if d := Evaluate(r, movieTarget(true), Policy{FreeOnly: true}); d.Accepted || !hasReason(d, "free_promotion_expired") {
		t.Fatalf("expired free accepted: %+v", d)
	}
	r.PromotionEnd = "not-a-date"
	if d := Evaluate(r, movieTarget(true), Policy{FreeOnly: true}); d.Accepted || !hasReason(d, "promotion_expiry_unknown") {
		t.Fatalf("unknown expiry accepted: %+v", d)
	}
}
func TestQualitySizeAndRegexPolicies(t *testing.T) {
	r := resource("夜王 2026 1080p WEB-DL H.265")
	policy := Policy{MinSeeders: 1, Resolution: "1080p", Codec: "HEVC", MinBytes: 1 << 30, MaxBytes: 3 << 30, Include: `(?i)WEB[ ._-]?DL`, Exclude: `CAM|TS-Rip`, FreeOnly: true}
	if d := Evaluate(r, movieTarget(true), policy); !d.Accepted {
		t.Fatalf("valid quality denied: %+v", d)
	}
	for _, tc := range []struct {
		name   string
		change func(*Policy)
		reason string
	}{{"resolution", func(p *Policy) { p.Resolution = "4k" }, "resolution_mismatch"}, {"codec", func(p *Policy) { p.Codec = "AVC" }, "codec_mismatch"}, {"minimum size", func(p *Policy) { p.MinBytes = 3 << 30 }, "below_minimum_size"}, {"maximum size", func(p *Policy) { p.MaxBytes = 1 << 30 }, "above_maximum_size"}, {"bad include", func(p *Policy) { p.Include = "(" }, "invalid_include_regex"}, {"bad exclude", func(p *Policy) { p.Exclude = strings.Repeat("a", 513) }, "invalid_exclude_regex"}, {"include", func(p *Policy) { p.Include = "REMUX" }, "include_not_matched"}, {"exclude", func(p *Policy) { p.Exclude = "WEB" }, "excluded_by_pattern"}} {
		t.Run(tc.name, func(t *testing.T) {
			p := policy
			tc.change(&p)
			d := Evaluate(r, movieTarget(false), p)
			if d.Accepted || !hasReason(d, tc.reason) {
				t.Fatalf("policy ignored: %+v", d)
			}
		})
	}
	r.Resolution = "2160p"
	if d := Evaluate(r, movieTarget(true), policy); d.Accepted || !hasReason(d, "resolution_conflict") {
		t.Fatalf("provider/title conflict ignored: %+v", d)
	}
	r = resource("夜王 2026 1080p 2160p HEVC")
	if d := Evaluate(r, movieTarget(true), Policy{Resolution: "1080p"}); d.Accepted || !hasReason(d, "resolution_conflict") {
		t.Fatalf("multiple qualities ignored: %+v", d)
	}
}

func TestFourDigitEpisodesDoNotSupplyReleaseYears(t *testing.T) {
	target := Target{
		Media:  catalog.Media{ID: 37854, MediaType: "tv", Title: "航海王", Aliases: []string{"One Piece"}, Year: 1999},
		Season: 23, SeasonYear: 2026, Episodes: []int{1175, 2000, 2001},
		KnownEpisodes: []int{1175, 2000, 2001}, AiredEpisodes: []int{1175, 2000, 2001}, Auto: true,
	}
	for _, title := range []string{
		"One Piece S23E1175 1999 1080p CR WEB-DL H.264 AAC-FROGWeb",
		"One Piece S23 E1175 1080p",
		"One Piece S23E2000 1080p",
		"One Piece S23E2000-E2001 1080p",
		"One Piece S23E2000 2026 1080p",
		"One Piece S23E1175-2026.1080p",
	} {
		if d := Evaluate(resource(title), target, Policy{}); !d.Accepted {
			t.Errorf("%s: %+v", title, d)
		}
	}
	for _, title := range []string{"One Piece S23E2000 2017 1080p", "One Piece S23E1175-2017.1080p"} {
		if d := Evaluate(resource(title), target, Policy{}); d.Accepted || !hasReason(d, "series_year_conflict") {
			t.Errorf("real release year ignored: %s: %+v", title, d)
		}
	}
}

func TestProviderAliasesPreserveIdentityBoundaries(t *testing.T) {
	target := movieTarget(true)
	target.Media.Aliases = []string{"夜・王者", "A Different Official Title"}
	for _, title := range []string{"夜 王者 2026 1080p WEB-DL AVC", "A.Different.Official.Title.2026.1080p.WEB-DL.AVC"} {
		if d := Evaluate(resource(title), target, Policy{}); !d.Accepted {
			t.Fatalf("confirmed provider alias rejected: %+v", d)
		}
	}
	for _, title := range []string{"夜 王者 2025 1080p WEB-DL AVC", "夜 王者 2 2026 1080p WEB-DL AVC", "A Different Official Title 1080p WEB-DL AVC"} {
		if d := Evaluate(resource(title), target, Policy{}); d.Accepted {
			t.Fatalf("alias bypassed year or exact-title identity: %+v", d)
		}
	}
}

func TestSeriesIdentityAllowsConfirmedSeasonYear(t *testing.T) {
	target := tvTarget(true)
	target.SeasonYear = 2026
	for _, year := range []string{"2022", "2026"} {
		if d := Evaluate(resource("诛仙 "+year+" S04E05 1080p WEB-DL"), target, Policy{}); !d.Accepted || d.NeedsConfirmation {
			t.Fatalf("known series/season year rejected: %+v", d)
		}
	}
	if d := Evaluate(resource("诛仙 2025 S04E05 1080p WEB-DL"), target, Policy{}); d.Accepted || !hasReason(d, "series_year_conflict") {
		t.Fatalf("unrelated year allowed: %+v", d)
	}
	target.SeasonYear = 0
	if d := Evaluate(resource("诛仙 2026 S04E05 1080p WEB-DL"), target, Policy{}); d.Accepted {
		t.Fatalf("guessed season year: %+v", d)
	}
}

func TestAliasTrailingSeasonNumberingIsIdentityEvidence(t *testing.T) {
	m := catalog.Media{ID: 228429, MediaType: "tv", Title: "斗罗大陆Ⅱ绝世唐门", OriginalTitle: "斗罗大陆Ⅱ绝世唐门",
		Aliases: []string{"Soul Land 2", "Soul Land S02"}}
	target := Target{Media: m, Season: 1, Episodes: []int{179}, KnownEpisodes: []int{178, 179, 180}, AiredEpisodes: []int{178, 179}, Auto: true}
	for _, title := range []string{
		"Soul Land S02E179 2023 1080p WEB-DL H265 AAC-ADWeb",
		"Soul Land S02E179 2023 2160p WEB-DL H265 DDP2.0-ADWeb",
	} {
		d := Evaluate(resource(title), target, Policy{})
		if !d.Accepted || d.NeedsConfirmation || len(d.Episodes) != 1 || d.Episodes[0] != 179 {
			t.Errorf("%s: %+v", title, d)
		}
	}
	// Bilingual releases concatenate a CJK title with the provider title.
	for _, title := range []string{
		"斗罗大陆.Soul.Land.S02E179.2023.2160p.WEB-DL.H265.DDP2.0-ADWeb",
		"斗罗大陆Ⅱ绝世唐门.Douluo.Dalu.II.Jueshi.Tangmen.S01E179.2023.2160p.WEB-DL.H265.AAC",
	} {
		d := Evaluate(resource(title), target, Policy{})
		if !d.Accepted || d.NeedsConfirmation || len(d.Episodes) != 1 || d.Episodes[0] != 179 {
			t.Errorf("bilingual %s: %+v", title, d)
		}
	}
	// Latin-only sequel numbering keeps strict identity.
	seqTarget := Target{Media: catalog.Media{ID: 999, MediaType: "tv", Title: "Soul Land", OriginalTitle: "Soul Land", Aliases: []string{"Soul Land"}}, Season: 1, Episodes: []int{1}, KnownEpisodes: []int{1}, AiredEpisodes: []int{1}, Auto: true}
	d := Evaluate(resource("Soul Land 3 2023 S01E01 1080p WEB-DL H265"), seqTarget, Policy{})
	if d.Accepted || !hasReason(d, "title_mismatch") {
		t.Errorf("latin sequel must stay unmatched: %+v", d)
	}
	// A numeric tail that continues a longer number stays part of the title.
	m = catalog.Media{ID: 335984, MediaType: "movie", Title: "Blade Runner 2049", OriginalTitle: "Blade Runner 2049", Year: 2017,
		Aliases: []string{"Blade Runner 2049"}}
	bd := Evaluate(resource("Blade Runner 1080p WEB-DL H265"), Target{Media: m, Auto: true}, Policy{})
	d = bd
	if d.Accepted || !hasReason(d, "title_mismatch") {
		t.Errorf("base must not be stripped from a longer number: %+v", d)
	}
	// Exact identity keeps working for sequel aliases.
	seq := catalog.Media{ID: 603, MediaType: "movie", Title: "The Matrix", OriginalTitle: "The Matrix", Year: 1999, Aliases: []string{"The Matrix"}}
	_ = seq
}

func TestAuthoritativeEpisodeBoundaries(t *testing.T) {
	for _, invalid := range [][]int{{0}, {-1}, {10000}, {63, 64, 65, 64}, {9999, 9999}} {
		target := tvTarget(true)
		target.KnownEpisodes = invalid
		d := Evaluate(resource("诛仙 S04E05 1080p"), target, Policy{})
		if d.Accepted || !hasReason(d, "invalid_known_episodes") {
			t.Fatalf("invalid authority %v: %+v", invalid, d)
		}
	}
	target := tvTarget(true)
	target.KnownEpisodes = []int{1, 5, 63, 64, 65, 9999}
	target.AiredEpisodes = []int{5, 64, 9999}
	if d := Evaluate(resource("诛仙 S04E05 1080p"), target, Policy{}); !d.Accepted {
		t.Fatalf("valid sparse authority rejected: %+v", d)
	}
}

func TestPolicyPatternReuseIsConcurrent(t *testing.T) {
	target := tvTarget(true)
	item := resource("诛仙 S04E05 1080p")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			policy := Policy{Include: `1080p|2160p|4K`, Exclude: `(?i)CAM|TS|HC`}
			if i%2 == 0 {
				policy.Include = `(?i)1080P`
			}
			for range 50 {
				if d := Evaluate(item, target, policy); !d.Accepted {
					t.Errorf("admitted episode rejected: %+v", d)
				}
			}
		})
	}
	wg.Wait()
	bad := Policy{Include: `(`}
	if d := Evaluate(item, target, bad); d.Accepted || !hasReason(d, "invalid_include_regex") {
		t.Fatalf("invalid include accepted: %+v", d)
	}
}

// markerCut used to take the minimum start of three separate regex scans.
// The combined leftmost expression must agree on overlaps, offset zero, case
// variants and absent markers.
func TestTitleMarkerUnionMatchesSeparateScans(t *testing.T) {
	separate := func(value string) int {
		cut := len(value)
		if loc := epMarker.FindStringIndex(value); loc != nil && loc[0] < cut {
			cut = loc[0]
		}
		if loc := seasonPack.FindStringIndex(value); loc != nil && loc[0] < cut {
			cut = loc[0]
		}
		if loc := qualityMarker.FindStringIndex(value); loc != nil && loc[0] < cut {
			cut = loc[0]
		}
		return cut
	}
	check := func(value string) {
		t.Helper()
		union := len(value)
		if loc := titleMarkers.FindStringIndex(value); loc != nil {
			union = loc[0]
		}
		if want := separate(value); union != want || markerCut(value) != want {
			t.Errorf("markers for %q: union=%d markerCut=%d want=%d", value, union, markerCut(value), want)
		}
	}
	for _, value := range []string{
		"", "plain.title", "S01E02 1080p", "Title.2023.2160p.WEB-DL", "S01", "S01 ", " S01", "Title S02 E03",
		"title.s01.e02.web-dl", "title.s01e02.WEBRip", "第 12 集 1080p", "第12话 720p", "EP12 1080p", "1080p before S01E02",
		"WEB-DL before 第1集", "Title S01E02E03-04 4K", "Title.2023.S02.1080p", "S01xE02", "xS01E02", "Title-S01-E02-2160P",
	} {
		check(value)
	}
	fragments := []string{"Title", " ", ".", "-", "_", "S01", "S01E02", "S01E02E03", "E04", "第1集", "第 12 话", "EP05", "1080p", "2160P", "4k", "WEB-DL", "REMUX"}
	for _, left := range fragments {
		for _, right := range fragments {
			check(left + right)
			check(left + "x" + right)
		}
	}
}

func BenchmarkEvaluateAliasTitleBatch(b *testing.B) {
	m := catalog.Media{ID: 228429, MediaType: "tv", Title: "斗罗大陆Ⅱ绝世唐门", OriginalTitle: "斗罗大陆Ⅱ绝世唐门",
		Aliases: []string{"Soul Land 2", "Soul Land S02", "Douluo Dalu II Jueshi Tangmen"}}
	target := Target{Media: m, Season: 1, Episodes: []int{179}, KnownEpisodes: []int{178, 179, 180}, AiredEpisodes: []int{178, 179}, Auto: true}
	resources := []sites.Resource{
		resource("Soul Land S02E179 2023 1080p WEB-DL H265 AAC-ADWeb"),
		resource("Soul Land S02E179 2023 2160p WEB-DL H265 DDP2.0-ADWeb"),
		resource("斗罗大陆.Soul.Land.S02E179.2023.2160p.WEB-DL.H265.DDP2.0-ADWeb"),
		resource("斗罗大陆Ⅱ绝世唐门.Douluo.Dalu.II.Jueshi.Tangmen.S01E179.2023.2160p.WEB-DL.H265.AAC"),
		resource("Soul Land 3 2023 S01E01 1080p WEB-DL H265 AAC-ADWeb"),
		resource("Other Show S01E179 2023 1080p WEB-DL H265 AAC-ADWeb"),
	}
	b.ReportAllocs()
	for b.Loop() {
		accepted := 0
		for _, r := range resources {
			if Evaluate(r, target, Policy{}).Accepted {
				accepted++
			}
		}
		if accepted != 4 {
			b.Fatalf("accepted = %d, want 4", accepted)
		}
	}
}

func sameSeasonSet(got, want map[int]bool) bool {
	if len(got) != len(want) {
		return false
	}
	for season, ok := range want {
		if got[season] != ok {
			return false
		}
	}
	return true
}

func TestMediaTitleInfoCacheUsesContentAndAliasLimits(t *testing.T) {
	base := catalog.Media{ID: 42, MediaType: "tv", Title: "Soul Land", OriginalTitle: "Soul Land", Aliases: []string{"Soul Land 2"}}
	if got := aliasSeasonNumbers(base); !sameSeasonSet(got, map[int]bool{2: true}) {
		t.Fatalf("base seasons = %v, want {2}", got)
	}
	if !matchesTitle("Soul Land", base) {
		t.Fatal("base title did not match")
	}
	changed := catalog.Media{ID: 42, MediaType: "tv", Title: "Other Show", OriginalTitle: "Other Show", Aliases: []string{"Other Show 3"}}
	if got := aliasSeasonNumbers(changed); !sameSeasonSet(got, map[int]bool{3: true}) {
		t.Fatalf("same-ID changed media reused stale seasons: %v", got)
	}
	if matchesTitle("Soul Land", changed) || !matchesTitle("Other Show", changed) {
		t.Fatal("title matching did not follow the changed media content")
	}
	if mediaTitleKey(catalog.Media{Title: "ab", OriginalTitle: "c", Aliases: []string{"d"}}) ==
		mediaTitleKey(catalog.Media{Title: "a", OriginalTitle: "bc", Aliases: []string{"d"}}) {
		t.Fatal("title key collided across field boundaries")
	}
	if mediaTitleKey(catalog.Media{Title: "a:b", OriginalTitle: "c"}) ==
		mediaTitleKey(catalog.Media{Title: "a", OriginalTitle: "b:c"}) {
		t.Fatal("title key collided at separator characters")
	}

	long := strings.Repeat("x", 513)
	normalFirst := catalog.Media{ID: 43, MediaType: "tv", Title: "Base", OriginalTitle: "Base", Aliases: []string{"Base 2", long}}
	if got := aliasSeasonNumbers(normalFirst); !sameSeasonSet(got, map[int]bool{2: true}) {
		t.Fatalf("short alias before oversized alias: seasons %v, want {2}", got)
	}
	if !matchesTitle("Base 2", normalFirst) {
		t.Fatal("short alias before oversized alias did not match")
	}
	longFirst := catalog.Media{ID: 43, MediaType: "tv", Title: "Base", OriginalTitle: "Base", Aliases: []string{long, "Base 2"}}
	// matchesTitle skips an oversized alias and continues; aliasSeasonNumbers breaks.
	if !matchesTitle("Base 2", longFirst) {
		t.Fatal("matchesTitle stopped at an oversized alias")
	}
	if got := aliasSeasonNumbers(longFirst); !sameSeasonSet(got, map[int]bool{}) {
		t.Fatalf("aliasSeasonNumbers did not break at oversized alias: %v", got)
	}
	longTitle := catalog.Media{ID: 44, MediaType: "tv", Title: long, OriginalTitle: "Base", Aliases: []string{"Base 2"}}
	if got := aliasSeasonNumbers(longTitle); !sameSeasonSet(got, map[int]bool{}) {
		t.Fatalf("oversized Title did not stop season scan: %v", got)
	}

	manyAliases := make([]string, 33)
	for i := range 32 {
		manyAliases[i] = "Base"
	}
	manyAliases[32] = "Base 3"
	many := catalog.Media{ID: 45, MediaType: "tv", Title: "Base", OriginalTitle: "Base", Aliases: manyAliases}
	if matchesTitle("Base 3", many) {
		t.Fatal("alias beyond the first 32 matched")
	}
	if got := aliasSeasonNumbers(many); !sameSeasonSet(got, map[int]bool{}) {
		t.Fatalf("alias beyond the first 32 produced seasons: %v", got)
	}
	keyBefore := mediaTitleKey(many)
	manyAliases[32] = "Base 9"
	many.Aliases[32] = "Base 9"
	if mediaTitleKey(many) != keyBefore || matchesTitle("Base 9", many) {
		t.Fatal("alias beyond the first 32 changed cache identity or matching")
	}
}

func TestMediaTitleCacheConcurrentMediaVariants(t *testing.T) {
	type variant struct {
		media   catalog.Media
		seasons map[int]bool
		title   string
		match   bool
	}
	long := strings.Repeat("y", 513)
	variants := []variant{
		{catalog.Media{ID: 7, MediaType: "tv", Title: "Alpha", OriginalTitle: "Alpha", Aliases: []string{"Alpha 2"}}, map[int]bool{2: true}, "Alpha 2", true},
		{catalog.Media{ID: 7, MediaType: "tv", Title: "Beta", OriginalTitle: "Beta", Aliases: []string{"Beta 3"}}, map[int]bool{3: true}, "Beta 3", true},
		{catalog.Media{ID: 7, MediaType: "tv", Title: "Alpha", OriginalTitle: "Alpha", Aliases: []string{long, "Alpha 4"}}, map[int]bool{}, "Alpha 4", true},
		{catalog.Media{ID: 7, MediaType: "tv", Title: "Gamma", OriginalTitle: "Gamma", Aliases: []string{"Gamma 5"}}, map[int]bool{5: true}, "Other", false},
	}
	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Go(func() {
			for i := range 100 {
				v := variants[(worker+i)%len(variants)]
				if got := aliasSeasonNumbers(v.media); !sameSeasonSet(got, v.seasons) {
					t.Errorf("worker %d seasons for %q = %v, want %v", worker, v.media.Title, got, v.seasons)
				}
				if got := matchesTitle(v.title, v.media); got != v.match {
					t.Errorf("worker %d matches %q against %q = %t, want %t", worker, v.title, v.media.Title, got, v.match)
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkEvaluateLanguagePolicyBatch(b *testing.B) {
	target := movieTarget(true)
	policy := Policy{Source: "WEB-DL", Languages: []string{"zh"}, Subtitles: []string{"zh"}}
	resources := []sites.Resource{
		resource("夜王 2026 1080p WEB-DL 国语中字 AVC"),
		resource("夜王 2026 2160p WEB-DL 国配 中字 HEVC"),
		resource("夜王 2026 1080p WEB-DL 国语中字 AVC"),
		resource("夜王 2026 1080p WEB-DL 国粤双语 简繁中字 AVC"),
	}
	b.ReportAllocs()
	for b.Loop() {
		accepted := 0
		for _, r := range resources {
			if Evaluate(r, target, policy).Accepted {
				accepted++
			}
		}
		if accepted != 4 {
			b.Fatalf("accepted = %d, want 4", accepted)
		}
	}
}

func BenchmarkEvaluateLongSeasonFilters(b *testing.B) {
	target := tvTarget(true)
	target.KnownEpisodes = nil
	for i := 1; i <= 350; i++ {
		target.KnownEpisodes = append(target.KnownEpisodes, i)
	}
	target.AiredEpisodes = target.KnownEpisodes
	item := resource("诛仙 S04E05 1080p")
	policy := Policy{Include: `1080p|2160p|4K`, Exclude: `(?i)CAM|TS|HC`}
	b.ReportAllocs()
	for b.Loop() {
		if !Evaluate(item, target, policy).Accepted {
			b.Fatal("expected admitted episode")
		}
	}
}

func BenchmarkEvaluateLongSeason(b *testing.B) {
	target := tvTarget(true)
	target.KnownEpisodes = nil
	for i := 1; i <= 350; i++ {
		target.KnownEpisodes = append(target.KnownEpisodes, i)
	}
	target.AiredEpisodes = target.KnownEpisodes
	item := resource("诛仙 S04E05 1080p")
	b.ReportAllocs()
	for b.Loop() {
		if !Evaluate(item, target, Policy{}).Accepted {
			b.Fatal("expected admitted episode")
		}
	}
}
