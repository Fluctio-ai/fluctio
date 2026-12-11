package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"net/http"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// tinyPNGDataURL encodes a flat-color PNG as a data URL — real decodeable
// image bytes for the shrink ladder.
func tinyPNGDataURL(t *testing.T, c color.RGBA) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for x := 0; x < 64; x++ {
		for y := 0; y < 64; y++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func imagePart(url string) provider.ContentPart {
	return provider.ContentPart{Type: "image_url", ImageURL: &provider.ImageURL{URL: url}}
}

func withShrunkBudget(t *testing.T, n int) {
	t.Helper()
	orig := mediaRequestBudgetBytes
	mediaRequestBudgetBytes = n
	t.Cleanup(func() { mediaRequestBudgetBytes = orig })
}

func TestEstimateMediaBytes(t *testing.T) {
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{
			{Type: "text", Text: "look"},
			imagePart("data:image/png;base64,AAAAAAAAAAAA"), // 28 chars
		}},
		{Role: "user", ContentParts: []provider.ContentPart{
			imagePart("https://example.com/a.jpg"), // pointer, no payload
		}},
	}
	if got := estimateMediaBytes(msgs); got != 34 {
		t.Errorf("estimate = %d, want 34 (data URLs only)", got)
	}
}

// TestApplyMediaBudgetShedsOldestFirst: over budget, the oldest image
// message sheds before newer ones, and the canonical slice is untouched.
func TestApplyMediaBudgetShedsOldestFirst(t *testing.T) {
	withShrunkBudget(t, 100)
	oldURL := tinyPNGDataURL(t, color.RGBA{255, 0, 0, 255})
	newURL := tinyPNGDataURL(t, color.RGBA{0, 255, 0, 255})
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{imagePart(oldURL)}},
		{Role: "user", ContentParts: []provider.ContentPart{imagePart(newURL)}},
	}
	snapshot := msgs[0].ContentParts

	out := applyMediaBudget(msgs)
	if estimateMediaBytes(out) > mediaRequestBudgetBytes {
		t.Errorf("budget not met: %d > %d", estimateMediaBytes(out), mediaRequestBudgetBytes)
	}
	// Canonical history untouched.
	if len(msgs[0].ContentParts) != 1 || msgs[0].ContentParts[0].ImageURL.URL != snapshot[0].ImageURL.URL {
		t.Error("applyMediaBudget mutated the caller's messages")
	}
	// The oldest message shed to placeholder; the newer one may survive.
	if strings.Contains(out[0].ContentParts[0].Text, "image omitted") == false {
		t.Errorf("oldest message not shed first: %+v", out[0].ContentParts)
	}
}

// TestApplyMediaBudgetPreservesText: placeholders keep the message's prose.
func TestApplyMediaBudgetPreservesText(t *testing.T) {
	withShrunkBudget(t, 20) // under the data-URL length, so the part sheds
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{
			{Type: "text", Text: "what is in this photo?"},
			imagePart("data:image/jpeg;base64,/9j/AAAA"),
		}},
	}
	out := applyMediaBudget(msgs)
	found := false
	ph := false
	for _, part := range out[0].ContentParts {
		if part.Type == "text" && part.Text == "what is in this photo?" {
			found = true
		}
		if part.Type == "text" && strings.Contains(part.Text, "image omitted") {
			ph = true
		}
	}
	if !found {
		t.Errorf("text part lost: %+v", out[0].ContentParts)
	}
	if !ph {
		t.Errorf("placeholder missing: %+v", out[0].ContentParts)
	}
}

// TestApplyMediaBudgetUndecodableSheds: garbage data URLs can't shrink, so
// the ladder replaces them with placeholders without hanging.
func TestApplyMediaBudgetUndecodableSheds(t *testing.T) {
	withShrunkBudget(t, 20)
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{imagePart("data:image/jpeg;base64,###not-base64###")}},
	}
	out := applyMediaBudget(msgs)
	if !strings.Contains(out[0].ContentParts[0].Text, "image omitted") {
		t.Errorf("undecodable image not replaced: %+v", out[0].ContentParts)
	}
}

// TestApplyMediaBudgetUnderBudgetNoop: a request within budget passes
// through byte-identical.
func TestApplyMediaBudgetUnderBudgetNoop(t *testing.T) {
	url := tinyPNGDataURL(t, color.RGBA{0, 0, 255, 255})
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{imagePart(url)}},
	}
	out := applyMediaBudget(msgs)
	if &out[0] != &msgs[0] || &out[0].ContentParts[0] != &msgs[0].ContentParts[0] {
		t.Error("under-budget request should share the original slice")
	}
}

