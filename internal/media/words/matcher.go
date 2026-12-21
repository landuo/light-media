// Package words implements MoviePilot's CustomIdentifiers preprocessing. Rules
// transform recognition text only; callers retain the real filename and path.
package words

import (
	"bytes"
	"container/list"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"light-media/internal/pyregex"
)

const MaxBytes = 8 << 20

var errRecognitionLimit = errors.New("recognition processing exceeded limits")

type cached struct {
	pattern string
	re      *regexp2.Regexp
	err     error
}

// Prepared titles repeat: one search evaluates and sorts the same release
// titles, periodic subscription checks see the same listings again, and
// several sites often return identical names. The rule list is immutable for
// one Matcher, so a bounded memo removes the repeated regex work without
// changing results. Limited results are never stored because they depend on
// the moment of the call and must be retried.
const (
	preparedEntries = 2048
	preparedBytes   = 4 << 20
)

type preparedEntry struct {
	key    string
	result Result
	bytes  int
}

type Matcher struct {
	words         []string
	rules         []wordRule
	mu            sync.Mutex
	cache         map[string]*list.Element
	lru           list.List
	replacements  map[replacementKey]replacementEntry
	prepared      map[string]*list.Element
	preparedLRU   list.List
	preparedBytes int
}

type replacementKey struct {
	pattern, value string
}

type replacementEntry struct {
	parts []replacementPart
	err   error
}

type wordRuleKind uint8

const (
	wordRuleSkip wordRuleKind = iota
	wordRuleReplace
	wordRuleOffset
	wordRuleComplex
	wordRuleMalformed
)

// The word list is immutable for one Matcher, so rule syntax is parsed once in
// New instead of re-splitting and regex-matching every rule for each title.
type wordRule struct {
	kind        wordRuleKind
	pattern     string
	replacement string
	front       string
	back        string
	expression  string
}
type Result struct {
	Title   string
	Applied []int
	Failed  int
	Limited bool
}

// MatchesRules only compares the immutable rules. Compiled programs can be
// reused by concurrent requests with the same frozen recognition settings.
func (m *Matcher) MatchesRules(rules []string) bool { return m != nil && slices.Equal(m.words, rules) }

func New(rules []string) (*Matcher, error) {
	total := 0
	for _, rule := range rules {
		total += len(rule)
		if len(rule) > 64<<10 {
			return nil, errors.New("recognition rule too large")
		}
	}
	if total > MaxBytes || len(rules) > 100000 {
		return nil, errors.New("recognition word list too large")
	}
	m := &Matcher{words: append([]string(nil), rules...), cache: map[string]*list.Element{}}
	m.rules = make([]wordRule, len(m.words))
	for i, word := range m.words {
		m.rules[i] = parseWordRule(word)
	}
	return m, nil
}

func parseWordRule(word string) wordRule {
	switch {
	case word == "" || strings.HasPrefix(word, "#"):
		return wordRule{kind: wordRuleSkip}
	case strings.Contains(word, " => ") && strings.Contains(word, " && ") && strings.Contains(word, " >> ") && strings.Contains(word, " <> "):
		fields := combined.FindStringSubmatch(word)
		if fields == nil {
			return wordRule{kind: wordRuleMalformed}
		}
		for n := 1; n < len(fields); n++ {
			fields[n] = strings.TrimSpace(fields[n])
		}
		return wordRule{kind: wordRuleComplex, pattern: fields[1], replacement: fields[2], front: fields[3], back: fields[4], expression: fields[5]}
	case strings.Contains(word, " => "):
		fields := strings.Split(word, " => ")
		return wordRule{kind: wordRuleReplace, pattern: fields[0], replacement: fields[1]}
	case strings.Contains(word, " >> ") && strings.Contains(word, " <> "):
		fields := strings.Split(word, " <> ")
		offset := strings.Split(fields[1], " >> ")
		if len(offset) < 2 {
			return wordRule{kind: wordRuleMalformed}
		}
		return wordRule{kind: wordRuleOffset, front: fields[0], back: offset[0], expression: offset[1]}
	case strings.TrimSpace(word) != "":
		return wordRule{kind: wordRuleReplace, pattern: word}
	default:
		return wordRule{kind: wordRuleSkip}
	}
}

// Python named captures use the default Unicode classes, dollar boundary and
// source capture order. RE2 mode would silently change these semantics.
func (m *Matcher) compile(pattern string) (*regexp2.Regexp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hit := m.cache[pattern]; hit != nil {
		m.lru.MoveToFront(hit)
		c := hit.Value.(cached)
		return c.re, c.err
	}
	re, err := pyregex.Compile(pattern, false)
	m.cache[pattern] = m.lru.PushFront(cached{pattern, re, err})
	if m.lru.Len() > 1024 {
		tail := m.lru.Back()
		delete(m.cache, tail.Value.(cached).pattern)
		m.lru.Remove(tail)
	}
	return re, err
}

