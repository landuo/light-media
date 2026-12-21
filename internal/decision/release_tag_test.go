package decision

import (
	"strings"
	"testing"

	"light-media/internal/sites"
)

// oldReleaseTagText is the original per-call marker scan; releaseTagSuffix and
// releaseTagText must keep producing the same suffix and audio text.
func oldReleaseTagText(resource sites.Resource) string {
	title := stripExtension(resource.Title)
	start := len(title)
	if m := epMarker.FindStringIndex(title); m != nil {
		start = m[1]
	} else if years := yearMarker.FindAllStringIndex(title, -1); len(years) > 0 {
		start = years[len(years)-1][1]
	} else if m := qualityMarker.FindStringIndex(title); m != nil {
		start = m[0]
	}
	return title[start:] + " " + resource.Subtitle
}

func TestReleaseTagSuffixAndAudioTextMatchSeparateScans(t *testing.T) {
	for _, tc := range []struct{ title, subtitle string }{
		{"English Teacher 2024 1080p WEB-DL 国语中字", "English"},
		{"夜王 2026 1080p WEB-DL 国语中字 AVC", "English 英语音轨"},
		{"夜王 2026 2160p BluRay REMUX HEVC", "中字"},
		{"诛仙 S04E05 1080p WEB-DL 国语中字", "English"},
		{"Show 第12集 1080p WEB-DL 中字", "国配 粤配"},
		{"Show EP05 720p HDTV 无中文字幕", "English"},
		{"Movie 2019 2021 1080p WEB-DL", "双语"},
		{"Movie 202019 1080p WEB-DL", "双语"},
		{"Movie 12019 1080p WEB-DL", "双语"},
		{"Movie 20192020 1080p WEB-DL", "双语"},
		{"Movie.S01E02E03.1080p.WEB-DL", "English 5.1"},
		{"No markers 1080p", "国语"},
	} {
		r := resource(tc.title)
		r.Subtitle = tc.subtitle
		want := oldReleaseTagText(r)
		if got := releaseTagText(r); got != want {
			t.Errorf("%q: releaseTagText = %q, want %q", tc.title, got, want)
		}
		if got := releaseTagSuffix(r.Title) + " " + r.Subtitle; got != want {
			t.Errorf("%q: suffix + subtitle = %q, want %q", tc.title, got, want)
		}
		audio := r
		audio.Subtitle = nativeLanguageWord.ReplaceAllString(r.Subtitle, " ") + " " + strings.Join(explicitNativeAudio.FindAllString(r.Subtitle, -1), " ")
		wantAudio := subLanguageContext.ReplaceAllString(audioNegatives.ReplaceAllString(oldReleaseTagText(audio), " "), " ")
		gotAudio := subLanguageContext.ReplaceAllString(audioNegatives.ReplaceAllString(releaseTagSuffix(r.Title)+" "+audio.Subtitle, " "), " ")
		if gotAudio != wantAudio {
			t.Errorf("%q: audio text = %q, want %q", tc.title, gotAudio, wantAudio)
		}
	}
}
