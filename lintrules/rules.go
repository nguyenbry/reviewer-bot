//go:build ruleguard

// Package lintrules holds the ruleguard rules that gocritic runs from
// .golangci.yaml. The ruleguard build tag keeps the file out of every build.
// go.mod still lists the dsl module because golangci-lint resolves the import
// from it.
//
// golangci-lint does not key its cache on this file. `just lint` keeps one
// cache directory per version of this file, so a rule change lints cold.
//
// Do not import a package here other than dsl: ruleguard type-checks other
// imports from source at each load, slowing down every cold lint run.
package lintrules

import "github.com/quasilyte/go-ruleguard/dsl"

// cleanupTestContext: the testing package cancels t.Context() before it runs
// the cleanups, so a cleanup that uses it fails or skips its work. The text
// check skips comment lines and context.WithoutCancel.
func cleanupTestContext(m dsl.Matcher) {
	m.Import("testing")
	m.Match(`$t.Cleanup($f)`).
		Where((m["t"].Type.Is(`*testing.T`) || m["t"].Type.Is(`*testing.B`) || m["t"].Type.Is(`testing.TB`)) &&
			m["f"].Text.Matches(`(?m)^[^/\n]*\b(t|tb|b)\.Context\(\)`) &&
			!m["f"].Text.Matches(`WithoutCancel`)).
		Report(`cleanupTestContext: t.Context() is canceled before cleanups run: use context.Background() in a cleanup`)
}

// defaultHTTPClient: http.DefaultClient has no timeout, so an outbound call on
// it can hang forever. Build a client with a Timeout, or give the request a
// context deadline on a client of your own.
func defaultHTTPClient(m dsl.Matcher) {
	m.Import("net/http")
	m.Match(`http.DefaultClient`, `http.Get($*_)`, `http.Post($*_)`, `http.Head($*_)`, `http.PostForm($*_)`).
		Where(!m.File().Name.Matches(`_test\.go$`)).
		Report(`defaultHTTPClient: $$ uses http.DefaultClient, which has no timeout: use a client with a Timeout`)
}

// structFilledAfterLiteral: exhaustruct checks a literal only where it is
// written. A struct built empty and filled field by field passes it, so a
// forgotten field is silent. Compute each field into a local, then build the
// struct in one complete literal. Test fixtures too. Known gap: it sees a field
// write only as a later statement of the same block, not inside an if or a
// loop.
func structFilledAfterLiteral(m dsl.Matcher) {
	m.Match(
		`$x := $t{}; $*_; $x.$f = $_`, `$x := &$t{}; $*_; $x.$f = $_`,
		`$x := $t{}; $*_; $x.$f.$g = $_`, `$x := &$t{}; $*_; $x.$f.$g = $_`,
		`var $x $t; $*_; $x.$f = $_`, `var $x $t; $*_; $x.$f.$g = $_`,
	).
		Report(`structFilledAfterLiteral: build $x in one complete literal: a field set after the literal escapes exhaustruct`)
}
