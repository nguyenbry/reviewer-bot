package trigger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	defaultBaseURL     = "https://api.github.com"
	defaultHTTPTimeout = 15 * time.Second
	perPage            = 100
	maxPages           = 50
	maxErrorBodyBytes  = 4096
)

var (
	// ErrEmptyToken reports a missing GitHub PAT.
	ErrEmptyToken = errors.New("github token is required")
	// ErrEmptyRepos reports an empty repository list.
	ErrEmptyRepos = errors.New("at least one repository is required")
	// ErrInvalidBaseURL reports a malformed GitHub API base URL.
	ErrInvalidBaseURL = errors.New("invalid github api base url")
	// ErrGitHubAPI reports a non-success response from the GitHub REST API.
	ErrGitHubAPI = errors.New("github api error")
	// ErrUntrustedPaginationHost reports a pagination Link pointing to a different host.
	ErrUntrustedPaginationHost = errors.New("pagination link points to a different host")
	// ErrPaginationLimit reports exceeding the page safeguard for a single repo poll.
	ErrPaginationLimit = errors.New("exceeded pull request pagination limit")
)

// APIError describes an unsuccessful GitHub REST API response.
type APIError struct {
	StatusCode int
	Repo       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("github api %d for %s: %s", e.StatusCode, e.Repo, e.Message)
	}
	return fmt.Sprintf("github api %d for %s", e.StatusCode, e.Repo)
}

// Unwrap allows matching with errors.Is(err, ErrGitHubAPI).
func (e *APIError) Unwrap() error { return ErrGitHubAPI }

// Config configures a GitHub PR Poller. Set either TokenProvider (for
// dynamically refreshed GitHub App installation tokens) or a static Token.
type Config struct {
	Token         string
	TokenProvider func(context.Context) (string, error)
	Repos         []Repo
	BaseURL       string
	HTTPClient    *http.Client
}

type repoState struct {
	repo      Repo
	baselined bool
	etag      string
	draftByPR map[int]bool
}

// Poller synchronously polls GitHub for open pull requests and emits newly
// eligible PRs (opened non-draft or transitioned from draft to ready).
//
// Poll is not safe for concurrent Poll calls; the loop drives it sequentially.
// ListPage reads only immutable config fields and is safe to call concurrently
// with Poll.
type Poller struct {
	tokenProvider   func(context.Context) (string, error)
	baseURL         *url.URL
	client          *http.Client
	configuredRepos []Repo
	repos           []*repoState
}