func TestDropMediaToWatermark(t *testing.T) {
	withShrunkBudget(t, 100)
	urls := []string{
		tinyPNGDataURL(t, color.RGBA{255, 0, 0, 255}),
		tinyPNGDataURL(t, color.RGBA{0, 255, 0, 255}),
		tinyPNGDataURL(t, color.RGBA{0, 0, 255, 255}),
	}
	msgs := make([]provider.Message, 0, 3)
	for _, u := range urls {
		msgs = append(msgs, provider.Message{Role: "user", ContentParts: []provider.ContentPart{imagePart(u)}})
	}
	out, changed := dropMediaToWatermark(msgs)
	if !changed {
		t.Fatal("nothing shed")
	}
	if estimateMediaBytes(out) > mediaRequestBudgetBytes/2 {
		t.Errorf("watermark not reached: %d", estimateMediaBytes(out))
	}
	// Nothing to shed → unchanged.
	if _, changed := dropMediaToWatermark([]provider.Message{{Role: "user", Content: "no images"}}); changed {
		t.Error("text-only history reported as shed")
	}
}

func TestIsMediaTooLargeError(t *testing.T) {
	if !isMediaTooLargeError(&provider.HTTPError{StatusCode: http.StatusRequestEntityTooLarge, Body: "big"}) {
		t.Error("413 not detected")
	}
	if !isMediaTooLargeError(errors.New("API error 400: {\"error\":{\"code\":\"request_too_large\"}}")) {
		t.Error("request_too_large body not detected")
	}
	if isMediaTooLargeError(errors.New("prompt is too long: 900000 tokens > 128000 maximum context")) {
		t.Error("context overflow misread as media")
	}
}

