package prompt

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

func TestOpenRejectsUnusableFiles(t *testing.T) {
	t.Parallel()

	blank := filepath.Join(t.TempDir(), "blank.md")
	if err := os.WriteFile(blank, []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatalf("write blank file: %v", err)
	}

	for _, tc := range []struct {
		name string
		path string
		want error
	}{
		{name: "blank path", path: "   ", want: ErrEmptyPath},
		{name: "missing file", path: filepath.Join(t.TempDir(), "missing.md"), want: os.ErrNotExist},
		{name: "whitespace only", path: blank, want: ErrEmptyFile},
	} {
		if _, err := Open(tc.path); !errors.Is(err, tc.want) {
			t.Errorf("%s: Open() error = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestRenderFillsInRepo(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "review.md")
	text := "Review the PR in `{{repo}}` (#{{pr}}).\ngh api repos/{{repo}}/pulls/{{pr}}/reviews\nLeave ${{ github.sha }} alone.\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	file, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// One prompt file serves every watched repo.
	for _, slug := range []string{"acme/app", "acme/api"} {
		repo, err := trigger.ParseRepo(slug)
		if err != nil {
			t.Fatalf("ParseRepo(%q): %v", slug, err)
		}
		pr, err := trigger.NewPullRequest(repo, 7)
		if err != nil {
			t.Fatalf("NewPullRequest: %v", err)
		}

		got, err := file.Render(pr, "claude -p")
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		want := "The PR number is 7. You're running in the `claude -p` mode. " +
			"Review the PR in `" + slug + "` (#7).\ngh api repos/" + slug + "/pulls/7/reviews\nLeave ${{ github.sha }} alone."
		if got != want {
			t.Errorf("prompt for %s = %q, want %q", slug, got, want)
		}
	}
}

func TestSavedRebuildsDisplayNameWithoutDiskAccess(t *testing.T) {
	t.Parallel()

	f := Saved("  prompts/deleted-review.md  ")
	if got := f.String(); got != "prompts/deleted-review.md" {
		t.Errorf("String() = %q, want %q", got, "prompts/deleted-review.md")
	}
	if got := f.Name(); got != "deleted-review.md" {
		t.Errorf("Name() = %q, want %q", got, "deleted-review.md")
	}
}
