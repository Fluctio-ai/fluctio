package channels

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/fluctio-ai/fluctio/internal/bus"
)

func TestWechatNormalizeMarkdownBlocks(t *testing.T) {
	cases := []struct{ in, want string }{
		// runs of blank lines collapse to one outside code blocks
		{"a\n\n\n\nb", "a\n\nb"},
		{"a\n\nb", "a\n\nb"},
		// surrounding blank lines + leading/trailing whitespace stripped
		{"\n\na\n\n", "a"},
		// blank lines inside a fenced block are preserved verbatim
		{"```\n\n\nx\n\n\n```", "```\n\n\nx\n\n\n```"},
	}
	for _, c := range cases {
		if got := wechatNormalizeMarkdownBlocks(c.in); got != c.want {
			t.Errorf("normalize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWechatWrapCopyFriendlyLines(t *testing.T) {
	// A long paragraph with spaces: every wrapped line fits the width.
	long := strings.Repeat("the quick brown fox ", 12)
	for _, line := range strings.Split(wechatWrapCopyFriendlyLines(long), "\n") {
		if n := utf8.RuneCountInString(line); n > wechatCopyLineWidth {
			t.Errorf("wrapped line %d runes > %d: %q", n, wechatCopyLineWidth, line)
		}
	}
	// Fenced code block lines are never wrapped, even when huge.
	code := "```\n" + strings.Repeat("x", 300) + "\n```"
	if got := wechatWrapCopyFriendlyLines(code); got != code {
		t.Errorf("code block should be preserved, got %q", got)
	}
	// Table rows (start with |) and the separator row are preserved.
	row := "| " + strings.Repeat("aa ", 80) + "|"
	if got := wechatWrapCopyFriendlyLines(row); got != row {
		t.Errorf("table row should be preserved, got len %d want %d", len(got), len(row))
	}
	sep := "| " + strings.Repeat("---|", 60)
	if got := wechatWrapCopyFriendlyLines(sep); got != sep {
		t.Errorf("table separator should be preserved, got len %d want %d", len(got), len(sep))
	}
	// A bare long token (URL / run of CJK with no spaces) is kept whole.
	url := "https://example.com/" + strings.Repeat("path/", 60)
	if got := wechatWrapCopyFriendlyLines(url); got != url {
		t.Errorf("bare long token should be preserved, got %q", got)
	}
}

// TestWechatAESECBRoundTrip guards the AES-128-ECB encrypt/decrypt pair
// that the iLink CDN envelope relies on. downloadAndDecryptBytes (the
// shared image + file download path) decrypts with wechatAESECBDecrypt;
// this asserts the pair is an exact inverse so inbound file attachments
// decrypt back to the bytes the sender uploaded.
func TestWechatAESECBRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef") // AES-128 = 16-byte key
	cases := [][]byte{
		[]byte("hello"),                       // short — needs PKCS7 padding
		[]byte(strings.Repeat("a", 16)),       // exactly one block
		[]byte(strings.Repeat("b", 100)),      // multi-block
		{0x50, 0x4b, 0x03, 0x04, 0, 0, 0, 0},  // zip magic — binary payload
		[]byte("中文文件名测试.tar.gz"),          // multibyte (UTF-8)
	}
	for i, pt := range cases {
		ct, err := wechatAESECBEncrypt(pt, key)
		if err != nil {
			t.Fatalf("case %d encrypt: %v", i, err)
		}
		if len(ct)%16 != 0 || len(ct) <= len(pt) {
			t.Errorf("case %d: ciphertext len %d not block-aligned padded > %d",
				i, len(ct), len(pt))
		}
		got, err := wechatAESECBDecrypt(ct, key)
		if err != nil {
			t.Fatalf("case %d decrypt: %v", i, err)
		}
		if string(got) != string(pt) {
			t.Errorf("case %d: round-trip mismatch (got %d bytes, want %d)",
				i, len(got), len(pt))
		}
	}
}

func TestWechatTextFailureStillAttemptsMedia(t *testing.T) {
	var uploadURLCalls, mediaSendCalls atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ilink/bot/sendmessage":
			var req wechatSendRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Msg.ItemList) > 0 && req.Msg.ItemList[0].Type == wechatItemTypeFile {
				mediaSendCalls.Add(1)
				_, _ = w.Write([]byte(`{"ret":0}`))
				return
			}
			_, _ = w.Write([]byte(`{"ret":-1,"errmsg":"context_token expired"}`))
		case "/ilink/bot/getuploadurl":
			uploadURLCalls.Add(1)
			_, _ = w.Write([]byte(`{"ret":0,"upload_full_url":"` + server.URL + `/cdn/upload"}`))
		case "/cdn/upload":
			w.Header().Set("X-Encrypted-Param", "param-1")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	w := &WeChat{
		accountID:  "bot-1",
		baseURL:    server.URL,
		httpClient: server.Client(),
		ctxTokens:  make(map[string]string),
	}
	err := w.SendMessage(bus.OutboundMessage{
		ChatID:     "user-1",
		Text:       "here is the file",
		MediaItems: []bus.MediaItem{{Filename: "report.pdf", ContentType: "application/pdf", Bytes: []byte("pdf")}},
	})
	if err == nil {
		t.Fatal("expected text send error to be returned")
	}
	if uploadURLCalls.Load() == 0 || mediaSendCalls.Load() == 0 {
		t.Fatalf("text send failure aborted media delivery: uploadURL=%d mediaSend=%d",
			uploadURLCalls.Load(), mediaSendCalls.Load())
	}
}

func TestWechatClassifySVGAsFile(t *testing.T) {
	cdnType, itemType := classifyWeChatMedia(bus.MediaItem{Filename: "diagram.svg", ContentType: "image/svg+xml"})
	if cdnType != wechatCDNMediaTypeFile || itemType != wechatItemTypeFile {
		t.Fatalf("classifyWeChatMedia(svg) = (%d, %d), want file (%d, %d)",
			cdnType, itemType, wechatCDNMediaTypeFile, wechatItemTypeFile)
	}
}
