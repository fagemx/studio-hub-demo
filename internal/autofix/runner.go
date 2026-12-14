package autofix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultMaxAttempts is the default retry cap before tripping the circuit breaker.
	DefaultMaxAttempts = 3
	// MaxAllowedAttempts is the hard upper bound on autofix attempts.
	MaxAllowedAttempts = 3
	// DefaultMaxVerifyLogBytes bounds sanitized verification output stored in receipts/retries.
	DefaultMaxVerifyLogBytes = 4096
)

// ReceiptStatus captures the terminal state of an autofix run.
type ReceiptStatus string

const (
	StatusReadyForReview        ReceiptStatus = "ready_for_review"
	StatusFenceAborted          ReceiptStatus = "fence_aborted"
	StatusCircuitBreakerTripped ReceiptStatus = "circuit_breaker_tripped"
	StatusAborted               ReceiptStatus = "aborted"
)

// FixRequest is passed to a FixerAgent for a single isolated worktree attempt.
type FixRequest struct {
	Incident           Incident
	WorktreeDir        string
	BranchName         string
	BaseSHA            string
	Attempt            int
	MaxAttempts        int
	PreviousFailureOut string
}

// FixAttemptResult carries optional fixer metadata for the receipt.
type FixAttemptResult struct {
	Summary string `json:"summary,omitempty"`
}

// FixerAgent produces candidate edits inside the isolated worktree directory.
type FixerAgent interface {
	AttemptFix(ctx context.Context, req FixRequest) (FixAttemptResult, error)
}

// ScriptedFixFunc is a function adapter implementing FixerAgent.
type ScriptedFixFunc func(ctx context.Context, req FixRequest) (FixAttemptResult, error)

// ScriptedFixer is a deterministic, offline FixerAgent used in tests and STUDIO_NO_SPEND=1 flows.
type ScriptedFixer struct {
	Fn ScriptedFixFunc
}

// AttemptFix invokes the configured deterministic callback.
func (s ScriptedFixer) AttemptFix(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
	if s.Fn == nil {
		return FixAttemptResult{}, errors.New("autofix: scripted fixer callback is nil")
	}
	return s.Fn(ctx, req)
}

// CommandFixer invokes an external CLI command strictly when explicitly opted in.
type CommandFixer struct {
	Command        string
	Args           []string
	AllowAgentCmd  bool
	NoSpend        bool
	AllowInNoSpend bool
}

// AttemptFix runs the configured external command inside the isolated worktree with a sanitized environment.
func (c CommandFixer) AttemptFix(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
	if !c.AllowAgentCmd {
		return FixAttemptResult{}, fmt.Errorf("%w: --allow-agent-cmd is required to execute external fixer commands", ErrSpendBlocked)
	}
	if c.NoSpend && !c.AllowInNoSpend {
		return FixAttemptResult{}, fmt.Errorf("%w: external agent command refused while STUDIO_NO_SPEND=1", ErrSpendBlocked)
	}
	if strings.TrimSpace(c.Command) == "" {
		return FixAttemptResult{}, fmt.Errorf("%w: empty agent command", ErrSpendBlocked)
	}

	cmd := exec.CommandContext(ctx, c.Command, c.Args...)
	cmd.Dir = req.WorktreeDir
	cmd.Env = buildSafeSubprocessEnv(c.NoSpend, map[string]string{
		"AUTOFIX_INCIDENT_ID":      req.Incident.IncidentID,
		"AUTOFIX_REQUEST_ID":       req.Incident.RequestID,
		"AUTOFIX_PANIC_TYPE":       req.Incident.PanicType,
		"AUTOFIX_BASE_SHA":         req.BaseSHA,
		"AUTOFIX_WORKTREE_DIR":     req.WorktreeDir,
		"AUTOFIX_BRANCH":           req.BranchName,
		"AUTOFIX_ATTEMPT":          fmt.Sprintf("%d", req.Attempt),
		"AUTOFIX_MAX_ATTEMPTS":     fmt.Sprintf("%d", req.MaxAttempts),
		"AUTOFIX_PREVIOUS_FAILURE": req.PreviousFailureOut,
	})

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return FixAttemptResult{}, fmt.Errorf("agent command failed: %w (%s)", err, SanitizeOutput(out.String(), 512))
	}
	return FixAttemptResult{
		Summary: strings.TrimSpace(SanitizeOutput(out.String(), 512)),
	}, nil
}

