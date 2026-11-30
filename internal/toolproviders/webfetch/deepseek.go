package webfetch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/httpclient"
	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

// DeepSeek calls api.deepseek.com/v1/tools/fetch, DeepSeek's hosted page
// fetcher: URL in, page title + markdown body out — rendering happens on
// their side, so JS-heavy pages work without a local headless browser.
// Requires a DeepSeek API key (Bearer).
type DeepSeek struct{}

func (DeepSeek) Category() string { return Category }
func (DeepSeek) Name() string     { return "deepseek" }

const (
	deepseekFetchTimeout = 45 * time.Second
	deepseekFetchURL     = "https://api.deepseek.com/v1/tools/fetch"
)

// safeDeepseekFetchClient bounds egress the same way the websearch package's
// shared client does: the Endpoint can be set at user/agent config scope,
// and a plain DefaultClient would let it target internal addresses while
// carrying the provider API key (SSRF + credential exfil).
var safeDeepseekFetchClient = httpclient.SafeClient(deepseekFetchTimeout)

func (d *DeepSeek) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	a, err := parseArgs(req.Args)
	if err != nil {
		return toolproviders.Response{}, err
	}
	if strings.TrimSpace(req.Config.APIKey) == "" {
		return toolproviders.Response{}, fmt.Errorf("deepseek: missing api key")
	}
	ctx, cancel := context.WithTimeout(ctx, deepseekFetchTimeout)
	defer cancel()

	// https-only endpoint override: the Bearer key must not ride along to a
	// plaintext target; the SafeClient already blocks internal addresses.
	endpoint := deepseekFetchURL
	if req.Config.Endpoint != "" {
		if !strings.HasPrefix(req.Config.Endpoint, "https://") {
			return toolproviders.Response{}, fmt.Errorf("deepseek: endpoint must be https")
		}
		endpoint = req.Config.Endpoint
	}
	buf, _ := json.Marshal(map[string]any{"url": a.URL})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(buf))
	if err != nil {
		return toolproviders.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+req.Config.APIKey)

	resp, err := safeDeepseekFetchClient.Do(httpReq)
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("deepseek request: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err := fmt.Errorf("deepseek HTTP %d: %s", resp.StatusCode, string(raw))
		switch {
		case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
			return toolproviders.Response{}, toolproviders.Retry(err)
		default:
			return toolproviders.Response{}, err
		}
	}
	var out struct {
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return toolproviders.Response{}, fmt.Errorf("deepseek decode: %w", err)
	}
	text := renderDeepSeekFetch(out.Title, out.Content)
	if strings.TrimSpace(text) == "" {
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}
	return toolproviders.Response{Text: truncate(text, a.MaxLen)}, nil
}

// renderDeepSeekFetch prefixes the page title (when present) so the model
// can cite the page even when the markdown body lost its heading.
func renderDeepSeekFetch(title, content string) string {
	title = strings.TrimSpace(title)
	content = strings.TrimSpace(content)
	if title == "" {
		return content
	}
	return title + "\n\n" + content
}
