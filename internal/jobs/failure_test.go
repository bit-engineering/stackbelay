package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
)

func TestCodeOf(t *testing.T) {
	base := errors.New("boom")
	if got := CodeOf(nil); got != "" {
		t.Errorf("CodeOf(nil) = %q", got)
	}
	if got := CodeOf(base); got != "" {
		t.Errorf("CodeOf(uncoded) = %q", got)
	}
	c := coded(CodeNewProblems, base)
	if got := CodeOf(c); got != CodeNewProblems {
		t.Errorf("CodeOf(coded) = %q", got)
	}
	// Through a fmt wrap and through errors.Join.
	if got := CodeOf(fmt.Errorf("outer: %w", c)); got != CodeNewProblems {
		t.Errorf("CodeOf(wrapped) = %q", got)
	}
	if got := CodeOf(errors.Join(errors.New("a"), c)); got != CodeNewProblems {
		t.Errorf("CodeOf(joined) = %q", got)
	}
	// The wrap keeps the message and the errors.Is chain.
	if c.Error() != "boom" || !errors.Is(c, base) {
		t.Errorf("coded error lost message or chain: %v", c)
	}
	if coded(CodeNewProblems, nil) != nil {
		t.Error("coded(nil) is not nil")
	}
}

// TestChangeFailureCodeContinueWithout: a change that failed with
// continue-without carries its code to the status the worker writes.
func TestChangeFailureCodeContinueWithout(t *testing.T) {
	e := newEnv(t)
	e.docker.failOn["WaitHealthy"] = errBoom
	e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
	e.docker.afterUp[0].Health = "unhealthy" // a new problem after the change
	c := change{name: "update", methods: []rollback.Method{rollback.MethodNone}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if CodeOf(err) != CodeContinueWithout {
		t.Errorf("code = %q, want %q (err: %v)", CodeOf(err), CodeContinueWithout, err)
	}
}

// TestChangeFailureCodeRetainedSnapshot: a retained snapshot from a
// previous failed change refuses the next one, coded.
func TestChangeFailureCodeRetainedSnapshot(t *testing.T) {
	e := newEnv(t)
	if err := os.MkdirAll(filepath.Join(snapshot.Dir(e.stack.Dir), snapshot.ReflinkDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if CodeOf(err) != CodeRetainedSnapshot {
		t.Errorf("code = %q, want %q (err: %v)", CodeOf(err), CodeRetainedSnapshot, err)
	}
}

// TestChangeFailureCodeNoMethod: no entry of the chain available at job
// start carries the no-method code.
func TestChangeFailureCodeNoMethod(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom // the only entry, restic, is unavailable
	c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if CodeOf(err) != CodeNoMethod {
		t.Errorf("code = %q, want %q (err: %v)", CodeOf(err), CodeNoMethod, err)
	}
	if !errors.Is(err, ErrNoAvailableMethod) {
		t.Errorf("the sentinel is lost through the code wrap: %v", err)
	}
}
