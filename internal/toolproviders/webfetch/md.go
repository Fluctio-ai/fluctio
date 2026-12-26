package webfetch

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-shiori/go-readability"
	"golang.org/x/net/html"
)

// UntrustedNote states what a failed quality gate means, for the model.
// Callers frame it for their surface: the web_fetch tool appends it inline
// to the fetched page text, the KB tools append it to a result message.
const UntrustedNote = "main-content extraction failed — the page's main content could not be isolated (JS-rendered, login-walled or non-article page), so the text may be mostly navigation/boilerplate rather than the article body"

// ExtractArticle extracts the readable article from raw HTML: readability's
// title, the main content region rendered as markdown (the same output shape
// the other web_fetch providers — jina/firecrawl/deepseek — return), and a
// quality verdict.
//
// Readability picks the main content region so nav/sidebar/footer chrome
// doesn't reach the output; WeChat's #js_content node is already the article
// body and takes precedence; plain tag stripping remains the fallback for
// pages readability rejects.
//
// trusted is false when the result looked like chrome rather than prose (CSR
// shell, nav list, login wall). The text is still returned — plain text from
// the best region available — so callers without a fallback (KB ingestion)
// can store it and say so, while chain-backed callers surface the miss as
// ErrNoResults so a cloud backend gets a shot. trusted is never true for an
// empty result, and title is empty when readability found none (callers that
// need one apply their own fallback).
func ExtractArticle(rawURL, htmlBody string) (title, markdown string, trusted bool) {
	htmlBody = strings.TrimPrefix(htmlBody, "\ufeff")

	// Readability always runs. For WeChat its body is useless (the article
	// sits in a hidden #js_content that scores poorly) but its title
	// inference is the best available.
	var article readability.Article
	if pageURL, err := url.Parse(rawURL); err == nil {
		if a, aerr := readability.FromReader(strings.NewReader(htmlBody), pageURL); aerr == nil {
			article = a
		}
	}
	title = strings.TrimSpace(article.Title)

	if isWeChatArticle(rawURL) {
		if node := findElement(parseHTML(htmlBody), "", "js_content"); node != nil {
			if md := renderMarkdown(node); md != "" {
				// #js_content IS the article by construction, so link
				// density says nothing here — only the length floor does
				// (deleted or restricted articles leave a one-line notice
				// in it).
				total, _ := regionStats(node)
				return title, md, longEnough(total)
			}
		}
	}
	if strings.TrimSpace(article.Content) != "" {
		// Gate on the region stats before rendering, so a chrome verdict
		// doesn't pay for a wasted markdown render.
		root := parseHTML(article.Content)
		if total, linkRunes := regionStats(root); gatePasses(total, linkRunes) {
			if md := renderMarkdown(root); md != "" {
				return title, md, true
			}
		}
		// Gate failed (or nothing renderable): same region, same verdict.
		// Surface it untrusted as plain text rather than rescuing it via a
		// TextContent branch — that would let link-dense chrome straight
		// past the density check.
		return title, plainText(article.TextContent), false
	}
	// Fallback: readability rejected the page (or errored). Whole-page
	// markdown would just decorate chrome with link syntax, so keep the
	// plain-text strip; the gate still decides trust from the page's own
	// visible text so a plain-but-readable page stays usable.
	return title, stripHTML(htmlBody), gatePasses(regionStats(parseHTML(htmlBody)))
}

// HTMLToMarkdown is ExtractArticle without the title, for callers that only
// need the body.
func HTMLToMarkdown(rawURL, htmlBody string) (string, bool) {
	_, md, trusted := ExtractArticle(rawURL, htmlBody)
	return md, trusted
}

// plainText normalizes readability's TextContent for output: BOM stripped,
// edges trimmed, blank runs collapsed (TextContent keeps the blank-line
// storms that the stripHTML and markdown paths clean up on their own).
func plainText(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "\ufeff"))
	return blankRunRe.ReplaceAllString(s, "\n\n")
}

// ---------- quality gate ----------

// minReadableRunes is the visible-text floor below which an extraction is
// treated as a miss (~a paragraph in any script). maxLinkDensity is the
// fraction of visible text allowed to sit inside <a> before the region
// reads as nav/list boilerplate — the same signal webxtract's body
// classifier and trafilatura's scoring both key on.
const (
	minReadableRunes = 200
	maxLinkDensity   = 0.6
)

