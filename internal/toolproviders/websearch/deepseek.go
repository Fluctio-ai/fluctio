package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

// DeepSeek calls api.deepseek.com/v1/tools/search, DeepSeek's hosted web
// search. Requires a DeepSeek API key (Bearer). Results carry a model-
// oriented `summary` (600-800 chars) alongside the short frontend `snippet`;
// we render the summary so the model sees the richer text.
type DeepSeek struct{}

func (DeepSeek) Category() string { return Category }
func (DeepSeek) Name() string     { return "deepseek" }

func (d *DeepSeek) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	a, err := parseArgs(req.Args)
	if err != nil {
		return toolproviders.Response{}, err
	}
	if req.Config.APIKey == "" {
		return toolproviders.Response{}, fmt.Errorf("deepseek: missing api key")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Endpoint override follows the full-URL convention (e.g. a
	// DeepSeek-compatible proxy). https-only: the key would otherwise ride
	// along to a plaintext target, and the SafeClient already blocks
	// internal addresses at dial time.
	endpoint := "https://api.deepseek.com/v1/tools/search"
	if req.Config.Endpoint != "" {
		if !strings.HasPrefix(req.Config.Endpoint, "https://") {
			return toolproviders.Response{}, fmt.Errorf("deepseek: endpoint must be https")
		}
		endpoint = req.Config.Endpoint
	}
	buf, _ := json.Marshal(deepSeekSearchBody(a.Query, a.Count))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(buf))
	if err != nil {
		return toolproviders.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+req.Config.APIKey)

	resp, err := safeWebsearchClient.Do(httpReq)
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("deepseek request: %w", err))
	}
	defer resp.Body.Close()
	if err := retriableHTTP("deepseek", resp); err != nil {
		return toolproviders.Response{}, err
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 5*1024*1024))
	if err != nil {
		return toolproviders.Response{}, fmt.Errorf("read response: %w", err)
	}
	items, err := parseDeepSeekResults(respBody)
	if err != nil {
		return toolproviders.Response{}, err
	}
	if len(items) == 0 {
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}
	return toolproviders.Response{Text: render(a.Query, items)}, nil
}

// deepSeekSearchBody builds the /tools/search payload. need_content stays
// off (the default): full page bodies would balloon the reply window, and
// the summary field is already the model-readable abstract. count clamps to
// the shared parseArgs range (DeepSeek itself allows up to 50).
func deepSeekSearchBody(query string, count int) map[string]any {
	return map[string]any{"query": query, "count": count}
}

func parseDeepSeekResults(data []byte) ([]resultItem, error) {
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
			Summary string `json:"summary"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("deepseek decode: %w", err)
	}
	items := make([]resultItem, 0, len(out.Results))
	for _, r := range out.Results {
		snippet := r.Summary
		if snippet == "" {
			snippet = r.Snippet
		}
		items = append(items, resultItem{Title: r.Title, URL: r.URL, Snippet: truncate(snippet, 800)})
	}
	return items, nil
}
