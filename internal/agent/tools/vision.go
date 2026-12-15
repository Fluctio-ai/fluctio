package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/fluctio-ai/fluctio/internal/httpclient"
	"github.com/fluctio-ai/fluctio/internal/toolproviders"
)

// visionMaxSide is the longest-side cap applied before sending an image to
// the model. 1568px is OpenAI's "high detail efficient" recommendation and
// a reasonable cap for GLM-4V / Qwen-VL too: anything bigger burns tokens
// without adding recognition fidelity, and some gateways reject very large
// payloads. Photos are downscaled; small images pass through unchanged.
const visionMaxSide = 1568

// RegisterVisionChain registers the vision tool against a provider chain.
// This gives the agent a multimodal fallback: when the primary model can't
// see images, it calls `vision` with an image FILE PATH (or http URL) plus a
// question and gets back a text answer from a model that can.
//
// Why the tool does ALL image preprocessing itself (not the LLM):
//   - An LLM cannot reliably copy large base64 into a tool argument — it
//     truncates, the endpoint receives a broken image, every call fails.
//  Taking a path and doing os.ReadFile in-process fixes that.
//   - Vision endpoints only accept PNG/JPEG/GIF/WebP. A user upload may be
//     BMP/TIFF/JFIF-with-weird-ext/… — the tool decodes and re-encodes to
//     JPEG so any decodable format works, no exec/python or authorization
//     round-trips needed from the agent.
//   - Large images are downscaled to keep payloads/tokens sane.
//
// Symmetric with image_gen: the model gives a short reference (a path), the
// tool does the heavy lifting.
func RegisterVisionChain(r *Registry, chain *toolproviders.Chain) {
	if chain == nil {
		return
	}
	// "none" sentinel: admin explicitly opted out. Skip registration so the
	// model falls back to its own multimodal capability (or does without).
	for _, ref := range chain.Order {
		name := ref
		if i := strings.IndexByte(ref, '/'); i >= 0 {
			name = ref[:i]
		}
		if name == "none" {
			return
		}
	}
	if !chain.Available() {
		return
	}
	r.Register("vision", "Understand an image via a multimodal vision model. Use this as a FALLBACK when you (the primary model) cannot see or recognize an image — e.g. the user uploaded a photo you can't view, or image_gen produced an image you need to verify. Pass `image` as an ABSOLUTE FILE PATH (e.g. the path of a user-uploaded photo) OR an http(s) URL. Do NOT pass raw base64 — it gets truncated and the call fails; the tool reads, transcodes and downscales the file for you. Supported input formats: PNG/JPEG/GIF/WebP/BMP/TIFF (HEIC/SVG are NOT supported — ask the user to convert those). Returns the vision model's text answer to `question`.", map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"image": map[string]interface{}{
				"type":        "string",
				"description": "Absolute file path of the image, or an http(s) URL. Do NOT pass base64 — pass a path and the tool reads/transcodes it.",
			},
			"question": map[string]interface{}{
				"type":        "string",
				"description": "What to ask about the image. Default: describe it in detail.",
			},
		},
		"required": []string{"image"},
	}, func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args map[string]any
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}
		// The model reports paths as it sees them in the sandbox/host tool
		// world: logical /workspace/<name>. This process runs on the host and
		// has no /workspace dir — map the prefix back to the mount root
		// (MountRoot), same as deliver_file does.
		if img, ok := args["image"].(string); ok {
			if isHTTPURL(img) {
				// Fetch remote images on the host and inline as JPEG base64:
				// many OpenAI-compatible endpoints (Kimi, self-hosted
				// gateways) reject remote URLs with "unsupported image url",
				// and fetching from the host uses the host's network/proxy
				// rather than the model provider's. SafeClient blocks SSRF
				// targets (loopback, RFC1918, cloud metadata) — never fall
				// back to forwarding a blocked URL to the provider.
				dataURL, err := fetchRemoteImageAsDataURL(ctx, img)
				if err != nil {
					return "", err
				}
				args["image"] = dataURL
			} else if !isImageURL(img) {
				img = mapWorkspaceImagePath(r, img)
				dataURL, err := ReadImageAsDataURL(img)
				if err != nil {
					return "", err
				}
				args["image"] = dataURL
				resp, err := chain.Execute(ctx, args)
				if err == nil {
					return resp.Text, nil
				}
				// Fallback: some vision endpoints (e.g. Agnes) only accept
				// public http(s) image URLs and reject data: URLs with a 4xx.
				// When a public image bridge is configured, retry once with a
				// short-lived URL for the same file before giving up.
				if isHTTP4xx(err) {
					if pubURL, perr := r.imagePublicURL(img); perr == nil {
						args["image"] = pubURL
						if resp, err = chain.Execute(ctx, args); err == nil {
							return resp.Text, nil
						}
					}
				}
				return "", err
			}
		}
		resp, err := chain.Execute(ctx, args)
		if err != nil {
			return "", err
		}
		return resp.Text, nil
	})
}

