package app

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"light-media/internal/catalog"
	"light-media/internal/media"
	"light-media/internal/releasemeta"
)

var directoryChineseSeasonSuffix = regexp.MustCompile(`第\s*[0-9一二三四五六七八九十]+\s*季$`)

func directoryLocalizedSeasonAliases(p media.ParseResult) ([]string, error) {
	if p.Type != "episode" || p.Original == nil || p.Original.Form != "season_episode" || p.Original.Season == nil {
		return nil, nil
	}
	var localized []string
	for _, name := range p.AlternateTitles {
		suffix := directoryChineseSeasonSuffix.FindStringIndex(name)
		if suffix == nil || suffix[0] == 0 {
			continue
		}
		season, err := releasemeta.SearchInputKeyword(name[suffix[0]:])
		if err != nil || season.Season == nil || !season.Season.IsInt64() || season.Season.Int64() != int64(*p.Original.Season) {
			return nil, bad("DIRECTORY_NUMBERING_REVIEW", "中文季号与文件中的季集编号不一致，请在“手动整理”中确认")
		}
		localized = append(localized, strings.TrimSpace(name[:suffix[0]]))
	}
	return localized, nil
}

// A bilingual release with redundant season numbering provides two title
// aliases and a release year. A partial hit or a solitary unrelated TV search
// result cannot override that evidence.
func (a *App) directoryBilingualTVMatches(ctx context.Context, p media.ParseResult) (map[int64]catalog.Media, bool, error) {
	primary, year := p.Title, p.Year
	if release := directoryTVReleaseYear.FindStringSubmatch(primary); release != nil {
		primary = release[1]
		if year == 0 {
			year, _ = strconv.Atoi(release[2])
		}
	}
	if year == 0 {
		return nil, false, nil
	}
	localized, err := directoryLocalizedSeasonAliases(p)
	if err != nil {
		return nil, true, err
	}
	if len(localized) == 0 {
		return nil, false, nil
	}
	// Preserve the existing precedence for an actual show named "Title 20xx".
	if primary != p.Title {
		matches, err := a.directoryTitleMatches(ctx, "tv", p.Year, []string{p.Title}, true, true)
		if err == nil && len(matches) != 0 {
			return matches, true, nil
		}
	}

	candidates := map[int64]catalog.Media{}
	var searchErr error
	queried := false
	for _, name := range append(localized, primary) {
		matches, err := a.directoryTitleMatches(ctx, "tv", 0, []string{name}, false, true)
		if err != nil {
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			searchErr = err
			continue
		}
		queried = true
		for id, candidate := range matches {
			candidates[id] = candidate
		}
	}
	if !queried {
		return nil, true, searchErr
	}
	for id, candidate := range candidates {
		if candidate.Year == year {
			continue
		}
		detail, err := a.media(ctx, "tv", id)
		if err != nil {
			return nil, true, err
		}
		matched := false
		for _, season := range detail.Seasons {
			if season.SeasonNumber == *p.Original.Season && strings.HasPrefix(season.AirDate, strconv.Itoa(year)+"-") {
				matched = true
				break
			}
		}
		if !matched {
			delete(candidates, id)
		}
	}
	return candidates, true, nil
}
