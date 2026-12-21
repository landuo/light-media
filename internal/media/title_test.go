package media

import (
	"strings"
	"testing"
	"unicode"
)

// referenceNormalizeTitle is the original strings.Map implementation, kept as
// the oracle for the optimized ASCII fast path and accent lookup.
func referenceNormalizeTitle(value string) string {
	return strings.Map(func(r rune) rune {
		r = unicode.ToLower(r)
		for _, group := range []struct {
			variants string
			plain    rune
		}{
			{"àáâãäåāăą", 'a'}, {"çćč", 'c'}, {"ďđ", 'd'},
			{"èéêëēėęě", 'e'}, {"ìíîïīįı", 'i'}, {"ñńň", 'n'},
			{"òóôõöøōő", 'o'}, {"ŕř", 'r'}, {"śšş", 's'},
			{"ťţ", 't'}, {"ùúûüūůűų", 'u'}, {"ýÿ", 'y'}, {"źżž", 'z'},
		} {
			if strings.ContainsRune(group.variants, r) {
				return group.plain
			}
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return r
		}
		return -1
	}, value)
}

func TestNormalizeTitleMatchesReference(t *testing.T) {
	for _, value := range []string{
		"", "Joker: Folie à Deux", "Joker.Folie.a.Deux", "夜王", "诛仙 S04E05 1080p",
		"ÀÉÎÕÜ ÇĎŇŘŠŤŹ", "Ａ１２３", "123 456", "One Piece 航海王", "İstanbul ıi",
		"Emoji 🎬 Movie", "tab\tnewline\n", "mixed_CASE.Title-2026", "ß", "Ǆ", "⑤Ⅷ",
		"invalid\xff\xfeutf8", "a\u0301", "ＡＢＣ", "KＫ", "①",
	} {
		if got, want := NormalizeTitle(value), referenceNormalizeTitle(value); got != want {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", value, got, want)
		}
	}
}

func BenchmarkNormalizeTitleMixed(b *testing.B) {
	values := []string{
		"Joker: Folie à Deux", "夜王", "诛仙 S04E05 1080p",
		"One Piece 航海王", "mixed_CASE.Title-2026",
	}
	b.ReportAllocs()
	for b.Loop() {
		for _, value := range values {
			if NormalizeTitle(value) == "" {
				b.Fatal("empty normalization")
			}
		}
	}
}