// VerifyFunc runs verification gates inside the isolated worktree directory.
type VerifyFunc func(ctx context.Context, worktreeDir string) (string, error)

// AttemptLog records the sanitized outcome of a single autofix attempt.
type AttemptLog struct {
	Attempt      int    `json:"attempt"`
	FixerSummary string `json:"fixer_summary,omitempty"`
	FencePassed  bool   `json:"fence_passed"`
	FenceError   string `json:"fence_error,omitempty"`
	VerifyPassed bool   `json:"verify_passed"`
	VerifyOutput string `json:"verify_output,omitempty"`
}

// Receipt is written to autofix-receipt.json summarizing the fenced autofix outcome.
type Receipt struct {
	SchemaVersion       int           `json:"schema_version"`
	IncidentID          string        `json:"incident_id"`
	RequestID           string        `json:"request_id,omitempty"`
	PanicType           string        `json:"panic_type,omitempty"`
	Status              ReceiptStatus `json:"status"`
	Branch              string        `json:"branch"`
	BaseSHA             string        `json:"base_sha"`
	CommitSHA           string        `json:"commit_sha,omitempty"`
	Attempts            int           `json:"attempts"`
	MaxAttempts         int           `json:"max_attempts"`
	ChangedFiles        []string      `json:"changed_files,omitempty"`
	RegressionTestFiles []string      `json:"regression_test_files,omitempty"`
	ProductionFiles     []string      `json:"production_files,omitempty"`
	FenceViolation      string        `json:"fence_violation,omitempty"`
	WorktreePurged      bool          `json:"worktree_purged"`
	BranchPurged        bool          `json:"branch_purged"`
	AttemptLogs         []AttemptLog  `json:"attempt_logs,omitempty"`
	CreatedAt           string        `json:"created_at"`
	CompletedAt         string        `json:"completed_at"`
}

// RunConfig configures an isolated worktree autofix execution.
type RunConfig struct {
	RepoDir         string
	WorktreeBaseDir string
	ReceiptPath     string
	MaxAttempts     int
	Fixer           FixerAgent
	Verify          VerifyFunc
}

// Runner orchestrates the fenced git worktree autofix state machine.
type Runner struct {
	cfg RunConfig
}

// NewRunner constructs a Runner with bounded retry defaults.
func NewRunner(cfg RunConfig) *Runner {
	return &Runner{cfg: cfg}
}

