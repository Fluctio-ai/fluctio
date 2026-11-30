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

// Yuanbao calls Tencent's 元宝搜索 (WSA) SearchPro endpoint in API-KEY
// compatibility mode: Bearer auth, {"Query": ...} in, Response.Pages out —
// where each page is itself a JSON-encoded string (double-encoded) carrying
// passage/title/url/site fields. Count is not sent: the API-KEY doc only
// specifies Query, and unknown params risk InvalidParameter.
type Yuanbao struct{}

func (Yuanbao) Category() string { return Category }
func (Yuanbao) Name() string     { return "yuanbao" }

func (y *Yuanbao) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	a, err := parseArgs(req.Args)
	if err != nil {
		return toolproviders.Response{}, err
	}
	if req.Config.APIKey == "" {
		return toolproviders.Response{}, fmt.Errorf("yuanbao: missing api key")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	endpoint := "https://api.wsa.cloud.tencent.com/SearchPro"
	if req.Config.Endpoint != "" {
		if !strings.HasPrefix(req.Config.Endpoint, "https://") {
			return toolproviders.Response{}, fmt.Errorf("yuanbao: endpoint must be https")
		}
		endpoint = req.Config.Endpoint
	}
	buf, _ := json.Marshal(yuanbaoBody(a.Query))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(buf))
	if err != nil {
		return toolproviders.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	httpReq.Header.Set("Authorization", "Bearer "+req.Config.APIKey)

	resp, err := safeWebsearchClient.Do(httpReq)
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("yuanbao request: %w", err))
	}
	defer resp.Body.Close()
	if err := retriableHTTP("yuanbao", resp); err != nil {
		return toolproviders.Response{}, err
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 5*1024*1024))
	if err != nil {
		return toolproviders.Response{}, fmt.Errorf("read response: %w", err)
	}
	// Tencent also reports business errors in-band (HTTP 200 + Error
	// object): quota exhaustion / outages deserve the fallback chain,
	// auth and config bugs surface as fatal.
	var envelope struct {
		Response struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
		} `json:"Response"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return toolproviders.Response{}, fmt.Errorf("yuanbao decode: %w", err)
	}
	if e := envelope.Response.Error; e != nil {
		err := fmt.Errorf("yuanbao: %s: %s", e.Code, e.Message)
		switch e.Code {
		case "RequestLimitExceeded", "InternalError", "ResourceUnavailable":
			return toolproviders.Response{}, toolproviders.Retry(err)
		default:
			return toolproviders.Response{}, err
		}
	}
	items, err := parseYuanbaoPages(respBody)
	if err != nil {
		return toolproviders.Response{}, err
	}
	if len(items) == 0 {
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}
	return toolproviders.Response{Text: render(a.Query, items)}, nil
}

func yuanbaoBody(query string) map[string]any {
	return map[string]any{"Query": query}
}

// parseYuanbaoPages decodes the envelope and then each double-encoded page
// string. A malformed page row is skipped, not fatal — one broken entry
// shouldn't discard the whole result set.
func parseYuanbaoPages(data []byte) ([]resultItem, error) {
	var envelope struct {
		Response struct {
			Pages []string `json:"Pages"`
		} `json:"Response"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("yuanbao decode: %w", err)
	}
	items := make([]resultItem, 0, len(envelope.Response.Pages))
	for _, raw := range envelope.Response.Pages {
		var page struct {
			Passage string `json:"passage"`
			Title   string `json:"title"`
			URL     string `json:"url"`
		}
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			continue
		}
		items = append(items, resultItem{Title: page.Title, URL: page.URL, Snippet: truncate(page.Passage, 800)})
	}
	return items, nil
}
