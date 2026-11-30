package restclient

import (
	"errors"
	"fmt"
)

// UnresolvedPathError is the client-side refusal to send a request whose path still carries a {placeholder}.
//
// NOTHING WAS SENT when this is returned: the check runs before the URI is built, so no vendor saw the
// request. That is what separates it from every other error this package returns, and it is why a caller
// may classify it differently from a vendor failure (issue 1008). It is a TYPE, not a string, so that
// classification does not depend on matching message text.
//
// The message is the one the plain fmt.Errorf used to carry, word for word -- it is the refusal operators
// already search for, and the refusal itself is correct (it is what stops buildPath addressing a literal
// `{repositoryId}`, issue 379).
type UnresolvedPathError struct {
	Path    string
	Missing []string
}

func (e *UnresolvedPathError) Error() string {
	return fmt.Sprintf("refusing to request %s: unresolved path parameter(s) %v -- the value is absent, so this request would address the literal template rather than a resource", e.Path, e.Missing)
}

// IsUnresolvedPath reports whether err is, or wraps, the refusal above.
func IsUnresolvedPath(err error) bool {
	var target *UnresolvedPathError
	return errors.As(err, &target)
}
