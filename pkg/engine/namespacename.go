// namespacename.go is the engine's rule for what a namespace may be
// called. The name is joined into filesystem paths — the WAL directory,
// the index store, every block's path, a truncate's archive — and nothing
// validated it (SEC-DATA-1 / SR-36): a name with a
// ".." component escaped the data root at the engine. The ingress and Go's
// router normalise a traversal to a 404 today, so this is defence in depth
// at the library boundary, where a caller that is not the member (the
// query service, a test, a future embedder) would otherwise have no wall.
package engine

import (
	"errors"
	"fmt"
	"strings"
)

// MaxNamespaceNameBytes bounds a name; a filesystem path component cannot
// exceed it anyway.
const MaxNamespaceNameBytes = 255

// ErrInvalidNamespace is a namespace name the engine refuses to put on
// disk: empty, too long, carrying a path separator, a NUL or control
// character, or a "." / ".." component. Not transient: the caller's name
// is wrong.
var ErrInvalidNamespace = errors.New("statefs: invalid namespace name")

// ValidateNamespace answers nil for a name the engine will place under its
// data root as exactly one path component, or ErrInvalidNamespace (wrapped
// with the reason) otherwise. Dots INSIDE a name are fine — "tenant.ns" is
// a common shape — only a whole component of "." or ".." is refused.
func ValidateNamespace(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: empty", ErrInvalidNamespace)
	case len(name) > MaxNamespaceNameBytes:
		return fmt.Errorf("%w: %d bytes, over %d", ErrInvalidNamespace, len(name), MaxNamespaceNameBytes)
	case name == "." || name == "..":
		return fmt.Errorf("%w: %q", ErrInvalidNamespace, name)
	case strings.ContainsAny(name, "/\\"):
		return fmt.Errorf("%w: contains a path separator", ErrInvalidNamespace)
	case strings.ContainsAny(name, "*?[]"):
		// A fork truncation and recovery glob the namespace's WAL directory
		// (truncate.go, wal_engine.go): a name that is itself a pattern
		// would match every other namespace's files on the member
		// (security review 2026-09-25, SR-39).
		return fmt.Errorf("%w: contains a glob metacharacter", ErrInvalidNamespace)
	}

	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: contains a control character", ErrInvalidNamespace)
		}
	}

	return nil
}