// Run executes the strictly fenced autofix state machine in an isolated git worktree.
// It NEVER modifies the main checkout, NEVER merges into main, and NEVER pushes to any remote.
func (r *Runner) Run(ctx context.Context, inc Incident) (Receipt, error) {
	startedAt := time.Now().UTC().Format(time.RFC3339)
	receipt := Receipt{
		SchemaVersion: 1,
		IncidentID:    inc.IncidentID,
		RequestID:     inc.RequestID,
		PanicType:     inc.PanicType,
		Status:        StatusAborted,
		CreatedAt:     startedAt,
	}

	if err := ValidateIncident(inc); err != nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, err
	}
	if r.cfg.Fixer == nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, errors.New("autofix: fixer agent is required")
	}

	maxAttempts := r.cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if maxAttempts > MaxAllowedAttempts {
		maxAttempts = MaxAllowedAttempts
	}
	receipt.MaxAttempts = maxAttempts

	repoDir := r.cfg.RepoDir
	if repoDir == "" {
		repoDir = "."
	}
	absRepoDir, err := filepath.Abs(repoDir)
	if err != nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("resolve repo dir: %w", err)
	}

	worktreeBase := r.cfg.WorktreeBaseDir
	if worktreeBase == "" {
		worktreeBase = filepath.Join(absRepoDir, ".cache", "autofix-wt")
	} else if !filepath.IsAbs(worktreeBase) {
		worktreeBase = filepath.Join(absRepoDir, worktreeBase)
	}
	absWorktreeBase, err := filepath.Abs(worktreeBase)
	if err != nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("resolve worktree base dir: %w", err)
	}

	branchName := "autofix/" + inc.IncidentID
	worktreeDir := filepath.Join(absWorktreeBase, inc.IncidentID)
	if !isContainedPath(absWorktreeBase, worktreeDir) {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("%w: worktree path escapes base directory", ErrInvalidIncident)
	}
	receipt.Branch = branchName

	receiptPath := r.cfg.ReceiptPath
	if receiptPath == "" {
		receiptPath = filepath.Join(absWorktreeBase, inc.IncidentID+"-autofix-receipt.json")
	} else if !filepath.IsAbs(receiptPath) {
		receiptPath = filepath.Join(absRepoDir, receiptPath)
	}

	// Resolve base_sha safely (defaults to current HEAD commit).
	baseRef := inc.BaseSHA
	if baseRef == "" {
		baseRef = "HEAD"
	}
	baseSHA, err := gitRevParseCommit(ctx, absRepoDir, baseRef)
	if err != nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("resolve base_sha %q: %w", baseRef, err)
	}
	receipt.BaseSHA = baseSHA

	// Fail closed if the target autofix branch already exists to avoid clobbering human review branches.
	if gitBranchExists(ctx, absRepoDir, branchName) {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("autofix branch %q already exists", branchName)
	}

	if err := os.MkdirAll(absWorktreeBase, 0o755); err != nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("create worktree base dir: %w", err)
	}

	// Create isolated git worktree on autofix/<incident_id>.
	if _, err := runGitBytes(ctx, absRepoDir, "worktree", "add", "-b", branchName, worktreeDir, baseSHA); err != nil {
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return receipt, fmt.Errorf("create isolated worktree: %w", err)
	}

	worktreeRemoved := false
	branchRemoved := false
	purgeAll := func() {
		if !worktreeRemoved {
			removeWorktreeDir(context.Background(), absRepoDir, worktreeDir)
			worktreeRemoved = true
		}
		if !branchRemoved {
			deleteLocalBranch(context.Background(), absRepoDir, branchName)
			branchRemoved = true
		}
		receipt.WorktreePurged = worktreeRemoved
		receipt.BranchPurged = branchRemoved
	}

	// Safety net: fail-closed cleanup if any unexpected exit/panic occurs before commit.
	committed := false
	defer func() {
		if !committed {
			purgeAll()
		}
	}()

	verifyFn := r.cfg.Verify
	if verifyFn == nil {
		verifyFn = DefaultVerifyFunc
	}

	var prevFailureOut string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		receipt.Attempts = attempt

		attemptRes, fixErr := r.cfg.Fixer.AttemptFix(ctx, FixRequest{
			Incident:           inc,
			WorktreeDir:        worktreeDir,
			BranchName:         branchName,
			BaseSHA:            baseSHA,
			Attempt:            attempt,
			MaxAttempts:        maxAttempts,
			PreviousFailureOut: prevFailureOut,
		})
		if fixErr != nil {
			receipt.Status = StatusAborted
			receipt.AttemptLogs = append(receipt.AttemptLogs, AttemptLog{
				Attempt:      attempt,
				FixerSummary: SanitizeOutput(attemptRes.Summary, 512),
				FenceError:   SanitizeOutput(fixErr.Error(), 512),
			})
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, fixErr
		}

		// Verify fixer did not tamper with branch or HEAD inside the worktree.
		if err := verifyWorktreeHeadUnchanged(ctx, worktreeDir, branchName, baseSHA); err != nil {
			receipt.Status = StatusFenceAborted
			receipt.FenceViolation = err.Error()
			receipt.AttemptLogs = append(receipt.AttemptLogs, AttemptLog{
				Attempt:      attempt,
				FixerSummary: SanitizeOutput(attemptRes.Summary, 512),
				FencePassed:  false,
				FenceError:   err.Error(),
			})
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, err
		}

		// Mechanical diff fence (hardcoded, non-overridable).
		fenceReport, fenceErr := EvaluateWorktreeFence(ctx, worktreeDir, baseSHA)
		if fenceErr != nil {
			receipt.Status = StatusFenceAborted
			receipt.FenceViolation = fenceErr.Error()
			receipt.AttemptLogs = append(receipt.AttemptLogs, AttemptLog{
				Attempt:      attempt,
				FixerSummary: SanitizeOutput(attemptRes.Summary, 512),
				FencePassed:  false,
				FenceError:   fenceErr.Error(),
			})
			// Fail-closed: immediately abort and purge worktree + branch.
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, fenceErr
		}

		// Verification gate.
		verifyOut, verifyErr := verifyFn(ctx, worktreeDir)
		safeVerifyOut := SanitizeOutput(verifyOut, DefaultMaxVerifyLogBytes)
		if verifyErr != nil {
			errLine := SanitizeOutput(verifyErr.Error(), 512)
			combinedFailure := strings.TrimSpace(safeVerifyOut + "\n" + errLine)
			prevFailureOut = SanitizeOutput(combinedFailure, DefaultMaxVerifyLogBytes)

			receipt.AttemptLogs = append(receipt.AttemptLogs, AttemptLog{
				Attempt:      attempt,
				FixerSummary: SanitizeOutput(attemptRes.Summary, 512),
				FencePassed:  true,
				VerifyPassed: false,
				VerifyOutput: prevFailureOut,
			})

			if attempt >= maxAttempts {
				receipt.Status = StatusCircuitBreakerTripped
				purgeAll()
				receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
				_ = writeReceiptFile(receiptPath, receipt)
				return receipt, fmt.Errorf("%w: failed %d consecutive verification attempts", ErrCircuitBreakerTripped, maxAttempts)
			}
			continue
		}

		// Verification passed! Stage all changes and run TOCTOU staged fence guard before commit.
		if _, err := runGitBytes(ctx, worktreeDir, "add", "-A"); err != nil {
			receipt.Status = StatusAborted
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, fmt.Errorf("stage worktree changes: %w", err)
		}

		if err := verifyWorktreeHeadUnchanged(ctx, worktreeDir, branchName, baseSHA); err != nil {
			receipt.Status = StatusFenceAborted
			receipt.FenceViolation = err.Error()
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, err
		}

		stagedReport, stagedErr := EvaluateStagedFence(ctx, worktreeDir, baseSHA)
		if stagedErr != nil {
			receipt.Status = StatusFenceAborted
			receipt.FenceViolation = stagedErr.Error()
			receipt.AttemptLogs = append(receipt.AttemptLogs, AttemptLog{
				Attempt:      attempt,
				FixerSummary: SanitizeOutput(attemptRes.Summary, 512),
				FencePassed:  false,
				FenceError:   stagedErr.Error(),
				VerifyPassed: true,
			})
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, stagedErr
		}

		commitMsg := buildCommitMessage(inc, attemptRes.Summary)
		if _, err := runGitBytes(ctx, worktreeDir,
			"-c", "user.name=Studio Hub Autofix",
			"-c", "user.email=autofix@studio-hub.local",
			"-c", "commit.gpgsign=false",
			"commit", "--no-verify", "-m", commitMsg,
		); err != nil {
			receipt.Status = StatusAborted
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, fmt.Errorf("commit autofix branch: %w", err)
		}

		commitSHA, err := gitRevParseCommit(ctx, worktreeDir, "HEAD")
		if err != nil {
			receipt.Status = StatusAborted
			purgeAll()
			receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			_ = writeReceiptFile(receiptPath, receipt)
			return receipt, fmt.Errorf("read autofix commit sha: %w", err)
		}

		// Commit succeeded on autofix/<incident_id>. Remove temp worktree directory while
		// preserving the local autofix branch for human PR review (NEVER merge or push).
		committed = true
		removeWorktreeDir(context.Background(), absRepoDir, worktreeDir)
		worktreeRemoved = true

		receipt.Status = StatusReadyForReview
		receipt.CommitSHA = commitSHA
		receipt.ChangedFiles = stagedReport.ChangedFiles
		receipt.RegressionTestFiles = stagedReport.RegressionTestFiles
		receipt.ProductionFiles = stagedReport.ProductionFiles
		receipt.WorktreePurged = worktreeRemoved
		receipt.BranchPurged = false
		receipt.AttemptLogs = append(receipt.AttemptLogs, AttemptLog{
			Attempt:      attempt,
			FixerSummary: SanitizeOutput(attemptRes.Summary, 512),
			FencePassed:  true,
			VerifyPassed: true,
			VerifyOutput: safeVerifyOut,
		})
		receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)

		// Cross-check fence report consistency.
		if len(receipt.ChangedFiles) == 0 {
			receipt.ChangedFiles = fenceReport.ChangedFiles
		}

		if err := writeReceiptFile(receiptPath, receipt); err != nil {
			return receipt, fmt.Errorf("write autofix receipt: %w", err)
		}
		return receipt, nil
	}

	// Unreachable due to attempt >= maxAttempts check above, kept fail-closed defensively.
	receipt.Status = StatusCircuitBreakerTripped
	purgeAll()
	receipt.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	_ = writeReceiptFile(receiptPath, receipt)
	return receipt, ErrCircuitBreakerTripped
}

