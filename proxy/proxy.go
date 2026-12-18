// Package proxy hosts a loopback-only credential-injecting HTTP mirror API for
// GitHub, Linear, and Slack. Review agents authenticate with a short-lived
// per-run bearer token (REVIEW_BOT_PROXY_TOKEN) and never see real upstream
// credentials, while Go enforces per-PR write boundaries, read-only GraphQL,
// Slack method allowlists, DM filtering, and SSRF protection.
package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	defaultGitHubBaseURL      = "https://api.github.com"
	defaultLinearBaseURL      = "https://api.linear.app"
	defaultSlackBaseURL       = "https://slack.com/api"
	defaultSlackFileHost      = "files.slack.com"
	defaultUpstreamTimeout    = 30 * time.Second
	serverReadHeaderTimeout   = 10 * time.Second
	serverShutdownTimeout     = 5 * time.Second
	runIDBytes                = 8
	runSecretBytes            = 24
	maxRequestBodyBytes       = 2 * 1024 * 1024
	maxUpstreamResponseBytes  = 8 * 1024 * 1024
	maxSlackFileResponseBytes = 4 * 1024 * 1024
	linearTokenRefreshSkew    = 5 * time.Minute
	defaultLinearTokenTTL     = 55 * time.Minute
)

var (
	// ErrInvalidConfig reports a malformed upstream base URL in proxy Config.
	ErrInvalidConfig = errors.New("invalid proxy configuration")
	// ErrLinearOAuth reports a failure minting a Linear OAuth client_credentials token.
	ErrLinearOAuth = errors.New("linear oauth token exchange failed")
)

var allowedSlackMethods = map[string]struct{}{
	"auth.test":                {},
	"search.messages":          {},
	"search.files":             {},
	"search.all":               {},
	"conversations.list":       {},
	"conversations.info":       {},
	"conversations.history":    {},
	"conversations.replies":    {},
	"conversations.members":    {},
	"files.list":               {},
	"files.info":               {},
	"canvases.sections.lookup": {},
	"pins.list":                {},
	"reactions.get":            {},
	"users.list":               {},
	"users.info":               {},
	"users.lookupByEmail":      {},
}

// Config configures the local mirror API proxy server.
type Config struct {
	GitHubTokenProvider     func(context.Context) (string, error)
	GitHubBaseURL           string
	LinearAPIKey            string
	LinearClientID          string
	LinearClientSecret      string
	LinearBaseURL           string
	SlackUserToken          string
	SlackBotToken           string
	SlackAllowDMs           bool
	SlackBaseURL            string
	SlackFileHost           string
	AllowInsecureFileScheme bool
	HTTPClient              *http.Client
}

type runGrant struct {
	secret []byte
	pr     trigger.PullRequest
}

// Server serves the loopback-only mirror API on 127.0.0.1:<ephemeral-port>.
type Server struct {
	githubTokenProvider func(context.Context) (string, error)
	githubBase          *url.URL
	linearAPIKey        string
	linearClientID      string
	linearClientSecret  string
	linearBase          *url.URL
	slackUserToken      string
	slackBotToken       string
	slackAllowDMs       bool
	slackBase           *url.URL
	slackFileHost       string
	allowInsecureFile   bool
	client              *http.Client

	ln      net.Listener
	httpSrv *http.Server

	grantsMu sync.RWMutex
	grants   map[string]runGrant

	linearMu      sync.Mutex
	linearTok     string
	linearExpires time.Time

	dmCacheMu sync.RWMutex
	dmCache   map[string]bool
}

