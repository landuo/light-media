package words

import (
	"fmt"
	"sync"
	"testing"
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
