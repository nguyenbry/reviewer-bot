package notify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordingSender struct {
	mu   sync.Mutex
	msgs []Message
	ch   chan Message
}

func (r *recordingSender) Send(_ context.Context, msg Message) error {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.mu.Unlock()
	select {
	case r.ch <- msg:
	default:
	}
	return nil
}

func TestParseModeAndCycle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw  string
		want Mode
	}{
		{"", ModeOn},
		{"on", ModeOn},
		{"ON", ModeOn},
		{"silent", ModeSilent},
		{"quiet", ModeSilent},
		{"off", ModeOff},
		{"false", ModeOff},
	}
	for _, tc := range cases {
		got, err := ParseMode(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ParseMode(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}
	if _, err := ParseMode("loud"); !errors.Is(err, ErrUnknownMode) {
		t.Fatalf("ParseMode(loud) error = %v, want ErrUnknownMode", err)
	}
	if ModeOn.Next() != ModeSilent || ModeSilent.Next() != ModeOff || ModeOff.Next() != ModeOn {
		t.Fatalf("Mode.Next() cycle broken: %v -> %v -> %v -> %v", ModeOn, ModeOn.Next(), ModeSilent.Next(), ModeOff.Next())
	}
}

func TestDispatcherRespectsModesAndSanitizesMessages(t *testing.T) {
	t.Parallel()

	rec := &recordingSender{mu: sync.Mutex{}, msgs: nil, ch: make(chan Message, 4)}
	d := NewDispatcher(rec, ModeOn, nil)
	defer d.Close()

	d.Notify(Message{
		Title:    "reviewer-bot \x1b[31m·\x1b[0m Done",
		Subtitle: "PR #42\nwith\tnewlines",
		Body:     "  ✓ review.md   done  ",
		Sound:    "Glass",
	})
	select {
	case got := <-rec.ch:
		if got.Title != "reviewer-bot · Done" || got.Subtitle != "PR #42 with newlines" || got.Body != "✓ review.md done" || got.Sound != "Glass" {
			t.Fatalf("ModeOn delivered %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ModeOn notification")
	}

	d.SetMode(ModeSilent)
	d.Notify(Message{Title: "Quiet", Subtitle: "Sub", Body: "No sound", Sound: "Ping"})
	select {
	case got := <-rec.ch:
		if got.Sound != "" || got.Body != "No sound" {
			t.Fatalf("ModeSilent delivered %+v, want empty sound", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ModeSilent notification")
	}

	d.SetMode(ModeOff)
	d.Notify(Message{Title: "Muted", Subtitle: "", Body: "Should drop", Sound: "Basso"})
	select {
	case got := <-rec.ch:
		t.Fatalf("ModeOff unexpectedly delivered %+v", got)
	case <-time.After(60 * time.Millisecond):
	}
}

func TestMacOSSenderPassesFieldsSafelyViaArgv(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only sender test")
	}

	dir := t.TempDir()
	outPath := filepath.Join(dir, "args.txt")
	script := filepath.Join(dir, "fake-osascript")
	body := "#!/bin/sh\nfor arg in \"$@\"; do printf '%s\\n---ARG---\\n' \"$arg\"; done > " + outPath + "\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("write fake osascript: %v", err)
	}

	sender := MacOSSender{binary: script}
	msg := Message{
		Title:    `reviewer-bot "quoted" \ title`,
		Subtitle: "PR #77 · author",
		Body:     `Check "quotes" & $(whoami)`,
		Sound:    "Ping",
	}
	if err := sender.Send(t.Context(), msg); err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read captured args: %v", err)
	}
	parts := strings.Split(strings.TrimSuffix(string(raw), "\n---ARG---\n"), "\n---ARG---\n")
	// Expected argv: -e, <script>, --, Body, Title, Subtitle, Sound
	if len(parts) != 7 {
		t.Fatalf("captured %d args (%q), want 7", len(parts), parts)
	}
	gotTail := parts[2:]
	wantTail := []string{"--", msg.Body, msg.Title, msg.Subtitle, msg.Sound}
	if !slices.Equal(gotTail, wantTail) {
		t.Fatalf("argv tail = %q, want %q", gotTail, wantTail)
	}
}
