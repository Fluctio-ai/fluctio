package kb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFetchURLContentExtractsArticle drives FetchURLContent against a local
// httptest server serving a page with nav + article + footer, and verifies
// the article comes back as markdown with structure intact (heading marker,
// paragraphs separated, not one fused blob).
func TestFetchURLContentExtractsArticle(t *testing.T) {
	// kbFetchClient applies the SSRF dial guards, which block the
	// 127.0.0.1 loopback httptest server — opt into the documented
	// loopback escape hatch for this test.
	t.Setenv("FLUCTIO_ALLOW_UNSAFE_LOOPBACK_FETCH", "1")
	const page = `<!DOCTYPE html><html><head><title>Test Article</title></head><body>
<nav>Home About Contact Login</nav>
<article>
<h1>Real Headline</h1>
<p>This is the first real paragraph about widgets and their uses. It has more than enough words for readability to score it highly as main content worth extracting.</p>
<p>A second paragraph elaborates on the widget theme with additional sentences and meaningful context for the reader to follow along.</p>
<p>The third paragraph continues the discussion with yet more prose about widgets, ensuring the article body dominates the page over navigation chrome.</p>
</article>
<aside>Sidebar promo buy now discount</aside>
<footer>Copyright notice links terms privacy</footer>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, page)
	}))
	defer srv.Close()

	title, body, err := FetchURLContent(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchURLContent: %v", err)
	}
	if title == "" {
		t.Errorf("empty title")
	}
	if !strings.Contains(body, "first real paragraph") {
		t.Errorf("body missing article text: %q", body)
	}
	// The body is markdown now (same shape the web_fetch providers return):
	// the article's h1 arrives as an ATX heading.
	if !strings.Contains(body, "# Real Headline") {
		t.Errorf("body missing markdown heading: %q", body)
	}
	// Structure must survive — paragraphs separated by newlines, not glued.
	if strings.Count(body, "\n") == 0 {
		t.Errorf("body has no newlines (structure lost): %q", body)
	}
}

// TestFetchURLArticleFlagsUntrusted verifies the quality verdict surfaces:
// a page whose visible text is all navigation chrome extracts to raw page
// text with trusted=false, so tools can warn instead of presenting it as the
// article.
func TestFetchURLArticleFlagsUntrusted(t *testing.T) {
	t.Setenv("FLUCTIO_ALLOW_UNSAFE_LOOPBACK_FETCH", "1")
	const page = `<!DOCTYPE html><html><head><title>Shell</title></head><body>
<div id="root"></div>
<nav><a href="/">首页</a><a href="/hot">沸点</a><a href="/rank">排行榜</a><a href="/login">登录</a></nav>
<footer>京ICP备12345号 © 2026</footer>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, page)
	}))
	defer srv.Close()

	_, _, trusted, err := FetchURLArticle(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchURLArticle: %v", err)
	}
	if trusted {
		t.Errorf("chrome-only page should not be trusted")
	}
}