// Start validates cfg, binds a loopback-only HTTP listener on 127.0.0.1:0,
// and begins serving mirror API requests immediately.
func Start(cfg Config) (*Server, error) {
	ghBase, err := parseBaseURL(cfg.GitHubBaseURL, defaultGitHubBaseURL)
	if err != nil {
		return nil, fmt.Errorf("github base url: %w", err)
	}
	linBase, err := parseBaseURL(cfg.LinearBaseURL, defaultLinearBaseURL)
	if err != nil {
		return nil, fmt.Errorf("linear base url: %w", err)
	}
	slkBase, err := parseBaseURL(cfg.SlackBaseURL, defaultSlackBaseURL)
	if err != nil {
		return nil, fmt.Errorf("slack base url: %w", err)
	}

	slackFileHost := strings.TrimSpace(cfg.SlackFileHost)
	if slackFileHost == "" {
		slackFileHost = defaultSlackFileHost
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: defaultUpstreamTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen proxy on loopback: %w", err)
	}

	s := &Server{
		githubTokenProvider: cfg.GitHubTokenProvider,
		githubBase:          ghBase,
		linearAPIKey:        strings.TrimSpace(cfg.LinearAPIKey),
		linearClientID:      strings.TrimSpace(cfg.LinearClientID),
		linearClientSecret:  strings.TrimSpace(cfg.LinearClientSecret),
		linearBase:          linBase,
		slackUserToken:      strings.TrimSpace(cfg.SlackUserToken),
		slackBotToken:       strings.TrimSpace(cfg.SlackBotToken),
		slackAllowDMs:       cfg.SlackAllowDMs,
		slackBase:           slkBase,
		slackFileHost:       slackFileHost,
		allowInsecureFile:   cfg.AllowInsecureFileScheme,
		client:              client,
		ln:                  ln,
		httpSrv:             nil,
		grantsMu:            sync.RWMutex{},
		grants:              make(map[string]runGrant),
		linearMu:            sync.Mutex{},
		linearTok:           "",
		linearExpires:       time.Time{},
		dmCacheMu:           sync.RWMutex{},
		dmCache:             make(map[string]bool),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.serveHTTP)

	s.httpSrv = &http.Server{
		Addr:                         ln.Addr().String(),
		Handler:                      mux,
		DisableGeneralOptionsHandler: false,
		TLSConfig:                    nil,
		ReadTimeout:                  0,
		ReadHeaderTimeout:            serverReadHeaderTimeout,
		WriteTimeout:                 0,
		IdleTimeout:                  0,
		MaxHeaderBytes:               0,
		TLSNextProto:                 nil,
		ConnState:                    nil,
		ErrorLog:                     nil,
		BaseContext:                  nil,
		ConnContext:                  nil,
		HTTP2:                        nil,
		Protocols:                    nil,
		MaxHeaderValueCount:          0,
		DisableClientPriority:        false,
	}

	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// BaseURL returns the loopback base URL (e.g. "http://127.0.0.1:51234").
func (s *Server) BaseURL() string {
	return "http://" + s.ln.Addr().String()
}

// Close gracefully stops the proxy server and revokes all active run tokens.
func (s *Server) Close() {
	s.grantsMu.Lock()
	clear(s.grants)
	s.grantsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
	defer cancel()
	_ = s.httpSrv.Shutdown(ctx)
}

// IssueRunToken mints an ephemeral bearer token scoped exclusively to pr and
// returns a revoke function that invalidates the token immediately.
func (s *Server) IssueRunToken(pr trigger.PullRequest) (string, func()) {
	idBuf := make([]byte, runIDBytes)
	secBuf := make([]byte, runSecretBytes)
	_, _ = rand.Read(idBuf)
	_, _ = rand.Read(secBuf)

	id := hex.EncodeToString(idBuf)
	sec := hex.EncodeToString(secBuf)
	full := id + "." + sec

	s.grantsMu.Lock()
	s.grants[id] = runGrant{
		secret: []byte(sec),
		pr:     pr,
	}
	s.grantsMu.Unlock()

	var once sync.Once
	revoke := func() {
		once.Do(func() {
			s.grantsMu.Lock()
			delete(s.grants, id)
			s.grantsMu.Unlock()
		})
	}
	return full, revoke
}

func (s *Server) authenticate(r *http.Request) (runGrant, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !ok || raw == "" {
		return runGrant{}, false
	}
	id, sec, ok := strings.Cut(raw, ".")
	if !ok || id == "" || sec == "" {
		return runGrant{}, false
	}
	s.grantsMu.RLock()
	grant, exists := s.grants[id]
	s.grantsMu.RUnlock()
	if !exists {
		return runGrant{}, false
	}
	if subtle.ConstantTimeCompare([]byte(sec), grant.secret) != 1 {
		return runGrant{}, false
	}
	return grant, true
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := s.authenticate(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid proxy run token")
		return
	}

	switch {
	case r.URL.Path == "/capabilities":
		s.handleCapabilities(w, r, grant)
	case strings.HasPrefix(r.URL.Path, "/github/"):
		s.handleGitHub(w, r, grant)
	case r.URL.Path == "/linear/graphql":
		s.handleLinear(w, r)
	case strings.HasPrefix(r.URL.Path, "/slack/"):
		s.handleSlack(w, r)
	case r.URL.Path == "/slack-file":
		s.handleSlackFile(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "unknown proxy endpoint")
	}
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request, grant runGrant) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	payload := map[string]any{
		"repo":          grant.pr.Repo().FullName(),
		"pr":            grant.pr.Number(),
		"github":        s.githubTokenProvider != nil,
		"linear":        s.hasLinear(),
		"slack":         s.hasSlack(),
		"slack_search":  s.slackUserToken != "",
		"slack_dms":     s.slackAllowDMs,
		"slack_methods": sortedSlackMethods(),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleGitHub(w http.ResponseWriter, r *http.Request, grant runGrant) {
	if s.githubTokenProvider == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "github integration is not configured")
		return
	}

	rawEscaped := r.URL.EscapedPath()
	if containsPathTraversal(rawEscaped) {
		writeJSONError(w, http.StatusForbidden, "path traversal is forbidden")
		return
	}
	upstreamPath := strings.TrimPrefix(r.URL.Path, "/github")
	if !strings.HasPrefix(upstreamPath, "/") || path.Clean(upstreamPath) != strings.TrimRight(upstreamPath, "/") {
		writeJSONError(w, http.StatusForbidden, "malformed github path")
		return
	}

	var bodyBytes []byte
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !isAllowedGitHubReadPath(upstreamPath, grant.pr.Repo()) {
			writeJSONError(w, http.StatusForbidden, "github read path is outside the active repository scope")
			return
		}
	case http.MethodPost:
		if !isAllowedGitHubWritePath(upstreamPath, grant.pr) {
			writeJSONError(w, http.StatusForbidden, "github write is only allowed to post reviews or comments on the active pull request")
			return
		}
		var err error
		bodyBytes, err = readBoundedBody(r.Body, maxRequestBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		if isGitHubReviewPath(upstreamPath, grant.pr) && isForbiddenReviewEvent(bodyBytes) {
			writeJSONError(w, http.StatusForbidden, "proxy blocks APPROVE review events; use COMMENT or REQUEST_CHANGES")
			return
		}
	default:
		writeJSONError(w, http.StatusForbidden, "github HTTP method is forbidden by proxy policy")
		return
	}

	tok, err := s.githubTokenProvider(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("mint github token: %v", err))
		return
	}

	target := s.githubBase.String() + upstreamPath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}

	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to build upstream github request")
		return
	}
	accept := strings.TrimSpace(r.Header.Get("Accept"))
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	upReq.Header.Set("Accept", accept)
	upReq.Header.Set("Authorization", "Bearer "+tok)
	upReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	upReq.Header.Set("User-Agent", "reviewer-bot")
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		upReq.Header.Set("Content-Type", ct)
	}
	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" {
		upReq.Header.Set("If-None-Match", inm)
	}

	s.forwardResponse(w, upReq, maxUpstreamResponseBytes)
}

