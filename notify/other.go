//go:build !darwin

package notify

import "context"

type noopSender struct{}

// NewDefaultSender returns a no-op Sender on non-macOS platforms.
func NewDefaultSender() Sender { return noopSender{} }

func (noopSender) Send(context.Context, Message) error { return nil }
