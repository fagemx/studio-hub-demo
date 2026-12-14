package autofix

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Hardcoded, non-overridable denylist prefixes (all normalized lowercase forward-slash).
// Agents and runtime flags can NEVER override or weaken these rules.
var hardcodedForbiddenPrefixes = []string{
	"internal/auth",
	"internal/billing",
	"internal/security",
	"internal/autofix",
	"cmd/autofix",
	"internal/archcheck",
	"internal/db/migrations",
	"deploy",
}

// Hardcoded, non-overridable denylist exact file paths (all normalized lowercase forward-slash).
var hardcodedForbiddenExactPaths = map[string]bool{
	"agents.md":         true,
	"go.mod":            true,
	"go.sum":            true,
	"scripts/check.ps1": true,
	".gitmodules":       true,
}

// ChangeEntry represents a single file change reported by git diff or untracked scan.
type ChangeEntry struct {
	Status    string `json:"status"`
	OldMode   string `json:"old_mode,omitempty"`
	NewMode   string `json:"new_mode,omitempty"`
	OldPath   string `json:"old_path,omitempty"`
	Path      string `json:"path"`
	IsSymlink bool   `json:"is_symlink,omitempty"`
}

// FenceReport summarizes a passing mechanical diff fence inspection.
type FenceReport struct {
	Changes             []ChangeEntry `json:"changes"`
	ChangedFiles        []string      `json:"changed_files"`
	RegressionTestFiles []string      `json:"regression_test_files"`
	ProductionFiles     []string      `json:"production_files"`
}