// gatePasses is the length floor plus the link-density check.
func gatePasses(total, linkRunes int) bool {
	return longEnough(total) && float64(linkRunes) <= maxLinkDensity*float64(total)
}

func longEnough(total int) bool { return total >= minReadableRunes }

// skipTags hold content that never reads as article prose.
var skipTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "iframe": true, "select": true, "option": true,
}

// parseHTML parses s — a fragment or a whole document — and returns its body
// element, or nil when the parse fails: html.Parse rejects markup nested
// deeper than 512 elements, and callers treat nil as "no extraction".
func parseHTML(s string) *html.Node {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return nil
	}
	return findElement(doc, "body", "")
}

// findElement returns the first element in root's subtree (preorder, root
// included) with the given tag and/or id — an empty argument matches any.
func findElement(root *html.Node, tag, id string) *html.Node {
	if root == nil {
		return nil
	}
	if root.Type == html.ElementNode && (tag == "" || root.Data == tag) && (id == "" || attr(root, "id") == id) {
		return root
	}
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if n := findElement(c, tag, id); n != nil {
			return n
		}
	}
	return nil
}

// regionStats counts visible text runes and how many of them sit inside an
// <a> element. Nil-safe: a nil root (failed parse) counts as empty.
func regionStats(root *html.Node) (total, linkRunes int) {
	if root == nil {
		return 0, 0
	}
	inLink := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.TextNode:
			r := utf8.RuneCountInString(n.Data)
			total += r
			if inLink > 0 {
				linkRunes += r
			}
			return
		case html.ElementNode:
			if skipTags[n.Data] {
				return
			}
			if n.Data == "a" {
				inLink++
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
			if n.Data == "a" {
				inLink--
			}
		}
	}
	walk(root)
	return total, linkRunes
}

// ---------- restricted HTML -> markdown converter ----------
//
// Only has to handle the well-formed markup readability emits (plus WeChat's
// #js_content), not arbitrary HTML. Unknown elements are transparent:
// inline-context ones render their children inline, container ones recurse
// as block contexts.

var blockTags = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true,
	"center": true, "details": true, "dd": true, "div": true, "dl": true,
	"dt": true, "fieldset": true, "figcaption": true, "figure": true,
	"footer": true, "form": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "header": true, "hr": true,
	"li": true, "main": true, "nav": true, "ol": true, "p": true,
	"pre": true, "section": true, "summary": true, "table": true, "ul": true,
}

// renderMarkdown renders the content region n as markdown blocks joined by
// blank lines.
func renderMarkdown(n *html.Node) string {
	return strings.TrimSpace(strings.Join(renderNode(n), "\n\n"))
}

func isBlock(n *html.Node) bool {
	return n.Type == html.ElementNode && blockTags[n.Data]
}

func hasBlockChild(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if isBlock(c) {
			return true
		}
	}
	return false
}

func renderBlocks(n *html.Node) []string {
	var out []string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, renderNode(c)...)
	}
	return out
}