// TestClassifyLLMErrorMedia400: a 400 whose body names the payload pins the
// error into the context_length class so it reaches PTL recovery (the media
// shed branch), instead of burning the retry ladder.
func TestClassifyLLMErrorMedia400(t *testing.T) {
	err := &provider.HTTPError{StatusCode: http.StatusBadRequest, Body: `{"error":{"code":"request_too_large","message":"payload too large"}}`}
	if got := classifyLLMError(err); got != "context_length" {
		t.Errorf("classify = %q, want context_length", got)
	}
	// The other payload wording shares the same classifier branch.
	err = &provider.HTTPError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"request entity too large"}}`}
	if got := classifyLLMError(err); got != "context_length" {
		t.Errorf("entity too large classify = %q, want context_length", got)
	}
	if !isMediaTooLargeError(err) {
		t.Error("entity too large not recognized as a media-shaped rejection")
	}
}

// TestApplyMediaBudgetShrinksLargeImage: a real 1600x1200 image goes down the
// shrink ladder — the result is smaller, still a JPEG data URL, and NOT
// degraded to a placeholder.
func TestApplyMediaBudgetShrinksLargeImage(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1600, 1200))
	rng := rand.New(rand.NewSource(1)) // deterministic high-entropy photo stand-in
	for x := 0; x < 1600; x++ {
		for y := 0; y < 1200; y++ {
			img.Set(x, y, color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	// A quarter of the payload: reachable by one or two ladder steps, so the
	// image must shrink rather than fall off the ladder to a placeholder.
	withShrunkBudget(t, len(url)/4)

	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{
			{Type: "text", Text: "what is in this image?"},
			imagePart(url),
		}},
	}
	out := applyMediaBudget(msgs)
	if got := estimateMediaBytes(out); got > mediaRequestBudgetBytes {
		t.Errorf("budget not met: %d > %d", got, mediaRequestBudgetBytes)
	}
	var outURL string
	for _, part := range out[0].ContentParts {
		if part.ImageURL != nil {
			outURL = part.ImageURL.URL
		}
		if part.Type == "text" && strings.Contains(part.Text, "image omitted") {
			t.Fatalf("large image degraded to placeholder instead of shrinking: %+v", out[0].ContentParts)
		}
	}
	if !strings.HasPrefix(outURL, "data:image/jpeg;base64,") {
		t.Errorf("shrunk image is not a JPEG data URL: %.60q", outURL)
	}
	if len(outURL) >= len(url) {
		t.Errorf("image did not shrink: %d -> %d bytes", len(url), len(outURL))
	}
	// The canonical slice is untouched.
	if msgs[0].ContentParts[1].ImageURL.URL != url {
		t.Error("applyMediaBudget mutated the caller's messages")
	}
}

// TestPTLMediaRecovery: a 413 from the provider routes into the media shed
// branch — no text compaction runs, the retry sees placeholdered images, and
// the shed copy is NOT flagged for persistence. The default budget stays
// (entry pass is a no-op): a provider can reject a payload our own budget
// accepted, and the shed must still happen.
func TestPTLMediaRecovery(t *testing.T) {
	url := tinyPNGDataURL(t, color.RGBA{255, 0, 0, 255})
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{imagePart(url)}},
		{Role: "assistant", Content: "earlier"},
	}
	calls := 0
	callLLM := func(_ context.Context, msgs []provider.Message, _ []provider.Tool) (*provider.Response, error) {
		calls++
		if calls == 1 {
			return nil, &provider.HTTPError{StatusCode: http.StatusRequestEntityTooLarge, Body: "request entity too large"}
		}
		// The retry must see the shed messages, not the originals.
		if !strings.Contains(msgs[0].ContentParts[0].Text, "image omitted") {
			t.Errorf("retry got unshed images: %+v", msgs[0].ContentParts)
		}
		return &provider.Response{Content: "recovered"}, nil
	}
	a := newStallTestAgent(t, &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {}})
	resp, _, persisted, err := a.callLLMWithPTLRecovery(context.Background(), msgs, nil, callLLM)
	if err != nil {
		t.Fatalf("PTL media recovery failed: %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (shed + retry)", calls)
	}
	if persisted {
		t.Error("media shed must not be flagged for persistence")
	}
	if resp.Content != "recovered" {
		t.Errorf("resp = %q", resp.Content)
	}
}

// TestPTLMediaShedRetryFallsBackToText: when the media shed retry STILL
// comes back oversized, the one-shot text compaction must still run instead
// of the turn dying with the 413. The history must be genuinely compactable
// (above the forced threshold), otherwise the text path rightly gives up
// too and the 413 surfaces.
func TestPTLMediaShedRetryFallsBackToText(t *testing.T) {
	url := tinyPNGDataURL(t, color.RGBA{255, 0, 0, 255})
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{imagePart(url)}},
	}
	fat := strings.Repeat("The parser needs to handle escaped quotes carefully. ", 100) // ~5.6KB
	for i := 0; i < 60; i++ {
		msgs = append(msgs,
			provider.Message{Role: "user", Content: fat, Origin: provider.OriginUser},
			provider.Message{Role: "assistant", Content: fat, Origin: provider.OriginUser},
		)
	}
	calls := 0
	callLLM := func(_ context.Context, _ []provider.Message, _ []provider.Tool) (*provider.Response, error) {
		calls++
		if calls <= 2 {
			return nil, &provider.HTTPError{StatusCode: http.StatusRequestEntityTooLarge, Body: "request entity too large"}
		}
		return &provider.Response{Content: "finally"}, nil
	}
	a := newStallTestAgent(t, &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {}})
	resp, _, _, err := a.callLLMWithPTLRecovery(context.Background(), msgs, nil, callLLM)
	if err != nil {
		t.Fatalf("shed-then-compact path failed: %v", err)
	}
	if calls < 3 {
		t.Errorf("calls = %d, want >= 3 (413, shed retry, post-compaction retry)", calls)
	}
	if resp.Content != "finally" {
		t.Errorf("resp = %q", resp.Content)
	}
}

// TestShedNeverTargetsHTTPImages: http(s) image references carry no payload
// — budget shedding must leave them (and messages carrying only them)
// untouched.
func TestShedNeverTargetsHTTPImages(t *testing.T) {
	withShrunkBudget(t, 20)
	msgs := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{
			imagePart("https://example.com/a.jpg"),
			imagePart("https://example.com/b.jpg"),
		}},
	}
	if _, changed := dropMediaToWatermark(msgs); changed {
		t.Error("http-only image message was shed")
	}
	out := applyMediaBudget(msgs)
	if len(out[0].ContentParts) != 2 || out[0].ContentParts[0].ImageURL == nil {
		t.Errorf("http images destroyed by budget: %+v", out[0].ContentParts)
	}
	// Mixed message: the data: image sheds, the http one survives.
	mixed := []provider.Message{
		{Role: "user", ContentParts: []provider.ContentPart{
			imagePart("data:image/jpeg;base64,/9j/AAAA"),
			imagePart("https://example.com/c.jpg"),
		}},
	}
	outMixed := applyMediaBudget(mixed)
	shedPh, keptHTTP := false, false
	for _, part := range outMixed[0].ContentParts {
		if part.Type == "text" && strings.Contains(part.Text, "image omitted") {
			shedPh = true
		}
		if part.ImageURL != nil && part.ImageURL.URL == "https://example.com/c.jpg" {
			keptHTTP = true
		}
	}
	if !shedPh || !keptHTTP {
		t.Errorf("mixed shed wrong: %+v", outMixed[0].ContentParts)
	}
}