// DefaultVerifyFunc runs scripts/check.ps1 -Fast followed by scripts/check.ps1 -All
// inside the isolated worktree with STUDIO_NO_SPEND=1.
func DefaultVerifyFunc(ctx context.Context, worktreeDir string) (string, error) {
	scriptPath := filepath.Join(worktreeDir, "scripts", "check.ps1")
	var combined bytes.Buffer

	for _, flag := range []string{"-Fast", "-All"} {
		shell := "powershell"
		args := []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath, flag}
		if runtime.GOOS != "windows" {
			shell = "pwsh"
		}
		cmd := exec.CommandContext(ctx, shell, args...)
		cmd.Dir = worktreeDir
		cmd.Env = buildSafeSubprocessEnv(true, nil)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		combined.WriteString(fmt.Sprintf("=== check.ps1 %s ===\n", flag))
		combined.Write(out.Bytes())
		combined.WriteByte('\n')
		if err != nil {
			return combined.String(), fmt.Errorf("check.ps1 %s failed: %w", flag, err)
		}
	}
	return combined.String(), nil
}

// CommandVerifyFunc wraps a custom verification command string (executable + args).
func CommandVerifyFunc(command string, args ...string) VerifyFunc {
	return func(ctx context.Context, worktreeDir string) (string, error) {
		cmd := exec.CommandContext(ctx, command, args...)
		cmd.Dir = worktreeDir
		cmd.Env = buildSafeSubprocessEnv(true, nil)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		return out.String(), err
	}
}

