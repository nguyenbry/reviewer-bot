package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSlackSenderPostsMessageAndChecksOKFlag(t *testing.T) {
	t.Parallel()

	var gotChannel string
	var gotText string
	var returnOK atomic.Bool
	returnOK.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat.postMessage" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer xoxb-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			Channel string `json:"channel"`
			Text    string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotChannel = body.Channel
		gotText = body.Text

		w.Header().Set("Content-Type", "application/json")
		if returnOK.Load() {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
	}))
	t.Cleanup(srv.Close)

	sender, err := newSlackSenderWithBaseURL("xoxb-test", "C0123456", srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("newSlackSenderWithBaseURL: %v", err)
	}

	err = sender.Send(t.Context(), Message{
		Title:    "reviewer-bot · Review Complete",
		Subtitle: "PR #42 · Fix auth",
		Body:     "✓ claude.md (claude-opus-5-5) · 1m10s",
		Sound:    "Glass",
	})
	if err != nil {
		t.Fatalf("Send(ok) error = %v", err)
	}
	if gotChannel != "C0123456" {
		t.Fatalf("channel = %q, want C0123456", gotChannel)
	}
	if !strings.Contains(gotText, "*reviewer-bot · Review Complete* — PR #42 · Fix auth") || !strings.Contains(gotText, "claude-opus-5-5") {
		t.Fatalf("unexpected Slack text: %q", gotText)
	}

	returnOK.Store(false)
	err = sender.Send(t.Context(), Message{
		Title:    "Test",
		Subtitle: "",
		Body:     "hello",
		Sound:    "",
	})
	if !errors.Is(err, ErrSlackAPI) || !strings.Contains(err.Error(), "channel_not_found") {
		t.Fatalf("Send(not_ok) error = %v, want ErrSlackAPI(channel_not_found)", err)
	}
}

type stubSenderFunc func(context.Context, Message) error

func (f stubSenderFunc) Send(ctx context.Context, msg Message) error { return f(ctx, msg) }

func TestMultiSenderFansOut(t *testing.T) {
	t.Parallel()

	var count atomic.Int32
	s := NewMultiSender(
		nil,
		stubSenderFunc(func(context.Context, Message) error {
			count.Add(1)
			return nil
		}),
		stubSenderFunc(func(context.Context, Message) error {
			count.Add(1)
			return ErrSlackAPI
		}),
	)

	err := s.Send(t.Context(), Message{Title: "Hi", Subtitle: "", Body: "body", Sound: ""})
	if !errors.Is(err, ErrSlackAPI) {
		t.Fatalf("Send() error = %v, want ErrSlackAPI", err)
	}
	if count.Load() != 2 {
		t.Fatalf("sender calls = %d, want 2", count.Load())
	}
}