// remoteVisionFetchClient applies the shared SSRF dial guards — the image
// URL comes from the model and can be steered by untrusted page content.
var remoteVisionFetchClient = httpclient.SafeClient(30 * time.Second)

func fetchRemoteImageAsDataURL(ctx context.Context, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("vision: invalid image url %q: %w", rawURL, err)
	}
	resp, err := remoteVisionFetchClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("vision: fetch image %q: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vision: fetch image %q: HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, visionMaxFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("vision: read image %q: %w", rawURL, err)
	}
	if len(data) > visionMaxFileBytes {
		return "", fmt.Errorf("vision: image %q exceeds the %d byte limit — downscale or convert it first", rawURL, visionMaxFileBytes)
	}
	return jpegDataURL(data, rawURL)
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// isImageURL reports whether s is already a URL form rather than a file
// path (http(s) URL or inline data: URL). Remote http(s) URLs are still
// downloaded and inlined by the caller; data: URLs pass through verbatim.
func isImageURL(s string) bool {
	return isHTTPURL(s) || strings.HasPrefix(s, "data:")
}

// mapWorkspaceImagePath rewrites the sandbox's logical /workspace prefix to
// the host-side mount root, mirroring deliver_file: files reported as
// /workspace/<name> live at MountRoot()/<name> on the host (the project root
// for project chats, UserRoot otherwise). Paths without the prefix pass
// through unchanged.
func mapWorkspaceImagePath(r *Registry, p string) string {
	root := r.MountRoot()
	if root == "" {
		return p
	}
	if p == "/workspace" {
		return root
	}
	if strings.HasPrefix(p, "/workspace/") {
		return filepath.Join(root, strings.TrimPrefix(p, "/workspace"))
	}
	return p
}

// isHTTP4xx reports whether a chain error carries an HTTP 4xx status —
// provider errors format as "<name> HTTP <code>: <body>" (see
// toolproviders/vision retriableHTTP). Used to decide whether swapping an
// inline data URL for a public URL is worth a retry: 4xx means the endpoint
// understood us but rejected the request (often the image encoding), while
// 5xx/network errors wouldn't change with a different URL. Deliberately
// coarse: an unrelated 401/429 also triggers one extra doomed attempt,
// which costs a single request and returns the original error either way.
func isHTTP4xx(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "HTTP 4")
}

// visionMaxFileBytes caps the file size vision reads into memory. The
// path is model-controlled; without a gate a multi-GB file (or a
// decompression bomb compressed to a few MB) is fully read AND decoded
// before any downscale, pushing host memory to GBs per call.
const visionMaxFileBytes = 25 * 1024 * 1024

// visionMaxPixels caps decoded image dimensions: a small-but-declared-
// huge image (e.g. 100000x100000 PNG) would allocate ~40GB of pixels
// during Decode even though the file itself is tiny.
const visionMaxPixels = 20000

