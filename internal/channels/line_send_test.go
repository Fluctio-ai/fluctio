package channels

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
)

type lineStubTransport struct {
	lastBody []byte
}

func (tr *lineStubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	tr.lastBody = b
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"sentMessages":[]}`)),
	}, nil
}

func TestLINESendMessageNotesUnsupportedAttachments(t *testing.T) {
	tr := &lineStubTransport{}
	l := &LINE{
		accountID:   "U_bot",
		httpClient:  &http.Client{Transport: tr},
		replyTokens: make(map[string]lineReplyToken),
	}
	err := l.SendMessage(bus.OutboundMessage{
		ChatID:     "U_user",
		Text:       "done",
		MediaItems: []bus.MediaItem{{Filename: "report.pdf", Bytes: []byte("pdf")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(tr.lastBody, &body); err != nil || len(body.Messages) != 1 {
		t.Fatalf("unexpected LINE push body: %s", tr.lastBody)
	}
	got := body.Messages[0].Text
	if !strings.Contains(got, "done") || !strings.Contains(got, "report.pdf") {
		t.Fatalf("LINE text = %q, want original text + note naming dropped attachment", got)
	}
}
