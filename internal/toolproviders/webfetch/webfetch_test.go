package webfetch

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

func TestHTMLToMarkdownExtractsWeChatArticleBody(t *testing.T) {
	html := `<html><head><script>window.cgiData = { noisy: "` + strings.Repeat("x", 1024) + `" }</script></head>
<body>
<div id="js_content" class="rich_media_content">
  <section><p>第一段&nbsp;内容</p><div><p>第二段 &amp; 更多</p></div>
  <p>` + strings.Repeat("这是公众号正文里的一段足够长的内容，用来超过质量门的最低字符门槛，模拟真实文章的篇幅长度。", 8) + `</p></section>
</div>
<script>window.after = "ignore me"</script>
</body></html>`

	got, trusted := HTMLToMarkdown("https://mp.weixin.qq.com/s/example", html)
	if !strings.Contains(got, "第一段 内容") || !strings.Contains(got, "第二段 & 更多") {
		t.Fatalf("expected article text, got %q", got)
	}
	if strings.Contains(got, "window.cgiData") || strings.Contains(got, "ignore me") {
		t.Fatalf("expected scripts to be ignored, got %q", got)
	}
	if !trusted {
		t.Fatalf("WeChat article body should pass the quality gate")
	}
}

// articlePage is the shared "clean article" fixture: enough prose to clear
// the quality gate, plus nav/aside/footer chrome readability must drop.
const articlePage = `<!DOCTYPE html><html><head><title>Test Article</title></head><body>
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

func TestExtractArticleReturnsArticleBody(t *testing.T) {
	title, got, trusted := ExtractArticle("https://example.com/post", articlePage)
	if title == "" {
		t.Errorf("empty title")
	}
	if !strings.Contains(got, "first real paragraph") || !strings.Contains(got, "third paragraph") {
		t.Fatalf("expected article body, got %q", got)
	}
	if strings.Contains(got, "Sidebar promo") || strings.Contains(got, "Copyright notice") || strings.Contains(got, "Home About Contact") {
		t.Fatalf("expected nav/sidebar/footer chrome to be removed, got %q", got)
	}
	i1, i2 := strings.Index(got, "first real paragraph"), strings.Index(got, "second paragraph")
	if i1 >= 0 && i2 > i1 && !strings.Contains(got[i1:i2], "\n") {
		t.Fatalf("paragraphs run together (structure lost): %q", got)
	}
	if !trusted {
		t.Fatalf("article body should pass the quality gate, got %q", got)
	}
}

func TestHTMLToMarkdownFallsBackToTagStrip(t *testing.T) {
	got, trusted := HTMLToMarkdown("https://example.com/plain", `<html><body><p>Plain text only</p></body></html>`)
	if !strings.Contains(got, "Plain text only") {
		t.Fatalf("fallback lost text: %q", got)
	}
	// Below the length floor the result is untrusted so callers can react.
	if trusted {
		t.Fatalf("tiny fallback page should not be trusted")
	}
}

func TestHTMLToMarkdownPreservesStructure(t *testing.T) {
	const page = `<!DOCTYPE html><html><head><title>Struct</title></head><body>
<article>
<h1>Go Notes</h1>
<p>This long opening paragraph talks about the go runtime and the memory model in enough detail to comfortably clear the quality gate's minimum length requirement for a trusted extraction result.</p>
<h2>Lists</h2>
<ul><li>one</li><li>two<ol><li>nested</li></ol></li></ul>
<p>Read <a href="https://go.dev/blog">the blog</a> and also <strong>practice</strong> with <code>append</code> regularly.</p>
<pre><code class="language-go">func main() {
	fmt.Println("hi")
}</code></pre>
<blockquote>Quoted wisdom lives here.</blockquote>
<h2>Table</h2>
<table><tr><th>Lang</th><th>Year</th></tr><tr><td>Go</td><td>2009</td></tr><tr><td>Rust</td><td>2010</td></tr></table>
<hr>
<p>Closing paragraph with additional words to keep the visible rune count above the floor even after readability trims the chrome around the article.</p>
</article>
</body></html>`

	got, trusted := HTMLToMarkdown("https://example.com/notes", page)
	if !trusted {
		t.Fatalf("structured article should pass the quality gate, got %q", got)
	}
	for _, want := range []string{
		"# Go Notes",
		"## Lists",
		"- one",
		"1. nested",
		"[the blog](https://go.dev/blog)",
		"**practice**",
		"`append`",
		// go-readability sanitizes attributes, so the language class does
		// not survive into Content and the fence is bare; the model infers
		// the language from the code itself.
		"```\nfunc main() {",
		"fmt.Println(\"hi\")",
		"> Quoted wisdom lives here.",
		"## Table",
		"| Lang | Year |",
		"| --- | --- |",
		"| Go | 2009 |",
		// Thematic breaks must never be "---": KB chunks re-join paragraphs
		// with single newlines, and a paragraph line followed by "---"
		// parses as a setext heading.
		"\n***\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("markdown output missing %q; got:\n%s", want, got)
		}
	}
}

