package sites

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// One representative authenticated search page: logout anchor in the header,
// no password input, 100 torrent rows.
func BenchmarkPageDOM(b *testing.B) {
	var body strings.Builder
	body.WriteString(authHTML)
	body.WriteString(`<table class="torrents"><tr><th>Title</th></tr>`)
	for i := 0; i < 100; i++ {
		body.WriteString(strings.ReplaceAll(nexusRow, "id=101", fmt.Sprintf("id=%d", i+1000)))
	}
	body.WriteString(`</table>`)
	page := []byte(body.String())
	b.ReportAllocs()
	for b.Loop() {
		if _, err := pageDOM(page); err != nil {
			b.Fatal(err)
		}
	}
}

func TestPageDOMErrorPrecedenceAndLogoutPaths(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"challenge-before-password", `<input type="password"><div class="cf-turnstile"></div>` + authHTML, "site_login_challenge"},
		{"password-wins-over-logout", authHTML + `<a href="logout.php">x</a><p>body</p><input type="password">`, "site_authentication_failed"},
		{"password-case-and-no-logout", `<input type="PASSWORD">`, "site_authentication_failed"},
		{"relative-logout", `<p>body</p><a href="logout">x</a>`, ""},
		{"suffix-logout", `<a href="/site/logout.php?x=1">x</a>`, ""},
		{"bare-slash-logout-not-recognized", `<a href="/logout">x</a>`, "site_authentication_or_template_changed"},
		{"non-anchor-logout", `<link href="logout.php">`, "site_authentication_or_template_changed"},
		{"invalid-href-then-valid", `<a href="%">bad</a><a href="logout.php">ok</a>`, ""},
		{"missing-logout", `<p>authenticated page</p>`, "site_authentication_or_template_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pageDOM([]byte(tc.body))
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Fatalf("pageDOM error = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHasClassMatchesFieldsSeqOnASCIIAndUnicodeWhitespace(t *testing.T) {
	for _, tc := range []struct {
		class, want string
		ok          bool
	}{
		{"foo bar", "foo", true},
		{"foo bar", "bar", true},
		{"foo bar", "fo", false},
		{" foo\tbar\nbaz\r\n", "baz", true},
		{"foobar foo", "foo", true},
		{"\u00a0foo\u00a0bar\u2003", "bar", true},
		{"", "foo", false},
		{"   ", "", false},
	} {
		n := &html.Node{Type: html.ElementNode, Data: "div", Attr: []html.Attribute{{Key: "class", Val: tc.class}}}
		want := false
		for v := range strings.FieldsSeq(tc.class) {
			if v == tc.want {
				want = true
				break
			}
		}
		if got := hasClass(n, tc.want); got != want || got != tc.ok {
			t.Errorf("hasClass(%q, %q) = %t, want %t (fields %t)", tc.class, tc.want, got, tc.ok, want)
		}
	}
	// attribute() reads the first class attribute; later duplicates are ignored.
	dup := &html.Node{Type: html.ElementNode, Data: "div", Attr: []html.Attribute{{Key: "class", Val: "first"}, {Key: "class", Val: "second"}}}
	if !hasClass(dup, "first") || hasClass(dup, "second") || hasClass(dup, "") {
		t.Fatal("duplicate class attribute changed lookup order")
	}
}

func TestFindVisitsOnlyElementsInDocumentOrder(t *testing.T) {
	doc, err := html.Parse(strings.NewReader(`<div id="a">text<span id="b">more</span><!-- comment --><p id="c"><b id="d">x</b></p></div>`))
	if err != nil {
		t.Fatal(err)
	}
	var want []*html.Node
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n.Type == html.ElementNode {
			want = append(want, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			visit(c)
		}
	}
	visit(doc)
	got := find(doc, func(*html.Node) bool { return true })
	if len(got) != len(want) {
		t.Fatalf("find returned %d elements, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] || got[i].Type != html.ElementNode {
			t.Fatalf("find[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}