func renderNode(n *html.Node) []string {
	if n.Type == html.TextNode {
		if s := strings.TrimSpace(collapseSpace(n.Data)); s != "" {
			return []string{s}
		}
		return nil
	}
	if n.Type != html.ElementNode { // comments, doctype
		return renderBlocks(n)
	}
	if skipTags[n.Data] || n.Data == "form" || n.Data == "button" || n.Data == "input" {
		return nil
	}
	switch n.Data {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		if s := strings.TrimSpace(renderInline(n)); s != "" {
			return []string{strings.Repeat("#", int(n.Data[1]-'0')) + " " + s}
		}
		return nil
	case "p":
		if s := strings.TrimSpace(renderInline(n)); s != "" {
			return []string{escapeLeading(s)}
		}
		return nil
	case "pre":
		if s := renderPre(n); s != "" {
			return []string{s}
		}
		return nil
	case "blockquote":
		inner := strings.Join(renderBlocks(n), "\n\n")
		if inner == "" {
			return nil
		}
		lines := strings.Split(inner, "\n")
		for i, l := range lines {
			if l == "" {
				lines[i] = ">"
			} else {
				lines[i] = "> " + l
			}
		}
		return []string{strings.Join(lines, "\n")}
	case "ul", "ol":
		return renderList(n)
	case "table":
		if s := renderTable(n); s != "" {
			return []string{s}
		}
		// Complex tables (colspan, block cells, nested tables) degrade to
		// one paragraph per row instead of emitting malformed pipes.
		var out []string
		for _, tr := range tableRows(n) {
			if s := strings.TrimSpace(renderInline(tr)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case "hr":
		// "***", not "---": KB stores article text as chunks and re-joins
		// paragraphs inside a chunk with single newlines, and a paragraph
		// line followed by "---" parses as a setext heading (the paragraph
		// would render as a giant h2). Asterisks are never an underline.
		return []string{"***"}
	case "dt":
		if s := strings.TrimSpace(renderInline(n)); s != "" {
			return []string{"**" + s + "**"}
		}
		return nil
	case "dd":
		if s := strings.TrimSpace(renderInline(n)); s != "" {
			return []string{escapeLeading(s)}
		}
		return nil
	}
	// Generic container (div/section/article/figure/nav/…): block children
	// recurse as blocks; inline-only content collapses into one paragraph.
	if hasBlockChild(n) {
		return renderBlocks(n)
	}
	if s := strings.TrimSpace(renderInline(n)); s != "" {
		return []string{escapeLeading(s)}
	}
	return nil
}

func renderList(n *html.Node) []string {
	ordered := n.Data == "ol"
	counter := 1
	if ordered {
		if v, err := strconv.Atoi(strings.TrimSpace(attr(n, "start"))); err == nil && v > 0 {
			counter = v
		}
	}
	var out []string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || c.Data != "li" {
			continue
		}
		item := strings.Join(renderBlocks(c), "\n\n")
		if item == "" {
			continue
		}
		marker := "-"
		if ordered {
			marker = strconv.Itoa(counter) + "."
			counter++
		}
		// First block rides the marker line; the rest (nested lists,
		// sub-paragraphs) indent under it by the marker width.
		pad := strings.Repeat(" ", len(marker)+1)
		lines := strings.Split(item, "\n")
		var b strings.Builder
		b.WriteString(marker + " " + lines[0])
		for _, l := range lines[1:] {
			b.WriteString("\n")
			if l != "" {
				b.WriteString(pad + l)
			}
		}
		out = append(out, b.String())
	}
	return out
}

func tableRows(n *html.Node) []*html.Node {
	var rows []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		switch c.Data {
		case "tr":
			rows = append(rows, c)
		case "thead", "tbody", "tfoot":
			for tr := c.FirstChild; tr != nil; tr = tr.NextSibling {
				if tr.Type == html.ElementNode && tr.Data == "tr" {
					rows = append(rows, tr)
				}
			}
		}
	}
	return rows
}

// renderTable emits a GFM pipe table when every row is a uniform run of
// th/td cells with inline content only; otherwise it returns "" and the
// caller degrades to per-row paragraphs.
func renderTable(n *html.Node) string {
	rows := tableRows(n)
	if len(rows) < 2 {
		return ""
	}
	type row = []string
	var cells []row
	for _, tr := range rows {
		var r row
		complex := false
		for c := tr.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if (c.Data != "td" && c.Data != "th") ||
				attr(c, "colspan") != "" || attr(c, "rowspan") != "" || hasBlockChild(c) {
				complex = true
				break
			}
			r = append(r, strings.ReplaceAll(strings.TrimSpace(renderInline(c)), "|", "\\|"))
		}
		if complex {
			return ""
		}
		cells = append(cells, r)
	}
	width := 0
	for _, r := range cells {
		if len(r) > width {
			width = len(r)
		}
	}
	if width == 0 {
		return ""
	}
	pad := func(r row) row {
		for len(r) < width {
			r = append(r, "")
		}
		return r
	}
	var b strings.Builder
	b.WriteString("| " + strings.Join(pad(cells[0]), " | ") + " |")
	b.WriteString("\n|" + strings.Repeat(" --- |", width))
	for _, r := range cells[1:] {
		b.WriteString("\n| " + strings.Join(pad(r), " | ") + " |")
	}
	return b.String()
}

