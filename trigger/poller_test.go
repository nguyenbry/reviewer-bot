package trigger

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestParseRepo(t *testing.T) {
	t.Parallel()

	repo, err := ParseRepo(" acme/review-bot ")
	if err != nil {
		t.Fatalf("ParseRepo() error = %v", err)
	}
	if repo.Owner() != "acme" || repo.Name() != "review-bot" || repo.FullName() != "acme/review-bot" {
		t.Fatalf("unexpected repo: %+v", repo)
	}
	if repo.URL() != "https://github.com/acme/review-bot" {
		t.Fatalf("URL() = %q", repo.URL())
	}

	for _, bad := range []string{"", "acme", "acme/", "/repo", "a/b/c"} {
		if _, err := ParseRepo(bad); !errors.Is(err, ErrInvalidRepo) {
			t.Errorf("ParseRepo(%q) error = %v, want ErrInvalidRepo", bad, err)
		}
	}
}

func TestPollerBaselineAndTransitions(t *testing.T) {
	t.Parallel()

	type fakePR struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Draft  bool   `json:"draft"`
		User   struct {
			Login string `json:"login"`
		} `json:"user"`
		Base struct {
			Repo struct {
				ID      int64  `json:"id"`
				HTMLURL string `json:"html_url"`
			} `json:"repo"`
		} `json:"base"`
	}

	makePR := func(num int, draft bool) fakePR {
		pr := fakePR{
			Number: num,
			Title:  fmt.Sprintf("Change %d", num),
			Draft:  draft,
			User: struct {
				Login string `json:"login"`
			}{Login: fmt.Sprintf("dev%d", num)},
			Base: struct {
				Repo struct {
					ID      int64  `json:"id"`
					HTMLURL string `json:"html_url"`
				} `json:"repo"`
			}{
				Repo: struct {
					ID      int64  `json:"id"`
					HTMLURL string `json:"html_url"`
				}{
					ID:      42,
					HTMLURL: "https://github.com/acme/app",
				},
			},
		}
		return pr
	}

	// Poll 1 (baseline): #1 ready, #2 draft -> emit nothing.
	// Poll 2: #1 still ready, #2 marked ready, #3 opened ready, #4 opened draft -> emit #2 and #3.
	// Poll 3: unchanged with ETag 304 -> emit nothing.
	// Poll 4: #4 still draft, #2 flipped back to draft -> emit nothing.
	// Poll 5: #2 flipped ready again -> emit #2.
	responses := [][]fakePR{
		{makePR(1, false), makePR(2, true)},
		{makePR(3, false), makePR(2, false), makePR(1, false), makePR(4, true)},
		nil, // 304
		{makePR(3, false), makePR(2, true), makePR(1, false), makePR(4, true)},
		{makePR(3, false), makePR(2, false), makePR(1, false), makePR(4, true)},
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret-pat" {
			t.Errorf("Authorization = %q, want Bearer secret-pat", got)
		}
		idx := int(calls.Add(1)) - 1
		if idx == 2 {
			if r.Header.Get("If-None-Match") != `"etag-2"` {
				t.Errorf("If-None-Match = %q, want %q", r.Header.Get("If-None-Match"), `"etag-2"`)
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if idx == 1 {
			w.Header().Set("ETag", `"etag-2"`)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(responses[idx])
	}))
	t.Cleanup(srv.Close)

	repo, err := ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	poller, err := NewPoller(Config{
		Token:      "secret-pat",
		Repos:      []Repo{repo},
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	// Poll 1: baseline -> no events.
	got, err := poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("poll 1 error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("poll 1 emitted %v, want empty baseline", got)
	}

	// Poll 2: #2 (draft->ready) and #3 (opened ready), sorted ascending.
	got, err = poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("poll 2 error = %v", err)
	}
	if len(got) != 2 || got[0].Number() != 2 || got[1].Number() != 3 {
		t.Fatalf("poll 2 emitted %v, want [#2 #3]", got)
	}
	if got[0].Repo().ID() != 42 || got[0].IdempotencyKey() != "acme/app#2" {
		t.Fatalf("unexpected PR metadata: id=%d key=%q", got[0].Repo().ID(), got[0].IdempotencyKey())
	}
	if got[0].Title() != "Change 2" || got[1].Title() != "Change 3" {
		t.Fatalf("titles = %q, %q, want them from GitHub", got[0].Title(), got[1].Title())
	}
	if got[0].Author() != "dev2" || got[1].Author() != "dev3" {
		t.Fatalf("authors = %q, %q, want them from GitHub", got[0].Author(), got[1].Author())
	}

	// Poll 3: 304 Not Modified -> no events.
	got, err = poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("poll 3 error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("poll 3 emitted %v, want empty", got)
	}

	// Poll 4: #2 back to draft -> no events.
	got, err = poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("poll 4 error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("poll 4 emitted %v, want empty", got)
	}

	// Poll 5: #2 ready again -> emits #2.
	got, err = poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("poll 5 error = %v", err)
	}
	if len(got) != 1 || got[0].Number() != 2 {
		t.Fatalf("poll 5 emitted %v, want [#2]", got)
	}
}

