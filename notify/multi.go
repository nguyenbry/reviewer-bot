package notify

import (
	"context"
	"errors"
)

type multiSender struct {
	senders []Sender
}

// NewMultiSender fans out each notification to every non-nil sender, joining
// any delivery errors without short-circuiting the remaining senders.
func NewMultiSender(senders ...Sender) Sender {
	active := make([]Sender, 0, len(senders))
	for _, s := range senders {
		if s != nil {
			active = append(active, s)
		}
	}
	if len(active) == 1 {
		return active[0]
	}
	return multiSender{senders: active}
}

func (m multiSender) Send(ctx context.Context, msg Message) error {
	var errs []error
	for _, s := range m.senders {
		if err := s.Send(ctx, msg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
