package proxy

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidGraphQL reports a malformed or empty GraphQL document.
	ErrInvalidGraphQL = errors.New("invalid graphql query")
	// ErrMutationForbidden reports a GraphQL mutation or subscription rejected by the read-only proxy.
	ErrMutationForbidden = errors.New("graphql mutations and subscriptions are forbidden")
	// ErrNoQueryOperation reports a GraphQL document containing no executable query operation.
	ErrNoQueryOperation = errors.New("graphql document must contain a query operation")
)

// ValidateReadOnlyGraphQL lexes a GraphQL document (respecting comments,
// strings, block strings, and nested braces/parens/brackets) and guarantees
// that every top-level definition is either a query or a fragment. Any
// mutation, subscription, schema definition, or unbalanced syntax is rejected.
func ValidateReadOnlyGraphQL(doc string) error {
	src := strings.TrimSpace(doc)
	if src == "" {
		return ErrInvalidGraphQL
	}

	var (
		i            = 0
		n            = len(src)
		braceDepth   = 0
		parenDepth   = 0
		bracketDepth = 0
		expectDef    = true
		hasQuery     = false
	)

	for i < n {
		ch := src[i]

		// Skip UTF-8 BOM, whitespace, and insignificant commas.
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ',' {
			i++
			continue
		}
		if ch == 0xEF && i+2 < n && src[i+1] == 0xBB && src[i+2] == 0xBF {
			i += 3
			continue
		}

		// Skip # comments to end of line.
		if ch == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		// Skip block strings ("""...""") and regular strings ("...").
		if ch == '"' {
			next, err := skipGraphQLString(src, i)
			if err != nil {
				return err
			}
			if expectDef && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
				return fmt.Errorf("%w: unexpected string at document root", ErrInvalidGraphQL)
			}
			i = next
			continue
		}

		// Track nesting delimiters.
		switch ch {
		case '{':
			if expectDef && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
				hasQuery = true
				expectDef = false
			}
			braceDepth++
			i++
			continue
		case '}':
			braceDepth--
			if braceDepth < 0 {
				return fmt.Errorf("%w: unmatched '}'", ErrInvalidGraphQL)
			}
			if braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
				expectDef = true
			}
			i++
			continue
		case '(':
			if expectDef && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
				return fmt.Errorf("%w: unexpected '(' at document root", ErrInvalidGraphQL)
			}
			parenDepth++
			i++
			continue
		case ')':
			parenDepth--
			if parenDepth < 0 {
				return fmt.Errorf("%w: unmatched ')'", ErrInvalidGraphQL)
			}
			i++
			continue
		case '[':
			if expectDef && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
				return fmt.Errorf("%w: unexpected '[' at document root", ErrInvalidGraphQL)
			}
			bracketDepth++
			i++
			continue
		case ']':
			bracketDepth--
			if bracketDepth < 0 {
				return fmt.Errorf("%w: unmatched ']'", ErrInvalidGraphQL)
			}
			i++
			continue
		}

		// Read identifier/name tokens.
		if isGraphQLNameStart(ch) {
			start := i
			i++
			for i < n && isGraphQLNameContinue(src[i]) {
				i++
			}
			word := src[start:i]
			if expectDef && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
				switch word {
				case "query":
					hasQuery = true
					expectDef = false
				case "fragment":
					expectDef = false
				case "mutation", "subscription":
					return fmt.Errorf("%w: %s", ErrMutationForbidden, word)
				default:
					return fmt.Errorf("%w: unsupported top-level definition %q", ErrMutationForbidden, word)
				}
			}
			continue
		}

		// Other tokens (numbers, punctuators like :, @, $, !, =, ..., |, &) are only valid inside definitions.
		if expectDef && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
			return fmt.Errorf("%w: unexpected token %q at document root", ErrInvalidGraphQL, ch)
		}
		i++
	}

	if braceDepth != 0 || parenDepth != 0 || bracketDepth != 0 || !expectDef {
		return fmt.Errorf("%w: unterminated operation or unbalanced delimiter", ErrInvalidGraphQL)
	}
	if !hasQuery {
		return ErrNoQueryOperation
	}
	return nil
}

func skipGraphQLString(src string, start int) (int, error) {
	n := len(src)
	// Block string: """..."""
	if start+2 < n && src[start] == '"' && src[start+1] == '"' && src[start+2] == '"' {
		i := start + 3
		for i < n {
			if src[i] == '\\' && i+3 < n && src[i+1] == '"' && src[i+2] == '"' && src[i+3] == '"' {
				i += 4
				continue
			}
			if i+2 < n && src[i] == '"' && src[i+1] == '"' && src[i+2] == '"' {
				return i + 3, nil
			}
			i++
		}
		return 0, fmt.Errorf("%w: unterminated block string", ErrInvalidGraphQL)
	}

	// Single-line string: "..."
	i := start + 1
	for i < n {
		ch := src[i]
		if ch == '\n' || ch == '\r' {
			return 0, fmt.Errorf("%w: unescaped newline in string", ErrInvalidGraphQL)
		}
		if ch == '\\' {
			i += 2
			continue
		}
		if ch == '"' {
			return i + 1, nil
		}
		i++
	}
	return 0, fmt.Errorf("%w: unterminated string", ErrInvalidGraphQL)
}

func isGraphQLNameStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isGraphQLNameContinue(ch byte) bool {
	return isGraphQLNameStart(ch) || (ch >= '0' && ch <= '9')
}