func TestPollerFailedBaselineRetriesCleanly(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"number":10,"draft":false}]`))
		}
	}))
	t.Cleanup(srv.Close)

	repo, _ := ParseRepo("acme/app")
	poller, err := NewPoller(Config{
		Token:      "bad-pat",
		Repos:      []Repo{repo},
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	// First poll fails with API error.
	_, err = poller.Poll(t.Context())
	if !errors.Is(err, ErrGitHubAPI) {
		t.Fatalf("poll 1 error = %v, want ErrGitHubAPI", err)
	}

	// Second poll succeeds and establishes baseline (does NOT emit pre-existing #10).
	got, err := poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("poll 2 error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("poll 2 emitted %v, want empty baseline after retry", got)
	}
}

func TestPollerPaginationAndUntrustedLink(t *testing.T) {
	t.Parallel()

	var srvURL string
	var pageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "":
			if pageCalls.Add(1) == 1 {
				// Baseline: empty.
				_, _ = w.Write([]byte(`[]`))
				return
			}
			w.Header().Set("Link", `<`+srvURL+`/repos/acme/app/pulls?state=open&page=2>; rel="next"`)
			_, _ = w.Write([]byte(`[{"number":1,"draft":false}]`))
		case "2":
			_, _ = w.Write([]byte(`[{"number":2,"draft":false}]`))
		}
	}))
	srvURL = srv.URL
	t.Cleanup(srv.Close)

	repo, _ := ParseRepo("acme/app")
	poller, err := NewPoller(Config{
		Token:      "pat",
		Repos:      []Repo{repo},
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	// Baseline.
	if _, err := poller.Poll(t.Context()); err != nil {
		t.Fatalf("baseline poll error = %v", err)
	}
	// Multi-page poll returns both PRs.
	got, err := poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("paginated poll error = %v", err)
	}
	if len(got) != 2 || got[0].Number() != 1 || got[1].Number() != 2 {
		t.Fatalf("paginated poll emitted %v, want [#1 #2]", got)
	}
}

func TestPollerListRecentSortsAndLimitsWithoutAffectingPollState(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/alpha/pulls":
			_, _ = w.Write([]byte(`[
				{"number":10,"title":"Alpha older","draft":true,"updated_at":"2026-12-15T10:00:00Z","user":{"login":"alice"},"base":{"repo":{"id":1,"html_url":"https://github.com/acme/alpha"}}},
				{"number":11,"title":"Alpha newest","draft":false,"updated_at":"2026-12-15T12:00:00Z","user":{"login":"bob"},"base":{"repo":{"id":1,"html_url":"https://github.com/acme/alpha"}}}
			]`))
		case "/repos/acme/beta/pulls":
			_, _ = w.Write([]byte(`[
				{"number":5,"title":"Beta middle","draft":false,"updated_at":"2026-12-15T11:00:00Z","user":{"login":"carol"},"base":{"repo":{"id":2,"html_url":"https://github.com/acme/beta"}}}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	alpha, err := ParseRepo("acme/alpha")
	if err != nil {
		t.Fatalf("ParseRepo alpha: %v", err)
	}
	beta, err := ParseRepo("acme/beta")
	if err != nil {
		t.Fatalf("ParseRepo beta: %v", err)
	}

	poller, err := NewPoller(Config{
		Token:      "pat",
		Repos:      []Repo{alpha, beta},
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	// ListRecent returns most recently updated first, capped to limit=2.
	recent, err := poller.ListRecent(t.Context(), 2)
	if err != nil {
		t.Fatalf("ListRecent error = %v", err)
	}
	if len(recent) != 2 {
		t.Fatalf("len(recent) = %d, want 2", len(recent))
	}
	if recent[0].String() != "acme/alpha#11" || recent[0].Title() != "Alpha newest" || recent[0].Author() != "bob" || recent[0].Draft() {
		t.Fatalf("unexpected recent[0]: %+v", recent[0])
	}
	if recent[1].String() != "acme/beta#5" || recent[1].Title() != "Beta middle" || recent[1].Author() != "carol" {
		t.Fatalf("unexpected recent[1]: %+v", recent[1])
	}

	// Calling ListRecent must not mark the poller as baselined; first Poll still baselines silently.
	polled, err := poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("Poll error = %v", err)
	}
	if len(polled) != 0 {
		t.Fatalf("first Poll after ListRecent emitted %v, want empty baseline", polled)
	}
}

func TestPullRequestTitleAuthorAndURL(t *testing.T) {
	t.Parallel()

	repo, err := ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := NewPullRequest(repo, 7)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	if got := pr.URL(); got != "https://github.com/acme/app/pull/7" {
		t.Errorf("URL() = %q", got)
	}

	// Titles come from strangers and are drawn in a terminal.
	titled := pr.WithTitle(" Fix\x1b]0;pwned\x07 the\nsync ")
	if got := titled.Title(); got != "Fix ]0;pwned the sync" {
		t.Errorf("Title() = %q, want control characters turned into spaces", got)
	}
	if titled.IdempotencyKey() != pr.IdempotencyKey() {
		t.Error("a title changed the idempotency key")
	}

	// So do logins, since the API can be any server.
	if got := pr.WithAuthor(" maya\x1b[2J\n").Author(); got != "maya [2J" {
		t.Errorf("Author() = %q, want control characters turned into spaces", got)
	}
}