func (s *Server) handleLinear(w http.ResponseWriter, r *http.Request) {
	if !s.hasLinear() {
		writeJSONError(w, http.StatusServiceUnavailable, "linear integration is not configured")
		return
	}
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "linear graphql requires POST")
		return
	}

	bodyBytes, err := readBoundedBody(r.Body, maxRequestBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	var payload struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "request body must be valid JSON with a query field")
		return
	}
	if err := ValidateReadOnlyGraphQL(payload.Query); err != nil {
		status := http.StatusForbidden
		if errors.Is(err, ErrInvalidGraphQL) || errors.Is(err, ErrNoQueryOperation) {
			status = http.StatusBadRequest
		}
		writeJSONError(w, status, err.Error())
		return
	}

	authHeader, err := s.linearAuthHeader(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("obtain linear token: %v", err))
		return
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.linearBase.String()+"/graphql", bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to build upstream linear request")
		return
	}
	upReq.Header.Set("Authorization", authHeader)
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("User-Agent", "reviewer-bot")

	s.forwardResponse(w, upReq, maxUpstreamResponseBytes)
}

func (s *Server) handleSlack(w http.ResponseWriter, r *http.Request) {
	if !s.hasSlack() {
		writeJSONError(w, http.StatusServiceUnavailable, "slack integration is not configured")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "slack proxy only supports GET and POST")
		return
	}

	method := strings.TrimPrefix(r.URL.Path, "/slack/")
	if _, ok := allowedSlackMethods[method]; !ok {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("slack method %q is not in the read-only allowlist", method))
		return
	}

	tok := s.slackUserToken
	if strings.HasPrefix(method, "search.") {
		if tok == "" {
			writeJSONError(w, http.StatusServiceUnavailable, "SLACK_USER_TOKEN is required for Slack search methods")
			return
		}
	} else if tok == "" {
		tok = s.slackBotToken
	}

	bodyBytes, err := readBoundedBody(r.Body, maxRequestBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	query := r.URL.Query()
	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))

	if !s.slackAllowDMs {
		var dmErr string
		query, bodyBytes, dmErr = s.enforceSlackDMRequestPolicy(r.Context(), method, tok, query, contentType, bodyBytes)
		if dmErr != "" {
			writeJSONError(w, http.StatusForbidden, dmErr)
			return
		}
	}

	target := s.slackBase.String() + "/" + method
	if encoded := query.Encode(); encoded != "" {
		target += "?" + encoded
	}

	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to build upstream slack request")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+tok)
	upReq.Header.Set("User-Agent", "reviewer-bot")
	if contentType != "" {
		upReq.Header.Set("Content-Type", contentType)
	}

	resp, err := s.client.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream slack request failed: %v", err))
		return
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponseBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "failed to read upstream slack response")
		return
	}

	if !s.slackAllowDMs && resp.StatusCode == http.StatusOK {
		filtered, blocked := filterSlackDMResponse(method, respBody)
		if blocked {
			writeJSONError(w, http.StatusForbidden, "direct messages are disabled by proxy policy")
			return
		}
		respBody = filtered
	}

	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