// NewPoller validates cfg and builds a Poller.
func NewPoller(cfg Config) (*Poller, error) {
	tokenProvider := cfg.TokenProvider
	if tokenProvider == nil {
		token := strings.TrimSpace(cfg.Token)
		if token == "" {
			return nil, ErrEmptyToken
		}
		tokenProvider = func(context.Context) (string, error) { return token, nil }
	}
	if len(cfg.Repos) == 0 {
		return nil, ErrEmptyRepos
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

	seen := make(map[string]struct{}, len(cfg.Repos))
	configured := make([]Repo, 0, len(cfg.Repos))
	states := make([]*repoState, 0, len(cfg.Repos))
	for _, repo := range cfg.Repos {
		if !repo.valid() {
			return nil, ErrInvalidRepo
		}
		key := strings.ToLower(repo.FullName())
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		configured = append(configured, repo)
		states = append(states, &repoState{
			repo:      repo,
			baselined: false,
			etag:      "",
			draftByPR: nil,
		})
	}

	return &Poller{
		tokenProvider:   tokenProvider,
		baseURL:         parsedBase,
		client:          client,
		configuredRepos: configured,
		repos:           states,
	}, nil
}

// Poll checks every configured repository once and returns any pull requests
// that became eligible since the previous poll. The first successful poll for a
// repository establishes the baseline and returns no events for pre-existing PRs.
//
// If some repositories succeed and others fail, Poll returns the eligible PRs
// from the repositories that succeeded alongside the combined error.
func (p *Poller) Poll(ctx context.Context) ([]PullRequest, error) {
	var eligible []PullRequest
	var errs []error

	for _, state := range p.repos {
		prs, err := p.pollRepo(ctx, state)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		eligible = append(eligible, prs...)
	}

	return eligible, errors.Join(errs...)
}

// ListPage fetches one 1-based page of all pull requests (open, closed, and
// merged) sorted descending by PR number across all configured repositories,
// without mutating poller baseline or ETag state. Safe to call concurrently
// with Poll.
func (p *Poller) ListPage(ctx context.Context, page, pageSize int) (Page, error) {
	if page <= 0 || pageSize <= 0 {
		return Page{}, nil
	}
	clampedSize := min(pageSize, perPage)

	var summaries []Summary
	var errs []error
	hasMore := false

	for _, repo := range p.configuredRepos {
		prs, repoMore, err := p.fetchRepoPRPage(ctx, repo, page, clampedSize)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if repoMore {
			hasMore = true
		}
		for _, pr := range prs {
			if pr.Number <= 0 {
				continue
			}
			enriched := repo.withMetadata(pr.Base.Repo.ID, pr.Base.Repo.HTMLURL)
			found := PullRequest{repo: enriched, number: pr.Number, title: "", author: ""}.
				WithTitle(pr.Title).
				WithAuthor(pr.User.Login)
			summaries = append(summaries, NewSummaryWithState(found, pr.prState(), pr.Draft, pr.UpdatedAt))
		}
	}

	slices.SortFunc(summaries, func(a, b Summary) int {
		if c := cmp.Compare(b.number, a.number); c != 0 {
			return c
		}
		return cmp.Compare(a.repo.FullName(), b.repo.FullName())
	})

	nextPage := 0
	if hasMore {
		nextPage = page + 1
	}
	return NewPage(summaries, nextPage, hasMore), errors.Join(errs...)
}

type ghPullRequest struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	State     string     `json:"state"`
	Draft     bool       `json:"draft"`
	UpdatedAt time.Time  `json:"updated_at"`
	MergedAt  *time.Time `json:"merged_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	Base struct {
		Repo struct {
			ID      int64  `json:"id"`
			HTMLURL string `json:"html_url"`
		} `json:"repo"`
	} `json:"base"`
}

func (pr ghPullRequest) prState() PRState {
	if pr.MergedAt != nil && !pr.MergedAt.IsZero() {
		return PRStateMerged
	}
	if strings.EqualFold(pr.State, "closed") {
		return PRStateClosed
	}
	return PRStateOpen
}

type ghErrorBody struct {
	Message string `json:"message"`
}

func (p *Poller) pollRepo(ctx context.Context, state *repoState) ([]PullRequest, error) {
	openPRs, newETag, notModified, err := p.fetchOpenPRs(ctx, state.repo, state.etag)
	if err != nil {
		return nil, err
	}
	if notModified {
		return nil, nil
	}

	nextDraft := make(map[int]bool, len(openPRs))
	var eligible []PullRequest

	for _, pr := range openPRs {
		if pr.Number <= 0 {
			continue
		}
		repo := state.repo.withMetadata(pr.Base.Repo.ID, pr.Base.Repo.HTMLURL)
		state.repo = repo
		nextDraft[pr.Number] = pr.Draft

		if !state.baselined || pr.Draft {
			continue
		}
		wasDraft, existed := state.draftByPR[pr.Number]
		if !existed || wasDraft {
			eligible = append(eligible, PullRequest{
				repo:   repo,
				number: pr.Number,
				title:  "",
				author: "",
			}.WithTitle(pr.Title).WithAuthor(pr.User.Login))
		}
	}

	state.baselined = true
	state.draftByPR = nextDraft
	state.etag = newETag

	slices.SortFunc(eligible, func(a, b PullRequest) int {
		return cmp.Compare(a.number, b.number)
	})
	return eligible, nil
}

func (p *Poller) fetchRepoPRPage(ctx context.Context, repo Repo, page, pageSize int) ([]ghPullRequest, bool, error) {
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/pulls?state=all&sort=created&direction=desc&per_page=%d&page=%d",
		p.baseURL.String(),
		url.PathEscape(repo.Owner()),
		url.PathEscape(repo.Name()),
		pageSize,
		page,
	)

	tok, err := p.tokenProvider(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("fetch github token for %s: %w", repo.FullName(), err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, fmt.Errorf("build request for %s: %w", repo.FullName(), err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "reviewer-bot")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("fetch pulls for %s: %w", repo.FullName(), err)
	}
	if resp.StatusCode != http.StatusOK {
		apiErr := decodeAPIError(resp, repo.FullName())
		_ = resp.Body.Close()
		return nil, false, apiErr
	}

	var prs []ghPullRequest
	decodeErr := json.NewDecoder(resp.Body).Decode(&prs)
	linkHeader := resp.Header.Get("Link")
	_ = resp.Body.Close()
	if decodeErr != nil {
		return nil, false, fmt.Errorf("decode pulls for %s: %w", repo.FullName(), decodeErr)
	}
	_, hasNext := parseNextLink(linkHeader)
	return prs, hasNext, nil
}

func (p *Poller) fetchOpenPRs(ctx context.Context, repo Repo, etag string) ([]ghPullRequest, string, bool, error) {
	nextURL := fmt.Sprintf(
		"%s/repos/%s/%s/pulls?state=open&sort=updated&direction=desc&per_page=%d",
		p.baseURL.String(),
		url.PathEscape(repo.Owner()),
		url.PathEscape(repo.Name()),
		perPage,
	)

	var all []ghPullRequest
	var firstPageETag string
	multiPage := false

	for page := range maxPages {
		tok, err := p.tokenProvider(ctx)
		if err != nil {
			return nil, "", false, fmt.Errorf("fetch github token for %s: %w", repo.FullName(), err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, "", false, fmt.Errorf("build request for %s: %w", repo.FullName(), err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "reviewer-bot")
		if page == 0 && etag != "" {
			req.Header.Set("If-None-Match", etag)
		}

		resp, err := p.client.Do(req)
		if err != nil {
			return nil, "", false, fmt.Errorf("fetch pulls for %s: %w", repo.FullName(), err)
		}

		if resp.StatusCode == http.StatusNotModified {
			_ = resp.Body.Close()
			return nil, etag, true, nil
		}

		if resp.StatusCode != http.StatusOK {
			apiErr := decodeAPIError(resp, repo.FullName())
			_ = resp.Body.Close()
			return nil, "", false, apiErr
		}

		var pagePRs []ghPullRequest
		decodeErr := json.NewDecoder(resp.Body).Decode(&pagePRs)
		linkHeader := resp.Header.Get("Link")
		respETag := resp.Header.Get("ETag")
		_ = resp.Body.Close()
		if decodeErr != nil {
			return nil, "", false, fmt.Errorf("decode pulls for %s: %w", repo.FullName(), decodeErr)
		}

		if page == 0 {
			firstPageETag = respETag
		}
		all = append(all, pagePRs...)

		next, hasNext := parseNextLink(linkHeader)
		if !hasNext {
			if multiPage {
				// Avoid caching a single-page ETag when results span multiple pages.
				return all, "", false, nil
			}
			return all, firstPageETag, false, nil
		}
		if err := p.validateNextURL(next); err != nil {
			return nil, "", false, err
		}
		multiPage = true
		nextURL = next
	}

	return nil, "", false, fmt.Errorf("%s: %w", repo.FullName(), ErrPaginationLimit)
}

func (p *Poller) validateNextURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != p.baseURL.Scheme || parsed.Host != p.baseURL.Host {
		return fmt.Errorf("%q: %w", raw, ErrUntrustedPaginationHost)
	}
	return nil
}

func decodeAPIError(resp *http.Response, repoName string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	var parsed ghErrorBody
	_ = json.Unmarshal(body, &parsed)
	msg := strings.TrimSpace(parsed.Message)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return &APIError{
		StatusCode: resp.StatusCode,
		Repo:       repoName,
		Message:    msg,
	}
}

func parseNextLink(header string) (string, bool) {
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.Index(part, "<")
		end := strings.Index(part, ">")
		if start >= 0 && end > start+1 {
			return part[start+1 : end], true
		}
	}
	return "", false
}