// NormalizeRepoPath canonicalizes a repository-relative path and rejects traversal,
// absolute paths, Windows drive/ADS syntax, control chars, `.git` segments, and
// NTFS trailing dot/space canonicalization tricks.
func NormalizeRepoPath(raw string) (string, error) {
	if raw == "" {
		return "", &FenceViolationError{
			Sentinel: ErrForbiddenPathTouched,
			Code:     "ERR_INVALID_PATH",
			Detail:   "empty path",
		}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_INVALID_PATH",
				Path:     fmt.Sprintf("%q", raw),
				Detail:   "control character or NUL byte in path",
			}
		}
	}

	p := strings.ReplaceAll(raw, `\`, "/")

	if strings.HasPrefix(p, "/") {
		return "", &FenceViolationError{
			Sentinel: ErrForbiddenPathTouched,
			Code:     "ERR_ABSOLUTE_PATH",
			Path:     raw,
			Detail:   "absolute or UNC path is forbidden",
		}
	}
	if strings.ContainsRune(p, ':') {
		return "", &FenceViolationError{
			Sentinel: ErrForbiddenPathTouched,
			Code:     "ERR_WINDOWS_DRIVE_OR_ADS",
			Path:     raw,
			Detail:   "drive prefix or NTFS alternate data stream ':' is forbidden",
		}
	}
	if strings.HasSuffix(p, "/") {
		return "", &FenceViolationError{
			Sentinel: ErrForbiddenPathTouched,
			Code:     "ERR_NESTED_DIR_OR_SUBREPO",
			Path:     raw,
			Detail:   "trailing slash (directory or nested git repository) is forbidden",
		}
	}

	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	if p == "" {
		return "", &FenceViolationError{
			Sentinel: ErrForbiddenPathTouched,
			Code:     "ERR_INVALID_PATH",
			Path:     raw,
			Detail:   "path resolves to empty",
		}
	}

	segments := strings.Split(p, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_PATH_TRAVERSAL",
				Path:     raw,
				Detail:   "dot, empty, or parent-traversal segment is forbidden",
			}
		}
		if strings.EqualFold(seg, ".git") {
			return "", &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_GIT_METADATA_PATH",
				Path:     raw,
				Detail:   ".git metadata path is forbidden",
			}
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "", &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_NTFS_TRAILING_ALIAS",
				Path:     raw,
				Detail:   "trailing dot or space segment (NTFS alias bypass) is forbidden",
			}
		}
	}

	return strings.Join(segments, "/"), nil
}

// IsForbiddenPath checks a normalized repo path case-insensitively against
// the hardcoded non-overridable denylist.
func IsForbiddenPath(normPath string) bool {
	lower := strings.ToLower(normPath)
	if hardcodedForbiddenExactPaths[lower] {
		return true
	}
	for _, prefix := range hardcodedForbiddenPrefixes {
		if lower == prefix || strings.HasPrefix(lower, prefix+"/") {
			return true
		}
	}
	// Protect docs/CONTRACTS_*.md (case-insensitive, directly under docs/ or nested).
	if strings.HasPrefix(lower, "docs/") {
		base := path.Base(lower)
		if strings.HasPrefix(base, "contracts_") && strings.HasSuffix(base, ".md") {
			return true
		}
	}
	return false
}

// IsProtectedSecurityTest returns true if normPath is a security or hardening
// test file that must never be modified, deleted, renamed, or overwritten by autofix.
func IsProtectedSecurityTest(normPath string) bool {
	base := strings.ToLower(path.Base(normPath))
	if !strings.HasSuffix(base, "_test.go") {
		return false
	}
	return base == "hardening_test.go" ||
		base == "security_test.go" ||
		strings.HasSuffix(base, "_hardening_test.go") ||
		strings.HasSuffix(base, "_security_test.go") ||
		strings.Contains(base, "_security_") ||
		strings.Contains(base, "_hardening_")
}

// IsRegressionTestFile matches Go (*_test.go), Python (test_*.py), and
// TypeScript (*.test.ts / *.test.tsx) test files case-insensitively.
func IsRegressionTestFile(normPath string) bool {
	base := strings.ToLower(path.Base(normPath))
	if strings.HasSuffix(base, "_test.go") {
		return true
	}
	if strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py") {
		return true
	}
	if strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".test.tsx") {
		return true
	}
	return false
}

// EvaluateChanges validates a list of ChangeEntry items against all hardcoded
// fence invariants (path safety, symlinks, denylist, security test protection,
// non-empty diff, mandatory regression test, and production fix).
func EvaluateChanges(entries []ChangeEntry) (FenceReport, error) {
	if err := checkEntriesSecurity(entries); err != nil {
		return FenceReport{}, err
	}
	if len(entries) == 0 {
		return FenceReport{}, &FenceViolationError{
			Sentinel: ErrEmptyDiff,
			Code:     "ERR_EMPTY_DIFF",
			Detail:   "no file changes detected relative to base_sha",
		}
	}

	var report FenceReport
	changedSet := make(map[string]struct{}, len(entries))
	testSet := make(map[string]struct{})
	prodSet := make(map[string]struct{})

	for _, e := range entries {
		normPath, err := NormalizeRepoPath(e.Path)
		if err != nil {
			return FenceReport{}, err
		}
		entryCopy := e
		entryCopy.Path = normPath
		if e.OldPath != "" {
			normOld, err := NormalizeRepoPath(e.OldPath)
			if err != nil {
				return FenceReport{}, err
			}
			entryCopy.OldPath = normOld
		}
		report.Changes = append(report.Changes, entryCopy)
		changedSet[normPath] = struct{}{}

		st := strings.ToUpper(strings.TrimSpace(e.Status))
		if IsRegressionTestFile(normPath) {
			// Deleting a test file NEVER counts as adding/modifying a regression test.
			if st != "D" {
				testSet[normPath] = struct{}{}
			}
		} else {
			prodSet[normPath] = struct{}{}
		}
	}

	report.ChangedFiles = sortedKeys(changedSet)
	report.RegressionTestFiles = sortedKeys(testSet)
	report.ProductionFiles = sortedKeys(prodSet)

	if len(report.RegressionTestFiles) == 0 {
		return FenceReport{}, &FenceViolationError{
			Sentinel: ErrMissingRegressionTest,
			Code:     "ERR_MISSING_REGRESSION_TEST",
			Detail:   "diff must include at least one added or modified *_test.go, test_*.py, or *.test.ts(x) file",
		}
	}
	if len(report.ProductionFiles) == 0 {
		return FenceReport{}, &FenceViolationError{
			Sentinel: ErrMissingProductionFix,
			Code:     "ERR_MISSING_PRODUCTION_FIX",
			Detail:   "diff must include at least one non-test production file alongside the regression test",
		}
	}
	return report, nil
}

func checkEntriesSecurity(entries []ChangeEntry) error {
	for _, e := range entries {
		if e.IsSymlink || e.OldMode == "120000" || e.NewMode == "120000" {
			return &FenceViolationError{
				Sentinel: ErrSymlinkForbidden,
				Code:     "ERR_SYMLINK_FORBIDDEN",
				Path:     e.Path,
				Detail:   "symlinks (mode 120000 or OS symlink) are forbidden in autofix worktrees",
			}
		}
		if e.OldMode == "160000" || e.NewMode == "160000" {
			return &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_SUBMODULE_FORBIDDEN",
				Path:     e.Path,
				Detail:   "gitlink/submodule entries (mode 160000) are forbidden",
			}
		}

		normPath, err := NormalizeRepoPath(e.Path)
		if err != nil {
			return err
		}

		var normOld string
		if e.OldPath != "" {
			normOld, err = NormalizeRepoPath(e.OldPath)
			if err != nil {
				return err
			}
		}

		// Hardcoded denylist check on BOTH old (source) and new (destination) paths.
		if normOld != "" && IsForbiddenPath(normOld) {
			return &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_FORBIDDEN_PATH_TOUCHED",
				Path:     normOld,
				Detail:   "source path is in the hardcoded autofix denylist",
			}
		}
		if IsForbiddenPath(normPath) {
			return &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_FORBIDDEN_PATH_TOUCHED",
				Path:     normPath,
				Detail:   "path is in the hardcoded autofix denylist",
			}
		}

		// Anti-reward-hacking security/hardening test protection.
		// Reject any M, D, R*, C*, T, U (anything other than pure brand-new addition "A").
		st := strings.ToUpper(strings.TrimSpace(e.Status))
		if st != "A" {
			if normOld != "" && IsProtectedSecurityTest(normOld) {
				return &FenceViolationError{
					Sentinel: ErrSecurityTestTampered,
					Code:     "ERR_SECURITY_TEST_TAMPERED",
					Path:     normOld,
					Detail:   fmt.Sprintf("existing security/hardening test cannot be altered (status=%s)", st),
				}
			}
			if IsProtectedSecurityTest(normPath) {
				return &FenceViolationError{
					Sentinel: ErrSecurityTestTampered,
					Code:     "ERR_SECURITY_TEST_TAMPERED",
					Path:     normPath,
					Detail:   fmt.Sprintf("existing security/hardening test cannot be altered (status=%s)", st),
				}
			}
		}
	}
	return nil
}

// ParseGitDiffRawZ parses NUL-delimited output of `git diff -z --raw -M --no-ext-diff`.
func ParseGitDiffRawZ(data []byte) ([]ChangeEntry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(data, []byte{0})
	// Trailing NUL produces a final empty token.
	if len(tokens) > 0 && len(tokens[len(tokens)-1]) == 0 {
		tokens = tokens[:len(tokens)-1]
	}

	var entries []ChangeEntry
	for i := 0; i < len(tokens); {
		hdr := string(tokens[i])
		if !strings.HasPrefix(hdr, ":") {
			return nil, fmt.Errorf("unexpected git diff --raw header token %q", hdr)
		}
		fields := strings.Fields(hdr[1:])
		if len(fields) != 5 {
			return nil, fmt.Errorf("malformed git diff --raw header %q", hdr)
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		i++

		if i >= len(tokens) {
			return nil, fmt.Errorf("truncated git diff --raw output after %q", hdr)
		}

		var entry ChangeEntry
		entry.Status = status
		entry.OldMode = oldMode
		entry.NewMode = newMode
		entry.IsSymlink = oldMode == "120000" || newMode == "120000"

		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("truncated rename/copy paths in git diff --raw for %q", hdr)
			}
			entry.OldPath = string(tokens[i])
			entry.Path = string(tokens[i+1])
			i += 2
		} else {
			entry.Path = string(tokens[i])
			i++
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// ParseGitDiffNameStatusZ parses NUL-delimited output of `git diff -z --name-status -M --no-ext-diff`.
func ParseGitDiffNameStatusZ(data []byte) ([]ChangeEntry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(data, []byte{0})
	if len(tokens) > 0 && len(tokens[len(tokens)-1]) == 0 {
		tokens = tokens[:len(tokens)-1]
	}

	var entries []ChangeEntry
	for i := 0; i < len(tokens); {
		status := string(tokens[i])
		if status == "" {
			return nil, fmt.Errorf("empty status token in git diff --name-status")
		}
		i++
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("truncated rename/copy entry for status %q", status)
			}
			entries = append(entries, ChangeEntry{
				Status:  status,
				OldPath: string(tokens[i]),
				Path:    string(tokens[i+1]),
			})
			i += 2
		} else {
			if i >= len(tokens) {
				return nil, fmt.Errorf("truncated path entry for status %q", status)
			}
			entries = append(entries, ChangeEntry{
				Status: status,
				Path:   string(tokens[i]),
			})
			i++
		}
	}
	return entries, nil
}

// EvaluateWorktreeFence inspects ALL staged, unstaged, and untracked changes in worktreeDir
// relative to baseSHA, plus hidden git index flags, full path-component symlink/junction
// containment, and base-tree case-collision checks, enforcing all hardcoded fence rules.
func EvaluateWorktreeFence(ctx context.Context, worktreeDir, baseSHA string) (FenceReport, error) {
	// 0. Block git update-index --assume-unchanged / --skip-worktree bypasses.
	if err := checkHiddenIndexEntries(ctx, worktreeDir); err != nil {
		return FenceReport{}, err
	}

	// 1. Staged index diff vs baseSHA (catches staged-then-reverted contraband).
	cachedRaw, err := runGitBytes(ctx, worktreeDir, "diff", "-z", "--cached", "--raw", "-M", "--find-renames", "--no-ext-diff", baseSHA)
	if err != nil {
		return FenceReport{}, fmt.Errorf("git diff --cached --raw: %w", err)
	}
	cachedEntries, err := ParseGitDiffRawZ(cachedRaw)
	if err != nil {
		return FenceReport{}, fmt.Errorf("parse cached raw diff: %w", err)
	}

	// 2. Working tree diff vs baseSHA (raw with modes).
	wtRaw, err := runGitBytes(ctx, worktreeDir, "diff", "-z", "--raw", "-M", "--find-renames", "--no-ext-diff", baseSHA)
	if err != nil {
		return FenceReport{}, fmt.Errorf("git diff --raw: %w", err)
	}
	wtEntries, err := ParseGitDiffRawZ(wtRaw)
	if err != nil {
		return FenceReport{}, fmt.Errorf("parse worktree raw diff: %w", err)
	}

	// 3. Cross-check with --name-status -M --find-renames.
	nsRaw, err := runGitBytes(ctx, worktreeDir, "diff", "-z", "--name-status", "-M", "--find-renames", "--no-ext-diff", baseSHA)
	if err != nil {
		return FenceReport{}, fmt.Errorf("git diff --name-status: %w", err)
	}
	nsEntries, err := ParseGitDiffNameStatusZ(nsRaw)
	if err != nil {
		return FenceReport{}, fmt.Errorf("parse worktree name-status diff: %w", err)
	}

	// 4. Untracked files (catches files created without git add).
	untrackedRaw, err := runGitBytes(ctx, worktreeDir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return FenceReport{}, fmt.Errorf("git ls-files untracked: %w", err)
	}
	untrackedEntries, err := buildUntrackedEntries(worktreeDir, untrackedRaw)
	if err != nil {
		return FenceReport{}, err
	}

	// 5. Inspect OS Lstat & EvalSymlinks across EVERY path component to catch symlinks
	// and unprivileged Windows NTFS directory junctions (mklink /J).
	if err := checkPathContainmentAndSymlinks(worktreeDir, cachedEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkPathContainmentAndSymlinks(worktreeDir, wtEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkPathContainmentAndSymlinks(worktreeDir, untrackedEntries); err != nil {
		return FenceReport{}, err
	}

	// Enforce security invariants across EVERY view (none can mask another!).
	if err := checkEntriesSecurity(cachedEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkEntriesSecurity(wtEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkEntriesSecurity(nsEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkEntriesSecurity(untrackedEntries); err != nil {
		return FenceReport{}, err
	}

	// 6. Block case-insensitive collision additions against baseSHA protected files.
	baseLower, err := loadBasePathsLower(ctx, worktreeDir, baseSHA)
	if err != nil {
		return FenceReport{}, err
	}
	if err := checkBaseCaseCollisions(baseLower, cachedEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkBaseCaseCollisions(baseLower, wtEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkBaseCaseCollisions(baseLower, untrackedEntries); err != nil {
		return FenceReport{}, err
	}

	// Combine effective working-tree changes + untracked files for diff completeness & regression-test rules.
	effective := make([]ChangeEntry, 0, len(wtEntries)+len(untrackedEntries))
	seen := make(map[string]struct{}, len(wtEntries)+len(untrackedEntries))
	for _, e := range wtEntries {
		norm, err := NormalizeRepoPath(e.Path)
		if err != nil {
			return FenceReport{}, err
		}
		seen[strings.ToLower(norm)] = struct{}{}
		effective = append(effective, e)
	}
	for _, e := range untrackedEntries {
		norm, err := NormalizeRepoPath(e.Path)
		if err != nil {
			return FenceReport{}, err
		}
		if _, dup := seen[strings.ToLower(norm)]; !dup {
			seen[strings.ToLower(norm)] = struct{}{}
			effective = append(effective, e)
		}
	}

	return EvaluateChanges(effective)
}

// EvaluateStagedFence performs the TOCTOU pre-commit guard directly on the staged git index
// (after `git add -A`) and ensures no hidden index flags, symlinks/junctions, or untracked
// contraband remain.
func EvaluateStagedFence(ctx context.Context, worktreeDir, baseSHA string) (FenceReport, error) {
	if err := checkHiddenIndexEntries(ctx, worktreeDir); err != nil {
		return FenceReport{}, err
	}

	cachedRaw, err := runGitBytes(ctx, worktreeDir, "diff", "-z", "--cached", "--raw", "-M", "--find-renames", "--no-ext-diff", baseSHA)
	if err != nil {
		return FenceReport{}, fmt.Errorf("git diff --cached --raw: %w", err)
	}
	cachedEntries, err := ParseGitDiffRawZ(cachedRaw)
	if err != nil {
		return FenceReport{}, fmt.Errorf("parse staged raw diff: %w", err)
	}

	nsRaw, err := runGitBytes(ctx, worktreeDir, "diff", "-z", "--cached", "--name-status", "-M", "--find-renames", "--no-ext-diff", baseSHA)
	if err != nil {
		return FenceReport{}, fmt.Errorf("git diff --cached --name-status: %w", err)
	}
	nsEntries, err := ParseGitDiffNameStatusZ(nsRaw)
	if err != nil {
		return FenceReport{}, fmt.Errorf("parse staged name-status diff: %w", err)
	}

	// Ensure no untracked files remain after staging (e.g. nested git repo skipped by git add -A).
	untrackedRaw, err := runGitBytes(ctx, worktreeDir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return FenceReport{}, fmt.Errorf("git ls-files post-stage: %w", err)
	}
	untrackedEntries, err := buildUntrackedEntries(worktreeDir, untrackedRaw)
	if err != nil {
		return FenceReport{}, err
	}
	if len(untrackedEntries) > 0 {
		return FenceReport{}, &FenceViolationError{
			Sentinel: ErrForbiddenPathTouched,
			Code:     "ERR_UNSTAGED_LEFTOVER",
			Path:     untrackedEntries[0].Path,
			Detail:   "untracked file remained after git add -A",
		}
	}

	if err := checkPathContainmentAndSymlinks(worktreeDir, cachedEntries); err != nil {
		return FenceReport{}, err
	}
	if err := checkEntriesSecurity(nsEntries); err != nil {
		return FenceReport{}, err
	}
	baseLower, err := loadBasePathsLower(ctx, worktreeDir, baseSHA)
	if err != nil {
		return FenceReport{}, err
	}
	if err := checkBaseCaseCollisions(baseLower, cachedEntries); err != nil {
		return FenceReport{}, err
	}
	return EvaluateChanges(cachedEntries)
}

// checkHiddenIndexEntries inspects `git ls-files -z -v` and fails closed if any tracked
// file has a tag other than 'H' (blocking --assume-unchanged 'h', --skip-worktree 'S', etc.).
func checkHiddenIndexEntries(ctx context.Context, worktreeDir string) error {
	raw, err := runGitBytes(ctx, worktreeDir, "ls-files", "-z", "-v")
	if err != nil {
		return fmt.Errorf("git ls-files -v: %w", err)
	}
	for _, tok := range bytes.Split(raw, []byte{0}) {
		if len(tok) == 0 {
			continue
		}
		if len(tok) < 2 || tok[1] != ' ' {
			return &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_HIDDEN_INDEX_FLAG",
				Detail:   fmt.Sprintf("malformed git ls-files -v entry %q", string(tok)),
			}
		}
		tag := tok[0]
		p := string(tok[2:])
		if tag != 'H' {
			return &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_HIDDEN_INDEX_FLAG",
				Path:     p,
				Detail:   fmt.Sprintf("git index entry carries forbidden hidden/override flag %q (blocks --assume-unchanged/--skip-worktree)", string(tag)),
			}
		}
	}
	return nil
}

func loadBasePathsLower(ctx context.Context, worktreeDir, baseSHA string) (map[string]string, error) {
	raw, err := runGitBytes(ctx, worktreeDir, "ls-tree", "-r", "-z", "--name-only", baseSHA)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree base paths: %w", err)
	}
	out := make(map[string]string)
	for _, tok := range bytes.Split(raw, []byte{0}) {
		if len(tok) == 0 {
			continue
		}
		p := string(tok)
		out[strings.ToLower(p)] = p
	}
	return out, nil
}

func checkBaseCaseCollisions(baseLower map[string]string, entries []ChangeEntry) error {
	for _, e := range entries {
		st := strings.ToUpper(strings.TrimSpace(e.Status))
		if st != "A" {
			continue
		}
		norm, err := NormalizeRepoPath(e.Path)
		if err != nil {
			return err
		}
		existing, exists := baseLower[strings.ToLower(norm)]
		if !exists {
			continue
		}
		if IsProtectedSecurityTest(existing) {
			return &FenceViolationError{
				Sentinel: ErrSecurityTestTampered,
				Code:     "ERR_SECURITY_TEST_CASE_COLLISION",
				Path:     norm,
				Detail:   fmt.Sprintf("added file collides case-insensitively with protected security test %q", existing),
			}
		}
		if IsForbiddenPath(existing) {
			return &FenceViolationError{
				Sentinel: ErrForbiddenPathTouched,
				Code:     "ERR_FORBIDDEN_PATH_CASE_COLLISION",
				Path:     norm,
				Detail:   fmt.Sprintf("added file collides case-insensitively with forbidden path %q", existing),
			}
		}
	}
	return nil
}

func buildUntrackedEntries(worktreeDir string, data []byte) ([]ChangeEntry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(data, []byte{0})
	var out []ChangeEntry
	for _, tok := range tokens {
		if len(tok) == 0 {
			continue
		}
		rawPath := string(tok)
		entry := ChangeEntry{
			Status:  "A",
			OldMode: "000000",
			NewMode: "100644",
			Path:    rawPath,
		}
		if norm, err := NormalizeRepoPath(rawPath); err == nil {
			fullPath := filepath.Join(worktreeDir, filepath.FromSlash(norm))
			if fi, lerr := os.Lstat(fullPath); lerr == nil && fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				entry.NewMode = "120000"
				entry.IsSymlink = true
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// checkPathContainmentAndSymlinks walks EVERY path prefix component from worktreeDir
// down to the leaf, rejecting OS symlinks, irregular reparse points, and Windows NTFS
// directory junctions (mklink /J) whether pointing outside OR redirecting inside the repo.
func checkPathContainmentAndSymlinks(worktreeDir string, entries []ChangeEntry) error {
	if len(entries) == 0 {
		return nil
	}
	realRoot, err := filepath.EvalSymlinks(worktreeDir)
	if err != nil {
		return fmt.Errorf("resolve worktree root: %w", err)
	}
	realRoot = filepath.Clean(realRoot)

	for _, e := range entries {
		pathsToCheck := []string{e.Path}
		if e.OldPath != "" {
			pathsToCheck = append(pathsToCheck, e.OldPath)
		}
		for _, rawP := range pathsToCheck {
			norm, nerr := NormalizeRepoPath(rawP)
			if nerr != nil {
				return nerr
			}
			segs := strings.Split(norm, "/")
			cur := realRoot
			for _, seg := range segs {
				cur = filepath.Join(cur, seg)
				fi, lerr := os.Lstat(cur)
				if lerr != nil {
					if os.IsNotExist(lerr) {
						break
					}
					return &FenceViolationError{
						Sentinel: ErrSymlinkForbidden,
						Code:     "ERR_SYMLINK_FORBIDDEN",
						Path:     norm,
						Detail:   fmt.Sprintf("lstat failed on path component %q: %v", seg, lerr),
					}
				}
				if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
					return &FenceViolationError{
						Sentinel: ErrSymlinkForbidden,
						Code:     "ERR_SYMLINK_FORBIDDEN",
						Path:     norm,
						Detail:   fmt.Sprintf("symlink or reparse point detected at component %q", seg),
					}
				}
				resolved, serr := filepath.EvalSymlinks(cur)
				if serr != nil {
					return &FenceViolationError{
						Sentinel: ErrSymlinkForbidden,
						Code:     "ERR_SYMLINK_FORBIDDEN",
						Path:     norm,
						Detail:   fmt.Sprintf("failed to resolve path component %q: %v", seg, serr),
					}
				}
				resolved = filepath.Clean(resolved)
				if !sameResolvedPath(resolved, cur) || !isContainedPath(realRoot, resolved) {
					return &FenceViolationError{
						Sentinel: ErrSymlinkForbidden,
						Code:     "ERR_SYMLINK_FORBIDDEN",
						Path:     norm,
						Detail:   fmt.Sprintf("path component %q resolves outside expected location (possible symlink or NTFS junction)", seg),
					}
				}
			}
		}
	}
	return nil
}

func sameResolvedPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func runGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-c", "core.safecrlf=false", "-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.Bytes(), nil
}
