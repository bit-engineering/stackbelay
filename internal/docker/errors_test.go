package docker

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"testing"
)

func TestErrorMessage(t *testing.T) {
	// The message text is unchanged from the former fmt.Errorf wrapping.
	e := &Error{Op: "image inspect -- x", Err: errors.New("exit status 1"), Stderr: "Error: No such image: x"}
	want := "docker image inspect -- x: exit status 1: Error: No such image: x"
	if e.Error() != want {
		t.Errorf("Error() = %q, want %q", e.Error(), want)
	}
}

func TestErrorClassifiers(t *testing.T) {
	noImage := &Error{Op: "image inspect", Err: errors.New("exit status 1"), Stderr: "Error response from daemon: No such image: x"}
	noContainer := &Error{Op: "container inspect", Err: errors.New("exit status 1"), Stderr: "Error response from daemon: No such container: abc"}
	other := &Error{Op: "ps", Err: errors.New("exit status 1"), Stderr: "permission denied"}

	// errors.As finds the *Error through wrapping, like the call sites wrap.
	wrapped := fmt.Errorf("listing images: %w", noImage)
	if !IsNoSuchImage(wrapped) {
		t.Error("IsNoSuchImage through a wrap")
	}
	if IsNoSuchImage(noContainer) || IsNoSuchImage(other) {
		t.Error("IsNoSuchImage false positives")
	}
	if IsNoSuchImage(errors.New("No such image: x")) {
		t.Error("IsNoSuchImage matches a plain error (no *Error in the chain)")
	}
	if !IsNoSuchContainer(fmt.Errorf("inspect: %w", noContainer)) {
		t.Error("IsNoSuchContainer through a wrap")
	}
	lower := &Error{Op: "rm", Err: errors.New("exit status 1"), Stderr: "no such container"}
	if !IsNoSuchContainer(lower) {
		t.Error("IsNoSuchContainer is case-insensitive")
	}
	if IsNoSuchContainer(noImage) || IsNoSuchContainer(errors.New("no such container")) {
		t.Error("IsNoSuchContainer false positives")
	}
}

func TestErrorExitCode(t *testing.T) {
	err := exec.CommandContext(context.Background(), "sh", "-c", "exit 3").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("test setup: %v is no ExitError", err)
	}
	if got := (&Error{Op: "x", Err: err}).ExitCode(); got != 3 {
		t.Errorf("ExitCode = %d, want 3", got)
	}
	if got := (&Error{Op: "x", Err: errors.New("start failure")}).ExitCode(); got != -1 {
		t.Errorf("ExitCode without ExitError = %d, want -1", got)
	}
}
