Review the pull request in repo `{{repo}}`.

## How you are running

- You are running non-interactively. Nobody is here to answer questions, so decide for yourself and keep going.
- The TUI only shows a short live progress tail while you run and clears it when you finish — keep your final response concise.
- Before starting the review, verify that `gh` can access the pull request and post comments. If it cannot (or if posting the review fails and cannot be fixed), stop immediately and start your final response with `ERROR: <reason>` so the runner marks the task as failed.
- Work in a temporary git worktree so you do not disturb any local checkouts. Give the worktree and any branch a unique name, because another review of the same pull request may be running at the same time.

## Deliverable

Post one formal GitHub review containing all inline comments:

- Put each comment on the exact diff line it refers to. Put any finding without a specific diff line in the top-level review `body`.
- If there are no findings, do not post a review — finish cleanly with a short summary.
- Submit the review with `"event": "COMMENT"` rather than leaving it pending.

```bash
gh api repos/{{repo}}/pulls/<PR>/reviews --method POST --input - <<'EOF'
{
  "commit_id": "<head_sha>",
  "body": "## Automated first-pass review\n\nSummary...",
  "event": "COMMENT",
  "comments": [
    {
      "path": "path/to/file.go",
      "line": 42,
      "side": "RIGHT",
      "body": "Finding details..."
    }
  ]
}
EOF
```