func renderPre(n *html.Node) string {
	code := rawText(n)
	code = strings.TrimPrefix(code, "\n")
	code = strings.TrimSuffix(code, "\n")
	if code == "" {
		return ""
	}
	lang := ""
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || c.Data != "code" {
			continue
		}
		for _, cl := range strings.Fields(attr(c, "class")) {
			if after, ok := strings.CutPrefix(cl, "language-"); ok {
				lang = after
			} else if after, ok := strings.CutPrefix(cl, "lang-"); ok {
				lang = after
			}
		}
	}
	fence := "```"
	for strings.Contains(code, fence) {
		fence += "`"
	}
	return fence + lang + "\n" + code + "\n" + fence
}

func renderInline(n *html.Node) string {
	var b strings.Builder
	renderInlineInto(&b, n)
	return b.String()
}

func renderInlineInto(b *strings.Builder, n *html.Node) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(collapseSpace(n.Data))
		return
	case html.ElementNode:
		if skipTags[n.Data] {
			return
		}
	default: // comments etc.
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderInlineInto(b, c)
		}
		return
	}
	switch n.Data {
	case "br":
		b.WriteString("\n")
	case "img":
		src := attr(n, "src")
		if src == "" {
			src = attr(n, "data-src") // WeChat lazy-loads images via data-src
		}
		if src == "" {
			if alt := strings.TrimSpace(attr(n, "alt")); alt != "" {
				b.WriteString(alt)
			}
			return
		}
		b.WriteString("![" + strings.TrimSpace(attr(n, "alt")) + "](" + mdLinkTarget(src) + ")")
	case "a":
		href := strings.TrimSpace(attr(n, "href"))
		text := strings.TrimSpace(paddedInner(n, ""))
		if href == "" || strings.HasPrefix(strings.ToLower(href), "javascript:") || strings.HasPrefix(href, "#") {
			b.WriteString(text)
			return
		}
		if text == "" {
			b.WriteString(mdLinkTarget(href))
			return
		}
		b.WriteString("[" + text + "](" + mdLinkTarget(href) + ")")
	case "strong", "b":
		b.WriteString(paddedInner(n, "**"))
	case "em", "i":
		b.WriteString(paddedInner(n, "*"))
	case "del", "s", "strike":
		b.WriteString(paddedInner(n, "~~"))
	case "code", "kbd", "samp", "tt":
		inner := strings.TrimSpace(collapseSpace(rawText(n)))
		if inner == "" {
			return
		}
		if strings.Contains(inner, "`") {
			b.WriteString("`` " + inner + " ``")
		} else {
			b.WriteString("`" + inner + "`")
		}
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderInlineInto(b, c)
		}
	}
}

// paddedInner renders children inline and peels edge whitespace off the
// content so markers hug the text ("foo **bar** baz", not "foo**bar**baz").
func paddedInner(n *html.Node, mark string) string {
	var inner strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderInlineInto(&inner, c)
	}
	s := collapseSpace(inner.String())
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	if strings.HasPrefix(s, " ") {
		b.WriteString(" ")
	}
	b.WriteString(mark + trimmed + mark)
	if strings.HasSuffix(s, " ") {
		b.WriteString(" ")
	}
	return b.String()
}

func rawText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
			return
		}
		if x.Type == html.ElementNode && skipTags[x.Data] {
			return
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

var (
	// FEFF folds like whitespace: sites emit it mid-document (BOM inside
	// the first <em>/<p>), where a leading-only trim can't reach it.
	wsRe = regexp.MustCompile(`[\s\x{00A0}\x{FEFF}]+`)

	// A paragraph whose text starts with markdown-syntax characters would
	// change meaning, so escape the lead ("# x" → "\# x", "1. x" → "1\. x").
	mdLeadSymRe = regexp.MustCompile(`^([#>*+\-])(\s|$)`)
	mdLeadNumRe = regexp.MustCompile(`^(\d+)([.)])(\s|$)`)
)

func collapseSpace(s string) string {
	return wsRe.ReplaceAllString(s, " ")
}

func escapeLeading(s string) string {
	if mdLeadSymRe.MatchString(s) {
		return "\\" + s
	}
	if m := mdLeadNumRe.FindStringSubmatch(s); m != nil {
		return m[1] + "\\" + m[2] + s[len(m[1])+len(m[2]):]
	}
	return s
}

// mdLinkTarget quotes a URL for inline markdown: targets containing
// whitespace or parentheses get angle brackets so "…/a_(b)" doesn't end the
// link early.
func mdLinkTarget(u string) string {
	if strings.ContainsAny(u, " \t\n()") {
		return "<" + u + ">"
	}
	return u
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}
