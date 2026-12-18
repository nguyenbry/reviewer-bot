package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

func testPR(t *testing.T, number int) trigger.PullRequest {
	t.Helper()
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, number)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	return pr
}

func TestValidateReadOnlyGraphQL(t *testing.T) {
	t.Parallel()

	allowed := []string{
		`{ viewer { id name } }`,
		`query { issues(filter: { title: { contains: "mutation bug" } }) { nodes { id } } }`,
		`query GetIssue($id: String!) { issue(id: $id) { id title description } }`,
		"fragment Fields on Issue { id title }\nquery Q { issue(id: \"1\") { ...Fields } }",
		`query WithBlockString { issues(filter: { description: { contains: """mutation { delete }""" } }) { nodes { id } } }`,
		`query WithDefaultObj($f: IssueFilter = { state: { name: { eq: "Done" } } }) { issues(filter: $f) { nodes { id } } }`,
	}
	for _, q := range allowed {
		if err := ValidateReadOnlyGraphQL(q); err != nil {
			t.Errorf("ValidateReadOnlyGraphQL(%q) error = %v, want nil", q, err)
		}
	}

	forbidden := []struct {
		name string
		doc  string
		want error
	}{
		{"mutation", `mutation { issueCreate(input: {}) { success } }`, ErrMutationForbidden},
		{"named mutation", `mutation Delete($id: String!) { issueDelete(id: $id) { success } }`, ErrMutationForbidden},
		{"subscription", `subscription { issueUpdates { id } }`, ErrMutationForbidden},
		{"smuggled second op", `query A { viewer { id } } mutation B { issueDelete(id: "1") { success } }`, ErrMutationForbidden},
		{"comment before mutation", "# query { viewer { id } }\nmutation { issueDelete(id: \"1\") { success } }", ErrMutationForbidden},
		{"fragment only", `fragment F on Issue { id }`, ErrNoQueryOperation},
		{"empty", `   `, ErrInvalidGraphQL},
		{"unclosed string", `query { issue(id: "oops) { id } }`, ErrInvalidGraphQL},
		{"unbalanced braces", `query { viewer { id }`, ErrInvalidGraphQL},
	}
	for _, tc := range forbidden {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateReadOnlyGraphQL(tc.doc)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ValidateReadOnlyGraphQL(%q) = %v, want %v", tc.doc, err, tc.want)
			}
		})
	}
}