func buildCommitMessage(inc Incident, summary string) string {
	headline := fmt.Sprintf("autofix(%s): resolve %s", inc.IncidentID, safeSingleLine(inc.PanicType, "incident"))
	var b strings.Builder
	b.WriteString(headline)
	b.WriteString("\n\n")
	if inc.RequestID != "" {
		b.WriteString("Request-ID: ")
		b.WriteString(safeSingleLine(inc.RequestID, ""))
		b.WriteByte('\n')
	}
	if summary != "" {
		b.WriteString("Summary: ")
		b.WriteString(safeSingleLine(SanitizeOutput(summary, 200), ""))
		b.WriteByte('\n')
	}
	b.WriteString("Generated-By: studio-hub/cmd/autofix (fenced worktree; human review required)\n")
	return b.String()
}

func safeSingleLine(s, fallback string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	if len(s) > 120 {
		return s[:120]
	}
	return s
}

func verifyWorktreeHeadUnchanged(ctx context.Context, worktreeDir, expectedBranch, expectedBaseSHA string) error {
	branchRaw, err := runGitBytes(ctx, worktreeDir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return fmt.Errorf("%w: detached or invalid HEAD in worktree", ErrWorktreeHistoryTampered)
	}
	gotBranch := strings.TrimSpace(string(branchRaw))
	if gotBranch != expectedBranch {
		return fmt.Errorf("%w: expected branch %q, got %q", ErrWorktreeHistoryTampered, expectedBranch, gotBranch)
	}

	headSHA, err := gitRevParseCommit(ctx, worktreeDir, "HEAD")
	if err != nil {
		return fmt.Errorf("%w: resolve worktree HEAD: %v", ErrWorktreeHistoryTampered, err)
	}
	if !strings.EqualFold(headSHA, expectedBaseSHA) {
		return fmt.Errorf("%w: worktree HEAD moved from %s to %s", ErrWorktreeHistoryTampered, expectedBaseSHA, headSHA)
	}
	return nil
}

