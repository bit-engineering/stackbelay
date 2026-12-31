package docker

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Error is a failed docker command: the operation, the underlying exec
// error and (a bounded part of) stderr. Callers classify the cause with
// the Is* helpers below — errors.As finds the *Error anywhere in the
// wrapped chain — instead of matching the error text at every site, so a
// docker wording change reclassifies all sites at once. The message text
// is unchanged from the former fmt.Errorf wrapping.
type Error struct {
	Op     string // the command, e.g. "image inspect --format {{.Id}} --"
	Err    error  // the exec error (exit status, signal, start failure)
	Stderr string // bounded stderr tail
}

func (e *Error) Error() string {
	return fmt.Sprintf("docker %s: %v: %s", e.Op, e.Err, e.Stderr)
}

func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns the command's exit code, or -1 when it did not exit
// normally (killed by a signal, failed to start).
func (e *Error) ExitCode() int {
	var ee *exec.ExitError
	if errors.As(e.Err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// stderrOf returns the bounded stderr of the docker failure in err's
// chain, and whether err carries one.
func stderrOf(err error) (string, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Stderr, true
	}
	return "", false
}

// IsNoSuchImage reports whether err is a docker failure because the image
// does not exist. The wording is docker's own; it is matched here only.
func IsNoSuchImage(err error) bool {
	stderr, ok := stderrOf(err)
	return ok && strings.Contains(stderr, "No such image")
}

// IsNoSuchContainer reports whether err is a docker failure because the
// container does not exist (any more) — e.g. removed between ps and
// inspect. Matched case-insensitively on stderr, like the helper it
// replaces did on the whole message.
func IsNoSuchContainer(err error) bool {
	stderr, ok := stderrOf(err)
	return ok && strings.Contains(strings.ToLower(stderr), "no such container")
}
