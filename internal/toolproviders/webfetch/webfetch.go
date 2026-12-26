// Package webfetch bundles built-in web_fetch providers. Every provider takes
// the same {url, max_length} arg shape and returns plain text the LLM can
// read directly. Per-call credentials/endpoint come from the
// toolproviders.Request.Config so providers stay stateless.
package webfetch

import (
	"fmt"
	stdhtml "html"
	"net/url"
	"regexp"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

// Category is the tool category these providers plug into.
const Category = "web_fetch"

// DefaultMaxLen is the cap when the caller doesn't pass max_length. Mirrors
// the value that the legacy direct-only web_fetch tool used so swapping in
// a chain doesn't change reply truncation behaviour.
const DefaultMaxLen = 10000

// webfetchMaxLengthCap is the hard ceiling for the model-controlled
// max_length arg. Left unbounded, a huge value drives the providers' 3x
// amplified read window (FetchReadLimit) and the in-memory body — an easy
// OOM. A float64 arg that overflows int on conversion also lands negative,
// which previously slipped past truncation. 2MB of text is far beyond what
// an LLM reply window needs.
const webfetchMaxLengthCap = 2 << 20

// RegisterAll installs every built-in web_fetch provider in r.
func RegisterAll(r *toolproviders.Registry) {
	r.Register(&Direct{})
	r.Register(&Jina{})
	r.Register(&Firecrawl{})
	r.Register(&DeepSeek{})
}

type args struct {
	URL    string
	MaxLen int
}

func parseArgs(raw map[string]any) (args, error) {
	var a args
	if s, ok := raw["url"].(string); ok {
		a.URL = strings.TrimSpace(s)
	}
	if a.URL == "" {
		return a, fmt.Errorf("url is required")
	}
	switch v := raw["max_length"].(type) {
	case float64:
		a.MaxLen = int(v)
	case int:
		a.MaxLen = v
	}
	// max_length is model-controlled, so clamp it: <=0 (missing, or a
	// float64 that overflowed int on conversion) falls back to the legacy
	// default, and anything above the cap is pinned to the cap. Without the
	// cap the providers' 3x-amplified read window is attacker-sized.
	if a.MaxLen <= 0 {
		a.MaxLen = DefaultMaxLen
	}
	if a.MaxLen > webfetchMaxLengthCap {
		a.MaxLen = webfetchMaxLengthCap
	}
	return a, nil
}

// truncate caps text at maxLen with a visible marker so the LLM knows the
// page was longer than what it received and can ask for a higher cap (or
// pick a more specific URL) instead of treating the cut as authoritative.
func truncate(text string, maxLen int) string {
	if maxLen <= 0 || len(text) <= maxLen {
		return text
	}
	return text[:maxLen] + "\n[...truncated]"
}

func isWeChatArticle(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "mp.weixin.qq.com" || strings.HasSuffix(host, ".mp.weixin.qq.com")
}

// FetchReadLimit returns how many raw bytes providers may read for a
// maxLen-char reply window: 3x, because HTML is verbose and tag stripping
// shrinks it substantially. The product is clamped to 3x the max_length cap
// so the amplified read window stays bounded even when a caller passes an
// uncapped maxLen straight in (parseArgs clamps its own path; this is the
// second line of defense).
func FetchReadLimit(rawURL string, maxLen int) int64 {
	if isWeChatArticle(rawURL) {
		return 2 << 20
	}
	return int64(min(maxLen*3, webfetchMaxLengthCap*3))
}

// extractElementByID returns the outer HTML of the first element with the
// given id, matched with balanced-tag scanning. Used for site-specific
// article nodes (WeChat's #js_content) that readability scores poorly.
var (
	htmlTagRe       = regexp.MustCompile(`<[^>]*>`)
	blockLevelTagRe = regexp.MustCompile(`(?is)</?(?:p|div|section|article|aside|header|footer|nav|main|figure|figcaption|blockquote|pre|li|ul|ol|dl|dd|dt|tr|table|thead|tbody|tfoot|td|th|caption|h[1-6]|br|hr)\b[^>]*>`)
	scriptTagRe     = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	styleTagRe      = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	spaceRunRe      = regexp.MustCompile(`[ \t\r\f]+`)
	lineEdgeRe      = regexp.MustCompile(` ?\n ?`)
	blankRunRe      = regexp.MustCompile(`\n{3,}`)
)

// stripHTML removes script/style blocks, turns block-level tags into newlines
// so paragraph structure survives, drops remaining HTML tags, and collapses
// whitespace. Mirrors the helper that lived in the agent's web_fetch tool so
// the Direct provider produces identical output.
func stripHTML(html string) string {
	html = scriptTagRe.ReplaceAllString(html, "")
	html = styleTagRe.ReplaceAllString(html, "")
	html = blockLevelTagRe.ReplaceAllString(html, "\n")

	text := htmlTagRe.ReplaceAllString(html, " ")

	text = strings.ReplaceAll(text, "&amp;", "&")
	text = strings.ReplaceAll(text, "&lt;", "<")
	text = strings.ReplaceAll(text, "&gt;", ">")
	text = strings.ReplaceAll(text, "&quot;", "\"")
	text = strings.ReplaceAll(text, "&#39;", "'")
	text = strings.ReplaceAll(text, "&nbsp;", " ")
	text = stdhtml.UnescapeString(text)

	text = spaceRunRe.ReplaceAllString(text, " ")
	// Line-edge spaces around newlines are what block-tag noise leaves
	// behind (" \n \n "); collapsing them keeps the max_length window from
	// filling with whitespace storms.
	text = lineEdgeRe.ReplaceAllString(text, "\n")
	text = blankRunRe.ReplaceAllString(text, "\n\n")

	return strings.TrimSpace(text)
}
