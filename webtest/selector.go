package webtest

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The selector engine is deliberately a subset, not an engine.
//
// Finding [data-error=title] in a validation fragment does not justify a CSS
// implementation with specificity, namespaces, and :nth-child(2n+1); a helper
// that pulls one in has spent a dependency on a search. What is here covers
// every selector in DESIGN.md §13.5 and in examples/notes, and it is small
// enough to test exhaustively:
//
//	selector  := compound (whitespace compound)*     descendant only
//	compound  := (tag | "#" id | "." class | "[" attr ("=" value)? "]")+
//	value     := unquoted | 'single-quoted' | "double-quoted"
//
// Everything else — the child, sibling, and column combinators, selector lists,
// pseudo-classes, pseudo-elements, the universal selector, and the substring
// attribute operators — fails the test by name. A silent no-match would turn an
// unsupported selector into a passing AssertCount(0), which is the one failure
// mode a test helper must not have.

// selectorGrammar is appended to every parse error. A developer who reached for
// `ul > li` needs to know what to write instead, not merely that they were
// wrong (DESIGN.md §14.6).
const selectorGrammar = "\n  webtest supports tag, #id, .class, [attr], [attr=value], " +
	"compounds of those, and descendant combination (a space)."

type compound struct {
	tag     string
	id      string
	classes []string
	attrs   []attrMatch
}

type attrMatch struct {
	name     string
	value    string
	hasValue bool
}

// selector is a descendant chain, outermost first.
type selector []compound

func parseSelector(css string) (selector, error) {
	fields := strings.Fields(css)
	if len(fields) == 0 {
		return nil, fmt.Errorf("empty CSS selector." + selectorGrammar)
	}

	var sel selector
	for _, f := range fields {
		c, err := parseCompound(f, css)
		if err != nil {
			return nil, err
		}
		sel = append(sel, c)
	}
	return sel, nil
}

func parseCompound(s, full string) (compound, error) {
	var c compound

	// A leading combinator arrives as its own field, which is where the
	// unsupported ones are easiest to name.
	if err := rejectUnsupported(s, full); err != nil {
		return c, err
	}

	i := 0
	for i < len(s) {
		switch s[i] {
		case '#':
			name, next, err := ident(s, i+1, "an id", full)
			if err != nil {
				return c, err
			}
			c.id, i = name, next
		case '.':
			name, next, err := ident(s, i+1, "a class", full)
			if err != nil {
				return c, err
			}
			c.classes, i = append(c.classes, name), next
		case '[':
			a, next, err := attribute(s, i, full)
			if err != nil {
				return c, err
			}
			c.attrs, i = append(c.attrs, a), next
		default:
			if i != 0 || !isIdentByte(s[i]) {
				return c, fmt.Errorf("cannot parse %q in CSS selector %q."+selectorGrammar, string(s[i]), full)
			}
			name, next, err := ident(s, i, "a tag name", full)
			if err != nil {
				return c, err
			}
			// html.Parse lower-cases element names, so the selector must too or
			// `DIV` would match nothing at all.
			c.tag, i = strings.ToLower(name), next
		}
	}
	return c, nil
}

// rejectUnsupported names the construct rather than the character, because
// "unexpected >" tells a developer nothing they did not already know.
func rejectUnsupported(s, full string) error {
	// The substring operators come first: each one ends in a character that
	// also means something else, and "*=" reported as the universal selector
	// would send a developer looking in the wrong place.
	for _, op := range []string{"^=", "$=", "*=", "~=", "|="} {
		if strings.Contains(s, op) {
			return fmt.Errorf("CSS selector %q uses the attribute operator %q, which webtest "+
				"does not support: only [attr] and [attr=value] exist here."+selectorGrammar, full, op)
		}
	}
	for _, u := range []struct{ token, what string }{
		{">", "the child combinator (>)"},
		{"+", "the adjacent-sibling combinator (+)"},
		{"~", "the sibling combinator (~)"},
		{",", "selector lists (,)"},
		{"::", "pseudo-elements (::)"},
		{":", "pseudo-classes (:)"},
		{"*", "the universal selector (*)"},
		{"|", "namespaces (|)"},
	} {
		if strings.Contains(s, u.token) {
			return fmt.Errorf("CSS selector %q uses %s, which webtest does not support."+
				selectorGrammar, full, u.what)
		}
	}
	return nil
}

func ident(s string, i int, what, full string) (string, int, error) {
	start := i
	for i < len(s) && isIdentByte(s[i]) {
		i++
	}
	if i == start {
		return "", 0, fmt.Errorf("CSS selector %q is missing %s."+selectorGrammar, full, what)
	}
	return s[start:i], i, nil
}

// attribute parses [attr] and [attr=value] starting at the '['.
func attribute(s string, i int, full string) (attrMatch, int, error) {
	var a attrMatch

	end := strings.IndexByte(s[i:], ']')
	if end < 0 {
		return a, 0, fmt.Errorf("CSS selector %q has an unclosed [."+selectorGrammar, full)
	}
	inner := s[i+1 : i+end]
	next := i + end + 1

	// The substring operators are already refused by rejectUnsupported, which
	// sees them before the '*' or '~' in them can be read as something else.
	name, value, hasValue := strings.Cut(inner, "=")
	name = strings.TrimSpace(name)
	if name == "" {
		return a, 0, fmt.Errorf("CSS selector %q has an attribute selector with no name."+selectorGrammar, full)
	}
	for j := 0; j < len(name); j++ {
		if !isIdentByte(name[j]) {
			return a, 0, fmt.Errorf("cannot parse attribute name %q in CSS selector %q."+
				selectorGrammar, name, full)
		}
	}

	// html.Parse lower-cases attribute names.
	a.name = strings.ToLower(name)
	if hasValue {
		a.hasValue = true
		a.value = unquote(strings.TrimSpace(value))
	}
	return a, next, nil
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// isIdentByte is CSS's identifier set, minus the escapes and the non-ASCII
// range that no test selector in this codebase uses.
func isIdentByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '-' || c == '_':
		return true
	default:
		return false
	}
}