func (s *Server) handleSlackFile(w http.ResponseWriter, r *http.Request) {
	if !s.hasSlack() {
		writeJSONError(w, http.StatusServiceUnavailable, "slack integration is not configured")
		return
	}
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "slack-file requires GET")
		return
	}
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || parsed.Host == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid slack file url")
		return
	}
	if parsed.Scheme != "https" && (!s.allowInsecureFile || parsed.Scheme != "http") {
		writeJSONError(w, http.StatusForbidden, "slack file url must use https")
		return
	}
	if !strings.EqualFold(parsed.Hostname(), s.slackFileHost) {
		writeJSONError(w, http.StatusForbidden, "slack file url host is not allowed")
		return
	}

	tok := s.slackUserToken
	if tok == "" {
		tok = s.slackBotToken
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, parsed.String(), nil)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to build slack file request")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+tok)
	upReq.Header.Set("User-Agent", "reviewer-bot")

	s.forwardResponse(w, upReq, maxSlackFileResponseBytes)
}

func (s *Server) enforceSlackDMRequestPolicy(
	ctx context.Context,
	method, token string,
	query url.Values,
	contentType string,
	body []byte,
) (url.Values, []byte, string) {
	if method == "conversations.list" {
		query, body = stripDMConversationTypes(query, contentType, body)
		return query, body, ""
	}

	channelID := extractSlackParam("channel", query, contentType, body)
	if channelID == "" {
		return query, body, ""
	}
	if strings.HasPrefix(channelID, "D") {
		return query, body, "direct messages (D* channels) are disabled by proxy policy"
	}
	// Slack uses G* IDs for both private channels and multi-party DMs (mpim).
	// Verify via cached conversations.info before reading history/replies/members.
	if strings.HasPrefix(channelID, "G") && method != "conversations.info" {
		if s.isSlackDMChannel(ctx, token, channelID) {
			return query, body, "group direct messages (mpim) are disabled by proxy policy"
		}
	}
	return query, body, ""
}

