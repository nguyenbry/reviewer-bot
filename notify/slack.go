package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultSlackAPIBase = "https://slack.com/api"
	slackHTTPTimeout    = 5 * time.Second
	maxSlackErrBytes    = 2048
)

var (
	// ErrSlackConfig reports missing Slack bot token or destination channel.
	ErrSlackConfig = errors.New("slack bot token and channel are required")
	// ErrSlackAPI reports an unsuccessful Slack chat.postMessage response.
	ErrSlackAPI = errors.New("slack notification failed")
)

// SlackSender posts review notifications to a Slack channel using a Slack Bot
// Token (xoxb-...) and chat.postMessage.
type SlackSender struct {
	token   string
	channel string
	baseURL string
	client  *http.Client
}

// NewSlackSender constructs a SlackSender targeting Slack's production Web API.
func NewSlackSender(token, channel string, client *http.Client) (*SlackSender, error) {
	return newSlackSenderWithBaseURL(token, channel, defaultSlackAPIBase, client)
}

func newSlackSenderWithBaseURL(token, channel, baseURL string, client *http.Client) (*SlackSender, error) {
	tok := strings.TrimSpace(token)
	ch := strings.TrimSpace(channel)
	if tok == "" || ch == "" {
		return nil, ErrSlackConfig
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultSlackAPIBase
	}
	if client == nil {
		client = &http.Client{Timeout: slackHTTPTimeout}
	}
	return &SlackSender{
		token:   tok,
		channel: ch,
		baseURL: base,
		client:  client,
	}, nil
}

// Send posts msg to the configured Slack channel.
func (s *SlackSender) Send(ctx context.Context, msg Message) error {
	text := formatSlackMessage(msg)
	if text == "" {
		return nil
	}
	payload, err := json.Marshal(struct {
		Channel     string `json:"channel"`
		Text        string `json:"text"`
		UnfurlLinks bool   `json:"unfurl_links"`
		UnfurlMedia bool   `json:"unfurl_media"`
	}{
		Channel:     s.channel,
		Text:        text,
		UnfurlLinks: false,
		UnfurlMedia: false,
	})
	if err != nil {
		return fmt.Errorf("marshal slack payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/chat.postMessage", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build slack request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "reviewer-bot")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSlackAPI, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxSlackErrBytes))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: status %d: %s", ErrSlackAPI, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("%w: decode response: %w", ErrSlackAPI, err)
	}
	if !parsed.OK {
		if parsed.Error != "" {
			return fmt.Errorf("%w: %s", ErrSlackAPI, parsed.Error)
		}
		return ErrSlackAPI
	}
	return nil
}

func formatSlackMessage(msg Message) string {
	var header string
	switch {
	case msg.Title != "" && msg.Subtitle != "":
		header = "*" + msg.Title + "* — " + msg.Subtitle
	case msg.Title != "":
		header = "*" + msg.Title + "*"
	case msg.Subtitle != "":
		header = msg.Subtitle
	}
	switch {
	case header != "" && msg.Body != "":
		return header + "\n" + msg.Body
	case header != "":
		return header
	default:
		return msg.Body
	}
}
