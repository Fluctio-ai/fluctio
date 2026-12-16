package channels

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/slack-go/slack"

	"github.com/fluctio-ai/fluctio/internal/bus"
)

func TestSlackSendMessageUploadsAttachmentWithSize(t *testing.T) {
	payload := []byte("pdf-bytes")
	var gotSize int
	var uploaded, completed bool

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/files.getUploadURLExternal":
			_ = r.ParseForm()
			gotSize, _ = strconv.Atoi(r.Form.Get("length"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":         true,
				"upload_url": server.URL + "/upload",
				"file_id":    "F1",
			})
		case "/upload":
			uploaded = true
			_, _ = w.Write([]byte("OK"))
		case "/files.completeUploadExternal":
			completed = true
			_, _ = w.Write([]byte(`{"ok":true,"files":[{"id":"F1"}]}`))
		case "/chat.postMessage":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	s := &Slack{client: slack.New("xoxb-test", slack.OptionAPIURL(server.URL+"/"))}
	err := s.SendMessage(bus.OutboundMessage{
		ChatID: "C1",
		Text:   "report attached",
		MediaItems: []bus.MediaItem{
			{Filename: "report.pdf", ContentType: "application/pdf", Bytes: payload},
			{Filename: "empty.pdf", Bytes: nil}, // skipped, not sent to Slack
		},
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if gotSize != len(payload) || !uploaded || !completed {
		t.Fatalf("gotSize=%d uploaded=%v completed=%v, want %d/true/true", gotSize, uploaded, completed, len(payload))
	}
}
