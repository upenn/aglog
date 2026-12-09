package internal

import (
	"errors"
	"fmt"
)

// Sentinel errors for Desktop API error mapping (spec §3.1). Handlers match
// with errors.Is — never by inspecting message text: a database error whose
// message happens to contain "not found" must not map to 404.
var (
	// ErrNotFound: the requested subject/object/project does not exist
	// (→ 404 not_found).
	ErrNotFound = errors.New("not found")
	// ErrPredicateNotAllowed: link predicate outside the whitelist
	// (→ 400 predicate_not_allowed).
	ErrPredicateNotAllowed = errors.New("predicate not allowed")
	// errUnsafeKnowledgeQuery: a request parameter is unsafe to pass to the engine
	// (e.g. a NUL in /knowledge q, which reaches PCRE and answers 500)
	// (→ 400 bad_request).
	errUnsafeKnowledgeQuery = errors.New("invalid query")
)

// taggedError attaches a sentinel to a fully-formatted message without
// altering it: Error() returns msg verbatim — committed fixture and CLI
// message texts stay byte-identical — while errors.Is matches via Unwrap.
type taggedError struct {
	msg      string
	sentinel error
}

// sentinelErrorf builds an error whose message is exactly
// fmt.Sprintf(format, args...) and which satisfies errors.Is(err, sentinel).
func sentinelErrorf(sentinel error, format string, args ...any) error {
	return &taggedError{msg: fmt.Sprintf(format, args...), sentinel: sentinel}
}

func (e *taggedError) Error() string { return e.msg }
func (e *taggedError) Unwrap() error { return e.sentinel }
