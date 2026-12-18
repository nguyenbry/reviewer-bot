package githubapp

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

func generateTestKeyPair(t *testing.T, pkcs8 bool) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	if pkcs8 {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
		}
		return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Headers: nil, Bytes: der})
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Headers: nil, Bytes: der})
}

func verifyJWT(t *testing.T, rawToken string, pub *rsa.PublicKey, wantIss string) {
	t.Helper()
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt parts = %d, want 3", len(parts))
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode jwt header: %v", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
		t.Fatalf("unmarshal jwt header: %v", err)
	}
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" {
		t.Fatalf("jwt header = %+v, want RS256/JWT", hdr)
	}

	claimRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode jwt claims: %v", err)
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimRaw, &claims); err != nil {
		t.Fatalf("unmarshal jwt claims: %v", err)
	}
	if claims.Iss != wantIss {
		t.Fatalf("jwt iss = %q, want %q", claims.Iss, wantIss)
	}
	if claims.Exp <= claims.Iat {
		t.Fatalf("jwt exp (%d) <= iat (%d)", claims.Exp, claims.Iat)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode jwt signature: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("jwt rsa verification failed: %v", err)
	}
}

func TestAuthMintsCachesAndRefreshesInstallationToken(t *testing.T) {
	t.Parallel()

	key, pemBytes := generateTestKeyPair(t, false)

	var mu sync.Mutex
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/98765/access_tokens" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		authHeader := r.Header.Get("Authorization")
		jwtStr, ok := strings.CutPrefix(authHeader, "Bearer ")
		if !ok {
			t.Errorf("missing Bearer prefix: %q", authHeader)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		verifyJWT(t, jwtStr, &key.PublicKey, "123456")

		n := calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_tok_" + string('0'+n),
			"expires_at": getNow().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	t.Cleanup(srv.Close)

	auth, err := New(Config{
		AppID:          "123456",
		InstallationID: "98765",
		PrivateKeyPEM:  pemBytes,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		Now:            getNow,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tok1, err := auth.Token(t.Context())
	if err != nil || tok1 != "ghs_tok_1" {
		t.Fatalf("Token(1) = (%q, %v), want (ghs_tok_1, nil)", tok1, err)
	}

	// Still well before the 5-minute refresh skew -> returns cached token.
	advance(50 * time.Minute)
	tok2, err := auth.Token(t.Context())
	if err != nil || tok2 != "ghs_tok_1" {
		t.Fatalf("Token(cached) = (%q, %v), want cached ghs_tok_1", tok2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", calls.Load())
	}

	// Inside the 5-minute refresh skew -> mints a fresh token.
	advance(6 * time.Minute)
	tok3, err := auth.Token(t.Context())
	if err != nil || tok3 != "ghs_tok_2" {
		t.Fatalf("Token(refreshed) = (%q, %v), want (ghs_tok_2, nil)", tok3, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("token endpoint calls = %d, want 2", calls.Load())
	}
}

func TestAuthSupportsPKCS8AndEscapedNewlines(t *testing.T) {
	t.Parallel()

	_, pemBytes := generateTestKeyPair(t, true)
	escaped := strings.ReplaceAll(string(pemBytes), "\n", `\n`)

	auth, err := New(Config{
		AppID:          "Iv23liExample",
		InstallationID: "42",
		PrivateKeyPEM:  []byte(escaped),
		BaseURL:        "https://api.github.com",
		HTTPClient:     nil,
		Now:            nil,
	})
	if err != nil {
		t.Fatalf("New(PKCS8 escaped) error = %v", err)
	}
	jwtStr, err := auth.signJWT(time.Now().UTC())
	if err != nil || strings.Count(jwtStr, ".") != 2 {
		t.Fatalf("signJWT = (%q, %v)", jwtStr, err)
	}
}

func TestAuthPreflightChecksEveryRepo(t *testing.T) {
	t.Parallel()

	_, pemBytes := generateTestKeyPair(t, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/77/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_preflight","expires_at":"2099-01-01T00:00:00Z"}`))
		case "/repos/acme/ok":
			if r.Header.Get("Authorization") != "Bearer ghs_preflight" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":1}`))
		case "/repos/acme/denied":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	auth, err := New(Config{
		AppID:          "1",
		InstallationID: "77",
		PrivateKeyPEM:  pemBytes,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		Now:            nil,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	okRepo, _ := trigger.ParseRepo("acme/ok")
	deniedRepo, _ := trigger.ParseRepo("acme/denied")

	if err := auth.Preflight(t.Context(), []trigger.Repo{okRepo}); err != nil {
		t.Fatalf("Preflight(ok) error = %v", err)
	}
	if err := auth.Preflight(t.Context(), []trigger.Repo{okRepo, deniedRepo}); !errors.Is(err, ErrPreflight) {
		t.Fatalf("Preflight(denied) error = %v, want ErrPreflight", err)
	}
}

func TestAuthValidationErrors(t *testing.T) {
	t.Parallel()

	_, pemBytes := generateTestKeyPair(t, false)
	if _, err := New(Config{AppID: "", InstallationID: "1", PrivateKeyPEM: pemBytes, BaseURL: "", HTTPClient: nil, Now: nil}); !errors.Is(err, ErrEmptyAppID) {
		t.Errorf("empty AppID error = %v, want ErrEmptyAppID", err)
	}
	if _, err := New(Config{AppID: "1", InstallationID: "", PrivateKeyPEM: pemBytes, BaseURL: "", HTTPClient: nil, Now: nil}); !errors.Is(err, ErrEmptyInstallationID) {
		t.Errorf("empty InstallationID error = %v, want ErrEmptyInstallationID", err)
	}
	if _, err := New(Config{AppID: "1", InstallationID: "1", PrivateKeyPEM: []byte("not-a-pem"), BaseURL: "", HTTPClient: nil, Now: nil}); !errors.Is(err, ErrInvalidPrivateKey) {
		t.Errorf("bad PEM error = %v, want ErrInvalidPrivateKey", err)
	}
}
