// Package notify dispatches native desktop notifications asynchronously so
// background review completions, failures, and interactive bot questions alert
// the user even while no TUI is attached.
package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

const (
	queueCapacity   = 16
	sendTimeout     = 5 * time.Second
	maxTitleRunes   = 80
	maxSubRunes     = 100
	maxBodyRunes    = 200
	maxSoundRunes   = 40
	errMessageLimit = 120
)

// ErrUnknownMode reports an unrecognized NOTIFICATIONS configuration value.
var ErrUnknownMode = errors.New("unknown notifications mode")

// Mode controls whether desktop notifications and sounds are emitted.
type Mode int32

const (
	// ModeOn delivers banners with sound (subject to OS Focus / Do Not Disturb).
	ModeOn Mode = iota
	// ModeSilent delivers banners without sound.
	ModeSilent
	// ModeOff disables desktop notifications entirely.
	ModeOff
)

// ParseMode parses an env value ("", "on", "silent", "off") into a Mode.
// An empty string defaults to ModeOn.
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "on", "true", "1":
		return ModeOn, nil
	case "silent", "quiet":
		return ModeSilent, nil
	case "off", "false", "0", "none":
		return ModeOff, nil
	default:
		return ModeOn, fmt.Errorf("%w %q, pick one of on, silent, off", ErrUnknownMode, raw)
	}
}

// String returns the canonical lowercase name of m.
func (m Mode) String() string {
	switch m {
	case ModeOn:
		return "on"
	case ModeSilent:
		return "silent"
	case ModeOff:
		return "off"
	}
	return "on"
}

// Next cycles ModeOn -> ModeSilent -> ModeOff -> ModeOn.
func (m Mode) Next() Mode {
	switch m {
	case ModeOn:
		return ModeSilent
	case ModeSilent:
		return ModeOff
	case ModeOff:
		return ModeOn
	}
	return ModeOn
}

// Message is one desktop notification payload.
type Message struct {
	Title    string
	Subtitle string
	Body     string
	Sound    string
}

// Sender delivers a single desktop notification to the host OS.
type Sender interface {
	Send(ctx context.Context, msg Message) error
}

// Dispatcher serializes desktop notifications on a single background worker
// with a bounded queue so notification delivery can never block callers.
type Dispatcher struct {
	sender Sender
	mode   atomic.Int32
	ch     chan Message
	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
	onErr  func(error)
}

// NewDispatcher creates and starts a Dispatcher using sender and initial mode.
// When sender is nil, NewDefaultSender() is used.
func NewDispatcher(sender Sender, initial Mode, onErr func(error)) *Dispatcher {
	if sender == nil {
		sender = NewDefaultSender()
	}
	d := &Dispatcher{
		sender: sender,
		mode:   atomic.Int32{},
		ch:     make(chan Message, queueCapacity),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
		once:   sync.Once{},
		onErr:  onErr,
	}
	d.mode.Store(int32(initial))
	go d.run()
	return d
}

// Mode returns the current notification mode.
func (d *Dispatcher) Mode() Mode {
	if d == nil {
		return ModeOff
	}
	return Mode(d.mode.Load())
}

// SetMode updates the live notification mode safely from any goroutine.
func (d *Dispatcher) SetMode(m Mode) {
	if d == nil {
		return
	}
	d.mode.Store(int32(m))
}

// Notify queues msg for asynchronous delivery if notifications are enabled.
// It never blocks; if the queue is full or closed, msg is dropped cleanly.
func (d *Dispatcher) Notify(msg Message) {
	if d == nil {
		return
	}
	mode := d.Mode()
	if mode == ModeOff {
		return
	}
	cleaned := Message{
		Title:    cleanText(msg.Title, maxTitleRunes),
		Subtitle: cleanText(msg.Subtitle, maxSubRunes),
		Body:     cleanText(msg.Body, maxBodyRunes),
		Sound:    cleanText(msg.Sound, maxSoundRunes),
	}
	if mode == ModeSilent {
		cleaned.Sound = ""
	}
	if cleaned.Title == "" && cleaned.Body == "" {
		return
	}
	select {
	case <-d.stopCh:
		return
	default:
	}
	select {
	case d.ch <- cleaned:
	case <-d.stopCh:
	default:
	}
}

// Close stops the worker and waits for any in-flight notification to finish.
func (d *Dispatcher) Close() {
	if d == nil {
		return
	}
	d.once.Do(func() {
		close(d.stopCh)
	})
	<-d.doneCh
}

func (d *Dispatcher) run() {
	defer close(d.doneCh)
	for {
		select {
		case <-d.stopCh:
			return
		case msg := <-d.ch:
			ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
			err := d.sender.Send(ctx, msg)
			cancel()
			if err != nil && d.onErr != nil {
				d.onErr(err)
			}
		}
	}
}

// TrimError shortens an error string onto one clean line for notification text.
func TrimError(s string) string {
	return cleanText(s, errMessageLimit)
}

func cleanText(s string, limit int) string {
	stripped := ansi.Strip(s)
	var b strings.Builder
	b.Grow(min(len(stripped), limit))
	runes := 0
	prevSpace := true
	for _, r := range stripped {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				runes++
				prevSpace = true
			}
		} else {
			b.WriteRune(r)
			runes++
			prevSpace = false
		}
		if runes >= limit {
			break
		}
	}
	return strings.TrimSpace(b.String())
}