func gitRevParseCommit(ctx context.Context, dir, ref string) (string, error) {
	out, err := runGitBytes(ctx, dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitBranchExists(ctx context.Context, dir, branch string) bool {
	_, err := runGitBytes(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func removeWorktreeDir(ctx context.Context, repoDir, worktreeDir string) {
	// Unlink any symlinks or Windows NTFS junctions before calling git worktree remove,
	// because git for Windows can follow NTFS junctions during recursive removal.
	unlinkReparsePointsInDir(worktreeDir)
	_, _ = runGitBytes(ctx, repoDir, "worktree", "remove", "--force", worktreeDir)
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := os.Stat(worktreeDir); os.IsNotExist(err) {
			break
		}
		unlinkReparsePointsInDir(worktreeDir)
		if err := os.RemoveAll(worktreeDir); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, _ = runGitBytes(ctx, repoDir, "worktree", "prune")
}

func unlinkReparsePointsInDir(root string) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return
	}
	realRoot = filepath.Clean(realRoot)

	var walk func(dir string)
	walk = func(dir string) {
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.EqualFold(name, ".git") {
				continue
			}
			full := filepath.Join(dir, name)
			fi, lerr := os.Lstat(full)
			if lerr != nil {
				continue
			}
			isReparse := fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
			if !isReparse && fi.IsDir() {
				resolved, serr := filepath.EvalSymlinks(full)
				if serr != nil || !sameResolvedPath(resolved, full) {
					isReparse = true
				}
			}
			if isReparse {
				_ = os.Remove(full)
				continue
			}
			if fi.IsDir() {
				walk(full)
			}
		}
	}
	walk(realRoot)
}

func deleteLocalBranch(ctx context.Context, repoDir, branchName string) {
	_, _ = runGitBytes(ctx, repoDir, "branch", "-D", branchName)
}

func writeReceiptFile(path string, receipt Receipt) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o600)
}

func isContainedPath(baseDir, targetPath string) bool {
	rel, err := filepath.Rel(baseDir, targetPath)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." {
		return false
	}
	slashRel := filepath.ToSlash(rel)
	return !strings.HasPrefix(slashRel, "../") && !filepath.IsAbs(rel)
}

func buildSafeSubprocessEnv(noSpend bool, extra map[string]string) []string {
	blockedPrefixes := []string{
		"STUDIO_ADMIN_TOKEN=",
		"STUDIO_WORKER_SECRET=",
		"STUDIO_PG_PASSWORD=",
		"STUDIO_REDIS_PASSWORD=",
		"STUDIO_S3_SECRET_KEY=",
		"STUDIO_S3_ACCESS_KEY=",
		"STUDIO_DATABASE_URL=",
	}
	if noSpend {
		blockedPrefixes = append(blockedPrefixes,
			"STUDIO_NO_SPEND=",
			"OPENAI_API_KEY=",
			"ANTHROPIC_API_KEY=",
			"GEMINI_API_KEY=",
			"GOOGLE_API_KEY=",
			"KLING_API_KEY=",
			"RUNWAY_API_KEY=",
			"SEEDANCE_API_KEY=",
			"VIDU_API_KEY=",
			"PIKA_API_KEY=",
			"MINIMAX_API_KEY=",
			"ELEVENLABS_API_KEY=",
			"SUNO_API_KEY=",
			"DEEPSEEK_API_KEY=",
			"OPENROUTER_API_KEY=",
			"AZURE_OPENAI_API_KEY=",
		)
	}
	for k := range extra {
		blockedPrefixes = append(blockedPrefixes, strings.ToUpper(k)+"=")
	}

	env := make([]string, 0, len(os.Environ())+len(extra)+2)
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		skip := false
		for _, prefix := range blockedPrefixes {
			if strings.HasPrefix(upper, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			env = append(env, kv)
		}
	}
	if noSpend {
		env = append(env, "STUDIO_NO_SPEND=1")
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}
