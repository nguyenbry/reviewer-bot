// Package trigger polls GitHub pull requests and detects when a PR becomes
// eligible for review (opened as non-draft or marked ready for review).
package trigger

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

var (
	// ErrInvalidRepo reports a malformed repository identifier.
	ErrInvalidRepo = errors.New("invalid repository: expected owner/name")
	// ErrInvalidPRNumber reports a non-positive pull request number.
	ErrInvalidPRNumber = errors.New("pull request number must be positive")
)

// Repo identifies a GitHub repository. Its zero value is unusable; construct
// one with ParseRepo or NewRepo.
type Repo struct {
	id      int64
	owner   string
	name    string
	htmlURL string
}

// ParseRepo parses an "owner/name" repository slug.
func ParseRepo(slug string) (Repo, error) {
	trimmed := strings.TrimSpace(slug)
	owner, name, ok := strings.Cut(trimmed, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return Repo{}, fmt.Errorf("%q: %w", slug, ErrInvalidRepo)
	}
	return NewRepo(0, owner, name, "")
}

// NewRepo constructs a validated Repo. When htmlURL is empty, the canonical
// github.com URL for owner/name is used.
func NewRepo(id int64, owner, name, htmlURL string) (Repo, error) {
	owner = strings.TrimSpace(owner)
	name = strings.TrimSpace(name)
	htmlURL = strings.TrimSpace(htmlURL)
	if id < 0 || owner == "" || name == "" || strings.ContainsAny(owner, "/ \t\n") || strings.ContainsAny(name, "/ \t\n") {
		return Repo{}, fmt.Errorf("%s/%s: %w", owner, name, ErrInvalidRepo)
	}
	if htmlURL == "" {
		htmlURL = "https://github.com/" + owner + "/" + name
	}
	return Repo{
		id:      id,
		owner:   owner,
		name:    name,
		htmlURL: htmlURL,
	}, nil
}

// ID returns the numeric GitHub repository ID, or 0 if not yet fetched from GitHub.
func (r Repo) ID() int64 { return r.id }

// Owner returns the GitHub repository owner.
func (r Repo) Owner() string { return r.owner }

// Name returns the GitHub repository name.
func (r Repo) Name() string { return r.name }

// FullName returns "owner/name".
func (r Repo) FullName() string { return r.owner + "/" + r.name }

// URL returns the repository's web URL.
func (r Repo) URL() string { return r.htmlURL }

// String returns the repository's "owner/name" representation.
func (r Repo) String() string { return r.FullName() }

func (r Repo) valid() bool { return r.owner != "" && r.name != "" }

func (r Repo) withMetadata(id int64, htmlURL string) Repo {
	if id > 0 {
		r.id = id
	}
	if htmlURL != "" {
		r.htmlURL = htmlURL
	}
	return r
}

// PullRequest identifies an eligible GitHub pull request emitted by the trigger.
type PullRequest struct {
	repo   Repo
	number int
	title  string
	author string
}

// NewPullRequest constructs a validated PullRequest.
func NewPullRequest(repo Repo, number int) (PullRequest, error) {
	if !repo.valid() {
		return PullRequest{}, ErrInvalidRepo
	}
	if number <= 0 {
		return PullRequest{}, fmt.Errorf("%d: %w", number, ErrInvalidPRNumber)
	}
	return PullRequest{
		repo:   repo,
		number: number,
		title:  "",
		author: "",
	}, nil
}

// WithTitle returns a copy of p carrying title for display, on one line. Anyone
// can open a pull request, so control characters that could drive a terminal
// become spaces.
func (p PullRequest) WithTitle(title string) PullRequest {
	p.title = printable(title)
	return p
}

// WithAuthor returns a copy of p carrying the GitHub login of whoever opened it,
// made printable like a title.
func (p PullRequest) WithAuthor(login string) PullRequest {
	p.author = printable(login)
	return p
}

// printable puts s on one line, with control characters that could drive a
// terminal turned into spaces.
func printable(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}), " ")
}

// Title returns the pull request title, or "" when it is not known.
func (p PullRequest) Title() string { return p.title }

// Author returns the GitHub login of whoever opened the pull request, or "" when
// it is not known.
func (p PullRequest) Author() string { return p.author }

// Repo returns the repository that owns this pull request.
func (p PullRequest) Repo() Repo { return p.repo }

// Number returns the pull request number.
func (p PullRequest) Number() int { return p.number }

// URL returns the pull request's page on GitHub.
func (p PullRequest) URL() string { return fmt.Sprintf("%s/pull/%d", p.repo.URL(), p.number) }

// IdempotencyKey returns a stable key identifying this pull request for
// active-task deduplication.
func (p PullRequest) IdempotencyKey() string {
	return fmt.Sprintf("%s#%d", p.repo.FullName(), p.number)
}

// String returns "<owner>/<name>#<number>".
func (p PullRequest) String() string { return p.IdempotencyKey() }

// PRState describes whether a listed pull request is open, closed, or merged.
type PRState uint8

const (
	// PRStateOpen reports an open pull request.
	PRStateOpen PRState = iota
	// PRStateClosed reports a closed, unmerged pull request.
	PRStateClosed
	// PRStateMerged reports a merged pull request.
	PRStateMerged
)

// Summary enriches a PullRequest with display metadata for interactive selection
// in the TUI. Embedding PullRequest promotes Repo, Number, Title, Author, URL,
// IdempotencyKey, and String without copying fields.
type Summary struct {
	PullRequest
	state     PRState
	draft     bool
	updatedAt time.Time
}

// NewSummary builds a Summary for an open pull request around a validated
// PullRequest that already carries its title and author.
func NewSummary(pr PullRequest, draft bool, updatedAt time.Time) Summary {
	return NewSummaryWithState(pr, PRStateOpen, draft, updatedAt)
}

// NewSummaryWithState builds a Summary carrying its open/closed/merged state.
func NewSummaryWithState(pr PullRequest, state PRState, draft bool, updatedAt time.Time) Summary {
	return Summary{
		PullRequest: pr,
		state:       state,
		draft:       draft,
		updatedAt:   updatedAt,
	}
}

// State reports whether the pull request is open, closed, or merged.
func (s Summary) State() PRState { return s.state }

// Draft reports whether the pull request is currently a draft.
func (s Summary) Draft() bool { return s.draft }

// UpdatedAt returns when the pull request was last updated on GitHub.
func (s Summary) UpdatedAt() time.Time { return s.updatedAt }

// Page is one paginated slice of pull requests returned for browsing in the
// picker. Its items are copied on construction and read so callers cannot
// mutate a cached page through its backing slice.
type Page struct {
	items   []Summary
	next    int
	hasMore bool
}

// NewPage builds a Page carrying a copy of items and its pagination cursor.
func NewPage(items []Summary, nextPage int, hasMore bool) Page {
	if !hasMore || nextPage <= 0 {
		hasMore = false
		nextPage = 0
	}
	return Page{
		items:   slices.Clone(items),
		next:    nextPage,
		hasMore: hasMore,
	}
}

// Items returns a copy of the pull requests on this page.
func (p Page) Items() []Summary { return slices.Clone(p.items) }

// NextPage returns the 1-based page number to request next, or 0 when no more
// pages follow.
func (p Page) NextPage() int { return p.next }

// HasMore reports whether another page is available after this one.
func (p Page) HasMore() bool { return p.hasMore }
