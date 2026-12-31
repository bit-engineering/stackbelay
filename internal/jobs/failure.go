package jobs

import "errors"

// FailureCode classifies a job failure for the notifications, so the
// short reason does not depend on the error text — the texts change and
// the text matching in notify drifted (it matched strings that exist
// nowhere). The worker sets the code where the failure is created, the
// manager persists it in the job result, and rows without a code (old
// jobs, manager-side failures) fall back to text matching.
type FailureCode string

const (
	// CodeContinueWithout marks a change that ran with continue-without and
	// failed — there is no rollback point to return to.
	CodeContinueWithout FailureCode = "continue-without"
	// CodeRollbackFailed marks a change that failed and whose rollback to the
	// snapshot failed too; manual intervention is required.
	CodeRollbackFailed FailureCode = "rollback-failed"
	// CodeNewProblems marks a change that settled with problems that were not
	// there before it.
	CodeNewProblems FailureCode = "new-problems"
	// CodeNoMethod marks a failure where no entry of the rollback-method
	// chain was available.
	CodeNoMethod FailureCode = "no-rollback-method"
	// CodeRetainedSnapshot marks a refusal because a previous failed change
	// left its snapshot behind; the new change refuses to run over it.
	CodeRetainedSnapshot FailureCode = "retained-snapshot"
)

// codedError wraps err with its failure code.
type codedError struct {
	code FailureCode
	err  error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

// coded wraps err with its failure code; nil stays nil.
func coded(code FailureCode, err error) error {
	if err == nil {
		return nil
	}
	return &codedError{code: code, err: err}
}

// CodeOf extracts the failure code of err (also through wraps and
// errors.Join), "" when the error carries none.
func CodeOf(err error) FailureCode {
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.code
	}
	return ""
}