func TestProxyAuthAndTokenRevocation(t *testing.T) {
	t.Parallel()

	srv, err := Start(Config{
		GitHubTokenProvider:     nil,
		GitHubBaseURL:           "",
		LinearAPIKey:            "",
		LinearClientID:          "",
		LinearClientSecret:      "",
		LinearBaseURL:           "",
		SlackUserToken:          "",
		SlackBotToken:           "",
		SlackAllowDMs:           false,
		SlackBaseURL:            "",
		SlackFileHost:           "",
		AllowInsecureFileScheme: false,
		HTTPClient:              nil,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(srv.Close)

	// Unauthenticated request -> 401.
	resp, err := http.Get(srv.BaseURL() + "/capabilities")
	if err != nil {
		t.Fatalf("GET /capabilities: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	tok, revoke := srv.IssueRunToken(testPR(t, 42))

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.BaseURL()+"/capabilities", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authed GET /capabilities: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authed status = %d, want 200", resp.StatusCode)
	}

	revoke()
	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.BaseURL()+"/capabilities", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("revoked GET /capabilities: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked status = %d, want 401", resp.StatusCode)
	}
}

func TestProxyGitHubScopeEnforcement(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ghs_real_app_token" {
			t.Errorf("upstream Authorization = %q, want Bearer ghs_real_app_token", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method,
			"path":   r.URL.Path,
		})
	}))
	t.Cleanup(upstream.Close)

	srv, err := Start(Config{
		GitHubTokenProvider: func(context.Context) (string, error) {
			return "ghs_real_app_token", nil
		},
		GitHubBaseURL:           upstream.URL,
		LinearAPIKey:            "",
		LinearClientID:          "",
		LinearClientSecret:      "",
		LinearBaseURL:           "",
		SlackUserToken:          "",
		SlackBotToken:           "",
		SlackAllowDMs:           false,
		SlackBaseURL:            "",
		SlackFileHost:           "",
		AllowInsecureFileScheme: false,
		HTTPClient:              upstream.Client(),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(srv.Close)

	tok, revoke := srv.IssueRunToken(testPR(t, 42))
	t.Cleanup(revoke)

	doReq := func(method, p, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, srv.BaseURL()+p, strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do(%s %s): %v", method, p, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	cases := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{"read active PR", http.MethodGet, "/github/repos/acme/app/pulls/42/files", "", http.StatusOK},
		{"read sibling PR in same repo", http.MethodGet, "/github/repos/acme/app/pulls/10", "", http.StatusOK},
		{"read other repo blocked", http.MethodGet, "/github/repos/acme/other/pulls/1", "", http.StatusForbidden},
		{"path traversal blocked", http.MethodGet, "/github/repos/acme/app/../../other/secret", "", http.StatusForbidden},
		{"post COMMENT review on active PR", http.MethodPost, "/github/repos/acme/app/pulls/42/reviews", `{"event":"COMMENT","body":"ok"}`, http.StatusOK},
		{"post APPROVE review blocked", http.MethodPost, "/github/repos/acme/app/pulls/42/reviews", `{"event":"APPROVE","body":"lgtm"}`, http.StatusForbidden},
		{"post review on wrong PR blocked", http.MethodPost, "/github/repos/acme/app/pulls/99/reviews", `{"event":"COMMENT","body":"nope"}`, http.StatusForbidden},
		{"post reply on active PR", http.MethodPost, "/github/repos/acme/app/pulls/42/comments/12345/replies", `{"body":"reply"}`, http.StatusOK},
		{"post issue comment on active PR", http.MethodPost, "/github/repos/acme/app/issues/42/comments", `{"body":"hi"}`, http.StatusOK},
		{"merge PR blocked", http.MethodPut, "/github/repos/acme/app/pulls/42/merge", `{}`, http.StatusForbidden},
		{"delete branch blocked", http.MethodDelete, "/github/repos/acme/app/git/refs/heads/main", "", http.StatusForbidden},
		{"create issue blocked", http.MethodPost, "/github/repos/acme/app/issues", `{"title":"spam"}`, http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := doReq(tc.method, tc.path, tc.body)
			if got != tc.want {
				t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

func TestProxyLinearReadOnlyAndOAuthClientCredentials(t *testing.T) {
	t.Parallel()

	var oauthCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			oauthCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"lin_oauth_tok","expires_in":3600}`))
		case "/graphql":
			if r.Header.Get("Authorization") != "Bearer lin_oauth_tok" {
				t.Errorf("linear Authorization = %q, want Bearer lin_oauth_tok", r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"u1"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	srv, err := Start(Config{
		GitHubTokenProvider:     nil,
		GitHubBaseURL:           "",
		LinearAPIKey:            "",
		LinearClientID:          "cid",
		LinearClientSecret:      "csec",
		LinearBaseURL:           upstream.URL,
		SlackUserToken:          "",
		SlackBotToken:           "",
		SlackAllowDMs:           false,
		SlackBaseURL:            "",
		SlackFileHost:           "",
		AllowInsecureFileScheme: false,
		HTTPClient:              upstream.Client(),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(srv.Close)

	tok, revoke := srv.IssueRunToken(testPR(t, 7))
	t.Cleanup(revoke)

	postGQL := func(query string) int {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"query": query})
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.BaseURL()+"/linear/graphql", strings.NewReader(string(payload)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /linear/graphql: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if got := postGQL(`query { issues(filter: { title: { contains: "mutation" } }) { nodes { id } } }`); got != http.StatusOK {
		t.Fatalf("query status = %d, want 200", got)
	}
	if got := postGQL(`query { viewer { id } }`); got != http.StatusOK {
		t.Fatalf("second query status = %d, want 200", got)
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("linear oauth token calls = %d, want 1 (cached)", oauthCalls.Load())
	}
	if got := postGQL(`mutation { issueDelete(id: "1") { success } }`); got != http.StatusForbidden {
		t.Fatalf("mutation status = %d, want 403", got)
	}
}

func TestProxySlackAllowlistDMFilteringAndFileSSRF(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer xoxp_secret_user" {
			t.Errorf("slack Authorization = %q, want Bearer xoxp_secret_user", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.list":
			if strings.Contains(r.URL.Query().Get("types"), "im") {
				t.Errorf("conversations.list leaked DM types: %q", r.URL.Query().Get("types"))
			}
			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C123","is_im":false,"is_mpim":false},{"id":"D999","is_im":true,"is_mpim":false}]}`))
		case "/conversations.info":
			ch := r.URL.Query().Get("channel")
			switch ch {
			case "G_MPIM":
				_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"G_MPIM","is_im":false,"is_mpim":true}}`))
			case "G_PRIV":
				_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"G_PRIV","is_im":false,"is_mpim":false}}`))
			default:
				_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"C123","is_im":false,"is_mpim":false}}`))
			}
		case "/conversations.history":
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"text":"hello"}]}`))
		case "/search.messages":
			_, _ = w.Write([]byte(`{"ok":true,"messages":{"matches":[{"text":"public msg","channel":{"id":"C123","is_im":false,"is_mpim":false}},{"text":"secret dm","channel":{"id":"D123","is_im":true,"is_mpim":false}},{"text":"secret mpim","channel":{"id":"G888","is_im":false,"is_mpim":true}}]}}`))
		case "/files-pri/T1-F1/spec.txt":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("private spec content"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	upURL, _ := url.Parse(upstream.URL)
	srv, err := Start(Config{
		GitHubTokenProvider:     nil,
		GitHubBaseURL:           "",
		LinearAPIKey:            "",
		LinearClientID:          "",
		LinearClientSecret:      "",
		LinearBaseURL:           "",
		SlackUserToken:          "xoxp_secret_user",
		SlackBotToken:           "xoxb_secret_bot",
		SlackAllowDMs:           false,
		SlackBaseURL:            upstream.URL,
		SlackFileHost:           upURL.Hostname(),
		AllowInsecureFileScheme: true,
		HTTPClient:              upstream.Client(),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(srv.Close)

	tok, revoke := srv.IssueRunToken(testPR(t, 5))
	t.Cleanup(revoke)

	getSlack := func(p string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.BaseURL()+p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// Write method forbidden.
	if status, _ := getSlack("/slack/chat.postMessage?channel=C123&text=hi"); status != http.StatusForbidden {
		t.Fatalf("chat.postMessage status = %d, want 403", status)
	}

	// conversations.list strips im/mpim from types AND filters DMs from response.
	status, body := getSlack("/slack/conversations.list?types=public_channel,im,mpim")
	if status != http.StatusOK || !strings.Contains(body, "C123") || strings.Contains(body, "D999") {
		t.Fatalf("conversations.list = (%d, %q), want C123 only", status, body)
	}

	// Direct D* channel blocked.
	if status, _ := getSlack("/slack/conversations.history?channel=D12345"); status != http.StatusForbidden {
		t.Fatalf("D* history status = %d, want 403", status)
	}
	// Group DM (G_MPIM) blocked via conversations.info check; normal private channel (G_PRIV) allowed.
	if status, _ := getSlack("/slack/conversations.history?channel=G_MPIM"); status != http.StatusForbidden {
		t.Fatalf("G_MPIM history status = %d, want 403", status)
	}
	if status, _ := getSlack("/slack/conversations.history?channel=G_PRIV"); status != http.StatusOK {
		t.Fatalf("G_PRIV history status = %d, want 200", status)
	}

	// search.messages strips DM and MPIM matches.
	status, body = getSlack("/slack/search.messages?query=deploy")
	if status != http.StatusOK || !strings.Contains(body, "public msg") || strings.Contains(body, "secret dm") || strings.Contains(body, "secret mpim") {
		t.Fatalf("search.messages = (%d, %q), want only public msg", status, body)
	}

	// /slack-file allows valid Slack file host and rejects SSRF host.
	goodFileURL := url.QueryEscape(upstream.URL + "/files-pri/T1-F1/spec.txt")
	if status, body := getSlack("/slack-file?url=" + goodFileURL); status != http.StatusOK || body != "private spec content" {
		t.Fatalf("valid /slack-file = (%d, %q)", status, body)
	}
	evilURL := url.QueryEscape("https://169.254.169.254/latest/meta-data/")
	if status, _ := getSlack("/slack-file?url=" + evilURL); status != http.StatusForbidden {
		t.Fatalf("SSRF /slack-file status = %d, want 403", status)
	}
}