var combined = regexp.MustCompile(`^\s*(.*?)\s*=>\s*(.*?)\s*&&\s*(.*?)\s*<>\s*(.*?)\s*>>\s*(.*?)\s*$`)

func (m *Matcher) Prepare(title string) Result {
	out := Result{Title: title, Applied: []int{}}
	if m == nil {
		return out
	}
	// Bound pathological remote rules without changing the on-disk user list.
	if len(title) > 64<<10 {
		out.Limited = true
		return out
	}
	if hit, ok := m.preparedResult(title); ok {
		return hit
	}
	deadline := time.Now().Add(2 * time.Second)
	for i, rule := range m.rules {
		if i%16 == 0 && time.Now().After(deadline) {
			out.Limited = true
			break
		}
		var applied bool
		var err error
		switch rule.kind {
		case wordRuleComplex:
			out.Title, applied, err = m.replace(out.Title, rule.pattern, rule.replacement)
			if applied {
				out.Title, applied, err = m.offset(out.Title, rule.front, rule.back, rule.expression)
			}
		case wordRuleReplace:
			out.Title, applied, err = m.replace(out.Title, rule.pattern, rule.replacement)
		case wordRuleOffset:
			out.Title, applied, err = m.offset(out.Title, rule.front, rule.back, rule.expression)
		case wordRuleMalformed:
			out.Failed++
			continue
		default:
			continue
		}
		if err != nil {
			out.Failed++
			if errors.Is(err, errRecognitionLimit) {
				out.Limited = true
				break
			}
		}
		if applied {
			out.Applied = append(out.Applied, i)
		}
	}
	if !out.Limited {
		m.storePrepared(title, out)
	}
	return out
}

// preparedResult returns a caller-owned copy: callers never share the memo's
// Applied slice, so a mutation cannot change later results.
func (m *Matcher) preparedResult(title string) (Result, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hit := m.prepared[title]
	if hit == nil {
		return Result{}, false
	}
	m.preparedLRU.MoveToFront(hit)
	out := hit.Value.(*preparedEntry).result
	out.Applied = append([]int{}, out.Applied...)
	return out, true
}

func (m *Matcher) storePrepared(title string, result Result) {
	result.Applied = append([]int{}, result.Applied...)
	entry := &preparedEntry{key: title, result: result, bytes: len(title) + len(result.Title) + len(result.Applied)*8 + 64}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prepared == nil {
		m.prepared = map[string]*list.Element{}
	}
	if old := m.prepared[title]; old != nil {
		m.preparedBytes -= old.Value.(*preparedEntry).bytes
		delete(m.prepared, title)
		m.preparedLRU.Remove(old)
	}
	if entry.bytes > preparedBytes/4 {
		return
	}
	m.prepared[title] = m.preparedLRU.PushFront(entry)
	m.preparedBytes += entry.bytes
	for m.preparedBytes > preparedBytes || m.preparedLRU.Len() > preparedEntries {
		tail := m.preparedLRU.Back()
		if tail == nil {
			break
		}
		old := tail.Value.(*preparedEntry)
		m.preparedBytes -= old.bytes
		delete(m.prepared, old.key)
		m.preparedLRU.Remove(tail)
	}
}

type replacementPart struct {
	literal   string
	group     int
	reference bool
}

// Replacement templates are immutable strings from the frozen rule list; a
// parsed template only depends on its compiled pattern's group names, so the
// validation and allocation happen once per distinct pattern/template.
const maxReplacementCache = 1024

func (m *Matcher) replacementParts(re *regexp2.Regexp, pattern, value string) ([]replacementPart, error) {
	m.mu.Lock()
	if entry, ok := m.replacements[replacementKey{pattern, value}]; ok {
		m.mu.Unlock()
		return entry.parts, entry.err
	}
	m.mu.Unlock()
	parts, err := replacement(re, value)
	m.mu.Lock()
	if m.replacements == nil {
		m.replacements = make(map[replacementKey]replacementEntry)
	}
	if len(m.replacements) < maxReplacementCache {
		m.replacements[replacementKey{pattern, value}] = replacementEntry{parts: parts, err: err}
	}
	m.mu.Unlock()
	return parts, err
}

