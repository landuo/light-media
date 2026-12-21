package sites

import (
	"bytes"
	"unicode/utf8"
)

// The passive JS Detection asset also appears on authenticated pages. Ignore
// only this exact path after lowercasing, not other challenge-platform URLs.
const passiveChallengePath = "/cdn-cgi/challenge-platform/scripts/jsd/main.js"

var loginChallengeMarkers = [...]string{"cf-chl-", "challenge-platform", "just a moment...", "g-recaptcha", "h-captcha", "turnstile"}

// All needles are ASCII. A rune whose Unicode lowercase is still non-ASCII
// (including RuneError for invalid UTF-8) is just a non-matching separator.
func lowerChallengeByte(b []byte) (byte, int) {
	c := b[0]
	if c < utf8.RuneSelf {
		return lowerASCII(c), 1
	}
	return lowerNonASCII(b)
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func lowerNonASCII(b []byte) (byte, int) {
	r, n := utf8.DecodeRune(b)
	// Only two non-ASCII runes have an ASCII Unicode lowercase mapping; every
	// other rune (including RuneError for invalid UTF-8) is a separator.
	switch r {
	case 0x0130: // LATIN CAPITAL LETTER I WITH DOT ABOVE
		return 'i', n
	case 0x212A: // KELVIN SIGN
		return 'k', n
	default:
		return 0, n
	}
}

// passivePathLen is called only on a slash. Count source bytes, not runes:
// for example, U+0130 lowercases to ASCII i inside the path.
func passivePathLen(b []byte) int {
	n := 1
	for i := 1; i < len(passiveChallengePath); i++ {
		if n == len(b) {
			return 0
		}
		c, size := lowerChallengeByte(b[n:])
		if c != passiveChallengePath[i] {
			return 0
		}
		n += size
	}
	return n
}

func hasLoginChallenge(b []byte) bool {
	// Search the logical stream after a single non-recursive ReplaceAll.
	// Carry the suffix across blocks so even markers joined by removing one
	// or more paths can match. No buffer grows with the response size.
	var block [4096]byte
	n, overlap := 0, 0
	for _, marker := range loginChallengeMarkers {
		overlap = max(overlap, len(marker)-1)
	}
	for len(b) > 0 {
		if n == len(block) {
			if containsChallengeMarker(block[:]) {
				return true
			}
			n = copy(block[:], block[n-overlap:])
		}
		// Lower a run of ASCII bytes in place. Slashes, non-ASCII runes and
		// full blocks leave the fast loop; passive paths are only attempted
		// on a slash that can actually begin one.
		space := len(block) - n
		i := 0
		for i < len(b) && i < space {
			c := b[i]
			if c >= utf8.RuneSelf || c == '/' {
				break
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			block[n+i] = c
			i++
		}
		if i > 0 {
			n += i
			b = b[i:]
			continue
		}
		if b[0] == '/' {
			if len(b) > 1 && (b[1] == 'c' || b[1] == 'C' || b[1] >= utf8.RuneSelf) {
				if size := passivePathLen(b); size != 0 {
					b = b[size:]
					continue
				}
			}
			block[n] = '/'
			n++
			b = b[1:]
			continue
		}
		c, size := lowerNonASCII(b)
		block[n] = c
		n++
		b = b[size:]
	}
	return containsChallengeMarker(block[:n])
}

// The two captcha markers are detected from their common "captcha" suffix and
// verified prefix, replacing two full block scans with one. The other markers
// stay exact literal searches; every match is checked against the original
// marker set in the oracle/fuzz tests.
var (
	challengeNeedles = [][]byte{[]byte("cf-chl-"), []byte("challenge-platform"), []byte("just a moment..."), []byte("turnstile")}
	captchaMarker    = []byte("captcha")
)

func containsChallengeMarker(block []byte) bool {
	for _, needle := range challengeNeedles {
		if bytes.Contains(block, needle) {
			return true
		}
	}
	for offset := 0; ; {
		index := bytes.Index(block[offset:], captchaMarker)
		if index < 0 {
			return false
		}
		pos := offset + index
		if pos >= 2 && block[pos-2] == 'h' && block[pos-1] == '-' {
			return true
		}
		if pos >= 4 && block[pos-4] == 'g' && block[pos-3] == '-' && block[pos-2] == 'r' && block[pos-1] == 'e' {
			return true
		}
		offset = pos + 1
	}
}
