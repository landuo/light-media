package media

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// titleLatinFolds maps common lowercased Latin accent spellings to their plain
// ASCII letter. The set is immutable and small enough to build once.
var titleLatinFolds = func() map[rune]rune {
	groups := []struct {
		variants string
		plain    rune
	}{
		{"àáâãäåāăą", 'a'}, {"çćč", 'c'}, {"ďđ", 'd'},
		{"èéêëēėęě", 'e'}, {"ìíîïīįı", 'i'}, {"ñńň", 'n'},
		{"òóôõöøōő", 'o'}, {"ŕř", 'r'}, {"śšş", 's'},
		{"ťţ", 't'}, {"ùúûüūůűų", 'u'}, {"ýÿ", 'y'}, {"źżž", 'z'},
	}
	folds := make(map[rune]rune, 80)
	for _, group := range groups {
		for _, r := range group.variants {
			folds[r] = group.plain
		}
	}
	return folds
}()

// NormalizeTitle treats release-name punctuation and common Latin accent
// spelling as equivalent, while retaining letters and numbers in other scripts.
// Identity still requires the provider's type/year and a unique matching title.
func NormalizeTitle(value string) string {
	var b strings.Builder
	changed := false
	for i, orig := range value {
		var out rune
		if orig < utf8.RuneSelf {
			switch {
			case orig >= 'a' && orig <= 'z', orig >= '0' && orig <= '9':
				out = orig
			case orig >= 'A' && orig <= 'Z':
				out = orig + ('a' - 'A')
			default:
				out = -1
			}
		} else {
			r := unicode.ToLower(orig)
			if plain, ok := titleLatinFolds[r]; ok {
				out = plain
			} else if unicode.IsLetter(r) || unicode.IsNumber(r) {
				out = r
			} else {
				out = -1
			}
		}
		if out == orig && orig != utf8.RuneError {
			if changed {
				b.WriteRune(orig)
			}
			continue
		}
		if !changed {
			changed = true
			b.Grow(len(value))
			b.WriteString(value[:i])
		}
		if out >= 0 {
			b.WriteRune(out)
		}
	}
	if !changed {
		return value
	}
	return b.String()
}