// ── matching ────────────────────────────────────────────────────────────────

// match returns every matching element in document order.
func (s selector) match(roots []*html.Node) []*html.Node {
	var out []*html.Node
	for _, root := range roots {
		walk(root, func(n *html.Node) {
			if n.Type == html.ElementNode && s.matches(n) {
				out = append(out, n)
			}
		})
	}
	return out
}

// matches walks the ancestor chain right to left. Greedy is correct for
// descendant-only selectors: consuming an ancestor as early as possible never
// costs a match, because any later ancestor that would have matched is still
// above the one consumed.
func (s selector) matches(n *html.Node) bool {
	if !s[len(s)-1].matches(n) {
		return false
	}
	rest := s[:len(s)-1]
	for p := n.Parent; p != nil && len(rest) > 0; p = p.Parent {
		if p.Type == html.ElementNode && rest[len(rest)-1].matches(p) {
			rest = rest[:len(rest)-1]
		}
	}
	return len(rest) == 0
}

func (c compound) matches(n *html.Node) bool {
	if c.tag != "" && n.Data != c.tag {
		return false
	}
	if c.id != "" && attrValue(n, "id") != c.id {
		return false
	}
	for _, want := range c.classes {
		if !hasClass(n, want) {
			return false
		}
	}
	for _, a := range c.attrs {
		v, ok := lookupAttr(n, a.name)
		if !ok || (a.hasValue && v != a.value) {
			return false
		}
	}
	return true
}

func lookupAttr(n *html.Node, name string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val, true
		}
	}
	return "", false
}

func attrValue(n *html.Node, name string) string {
	v, _ := lookupAttr(n, name)
	return v
}

func hasClass(n *html.Node, want string) bool {
	for _, c := range strings.Fields(attrValue(n, "class")) {
		if c == want {
			return true
		}
	}
	return false
}

func walk(n *html.Node, fn func(*html.Node)) {
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, fn)
	}
}

// parseDocument parses a full page as a document and a fragment as a fragment.
//
// The distinction matters: html.Parse synthesises html, head, and body around
// anything handed to it, so a fragment parsed that way would answer yes to
// Select("html") — and the fragment-versus-page split is precisely what these
// tests exist to check (DESIGN.md §11.2).
func parseDocument(body string) ([]*html.Node, error) {
	if _, full := pageMarker(body); full {
		doc, err := html.Parse(strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		return []*html.Node{doc}, nil
	}
	return html.ParseFragment(strings.NewReader(body), &html.Node{
		Type:     html.ElementNode,
		Data:     "body",
		DataAtom: atom.Body,
	})
}

// ── nodes ───────────────────────────────────────────────────────────────────

// Node is the result of a Select: every element that matched, in document
// order. The single-element assertions read the first match, which is what a
// selector written to identify one element means.
type Node struct {
	t     testingT
	resp  *Response
	sel   string
	nodes []*html.Node
}

// Count returns how many elements matched.
func (n *Node) Count() int { return len(n.nodes) }

// Text returns the first match's text with runs of whitespace collapsed, or ""
// when nothing matched. HTML puts newlines and indentation inside elements;
// nobody writing a test means them.
func (n *Node) Text() string {
	if len(n.nodes) == 0 {
		return ""
	}
	return textOf(n.nodes[0])
}

// Attr returns an attribute of the first match. The bool is false when nothing
// matched or the attribute is absent.
func (n *Node) Attr(name string) (string, bool) {
	if len(n.nodes) == 0 {
		return "", false
	}
	return lookupAttr(n.nodes[0], strings.ToLower(name))
}

// AssertCount asserts how many elements matched.
func (n *Node) AssertCount(want int) *Node {
	n.t.Helper()
	if len(n.nodes) != want {
		n.resp.fail("%q matched %d element(s), want %d", n.sel, len(n.nodes), want)
	}
	return n
}

// AssertText asserts the first match's text, with runs of whitespace collapsed
// on both sides of the comparison.
func (n *Node) AssertText(want string) *Node {
	n.t.Helper()
	n.requireMatch()
	if got := textOf(n.nodes[0]); got != collapse(want) {
		n.resp.fail("%q text = %q, want %q", n.sel, got, want)
	}
	return n
}

// AssertContains asserts the first match's text contains a substring, for the
// elements whose wording is not the assertion.
func (n *Node) AssertContains(want string) *Node {
	n.t.Helper()
	n.requireMatch()
	if got := textOf(n.nodes[0]); !strings.Contains(got, collapse(want)) {
		n.resp.fail("%q text = %q, want it to contain %q", n.sel, got, want)
	}
	return n
}

// AssertAttr asserts an attribute of the first match.
func (n *Node) AssertAttr(name, want string) *Node {
	n.t.Helper()
	n.requireMatch()
	got, ok := lookupAttr(n.nodes[0], strings.ToLower(name))
	if !ok {
		n.resp.fail("%q has no %s attribute, want %q", n.sel, name, want)
	}
	if got != want {
		n.resp.fail("%q %s = %q, want %q", n.sel, name, got, want)
	}
	return n
}

func (n *Node) requireMatch() {
	n.t.Helper()
	if len(n.nodes) == 0 {
		n.resp.fail("%q matched no element", n.sel)
	}
}

func textOf(n *html.Node) string {
	var b strings.Builder
	walk(n, func(c *html.Node) {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	})
	return collapse(b.String())
}

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }
