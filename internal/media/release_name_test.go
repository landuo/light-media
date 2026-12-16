package media

import (
	"reflect"
	"testing"
)

func TestMovieBilingualHighFrameRateReleaseName(t *testing.T) {
	for _, rate := range []string{"60Fps", "59.94fps", "120FPS"} {
		name := "[飞驰人生3].Pegasus.3.2026.2160p.WEB-DL." + rate + ".HDRVivid.H265.10bit.AAC-UBWEB.mp4"
		p := Parse(name)
		if p.Status != Parsed || p.Type != "movie" || p.Title != "Pegasus 3" || p.Year != 2026 || !reflect.DeepEqual(p.AlternateTitles, []string{"飞驰人生3"}) {
			t.Fatalf("%s: %+v", name, p)
		}
	}
	for _, name := range []string{
		"[飞驰人生3].Pegasus.3.2026.2160p.WEB-DL.60Fps.HDRVivid.This.Is.Another.Film.H265.AAC-UBWEB.mp4",
		"[飞驰人生3].Pegasus.3.2026.2160p.WEB-DL.60Fps.HDRVivid.UNKNOWN.H265.AAC-UBWEB.mp4",
	} {
		if p := Parse(name); p.Status == Parsed {
			t.Fatalf("unknown release suffix accepted: %s: %+v", name, p)
		}
	}
}

func TestBilingualTitleDoesNotDiscardOtherBracketedInformation(t *testing.T) {
	for _, tc := range []struct {
		name, title string
	}{
		{"[English.Group].Film.2024.1080p.WEB-DL.mkv", "[English Group] Film"},
		{"[2160].Film.2024.1080p.WEB-DL.mkv", "[2160] Film"},
		{"Film.[副标题].2024.1080p.WEB-DL.mkv", "Film [副标题]"},
	} {
		p := Parse(tc.name)
		if p.Status != Parsed || p.Title != tc.title || len(p.AlternateTitles) != 0 {
			t.Fatalf("bracketed information was silently removed: %+v", p)
		}
	}
}

func TestM2TSReleaseNamesUseTheSameIdentityParsing(t *testing.T) {
	for _, name := range []string{"Film.2024.1080p.BluRay.m2ts", "Series.S02E03.m2ts"} {
		if p := Parse(name); p.Status != Parsed {
			t.Fatalf("supported media extension rejected: %s: %+v", name, p)
		}
	}
}

func TestFourDigitSeasonEpisodeReleaseNames(t *testing.T) {
	for _, tc := range []struct {
		name     string
		episodes []int
		year     int
	}{
		{"One.Piece.S23E1160.1999.1080p.WEB-DL.mkv", []int{1160}, 1999},
		{"One.Piece.S23 E1175.1080p.WEB-DL.mkv", []int{1175}, 0},
		{"One.Piece.S23E1160-E1162.mkv", []int{1160, 1161, 1162}, 0},
		{"One.Piece.S23E1160-1162.mkv", []int{1160, 1161, 1162}, 0},
		{"One.Piece.S23E1160E1180.mkv", []int{1160, 1180}, 0},
		{"One.Piece.S23E999E1000.mkv", []int{999, 1000}, 0},
		{"One.Piece.S23E1160-2026.1080p.WEB-DL.mkv", []int{1160}, 2026},
	} {
		p := Parse(tc.name)
		if p.Status != Parsed || p.Type != "episode" || p.Title != "One Piece" || p.Year != tc.year ||
			p.Original == nil || p.Original.Season == nil || *p.Original.Season != 23 || !reflect.DeepEqual(p.Original.Episodes, tc.episodes) {
			t.Errorf("%s: %+v numbering=%+v", tc.name, p, p.Original)
		}
	}
	for _, name := range []string{
		"One.Piece.S23E11600.mkv",
		"One.Piece.S23E11600-2026.1080p.mkv",
		"One.Piece.S23 E11600.mkv",
		"One.Piece.S23E1160E11800.mkv",
		"One.Piece.S23E1160-E11800.mkv",
		"One.Piece.S23E1160-11800.mkv",
		"One.Piece.S23E1160E1160.mkv",
		"One.Piece.S23E1160.第1161集.mkv",
	} {
		if p := Parse(name); p.Status == Parsed {
			t.Errorf("accepted ambiguous or out-of-range numbering: %s: %+v", name, p)
		}
	}
}

func TestMovieReleaseNamesKeepTechnicalSuffixOutOfIdentity(t *testing.T) {
	for _, name := range []string{
		"Joker.Folie.a.Deux.2024.2160p.AMZN.WEB-DL.H265.HDR.DDP5.1-ADWeb.mkv",
		"Joker.Folie.a.Deux.2024.1080p.NF.WEB-DL.H264.DDP5.1-TEST.mkv",
		"Joker.Folie.a.Deux.2024.2160p.BluRay.DTS-HD.MA5.1.x265-TEST.mkv",
	} {
		p := Parse(name)
		if p.Status != Parsed || p.Title != "Joker Folie a Deux" || p.Year != 2024 || p.Type != "movie" {
			t.Fatalf("%s: %+v", name, p)
		}
	}
	if p := Parse("Joker.2024.This.Is.Another.Film-TEST.mkv"); p.Status == Parsed {
		t.Fatal("arbitrary second title accepted")
	}
	if NormalizeTitle("Joker: Folie à Deux") != NormalizeTitle("Joker.Folie.a.Deux") {
		t.Fatal("release accent variant rejected")
	}
}

func TestMovieReleaseNamesAcceptUltraHDBlurayAudioSuffixes(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		year        int
	}{
		{"Furious.7.2015.Extended.UHD.Blu-ray.2160p.REMUX.HEVC.DTS-X.HRA7.1-HDH.mkv", "Furious 7", 2015},
		{"Fast.Five.2011.UHD.Blu-ray.2160p.REMUX.HEVC.DTS-X.MA7.1-HDH.mkv", "Fast Five", 2011},
		{"Fast.and.Furious.6.2013.Extended.UHD.Blu-ray.2160p.REMUX.HEVC.DTS5.1-HDH.mkv", "Fast and Furious 6", 2013},
		{"Fast.X.2023.UHD.Blu-ray.2160p.REMUX.HEVC.Atmos.TrueHD7.1-HDH.mkv", "Fast X", 2023},
	} {
		p := Parse(tc.name)
		if p.Status != Parsed || p.Type != "movie" || p.Title != tc.title || p.Year != tc.year {
			t.Fatalf("%s: %+v", tc.name, p)
		}
	}
	if p := Parse("Furious.7.2015.UHD.Blu-ray.2160p.Another.Film.DTS-X.HRA7.1-HDH.mkv"); p.Status == Parsed {
		t.Fatalf("accepted another title in the release suffix: %+v", p)
	}
}

func TestMovieITunesReleaseNames(t *testing.T) {
	for _, platform := range []string{"iT", "IT", "it", "iTunes"} {
		name := "Moana.2026.2160p." + platform + ".WEB-DL.DDP5.1.Atmos.H.265-DepWeb.mkv"
		p := Parse(name)
		if p.Status != Parsed || p.Title != "Moana" || p.Year != 2026 || p.Type != "movie" {
			t.Fatalf("%s: %+v", name, p)
		}
	}
	for _, name := range []string{
		"Moana.2026.2160p.It.Is.Another.Film.WEB-DL.DDP5.1.Atmos.H.265-DepWeb.mkv",
		"Moana.2026.2160p.iT.UNKNOWN.WEB-DL.DDP5.1.Atmos.H.265-DepWeb.mkv",
	} {
		if p := Parse(name); p.Status == Parsed {
			t.Fatalf("unrecognized title or suffix accepted: %s: %+v", name, p)
		}
	}
	if p := Parse("It.2017.2160p.iT.WEB-DL.H.265-DepWeb.mkv"); p.Status != Parsed || p.Title != "It" || p.Year != 2017 {
		t.Fatalf("platform marker changed film title: %+v", p)
	}
}

func TestMovieReleaseNamesAcceptAudioCountAndHyphenatedGroupAfterDot(t *testing.T) {
	name := "God.of.Gamblers.II.1991.BluRay.1080p.x265.10bit.2Audio.MNHD-FRDS.mkv"
	p := Parse(name)
	if p.Status != Parsed || p.Type != "movie" || p.Title != "God of Gamblers II" || p.Year != 1991 {
		t.Fatalf("%s: %+v", name, p)
	}
}
