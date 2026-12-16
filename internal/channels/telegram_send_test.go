package channels

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/fluctio-ai/fluctio/internal/bus"
)

func newTestTelegram(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *Telegram {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/bot123:abc/getMe" {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123,"is_bot":true,"first_name":"test"}}`))
			return
		}
		handle(w, r)
	}))
	t.Cleanup(server.Close)

	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("123:abc", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	return &Telegram{bot: bot, accountID: "tg-1"}
}

func TestTelegramMarkdownParseErrorFallsBackToPlainText(t *testing.T) {
	var mu sync.Mutex
	var modes []string

	tg := newTestTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot123:abc/sendMessage" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		mode := r.Form.Get("parse_mode")
		mu.Lock()
		modes = append(modes, mode)
		mu.Unlock()
		if mode != "" {
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: Character '*' expected"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	})

	err := tg.SendMessage(bus.OutboundMessage{
		ChatID:    "42",
		Text:      "unclosed *bold and [link",
		ParseMode: "Markdown",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(modes) != 2 || modes[0] != "Markdown" || modes[1] != "" {
		t.Fatalf("parse_mode sequence = %v, want [Markdown \"\"]", modes)
	}
}

func TestTelegramSVGSendsAsDocument(t *testing.T) {
	var methods []string
	tg := newTestTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
	})

	err := tg.SendMessage(bus.OutboundMessage{
		ChatID: "42",
		MediaItems: []bus.MediaItem{
			{Filename: "diagram.svg", ContentType: "image/svg+xml", Bytes: []byte("<svg/>")},
		},
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if len(methods) != 1 || methods[0] != "/bot123:abc/sendDocument" {
		t.Fatalf("methods = %v, want [/bot123:abc/sendDocument]", methods)
	}
}
