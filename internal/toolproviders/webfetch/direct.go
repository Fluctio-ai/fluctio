package webfetch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/fluctio-ai/fluctio/internal/httpclient"
	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

// Direct is the no-key built-in fetcher: net/http GET, readability
// extraction to markdown behind a quality gate, truncate.
// It opts into CredentialFree so the chain treats it as available even
// without an API key — admins pick it from the dashboard the same way they
// pick any other provider.
type Direct struct{}

func (Direct) Category() string     { return Category }
func (Direct) Name() string         { return "direct" }
func (Direct) CredentialFree() bool { return true }

const directTimeout = 30 * time.Second

// directFetchClient applies the shared SSRF dial guards — the chain's
// URL comes from the model, which can be steered by chatter content, so
// internal targets must be unreachable. See internal/httpclient/safefetch.go.
var directFetchClient = httpclient.SafeClient(0)

func (d *Direct) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	a, err := parseArgs(req.Args)
	if err != nil {
		return toolproviders.Response{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, directTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return toolproviders.Response{}, err
	}

	resp, err := directFetchClient.Do(httpReq)
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("direct fetch: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Promote 429/5xx to retriable so the chain falls through to the
		// next provider; 4xx config-style errors are surfaced as-is.
		err := fmt.Errorf("direct HTTP %d", resp.StatusCode)
		switch {
		case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
			return toolproviders.Response{}, toolproviders.Retry(err)
		default:
			return toolproviders.Response{}, err
		}
	}

	// Read 3× the cap because HTML is verbose and stripping tags shrinks
	// it substantially. WeChat articles are much larger before the
	// #js_content article body, so give those a bounded larger window and
	// extract the article node before truncating.
	body, err := io.ReadAll(io.LimitReader(resp.Body, FetchReadLimit(a.URL, a.MaxLen)))
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("direct read: %w", err))
	}
	text, err := d.extract(a.URL, string(body), a.MaxLen)
	if err != nil {
		return toolproviders.Response{}, err
	}
	return toolproviders.Response{Text: text}, nil
}

// extract renders the readability path and applies the quality gate. Split
// from Execute so tests can drive it without a live fetch.
//
// A gate miss surfaces as ErrNoResults rather than the old behaviour of
// returning whole-page stripped chrome as if it were the article: the chain
// treats ErrNoResults as retriable, so a configured fallback (jina,
// firecrawl, deepseek) gets a shot at the URL instead of never being tried
// behind a confident-looking 200. With no fallback configured the model
// sees a plain failure, which is still more honest than a page of nav junk.
func (d *Direct) extract(rawURL, body string, maxLen int) (string, error) {
	md, trusted := HTMLToMarkdown(rawURL, body)
	// ExtractArticle guarantees trusted implies non-empty output, and the
	// chain's isEmpty check would map an empty result to ErrNoResults
	// anyway.
	if !trusted {
		return "", toolproviders.ErrNoResults
	}
	return truncate(md, maxLen), nil
}
