package words

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dlclark/regexp2/v2"
)

// These rules mirror the CustomIdentifiers shapes seen in production: label
// replacements, regex replacements, offset rules and combined rules. Titles are
// unique per cycle so the prepared-result memo does not hide rule parsing.
var uniqueTitleRules = []string{
	`(?i)Example => 测试`,
	`(?i)腾讯视频 => WEB-DL`,
	`(?i)WeTV => WEB-DL`,
	`(?i)优酷 => WEB-DL`,
	`(?i)爱奇艺 => WEB-DL`,
	`(?i)Netflix => NF`,
	`(?i)Disney\+? => DSNP`,
	`(?i)AMZN => AMZN`,
	`(?i)ATVP => ATVP`,
	`(?i)HMAX => HMAX`,
	`(?i)Blu-?Ray => BluRay`,
	`(?i)UHD => UHD`,
	`第(\d+)集 => E\1`,
	`第([一二三四五六七八九十]+)集 => E\1`,
	`(?<=S\d+)E(\d+) => E\1`,
	`(?i)国语 => 国语`,
	`(?i)中字 => 中字`,
	`(?i)双语 => 双语`,
	`(?i)4K => 2160p`,
	`(?i)2160P => 2160p`,
	`E => E && 第 <> 集 >> EP+1`,
	`E(\d+) => E\1 && S <> E >> EP+1`,
	`测试 => 测试 && 第 <> 集 >> EP+2`,
	`WEB => WEB && S <> E >> EP+1`,
	`H265 => H265 && S <> E >> EP+1`,
	`S => S && 第 <> 集 >> EP-1`,
	`第 <> 集 >> EP-1`,
	`第 <> 集 >> EP+2`,
	`E <> \.mkv >> EP-2`,
}

func uniquePrepareTitles() []string {
	titles := make([]string, 4096)
	for i := range titles {
		titles[i] = fmt.Sprintf("测试剧集.S%02dE%03d.%d.2160p.WEB-DL.H265.国语中字", i/100%10+1, i%100, i)
	}
	return titles
}