// Python replacement syntax is deliberately independent of .NET's $ syntax.
func replacement(re *regexp2.Regexp, value string) ([]replacementPart, error) {
	parts := []replacementPart{}
	var literal strings.Builder
	flush := func() {
		if literal.Len() > 0 {
			parts = append(parts, replacementPart{literal: literal.String()})
			literal.Reset()
		}
	}
	group := func(name string) error {
		number := re.GroupNumberFromName(name)
		if n, err := strconv.Atoi(name); err == nil {
			number = -1
			for _, slot := range re.GetGroupNumbers() {
				if slot == n {
					number = n
					break
				}
			}
		}
		if number < 0 {
			return errors.New("invalid group reference")
		}
		flush()
		parts = append(parts, replacementPart{group: number, reference: true})
		return nil
	}
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			literal.WriteByte(value[i])
			continue
		}
		i++
		if i == len(value) {
			return nil, errors.New("invalid replacement escape")
		}
		ch := value[i]
		if ch == 'g' && i+1 < len(value) && value[i+1] == '<' {
			end := strings.IndexByte(value[i+2:], '>')
			if end < 0 {
				return nil, errors.New("invalid group reference")
			}
			if err := group(value[i+2 : i+2+end]); err != nil {
				return nil, err
			}
			i += end + 2
			continue
		}
		if ch >= '0' && ch <= '9' {
			start := i
			if ch == '0' || (i+2 < len(value) && ch <= '7' && value[i+1] >= '0' && value[i+1] <= '7' && value[i+2] >= '0' && value[i+2] <= '7') {
				for i+1 < len(value) && i-start < 2 && value[i+1] >= '0' && value[i+1] <= '7' {
					i++
				}
				n, err := strconv.ParseInt(value[start:i+1], 8, 32)
				if err != nil || n > 255 {
					return nil, errors.New("invalid octal escape")
				}
				literal.WriteRune(rune(n))
				continue
			}
			if i+1 < len(value) && value[i+1] >= '0' && value[i+1] <= '9' {
				i++
			}
			if err := group(value[start : i+1]); err != nil {
				return nil, err
			}
			continue
		}
		escapes := map[byte]byte{'\\': '\\', 'n': '\n', 'r': '\r', 't': '\t', 'a': '\a', 'b': '\b', 'f': '\f', 'v': '\v'}
		if decoded, ok := escapes[ch]; ok {
			literal.WriteByte(decoded)
		} else if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') {
			return nil, errors.New("invalid replacement escape")
		} else {
			literal.WriteByte('\\')
			literal.WriteByte(ch)
		}
	}
	flush()
	return parts, nil
}

// literalPattern reports a rule pattern with no regex operators, optionally
// wrapped in regexp2's leading (?i) flag. Cased non-ASCII letters stay on the
// regexp2 path; so do titles containing non-ASCII cased runes for folded rules,
// because Unicode folding (ſ, K, İ, …) is not ASCII folding.
func literalPattern(pattern string) (literal string, caseFold, ok bool) {
	if pattern == "" {
		return "", false, false
	}
	if !strings.HasPrefix(pattern, "(?i)") {
		if strings.ContainsAny(pattern, `\.^$|?*+()[]{}`) {
			return "", false, false
		}
		return pattern, false, true
	}
	literal = pattern[4:]
	if literal == "" || strings.ContainsAny(literal, `\.^$|?*+()[]{}`) {
		return "", false, false
	}
	for _, r := range literal {
		if r >= utf8.RuneSelf && unicode.SimpleFold(r) != r {
			return "", false, false
		}
		if r < utf8.RuneSelf && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			caseFold = true
		}
	}
	return literal, caseFold, true
}

func foldSafeTitle(title string) bool {
	for _, r := range title {
		if r >= utf8.RuneSelf && unicode.SimpleFold(r) != r {
			return false
		}
	}
	return true
}

