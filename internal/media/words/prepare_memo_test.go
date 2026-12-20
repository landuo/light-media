package words

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// These rules mirror the shape of production CustomIdentifiers: most are
// Unicode-aware regex replacements that do not match a given title. A periodic
// subscription check sees the same release titles again on every run.
var prepareBenchmarkRules = []string{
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
	`第(\d+)集 => E$1`,
	`第([一二三四五六七八九十]+)集 => E$1`,
	`(?<=S\d+)E(\d+) => E$1`,
	`(?i)国语 => 国语`,
	`(?i)中字 => 中字`,
	`(?i)双语 => 双语`,
	`(?i)4K => 2160p`,
	`(?i)2160P => 2160p`,
}

func prepareBenchmarkTitles() []string {
	titles := make([]string, 0, 64)
	for n := 0; n < 64; n++ {
		titles = append(titles, fmt.Sprintf("测试剧集.S%02dE%02d.%d.2160p.WEB-DL.H265.国语中字", n/10+1, n%10+1, 2020+n%5))
	}
	return titles
}

func TestPrepareMemoReusesResultWithoutSharingApplied(t *testing.T) {
	m, err := New([]string{`Show => 测试`, `第(\d+)集 => E\1`})
	if err != nil {
		t.Fatal(err)
	}
	first := m.Prepare("Show.第2集")
	if first.Title != "测试.E2" || len(first.Applied) != 2 {
		t.Fatalf("unexpected result: %+v", first)
	}
	if len(m.prepared) != 1 {
		t.Fatalf("prepared result was not memoized: %d entries", len(m.prepared))
	}
	first.Applied[0] = 999
	second := m.Prepare("Show.第2集")
	if second.Title != "测试.E2" || !reflect.DeepEqual(second.Applied, []int{0, 1}) {
		t.Fatalf("cached result was corrupted: %+v", second)
	}
	third := m.Prepare("Other.第3集")
	if third.Title != "Other.E3" || !reflect.DeepEqual(third.Applied, []int{1}) {
		t.Fatalf("uncached title regressed: %+v", third)
	}
}

func TestPrepareMemoSkipsLimitedResults(t *testing.T) {
	m, err := New([]string{`a => ` + strings.Repeat("b", 100)})
	if err != nil {
		t.Fatal(err)
	}
	title := strings.Repeat("a", 1000)
	result := m.Prepare(title)
	if !result.Limited {
		t.Fatal("expected a limited recognition result")
	}
	if _, cached := m.prepared[title]; cached || len(m.prepared) != 0 {
		t.Fatal("a time/capacity-limited result must not be memoized")
	}
}

func TestPrepareMemoStaysBounded(t *testing.T) {
	m, err := New([]string{`Show => 测试`})
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < preparedEntries+64; n++ {
		m.Prepare(fmt.Sprintf("Show.%d", n))
	}
	if len(m.prepared) > preparedEntries || m.preparedBytes > preparedBytes {
		t.Fatalf("prepared memo grew past its bound: %d entries, %d bytes", len(m.prepared), m.preparedBytes)
	}
	if m.preparedLRU.Len() != len(m.prepared) {
		t.Fatalf("prepared LRU and map diverged: %d vs %d", m.preparedLRU.Len(), len(m.prepared))
	}
}

func BenchmarkPrepareRepeatedReleaseTitles(b *testing.B) {
	m, err := New(prepareBenchmarkRules)
	if err != nil {
		b.Fatal(err)
	}
	titles := prepareBenchmarkTitles()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Prepare(titles[i%len(titles)])
	}
}
