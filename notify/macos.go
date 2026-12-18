//go:build darwin

package notify

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// displayNotificationScript passes all fields as AppleScript argv parameters
// rather than interpolated string literals so untrusted PR titles, quotes, or
// backslashes can never execute AppleScript syntax.
const displayNotificationScript = `on run argv
	set nBody to item 1 of argv
	set nTitle to item 2 of argv
	set nSub to item 3 of argv
	set nSound to item 4 of argv
	if nSub is not "" and nSound is not "" then
		display notification nBody with title nTitle subtitle nSub sound name nSound
	else if nSub is not "" then
		display notification nBody with title nTitle subtitle nSub
	else if nSound is not "" then
		display notification nBody with title nTitle sound name nSound
	else
		display notification nBody with title nTitle
	end if
end run`

// MacOSSender posts native macOS Notification Center alerts via osascript.
type MacOSSender struct {
	binary string
}

// NewDefaultSender returns a MacOSSender using /usr/bin/osascript on PATH.
func NewDefaultSender() Sender {
	return MacOSSender{binary: "osascript"}
}

// Send dispatches msg through osascript, respecting macOS Focus / Do Not Disturb.
func (s MacOSSender) Send(ctx context.Context, msg Message) error {
	bin := s.binary
	if bin == "" {
		bin = "osascript"
	}
	cmd := exec.CommandContext(ctx, bin,
		"-e", displayNotificationScript,
		"--",
		msg.Body,
		msg.Title,
		msg.Subtitle,
		msg.Sound,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return fmt.Errorf("osascript notification: %w: %s", err, detail)
		}
		return fmt.Errorf("osascript notification: %w", err)
	}
	return nil
}
