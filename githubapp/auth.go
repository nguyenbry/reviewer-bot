// Package githubapp mints and caches short-lived GitHub App installation access
// tokens using pure-stdlib RS256 JWT signing so reviewer-bot can poll, fetch,
// and post reviews under a dedicated bot identity instead of a personal account.
package githubapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	defaultBaseURL        = "https://api.github.com"
	defaultHTTPTimeout    = 15 * time.Second
	jwtIssuedAtSkew       = 60 * time.Second
	jwtLifetime           = 9 * time.Minute
	tokenRefreshSkew      = 5 * time.Minute
	fallbackTokenLifetime = 55 * time.Minute
	maxErrorBodyBytes     = 4096
)

var (
	// ErrEmptyAppID reports a missing GitHub App ID or Client ID.
	ErrEmptyAppID = errors.New("github app id is required")
	// ErrEmptyInstallationID reports a missing GitHub App installation ID.
	ErrEmptyInstallationID = errors.New("github app installation id is required")
	// ErrInvalidPrivateKey reports a missing or unparseable RSA PEM private key.
	ErrInvalidPrivateKey = errors.New("invalid github app rsa private key")
	// ErrInvalidBaseURL reports a malformed GitHub API base URL.
	ErrInvalidBaseURL = errors.New("invalid github api base url")
	// ErrTokenExchange reports a failure minting a GitHub App installation token.
	ErrTokenExchange = errors.New("github app token exchange failed")
	// ErrPreflight reports a startup repository access failure for the GitHub App.
	ErrPreflight = errors.New("github app preflight failed")
)

// Config configures a GitHub App installation token provider.
type Config struct {
	AppID          string
	InstallationID string
	PrivateKeyPEM  []byte
	BaseURL        string
	HTTPClient     *http.Client
	Now            func() time.Time
}

// Auth mints and caches GitHub App installation access tokens. It is safe for
// concurrent use by the poller, git mirror manager, and local HTTP proxy.
type Auth struct {
	appID          string
	installationID string
	key            *rsa.PrivateKey
	baseURL        string
	client         *http.Client
	now            func() time.Time

	mu        sync.Mutex
	cachedTok string
	expiresAt time.Time
}

// New validates cfg and builds an Auth ready to mint installation tokens.
func New(cfg Config) (*Auth, error) {
	appID := strings.TrimSpace(cfg.AppID)
	if appID == "" {
		return nil, ErrEmptyAppID
	}
	instID := strings.TrimSpace(cfg.InstallationID)
	if instID == "" {
		return nil, ErrEmptyInstallationID
	}
	key, err := parseRSAPrivateKey(cfg.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}

	rawBase := strings.TrimSpace(cfg.BaseURL)
	if rawBase == "" {
		rawBase = defaultBaseURL
	}
	parsedBase, err := url.Parse(strings.TrimRight(rawBase, "/"))
	if err != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		return nil, fmt.Errorf("%q: %w", rawBase, ErrInvalidBaseURL)
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Auth{
		appID:          appID,
		installationID: instID,
		key:            key,
		baseURL:        parsedBase.String(),
		client:         client,
		now:            nowFn,
		mu:             sync.Mutex{},
		cachedTok:      "",
		expiresAt:      time.Time{},
	}, nil
}

// Token returns a valid installation access token, transparently refreshing
// when the cached token is absent or within 5 minutes of expiry.
func (a *Auth) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now().UTC()
	if a.cachedTok != "" && now.Add(tokenRefreshSkew).Before(a.expiresAt) {
		return a.cachedTok, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	jwt, err := a.signJWT(now)
	if err != nil {
		return "", fmt.Errorf("sign github app jwt: %w", err)
	}

	endpoint := fmt.Sprintf(
		"%s/app/installations/%s/access_tokens",
		a.baseURL,
		url.PathEscape(a.installationID),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "reviewer-bot")

	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrTokenExchange, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d: %s", ErrTokenExchange, resp.StatusCode, readErrorSnippet(resp.Body))
	}

	var parsed struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", fmt.Errorf("%w: decode response: %w", ErrTokenExchange, err)
	}
	if strings.TrimSpace(parsed.Token) == "" {
		return "", fmt.Errorf("%w: empty token in response", ErrTokenExchange)
	}
	exp := parsed.ExpiresAt.UTC()
	if exp.IsZero() {
		exp = now.Add(fallbackTokenLifetime)
	}

	a.cachedTok = parsed.Token
	a.expiresAt = exp
	return a.cachedTok, nil
}

// Preflight verifies that the GitHub App can mint an installation token and
// read every configured repository before the daemon enters its polling loop.
func (a *Auth) Preflight(ctx context.Context, repos []trigger.Repo) error {
	tok, err := a.Token(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPreflight, err)
	}
	for _, repo := range repos {
		endpoint := fmt.Sprintf(
			"%s/repos/%s/%s",
			a.baseURL,
			url.PathEscape(repo.Owner()),
			url.PathEscape(repo.Name()),
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return fmt.Errorf("%w: build repo request %s: %w", ErrPreflight, repo.FullName(), err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "reviewer-bot")

		resp, err := a.client.Do(req)
		if err != nil {
			return fmt.Errorf("%w: repo %s: %w", ErrPreflight, repo.FullName(), err)
		}
		status := resp.StatusCode
		snippet := ""
		if status != http.StatusOK {
			snippet = readErrorSnippet(resp.Body)
		}
		_ = resp.Body.Close()
		if status != http.StatusOK {
			return fmt.Errorf("%w: repo %s returned status %d: %s", ErrPreflight, repo.FullName(), status, snippet)
		}
	}
	return nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

type jwtClaims struct {
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
	Iss string `json:"iss"`
}

func (a *Auth) signJWT(now time.Time) (string, error) {
	hdrBytes, err := json.Marshal(jwtHeader{Alg: "RS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	claimBytes, err := json.Marshal(jwtClaims{
		Iat: now.Add(-jwtIssuedAtSkew).Unix(),
		Exp: now.Add(jwtLifetime).Unix(),
		Iss: a.appID,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	// Support env-inlined PEMs that use literal "\n" escapes.
	normalized := strings.ReplaceAll(strings.TrimSpace(string(pemBytes)), `\n`, "\n")
	if normalized == "" {
		return nil, ErrInvalidPrivateKey
	}
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block found", ErrInvalidPrivateKey)
	}
	if pkcs1Key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return pkcs1Key, nil
	}
	pkcs8Any, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPrivateKey, err)
	}
	rsaKey, ok := pkcs8Any.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: key is not RSA", ErrInvalidPrivateKey)
	}
	return rsaKey, nil
}

func readErrorSnippet(r io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Message) != "" {
		return strings.TrimSpace(parsed.Message)
	}
	return strings.TrimSpace(string(raw))
}