func TestPreparedRulesPreserveFailuresIndicesAndOffsets(t *testing.T) {
	m, err := New([]string{
		"# comment",
		"",
		"  ",
		"Show => 测试",
		"X >> Y <> Z",
		"A => B && C >> D <> E",
		"第 <> 集 >> EP-1",
		"12 => X",
		`(Show) => \9`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for call := range 2 {
		got := m.Prepare("Show 第01集 12")
		if got.Title != "测试 第00集 X" || got.Limited || got.Failed != 3 {
			t.Fatalf("call %d: title=%q failed=%d limited=%t", call, got.Title, got.Failed, got.Limited)
		}
		wantApplied := []int{3, 6, 7}
		if fmt.Sprint(got.Applied) != fmt.Sprint(wantApplied) {
			t.Fatalf("call %d: applied=%v, want %v", call, got.Applied, wantApplied)
		}
	}
}

func TestReplacementTemplateCacheKeepsSemanticsAndIsConcurrent(t *testing.T) {
	m, err := New([]string{`(Show) (\d+) => \2-\1`, `(?P<name>Show) (?P<num>\d+) => \g<num>-\g<name>`})
	if err != nil {
		t.Fatal(err)
	}
	first := m.Prepare("Show 12")
	second := m.Prepare("Show 12")
	if first.Title != "12-Show" || second.Title != "12-Show" || first.Failed != 0 || second.Failed != 0 {
		t.Fatalf("regex replacement changed: first=%+v second=%+v", first, second)
	}
	for range 2 {
		if _, _, err := m.replace("Show 12", `(Show) (\d+)`, `\9`); err == nil {
			t.Fatal("invalid group reference was accepted")
		}
	}
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Go(func() {
			for i := range 100 {
				title := fmt.Sprintf("Show %d", n*100+i)
				got := m.Prepare(title)
				want := fmt.Sprintf("%d-Show", n*100+i)
				if got.Title != want || got.Failed != 0 {
					t.Errorf("%q: %+v, want %q", title, got, want)
				}
			}
		})
	}
	wg.Wait()
	if !m.MatchesRules([]string{`(Show) (\d+) => \2-\1`, `(?P<name>Show) (?P<num>\d+) => \g<num>-\g<name>`}) {
		t.Fatal("rules changed")
	}
}

func regexp2LiteralReplace(t *testing.T, title, pattern, value string) (string, bool, error) {
	t.Helper()
	m, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	re, err := m.compile(pattern)
	if err != nil {
		return title, false, err
	}
	if _, err := replacement(re, value); err != nil {
		return title, false, err
	}
	count := 0
	out, err := re.ReplaceFunc(title, func(regexp2.Match) string {
		count++
		return value
	}, -1, -1)
	if err != nil || len(out) > 64<<10 {
		return title, false, errRecognitionLimit
	}
	return out, count > 0, nil
}

func TestCaseInsensitiveLiteralRulesMatchRegexp2(t *testing.T) {
	for _, tc := range []struct{ title, pattern, value string }{
		{"Example.example.EXAMPLE 中", `(?i)Example`, "测试"},
		{"腾讯视频.剧集.腾讯视频", `(?i)腾讯视频`, "WEB-DL"},
		{"电影 4K 2160p 4k", `(?i)4K`, "2160p"},
		{"中字 中字 中字", `(?i)中字`, "字幕"},
		{"web-dl WEB-DL Web-DL", `(?i)WEB-DL`, "WEB-DL"},
		{"aaaaa", `(?i)aa`, "X"},
		{"Show Me", `(?i)Show`, "$1"},
		{"K K k", `(?i)k`, "X"},
		{"ſ S s", `(?i)s`, "X"},
		{"İ I ı i", `(?i)i`, "X"},
		{"é É e", `(?i)É`, "E"},
		{"Example 中", `(?i)Example 中`, "X"},
		{"NoMatch", `(?i)Absent`, "X"},
	} {
		m, err := New(nil)
		if err != nil {
			t.Fatal(err)
		}
		got, applied, err := m.replace(tc.title, tc.pattern, tc.value)
		want, wantApplied, wantErr := regexp2LiteralReplace(t, tc.title, tc.pattern, tc.value)
		if got != want || applied != wantApplied || (err == nil) != (wantErr == nil) {
			t.Errorf("%q %q => %q: got (%q, %t, %v), regexp2 (%q, %t, %v)", tc.title, tc.pattern, tc.value, got, applied, err, want, wantApplied, wantErr)
		}
	}
	m, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, applied, err := m.replace("AA", `(?i)a`, strings.Repeat("x", 64<<10)); err != errRecognitionLimit || applied {
		t.Fatalf("oversized folded replacement: applied=%t err=%v", applied, err)
	}
	if _, applied, err := m.replace("Show", `(?i)Show`, `\q`); err == nil || applied {
		t.Fatalf("backslash replacement was accepted: applied=%t err=%v", applied, err)
	}
}

var caseInsensitiveLabelRules = []string{
	`(?i)Example => 测试`,
	`(?i)Netflix => NF`,
	`(?i)WEB-DL => WEB-DL`,
	`(?i)H265 => H265`,
	`(?i)国语 => 国语`,
	`(?i)中字 => 中字`,
	`(?i)2160p => 2160p`,
	`(?i)1080p => 1080p`,
	`(?i)AMZN => AMZN`,
	`(?i)ATVP => ATVP`,
	`(?i)UHD => UHD`,
	`(?i)BluRay => BluRay`,
	`(?i)WEBRip => WEBRip`,
}

func TestLiteralPatternClassifiesOnlySafeLiterals(t *testing.T) {
	for _, tc := range []struct {
		pattern, literal string
		fold, ok         bool
	}{
		{`(?i)Example`, "Example", true, true},
		{`(?i)腾讯视频`, "腾讯视频", false, true},
		{`(?i)WEB-DL`, "WEB-DL", true, true},
		{`Example`, "Example", false, true},
		{`(?i)Ex.ample`, "", false, false},
		{`(?i)Example|Other`, "", false, false},
		{`(?i)É`, "", false, false},
		{`(?i)`, "", false, false},
		{``, "", false, false},
		{`Ex(ample)`, "", false, false},
	} {
		literal, fold, ok := literalPattern(tc.pattern)
		if literal != tc.literal || fold != tc.fold || ok != tc.ok {
			t.Errorf("literalPattern(%q) = (%q, %t, %t), want (%q, %t, %t)", tc.pattern, literal, fold, ok, tc.literal, tc.fold, tc.ok)
		}
	}
}

func TestLiteralFastPathStaysOffRegexp2(t *testing.T) {
	m, err := New([]string{`(?i)Example => 测试`, `(?i)腾讯视频 => WEB-DL`})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Prepare("Example 腾讯视频"); got.Title != "测试 WEB-DL" || got.Failed != 0 {
		t.Fatalf("literal rules: %+v", got)
	}
	m.mu.Lock()
	compiled, parsed := len(m.cache), len(m.replacements)
	m.mu.Unlock()
	if compiled != 0 || parsed != 0 {
		t.Fatalf("literal rules compiled regexp2: cache=%d replacements=%d", compiled, parsed)
	}
	// A regex operator, a non-ASCII cased literal, and a title containing a
	// non-ASCII case-foldable rune must all stay on the regexp2 path.
	m2, err := New([]string{`(?i)Ex.ample => 测试`, `(?i)É => E`, `(?i)k => K`})
	if err != nil {
		t.Fatal(err)
	}
	m2.Prepare("Example É K K")
	m2.mu.Lock()
	compiled, parsed = len(m2.cache), len(m2.replacements)
	m2.mu.Unlock()
	if compiled != 3 || parsed != 3 {
		t.Fatalf("non-literal/Unicode-cased rules skipped regexp2: cache=%d replacements=%d", compiled, parsed)
	}
}

func BenchmarkPrepareCaseInsensitiveLabels(b *testing.B) {
	m, err := New(caseInsensitiveLabelRules)
	if err != nil {
		b.Fatal(err)
	}
	titles := uniquePrepareTitles()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := m.Prepare(titles[i%len(titles)]); got.Title == "" {
			b.Fatal("empty recognition result")
		}
	}
}

func BenchmarkPrepareUniqueReleaseTitles(b *testing.B) {
	m, err := New(uniqueTitleRules)
	if err != nil {
		b.Fatal(err)
	}
	titles := uniquePrepareTitles()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := m.Prepare(titles[i%len(titles)]); got.Title == "" {
			b.Fatal("empty recognition result")
		}
	}
}