// foldASCII lowercases ASCII letters only into dst (using stack storage when
// it fits). Callers have checked that any non-ASCII rune in the string is
// caseless, so its byte length is unchanged and offsets found in the folded
// bytes address the same bytes in the original string.
func foldASCII(dst []byte, value string) []byte {
	if cap(dst) < len(value) {
		dst = make([]byte, 0, len(value))
	} else {
		dst = dst[:0]
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// replaceLiteralFold replaces every non-overlapping ASCII case-insensitive
// occurrence. The caller has checked that non-ASCII runes in title and literal
// are caseless, so ASCII folding gives regexp2's IgnoreCase result here.
func replaceLiteralFold(title string, foldedTitle, foldedLiteral []byte, value string, count int, literalLen int) string {
	var b strings.Builder
	b.Grow(len(title) + count*(len(value)-literalLen))
	last := 0
	for offset := 0; offset < len(foldedTitle); {
		index := bytes.Index(foldedTitle[offset:], foldedLiteral)
		if index < 0 {
			break
		}
		start := offset + index
		b.WriteString(title[last:start])
		b.WriteString(value)
		last = start + literalLen
		offset = last
	}
	b.WriteString(title[last:])
	return b.String()
}

func (m *Matcher) replace(title, pattern, value string) (string, bool, error) {
	// These rules have neither regex operators nor replacement escapes. Avoid
	// keeping a compiled Unicode search table for every literal in the list.
	if literal, caseFold, ok := literalPattern(pattern); ok && !strings.Contains(value, `\`) && utf8.ValidString(pattern) && utf8.ValidString(title) && utf8.ValidString(value) && (!caseFold || foldSafeTitle(title)) {
		if !caseFold {
			count := strings.Count(title, literal)
			if count == 0 {
				return title, false, nil
			}
			if int64(len(title))+int64(count)*int64(len(value)-len(literal)) > 64<<10 {
				return title, false, errRecognitionLimit
			}
			return strings.ReplaceAll(title, literal, value), true, nil
		}
		// Compute the count before building so the 64 KiB bound is checked
		// without allocating an oversized result.
		var titleStack [512]byte
		var literalStack [128]byte
		foldedLiteral := foldASCII(literalStack[:0], literal)
		foldedTitle := foldASCII(titleStack[:0], title)
		count := bytes.Count(foldedTitle, foldedLiteral)
		if count == 0 {
			return title, false, nil
		}
		if int64(len(title))+int64(count)*int64(len(value)-len(literal)) > 64<<10 {
			return title, false, errRecognitionLimit
		}
		return replaceLiteralFold(title, foldedTitle, foldedLiteral, value, count, len(literal)), true, nil
	}
	re, err := m.compile(pattern)
	if err != nil {
		return title, false, err
	}
	parts, err := m.replacementParts(re, pattern, value)
	if err != nil {
		return title, false, err
	}
	count := 0
	out, err := re.ReplaceFunc(title, func(match regexp2.Match) string {
		count++
		var b strings.Builder
		for _, p := range parts {
			if p.reference {
				if g := match.GroupByNumber(p.group); g != nil {
					b.WriteString(g.String())
				}
			} else {
				b.WriteString(p.literal)
			}
		}
		return b.String()
	}, -1, -1)
	if err != nil || len(out) > 64<<10 {
		return title, false, errRecognitionLimit
	}
	return out, count > 0, nil
}

func (m *Matcher) offset(title, front, back, expression string) (string, bool, error) {
	for _, pattern := range []string{back, front} {
		if pattern != "" {
			re, err := m.compile(pattern)
			if err != nil {
				return title, false, err
			}
			found, err := re.MatchString(title)
			if err != nil {
				return title, false, errRecognitionLimit
			}
			if !found {
				return title, false, nil
			}
		}
	}
	re, err := m.compile(`(?<=` + front + `.*?)[0-9一二三四五六七八九十]+(?=.*?` + back + `)`)
	if err != nil {
		return title, false, err
	}
	// regex.findall returns captures instead of the whole match when either
	// locator captures. Original cn2an then fails; do not invent a new meaning.
	if len(re.GetGroupNumbers()) > 1 {
		return title, false, errors.New("capturing offset locator")
	}
	match, err := re.FindStringMatch(title)
	if err != nil {
		return title, false, errRecognitionLimit
	}
	if match == nil {
		return title, false, nil
	}
	type pair struct{ old, new string }
	pairs := []pair{}
	positions := map[string]int{}
	earlier := false
	for match != nil {
		old := match.String()
		number, err := chineseNumber(old)
		if err != nil {
			return title, false, err
		}
		next, err := calculate(expression, number)
		if err != nil {
			return title, false, err
		}
		if number > next {
			earlier = true
		} else if number < next {
			earlier = false
		}
		formatted, err := formatNumber(old, next)
		if err != nil {
			return title, false, err
		}
		if pos, ok := positions[old]; ok {
			pairs[pos].new = formatted
		} else {
			positions[old] = len(pairs)
			pairs = append(pairs, pair{old, formatted})
		}
		match, err = re.FindNextMatch(match)
		if err != nil {
			return title, false, errRecognitionLimit
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		if earlier {
			return pairs[i].new < pairs[j].new
		}
		return pairs[i].new > pairs[j].new
	})
	for _, p := range pairs {
		next, _, err := m.replace(title, `(?<=`+front+`.*?)`+p.old+`(?=.*?`+back+`)`, p.new)
		if err != nil {
			return title, false, err
		}
		title = next
	}
	return title, true, nil
}