func TestHTMLToMarkdownStripsBOM(t *testing.T) {
	page := "\ufeff<html><body><article><p>" +
		strings.Repeat("这是一段足够长的正文内容，用来超过质量门的最低字符门槛，保证提取结果被判定为可信。", 10) +
		"</p></article></body></html>"
	got, _ := HTMLToMarkdown("https://example.com/bom", page)
	if strings.ContainsRune(got, '\ufeff') {
		t.Fatalf("BOM survived extraction: %q", got[:min(20, len(got))])
	}
}

func TestStripHTMLCollapsesWhitespaceRuns(t *testing.T) {
	in := "<p>a</p>\n \n <p>b</p> <span>c</span>\n\n\n\n<p>d</p>"
	got := stripHTML(in)
	if strings.Contains(got, "\n \n") || strings.Contains(got, " \n") {
		t.Fatalf("line-edge spaces survived: %q", got)
	}
	if !strings.Contains(got, "a\n\nb") || !strings.Contains(got, "c") || !strings.Contains(got, "d") {
		t.Fatalf("unexpected collapse: %q", got)
	}
}

func TestDirectExtractRejectsChromeOnlyPages(t *testing.T) {
	d := &Direct{}
	// CSR shell: almost no visible text at all.
	shell := `<html><body><div id="root"></div><nav><a href="/">首页</a><a href="/hot">沸点</a><a href="/login">登录</a></nav><footer>京ICP备12345号</footer></body></html>`
	if _, err := d.extract("https://example.com/", shell, 10000); !errors.Is(err, toolproviders.ErrNoResults) {
		t.Fatalf("CSR shell should surface ErrNoResults, got err=%v", err)
	}
	// Link-dense chrome: plenty of visible text, but it's all inside <a>.
	var links strings.Builder
	for i := 0; i < 20; i++ {
		links.WriteString(`<p><a href="/c/">栏目分类导航入口编号` + strconv.Itoa(i) + `号</a></p>`)
	}
	dense := "<html><body>" + links.String() + "</body></html>"
	if _, err := d.extract("https://example.com/list", dense, 10000); !errors.Is(err, toolproviders.ErrNoResults) {
		t.Fatalf("link-dense chrome should surface ErrNoResults, got err=%v", err)
	}
}

func TestDirectExtractAcceptsArticle(t *testing.T) {
	d := &Direct{}
	got, err := d.extract("https://example.com/ok", articlePage, 10000)
	if err != nil {
		t.Fatalf("article should pass the gate: %v", err)
	}
	if !strings.Contains(got, "# Real Headline") || !strings.Contains(got, "first real paragraph") {
		t.Fatalf("expected markdown article, got %q", got)
	}
}

// A WeChat article that is mostly links (nav-style roundups) must still be
// trusted: #js_content IS the article body by construction, so the link
// density check that guards the generic readability path does not apply.
func TestExtractArticleWeChatLinkDenseStillTrusted(t *testing.T) {
	var links strings.Builder
	for i := 0; i < 30; i++ {
		links.WriteString(`<p>第` + strconv.Itoa(i) + `期：<a href="https://example.com/p">往期文章推荐入口</a>，简介文字若干，超过一行的摘要内容。</p>`)
	}
	page := `<html><body>
<div class="rich_media_content" id="js_content">` + links.String() + `</div>
</body></html>`
	_, md, trusted := ExtractArticle("https://mp.weixin.qq.com/s/dense", page)
	if !trusted {
		t.Fatalf("link-dense WeChat article should stay trusted, got %q", md)
	}
	if !strings.Contains(md, "[往期文章推荐入口](https://example.com/p)") {
		t.Fatalf("expected markdown links in WeChat body, got %q", md)
	}
}

func TestFetchReadLimitUsesLargerWindowForWeChat(t *testing.T) {
	if got := FetchReadLimit("https://mp.weixin.qq.com/s/example", 10000); got < 1<<20 {
		t.Fatalf("FetchReadLimit for WeChat = %d, want a large bounded window", got)
	}
	if got := FetchReadLimit("https://example.com/post", 10000); got != 30000 {
		t.Fatalf("FetchReadLimit for regular URL = %d, want 30000", got)
	}
}

// DeepSeek fetch returns {title, content}; the title prefixes the body so
// the model can cite the page, and a missing title degrades to bare content.
func TestRenderDeepSeekFetch(t *testing.T) {
	if got := renderDeepSeekFetch("Page Title", "body"); got != "Page Title\n\nbody" {
		t.Fatalf("title+content = %q", got)
	}
	if got := renderDeepSeekFetch("", "body only"); got != "body only" {
		t.Fatalf("content-only = %q", got)
	}
	if got := renderDeepSeekFetch("  Title  ", "  body  "); got != "Title\n\nbody" {
		t.Fatalf("whitespace not trimmed: %q", got)
	}
}
