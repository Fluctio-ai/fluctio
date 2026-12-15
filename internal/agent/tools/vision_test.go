package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

type captureVisionProvider struct {
	gotImage string
	called   bool
}

func (p *captureVisionProvider) Category() string { return "vision" }
func (p *captureVisionProvider) Name() string     { return "capture" }
func (p *captureVisionProvider) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	p.called = true
	p.gotImage, _ = req.Args["image"].(string)
	return toolproviders.Response{Text: "ok"}, nil
}

func newCaptureVisionRegistry(t *testing.T, cap *captureVisionProvider) *Registry {
	t.Helper()
	reg := toolproviders.NewRegistry()
	reg.Register(cap)
	r := NewRegistry(t.TempDir(), t.TempDir())
	RegisterVisionChain(r, &toolproviders.Chain{
		Category: "vision",
		Order:    []string{"capture/test-model"},
		Registry: reg,
		GetConfig: func(string) toolproviders.ProviderConfig {
			return toolproviders.ProviderConfig{APIKey: "k"}
		},
	})
	return r
}

// TestVisionToolDownloadsRemoteURLToDataURL pins that http(s) images are
// fetched on the host and inlined as JPEG data URLs before hitting the
// provider — many OpenAI-compatible endpoints (e.g. Kimi For Coding)
// reject remote image URLs with "unsupported image url".
func TestVisionToolDownloadsRemoteURLToDataURL(t *testing.T) {
	t.Setenv("FLUCTIO_ALLOW_UNSAFE_LOOPBACK_FETCH", "1")

	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBuf.Bytes())
	}))
	defer srv.Close()

	cap := &captureVisionProvider{}
	r := newCaptureVisionRegistry(t, cap)

	args, _ := json.Marshal(map[string]any{"image": srv.URL + "/pixel.png", "question": "color?"})
	if _, err := r.Execute(context.Background(), "vision", string(args)); err != nil {
		t.Fatalf("vision: %v", err)
	}
	if !cap.called {
		t.Fatal("provider was not called")
	}
	const prefix = "data:image/jpeg;base64,"
	if !strings.HasPrefix(cap.gotImage, prefix) {
		t.Fatalf("provider got %q, want %s... (remote URL must be downloaded and inlined)", cap.gotImage[:min(60, len(cap.gotImage))], prefix)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(cap.gotImage, prefix))
	if err != nil || len(raw) < 3 || raw[0] != 0xff || raw[1] != 0xd8 {
		t.Fatalf("inlined payload is not valid base64 JPEG: err=%v", err)
	}
}

// TestVisionToolBlocksSSRFRemoteURL ensures the model-controlled image URL
// cannot probe loopback / cloud metadata, and a blocked URL is never
// forwarded to the external vision provider.
func TestVisionToolBlocksSSRFRemoteURL(t *testing.T) {
	t.Setenv("FLUCTIO_ALLOW_UNSAFE_LOOPBACK_FETCH", "0")

	cap := &captureVisionProvider{}
	r := newCaptureVisionRegistry(t, cap)

	args, _ := json.Marshal(map[string]any{"image": "http://169.254.169.254/latest/meta-data"})
	_, err := r.Execute(context.Background(), "vision", string(args))
	if err == nil {
		t.Fatal("expected SSRF block error for metadata address")
	}
	if cap.called {
		t.Fatal("blocked SSRF URL must not be forwarded to the vision provider")
	}
}


func TestMapWorkspaceImagePath(t *testing.T) {
	root := filepath.Join("workspaces", "agt_1", "projects", "proj_1")
	r := NewRegistry("sys", root)

	cases := []struct{ in, want string }{
		{"/workspace", root},
		{"/workspace/ocr_pages/p6.png", filepath.Join(root, "ocr_pages", "p6.png")},
		{"/workspace/xjxk_p5.png", filepath.Join(root, "xjxk_p5.png")},
		// Absolute host paths (e.g. the server's /www/fluctio/...) pass
		// through unchanged — only the sandbox's logical prefix maps.
		{"/www/fluctio/workspaces/a.png", "/www/fluctio/workspaces/a.png"},
		{"relative.png", "relative.png"},
	}
	for _, c := range cases {
		if got := mapWorkspaceImagePath(r, c.in); got != c.want {
			t.Errorf("mapWorkspaceImagePath(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	// No bound user root: leave the path untouched rather than guessing.
	rEmpty := NewRegistry("sys", "")
	if got := mapWorkspaceImagePath(rEmpty, "/workspace/a.png"); got != "/workspace/a.png" {
		t.Errorf("empty root: got %q, want unchanged path", got)
	}
}

func TestIsHTTP4xx(t *testing.T) {
	cases := []struct {
		err  string
		want bool
	}{
		{"openai/agnes-2.5-flash: openai HTTP 400: {\"error\":{\"code\":\"invalid_request\"}}", true},
		{"openai HTTP 422: malformed image_url", true},
		{"openai HTTP 429: rate limited", true}, // coarse by design: costs one doomed retry
		{"openai HTTP 500: upstream boom", false},
		{"openai HTTP 503: overloaded", false},
		{"openai vision request: dial tcp: timeout", false},
		{"", false},
	}
	for _, c := range cases {
		var err error
		if c.err != "" {
			err = fmt.Errorf("%s", c.err)
		}
		if got := isHTTP4xx(err); got != c.want {
			t.Errorf("isHTTP4xx(%q) = %v, want %v", c.err, got, c.want)
		}
	}
	if isHTTP4xx(nil) {
		t.Error("isHTTP4xx(nil) = true, want false")
	}
}
