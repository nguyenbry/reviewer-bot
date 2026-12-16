package task

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

func TestBuildReviewPromptFillsInRepo(t *testing.T) {
	t.Parallel()

	promptFile := filepath.Join(t.TempDir(), "review.md")
	prompt := "Review the PR in `{{repo}}`.\ngh api repos/{{repo}}/pulls/<PR>/reviews\nLeave ${{ github.sha }} alone.\n"
	if err := os.WriteFile(promptFile, []byte(prompt), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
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

		got, err := buildReviewPrompt(promptFile, "claude -p", pr)
		if err != nil {
			t.Fatalf("buildReviewPrompt: %v", err)
		}
		want := "The PR number is 7. You're running in the `claude -p` mode. " +
			"Review the PR in `" + slug + "`.\ngh api repos/" + slug + "/pulls/<PR>/reviews\nLeave ${{ github.sha }} alone."
		if got != want {
			t.Errorf("prompt for %s = %q, want %q", slug, got, want)
		}
	}
}