// reencodeJPEGBytes is the shared decode → pixel-guard → downscale → JPEG
// pipeline behind ReadImageAsDataURL and ReencodeImageData. label is the
// source path (quoted into error messages) for ReadImageAsDataURL, or ""
// for ReencodeImageData, which keeps its terse, path-less error style.
func reencodeJPEGBytes(data []byte, maxSide, quality int, label string) ([]byte, error) {
	// Cheap header-only probe before the full decode rejects dimension
	// bombs without allocating their pixel buffers.
	if cfg, _, dErr := image.DecodeConfig(bytes.NewReader(data)); dErr == nil {
		if cfg.Width > visionMaxPixels || cfg.Height > visionMaxPixels {
			if label != "" {
				return nil, fmt.Errorf("vision: image %q is %dx%d, over the %dpx limit — downscale it first", label, cfg.Width, cfg.Height, visionMaxPixels)
			}
			return nil, fmt.Errorf("vision: image is %dx%d, over the %dpx limit", cfg.Width, cfg.Height, visionMaxPixels)
		}
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		if label != "" {
			return nil, fmt.Errorf("vision: decode %q (detected format %q) — if it's HEIC/SVG or another unsupported format, ask the user to convert to PNG/JPEG first: %w", label, format, err)
		}
		return nil, fmt.Errorf("vision: decode: %w", err)
	}
	img = downscaleIfNeeded(img, maxSide)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("vision: encode jpeg: %w", err)
	}
	return buf.Bytes(), nil
}

// ReadImageAsDataURL reads the file at path, decodes it (any registered
// format: PNG/JPEG/GIF/BMP/TIFF/WEBP), downscales if its longest side exceeds
// visionMaxSide, and re-encodes as JPEG into a data: URL. Re-encoding to JPEG
// normalizes odd containers (JFIF, progressive, weird extensions) down to the
// one format every vision endpoint accepts. Returns a clear error for formats
// Go can't decode (HEIC/SVG/…).
func ReadImageAsDataURL(path string) (string, error) {
	if fi, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("vision: stat image %q: %w", path, err)
	} else if fi.Size() > visionMaxFileBytes {
		return "", fmt.Errorf("vision: image %q is %d bytes, over the %d byte limit — downscale or convert it first", path, fi.Size(), visionMaxFileBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("vision: read image %q: %w", path, err)
	}
	return jpegDataURL(data, path)
}

// jpegDataURL transcodes raw image bytes to a downscaled JPEG data URL.
func jpegDataURL(data []byte, label string) (string, error) {
	out, err := reencodeJPEGBytes(data, visionMaxSide, 85, label)
	if err != nil {
		return "", err
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(out), nil
}

// downscaleIfNeeded shrinks src so its longest side is at most maxSide, using
// Catmull-Rom for decent quality. Images already within the cap pass through
// unchanged. Maintains aspect ratio.
func downscaleIfNeeded(src image.Image, maxSide int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxSide && h <= maxSide {
		return src
	}
	var nw, nh int
	if w >= h {
		nw = maxSide
		nh = max(1, h*maxSide/w)
	} else {
		nh = maxSide
		nw = max(1, w*maxSide/h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}

// ReencodeImageData decodes raw image bytes, downscales so the longest side
// is at most maxSide, and re-encodes as JPEG at the given quality. Used by
// the request media budget to shrink already-inlined images (data URLs)
// without touching the original files.
//
// No raw-size guard on purpose: these bytes already passed
// ReadImageAsDataURL's 25MB file cap at ingest, and re-imposing it here
// would strand the LARGEST inlined images — exactly the ones the budget
// most needs to shrink — at the placeholder fallback. Decode bombs are
// still rejected by the pixel-dimension guard below, which is the actual
// memory defense.
func ReencodeImageData(data []byte, maxSide, quality int) ([]byte, error) {
	return reencodeJPEGBytes(data, maxSide, quality, "")
}
