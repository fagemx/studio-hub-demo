package autofix

import (
	"errors"
	"fmt"
)

var (
	// ErrInvalidIncident indicates malformed or unsafe incident metadata (e.g. invalid incident_id or base_sha).
	ErrInvalidIncident = errors.New("autofix: invalid incident")

	// ErrForbiddenPathTouched indicates a diff or untracked file touched a hardcoded denylisted path or invalid path.
	ErrForbiddenPathTouched = errors.New("autofix: forbidden path touched")

	// ErrSecurityTestTampered indicates an existing security or hardening test was modified, deleted, renamed, or overwritten.
	ErrSecurityTestTampered = errors.New("autofix: security or hardening test tampered")

	// ErrSymlinkForbidden indicates a symlink (git mode 120000 or OS symlink) was introduced or altered in the worktree.
	ErrSymlinkForbidden = errors.New("autofix: symlink forbidden in worktree")

	// ErrMissingRegressionTest indicates the diff contains no added or modified regression test file.
	ErrMissingRegressionTest = errors.New("autofix: missing regression test in diff")

	// ErrMissingProductionFix indicates the diff contains no non-test production file change.
	ErrMissingProductionFix = errors.New("autofix: missing production fix in diff")

	// ErrEmptyDiff indicates the fixer attempt produced no changes relative to base_sha.
	ErrEmptyDiff = errors.New("autofix: empty diff")

	// ErrCircuitBreakerTripped indicates verification failed MaxAttempts consecutive times and the worktree/branch were purged.
	ErrCircuitBreakerTripped = errors.New("autofix: circuit breaker tripped after max attempts")

	// ErrSpendBlocked indicates an external agent command was blocked by STUDIO_NO_SPEND=1 or missing --allow-agent-cmd.
	ErrSpendBlocked = errors.New("autofix: external agent command blocked")

	// ErrWorktreeHistoryTampered indicates the fixer modified HEAD or switched branches inside the isolated worktree.
	ErrWorktreeHistoryTampered = errors.New("autofix: worktree branch or HEAD tampered")
)

// FenceViolationError wraps a sentinel fence error with structured diagnostic metadata.
type FenceViolationError struct {
	Sentinel error
	Code     string
	Path     string
	Detail   string
}

func (e *FenceViolationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Path != "" && e.Detail != "" {
		return fmt.Sprintf("%s [%s] (%s): %s", e.Sentinel.Error(), e.Code, e.Path, e.Detail)
	}
	if e.Path != "" {
		return fmt.Sprintf("%s [%s] (%s)", e.Sentinel.Error(), e.Code, e.Path)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s [%s]: %s", e.Sentinel.Error(), e.Code, e.Detail)
	}
	return fmt.Sprintf("%s [%s]", e.Sentinel.Error(), e.Code)
}

func (e *FenceViolationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Sentinel
}
