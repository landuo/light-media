package sites

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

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