func (s *Server) isSlackDMChannel(ctx context.Context, token, channelID string) bool {
	s.dmCacheMu.RLock()
	cached, found := s.dmCache[channelID]
	s.dmCacheMu.RUnlock()
	if found {
		return cached
	}

	endpoint := s.slackBase.String() + "/conversations.info?channel=" + url.QueryEscape(channelID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return true
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "reviewer-bot")

	resp, err := s.client.Do(req)
	if err != nil {
		return true
	}
	defer func() { _ = resp.Body.Close() }()

	var parsed struct {
		OK      bool `json:"ok"`
		Channel struct {
			IsIM   bool `json:"is_im"`
			IsMPIM bool `json:"is_mpim"`
		} `json:"channel"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxUpstreamResponseBytes)).Decode(&parsed); err != nil || !parsed.OK {
		return true
	}
	isDM := parsed.Channel.IsIM || parsed.Channel.IsMPIM
	s.dmCacheMu.Lock()
	s.dmCache[channelID] = isDM
	s.dmCacheMu.Unlock()
	return isDM
}

func stripDMConversationTypes(query url.Values, contentType string, body []byte) (url.Values, []byte) {
	sanitize := func(raw string) string {
		if strings.TrimSpace(raw) == "" {
			return "public_channel,private_channel"
		}
		var kept []string
		for part := range strings.SplitSeq(raw, ",") {
			p := strings.TrimSpace(part)
			if p == "public_channel" || p == "private_channel" {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			return "public_channel,private_channel"
		}
		return strings.Join(kept, ",")
	}

	if query.Has("types") {
		query.Set("types", sanitize(query.Get("types")))
	}

	lowerCT := strings.ToLower(contentType)
	switch {
	case strings.Contains(lowerCT, "application/json") && len(body) > 0:
		var obj map[string]any
		if json.Unmarshal(body, &obj) == nil {
			raw, _ := obj["types"].(string)
			obj["types"] = sanitize(raw)
			if updated, err := json.Marshal(obj); err == nil {
				body = updated
			}
		}
	case strings.Contains(lowerCT, "application/x-www-form-urlencoded") && len(body) > 0:
		if vals, err := url.ParseQuery(string(body)); err == nil {
			vals.Set("types", sanitize(vals.Get("types")))
			body = []byte(vals.Encode())
		}
	default:
		if !query.Has("types") {
			query.Set("types", "public_channel,private_channel")
		}
	}
	return query, body
}

func extractSlackParam(name string, query url.Values, contentType string, body []byte) string {
	if v := strings.TrimSpace(query.Get(name)); v != "" {
		return v
	}
	lowerCT := strings.ToLower(contentType)
	switch {
	case strings.Contains(lowerCT, "application/json") && len(body) > 0:
		var obj map[string]any
		if json.Unmarshal(body, &obj) == nil {
			if s, ok := obj[name].(string); ok {
				return strings.TrimSpace(s)
			}
		}
	case strings.Contains(lowerCT, "application/x-www-form-urlencoded") && len(body) > 0:
		if vals, err := url.ParseQuery(string(body)); err == nil {
			return strings.TrimSpace(vals.Get(name))
		}
	}
	return ""
}

func filterSlackDMResponse(method string, raw []byte) ([]byte, bool) {
	switch method {
	case "conversations.info":
		var doc struct {
			OK      bool `json:"ok"`
			Channel struct {
				ID     string `json:"id"`
				IsIM   bool   `json:"is_im"`
				IsMPIM bool   `json:"is_mpim"`
			} `json:"channel"`
		}
		if json.Unmarshal(raw, &doc) == nil && doc.OK {
			if doc.Channel.IsIM || doc.Channel.IsMPIM || strings.HasPrefix(doc.Channel.ID, "D") {
				return nil, true
			}
		}
		return raw, false

	case "conversations.list":
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			return raw, false
		}
		channels, ok := doc["channels"].([]any)
		if !ok {
			return raw, false
		}
		filtered := make([]any, 0, len(channels))
		for _, item := range channels {
			ch, isMap := item.(map[string]any)
			if !isMap || isDMChannelMap(ch) {
				continue
			}
			filtered = append(filtered, ch)
		}
		doc["channels"] = filtered
		if out, err := json.Marshal(doc); err == nil {
			return out, false
		}
		return raw, false

	case "search.messages", "search.files", "search.all":
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			return raw, false
		}
		changed := false
		if filterSearchMessagesBucket(doc) {
			changed = true
		}
		if filterSearchFilesBucket(doc) {
			changed = true
		}
		if !changed {
			return raw, false
		}
		if out, err := json.Marshal(doc); err == nil {
			return out, false
		}
		return raw, false

	default:
		return raw, false
	}
}

func filterSearchMessagesBucket(doc map[string]any) bool {
	bucket, ok := doc["messages"].(map[string]any)
	if !ok {
		return false
	}
	matches, ok := bucket["matches"].([]any)
	if !ok {
		return false
	}
	kept := make([]any, 0, len(matches))
	for _, item := range matches {
		m, isMap := item.(map[string]any)
		if !isMap {
			kept = append(kept, item)
			continue
		}
		if ch, ok := m["channel"].(map[string]any); ok && isDMChannelMap(ch) {
			continue
		}
		kept = append(kept, m)
	}
	bucket["matches"] = kept
	return true
}

func filterSearchFilesBucket(doc map[string]any) bool {
	bucket, ok := doc["files"].(map[string]any)
	if !ok {
		return false
	}
	matches, ok := bucket["matches"].([]any)
	if !ok {
		return false
	}
	kept := make([]any, 0, len(matches))
	for _, item := range matches {
		m, isMap := item.(map[string]any)
		if !isMap {
			kept = append(kept, item)
			continue
		}
		channels, _ := m["channels"].([]any)
		groups, _ := m["groups"].([]any)
		ims, _ := m["ims"].([]any)
		if len(channels) == 0 && len(groups) == 0 && len(ims) > 0 {
			continue
		}
		delete(m, "ims")
		kept = append(kept, m)
	}
	bucket["matches"] = kept
	return true
}

func isDMChannelMap(ch map[string]any) bool {
	if isIM, _ := ch["is_im"].(bool); isIM {
		return true
	}
	if isMPIM, _ := ch["is_mpim"].(bool); isMPIM {
		return true
	}
	if id, _ := ch["id"].(string); strings.HasPrefix(id, "D") {
		return true
	}
	return false
}

func (s *Server) linearAuthHeader(ctx context.Context) (string, error) {
	if s.linearAPIKey != "" {
		return s.linearAPIKey, nil
	}
	s.linearMu.Lock()
	defer s.linearMu.Unlock()

	now := time.Now().UTC()
	if s.linearTok != "" && now.Add(linearTokenRefreshSkew).Before(s.linearExpires) {
		return "Bearer " + s.linearTok, nil
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {s.linearClientID},
		"client_secret": {s.linearClientSecret},
		"scope":         {"read"},
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		s.linearBase.String()+"/oauth/token",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "reviewer-bot")

	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrLinearOAuth, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRequestBodyBytes))
		return "", fmt.Errorf("%w: status %d: %s", ErrLinearOAuth, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", fmt.Errorf("%w: invalid token payload", ErrLinearOAuth)
	}
	ttl := defaultLinearTokenTTL
	if parsed.ExpiresIn > 0 {
		ttl = time.Duration(parsed.ExpiresIn) * time.Second
	}
	s.linearTok = parsed.AccessToken
	s.linearExpires = now.Add(ttl)
	return "Bearer " + s.linearTok, nil
}

func (s *Server) forwardResponse(w http.ResponseWriter, upReq *http.Request, maxBytes int64) {
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream request failed: %v", err))
		return
	}
	defer func() { _ = resp.Body.Close() }()

	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, maxBytes))
}

func (s *Server) hasLinear() bool {
	return s.linearAPIKey != "" || (s.linearClientID != "" && s.linearClientSecret != "")
}

func (s *Server) hasSlack() bool {
	return s.slackUserToken != "" || s.slackBotToken != ""
}

func isAllowedGitHubReadPath(upstreamPath string, repo trigger.Repo) bool {
	prefix := strings.ToLower("/repos/" + repo.Owner() + "/" + repo.Name())
	lower := strings.ToLower(upstreamPath)
	return lower == prefix || strings.HasPrefix(lower, prefix+"/")
}

func isAllowedGitHubWritePath(upstreamPath string, pr trigger.PullRequest) bool {
	if isGitHubReviewPath(upstreamPath, pr) {
		return true
	}
	repoPrefix := strings.ToLower("/repos/" + pr.Repo().Owner() + "/" + pr.Repo().Name())
	lower := strings.ToLower(upstreamPath)
	num := strconv.Itoa(pr.Number())

	// Allow top-level issue comments on this exact PR.
	if lower == repoPrefix+"/issues/"+num+"/comments" {
		return true
	}
	// Allow replying to an inline review comment thread on this exact PR.
	replyPrefix := repoPrefix + "/pulls/" + num + "/comments/"
	if rest, ok := strings.CutPrefix(lower, replyPrefix); ok {
		commentID, hasReplies := strings.CutSuffix(rest, "/replies")
		if hasReplies && isAllDigits(commentID) {
			return true
		}
	}
	return false
}

func isGitHubReviewPath(upstreamPath string, pr trigger.PullRequest) bool {
	want := strings.ToLower(fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", pr.Repo().Owner(), pr.Repo().Name(), pr.Number()))
	return strings.ToLower(upstreamPath) == want
}

func isForbiddenReviewEvent(body []byte) bool {
	var parsed struct {
		Event string `json:"event"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(parsed.Event), "APPROVE")
}

func containsPathTraversal(escapedPath string) bool {
	lower := strings.ToLower(escapedPath)
	return strings.Contains(lower, "..") ||
		strings.Contains(lower, "%2e") ||
		strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "\\") ||
		strings.Contains(lower, "%5c")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseBaseURL(raw, fallback string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = fallback
	}
	parsed, err := url.Parse(strings.TrimRight(trimmed, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("%q: %w", trimmed, ErrInvalidConfig)
	}
	return parsed, nil
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrInvalidConfig
	}
	return data, nil
}

func copyResponseHeaders(dst, src http.Header) {
	for _, key := range []string{"Content-Type", "ETag", "Link", "X-RateLimit-Remaining", "X-RateLimit-Reset", "Retry-After"} {
		if v := src.Get(key); v != "" {
			dst.Set(key, v)
		}
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func sortedSlackMethods() []string {
	return []string{
		"auth.test",
		"canvases.sections.lookup",
		"conversations.history",
		"conversations.info",
		"conversations.list",
		"conversations.members",
		"conversations.replies",
		"files.info",
		"files.list",
		"pins.list",
		"reactions.get",
		"search.all",
		"search.files",
		"search.messages",
		"users.info",
		"users.list",
		"users.lookupByEmail",
	}
}
