set shell := ["bash", "-eu", "-o", "pipefail", "-c"]

# macOS Bash 3.2 has no wait -n. Wait for every check and return a failure
# even when a later check succeeds.
wait_checks := '''
wait_checks() {
  local pid status=0
  for pid in "$@"; do wait "$pid" || status=$?; done
  return "$status"
}
'''

default:
    @just --list

# Run the CLI.
[positional-arguments]
run *args:
    go run . "$@"

# Show the TUI with made-up pull requests and reviews. Needs no setup.
demo:
    go run . --demo

# Autoformat all Go source (go fix, goimports, and golangci-lint's configured
# gci + gofumpt formatters).
fmt path="./...":
    go fix {{ path }}
    golangci-lint fmt -E goimports {{ path }}
    golangci-lint fmt {{ path }}

# Run the linters in check mode (no fixes).
lint path="./...":
    #!/usr/bin/env bash
    set -euo pipefail
    # golangci-lint does not key its cache on lintrules/rules.go. A cache
    # directory per version of the file makes a rule change lint cold.
    export GOLANGCI_LINT_CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/golangci-lint-rules-$(git hash-object lintrules/rules.go)"
    golangci-lint config verify
    {{ wait_checks }}
    golangci-lint run {{ path }} & lint_pid=$!
    # Prints the changes that `go fix` would make, and fails when there are any.
    go fix -diff {{ path }} & fix_pid=$!
    wait_checks "$lint_pid" "$fix_pid"

# Lightest compile/vet check.
check path="./...":
    #!/usr/bin/env bash
    set -euo pipefail
    {{ wait_checks }}
    go build {{ path }} & build_pid=$!
    go vet {{ path }} & vet_pid=$!
    wait_checks "$build_pid" "$vet_pid"

# The sqlc command. `go tool sqlc` builds the version go.mod pins. Set SQLC to
# a prebuilt release binary when you want to skip the source build.
sqlc_bin := env("SQLC", "go tool sqlc")

# Regenerate typed Postgres queries from store/migrations and store/queries.
sqlc:
    {{ sqlc_bin }} generate -f store/sqlc.yaml

# Run the Go test suite. Extra flags pass through: `just test -run TestRun ./...`.
[positional-arguments]
test *args="./...":
    go test "$@"

# Regenerate sqlc queries, then run compile, vet, lint, and tests.
verify: sqlc check lint test
