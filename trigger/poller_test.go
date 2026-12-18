package trigger

import (
	"context"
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
		Token:         "secret-pat",
		TokenProvider: nil,
		Repos:         []Repo{repo},
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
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
		Token:         "bad-pat",
		TokenProvider: nil,
		Repos:         []Repo{repo},
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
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
		Token:         "pat",
		TokenProvider: nil,
		Repos:         []Repo{repo},
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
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

func TestPollerListPageSortsDescendingPaginatesAndPreservesPollState(t *testing.T) {
	t.Parallel()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		if q.Get("state") == "all" {
			if q.Get("sort") != "created" || q.Get("direction") != "desc" {
				t.Errorf("unexpected ListPage query: %s", r.URL.RawQuery)
			}
		}
		page := q.Get("page")
		switch r.URL.Path {
		case "/repos/acme/alpha/pulls":
			switch page {
			case "", "1":
				if q.Get("state") == "all" {
					w.Header().Set("Link", `<`+srvURL+`/repos/acme/alpha/pulls?state=all&page=2>; rel="next"`)
				}
				_, _ = w.Write([]byte(`[
					{"number":10,"title":"Alpha draft","state":"open","draft":true,"updated_at":"2026-12-15T10:00:00Z","user":{"login":"alice"},"base":{"repo":{"id":1,"html_url":"https://github.com/acme/alpha"}}},
					{"number":12,"title":"Alpha merged","state":"closed","merged_at":"2026-12-15T11:30:00Z","draft":false,"updated_at":"2026-12-15T12:00:00Z","user":{"login":"bob"},"base":{"repo":{"id":1,"html_url":"https://github.com/acme/alpha"}}}
				]`))
			case "2":
				_, _ = w.Write([]byte(`[
					{"number":8,"title":"Alpha closed","state":"closed","draft":false,"updated_at":"2026-12-14T10:00:00Z","user":{"login":"dan"},"base":{"repo":{"id":1,"html_url":"https://github.com/acme/alpha"}}}
				]`))
			}
		case "/repos/acme/beta/pulls":
			switch page {
			case "", "1":
				_, _ = w.Write([]byte(`[
					{"number":11,"title":"Beta open","state":"open","draft":false,"updated_at":"2026-12-15T11:00:00Z","user":{"login":"carol"},"base":{"repo":{"id":2,"html_url":"https://github.com/acme/beta"}}}
				]`))
			case "2":
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srvURL = srv.URL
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
		Token:         "pat",
		TokenProvider: nil,
		Repos:         []Repo{alpha, beta},
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	// Page 1 returns all PRs sorted descending by PR number (#12, #11, #10) with hasMore=true.
	p1, err := poller.ListPage(t.Context(), 1, 2)
	if err != nil {
		t.Fatalf("ListPage(1) error = %v", err)
	}
	if !p1.HasMore() || p1.NextPage() != 2 {
		t.Fatalf("page 1 cursor = (hasMore=%v, next=%d), want (true, 2)", p1.HasMore(), p1.NextPage())
	}
	items := p1.Items()
	if len(items) != 3 {
		t.Fatalf("len(page 1) = %d, want 3", len(items))
	}
	if items[0].String() != "acme/alpha#12" || items[0].State() != PRStateMerged || items[0].Author() != "bob" {
		t.Fatalf("unexpected items[0]: %+v", items[0])
	}
	if items[1].String() != "acme/beta#11" || items[1].State() != PRStateOpen || items[1].Draft() {
		t.Fatalf("unexpected items[1]: %+v", items[1])
	}
	if items[2].String() != "acme/alpha#10" || items[2].State() != PRStateOpen || !items[2].Draft() {
		t.Fatalf("unexpected items[2]: %+v", items[2])
	}

	// Page 2 returns the remaining closed PR and signals end of list.
	p2, err := poller.ListPage(t.Context(), p1.NextPage(), 2)
	if err != nil {
		t.Fatalf("ListPage(2) error = %v", err)
	}
	if p2.HasMore() || p2.NextPage() != 0 {
		t.Fatalf("page 2 cursor = (hasMore=%v, next=%d), want (false, 0)", p2.HasMore(), p2.NextPage())
	}
	p2Items := p2.Items()
	if len(p2Items) != 1 || p2Items[0].String() != "acme/alpha#8" || p2Items[0].State() != PRStateClosed {
		t.Fatalf("unexpected page 2 items: %+v", p2Items)
	}

	// Calling ListPage must not mark the poller as baselined; first Poll still baselines silently.
	polled, err := poller.Poll(t.Context())
	if err != nil {
		t.Fatalf("Poll error = %v", err)
	}
	if len(polled) != 0 {
		t.Fatalf("first Poll after ListPage emitted %v, want empty baseline", polled)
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

func TestPollerUsesDynamicTokenProvider(t *testing.T) {
	t.Parallel()

	var seenTokens []string
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenTokens = append(seenTokens, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)

	repo, _ := ParseRepo("acme/app")
	poller, err := NewPoller(Config{
		Token: "",
		TokenProvider: func(context.Context) (string, error) {
			return fmt.Sprintf("ghs_dynamic_%d", calls.Add(1)), nil
		},
		Repos:      []Repo{repo},
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}
	if _, err := poller.Poll(t.Context()); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if _, err := poller.Poll(t.Context()); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if len(seenTokens) != 2 || seenTokens[0] != "Bearer ghs_dynamic_1" || seenTokens[1] != "Bearer ghs_dynamic_2" {
		t.Fatalf("seen Authorization headers = %q, want dynamic tokens", seenTokens)
	}
}
