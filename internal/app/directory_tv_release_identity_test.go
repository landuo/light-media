package app

import (
	"path/filepath"
	"testing"

	"light-media/internal/catalog"
	"light-media/internal/media"
)

func TestDirectoryBilingualTVMatchesFromByTitleAndSeasonYear(t *testing.T) {
	a, source, _ := importTestApp(t)
	from := catalog.Media{ID: 124364, MediaType: "tv", Title: "梦魇绝镇", OriginalTitle: "From", Year: 2022,
		Seasons: []catalog.SeasonSummary{{SeasonNumber: 1, AirDate: "2022-02-20"}, {SeasonNumber: 2, AirDate: "2023-04-23"}, {SeasonNumber: 4, AirDate: "2026-04-19"}}}
	unrelated := catalog.Media{ID: 250203, MediaType: "tv", Title: "好莱坞好兄弟", OriginalTitle: "Hollywood", Year: 2026,
		Seasons: []catalog.SeasonSummary{{SeasonNumber: 4, AirDate: "2026-04-20"}}}
	onePage := func(results ...catalog.Media) catalog.Page {
		return catalog.Page{Page: 1, TotalPages: 1, TotalResults: len(results), Results: results}
	}
	tooBroad := catalog.Page{Page: 1, TotalPages: 9, TotalResults: 180, Results: []catalog.Media{unrelated}}
	importCache(t, a, "directory-identify:tv:From 2022", tooBroad)
	importCache(t, a, "directory-identify:tv:From 2023", tooBroad)
	importCache(t, a, "directory-identify:tv:From 2026", onePage(unrelated))
	importCache(t, a, "directory-identify:tv:From", tooBroad)
	importCache(t, a, "directory-identify:tv:梦魇绝镇", onePage(from))
	importCache(t, a, "media:tv:124364", from)
	for _, tt := range []struct {
		name            string
		season, episode int
	}{
		{"[梦魇绝镇 第一季].From.2022.S01E01.2160p.MGMP.WEB-DL.H265.AAC-UBWEB.mkv", 1, 1},
		{"[梦魇绝镇 第二季].From.2023.S02E01.2160p.MGMP.WEB-DL.H265.AAC-UBWEB.mkv", 2, 1},
		{"[梦魇绝镇 第四季].From.2026.S04E10.2160p.AMZN.WEB-DL.H265.DDP5.1-UBWEB.mkv", 4, 10},
		{"[梦魇绝镇 第4季].From.S04E10.2026.2160p.AMZN.WEB-DL.mkv", 4, 10},
	} {
		result, err := a.directoryFileIdentity(t.Context(), DirectoryRule{MediaType: "tv"}, importScanFile{Path: filepath.Join(source, tt.name), Parsed: media.Parse(tt.name)})
		if err != nil || result.TMDBID != from.ID || len(result.Files) != 1 {
			t.Fatalf("%s: got %+v, %v", tt.name, result, err)
		}
		file := result.Files[0]
		if file.Season != tt.season || len(file.Episodes) != 1 || file.Episodes[0] != tt.episode {
			t.Fatalf("%s: unexpected episode %+v", tt.name, file)
		}
	}

	// An unrelated singleton must not win even if it has the advertised
	// premiere year and both name searches return it.
	importCache(t, a, "directory-identify:tv:梦魇绝镇", onePage(unrelated))
	importCache(t, a, "directory-identify:tv:From", onePage(unrelated))
	name := "[梦魇绝镇 第四季].From.2026.S04E10.2160p.AMZN.WEB-DL.mkv"
	if got, err := a.directoryFileIdentity(t.Context(), DirectoryRule{MediaType: "tv"}, importScanFile{Path: filepath.Join(source, name), Parsed: media.Parse(name)}); err == nil || got.TMDBID != 0 {
		t.Fatalf("an unrelated singleton was accepted: %+v, %v", got, err)
	}
	name = "[梦魇绝镇 第三季].From.2026.S04E10.2160p.AMZN.WEB-DL.mkv"
	if got, err := a.directoryFileIdentity(t.Context(), DirectoryRule{MediaType: "tv"}, importScanFile{Path: filepath.Join(source, name), Parsed: media.Parse(name)}); err == nil || got.TMDBID != 0 {
		t.Fatalf("conflicting season labels were accepted: %+v, %v", got, err)
	}
}
