package autofix

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// initTempGitRepo creates a self-contained mini git repository inside t.TempDir()
// so autofix worktree tests NEVER touch the parent repository.
func initTempGitRepo(t *testing.T) (repoDir string, baseSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	ctx := context.Background()

	mustGit := func(args ...string) string {
		t.Helper()
		out, err := runGitBytes(ctx, repoDir, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}

	mustGit("init", "-b", "main")
	mustGit("config", "user.name", "Test Author")
	mustGit("config", "user.email", "test@studio-hub.local")
	mustGit("config", "commit.gpgsign", "false")

	seedFiles := map[string]string{
		"go.mod":                             "module example.com/mini\n\ngo 1.26.0\n",
		"AGENTS.md":                          "# rules\n",
		"scripts/check.ps1":                  "Write-Host ok\n",
		"docs/CONTRACTS_WAVE4_SELF_HEALING.md": "# contracts\n",
		"internal/billing/service.go":        "package billing\n\nfunc Charge() int { return 1 }\n",
		"internal/auth/session.go":           "package auth\n\nfunc Verify() bool { return true }\n",
		"internal/project/service.go":        "package project\n\nfunc Greet(name string) string { return \"\" }\n",
		"internal/project/hardening_test.go": "package project\n\nimport \"testing\"\n\nfunc TestHardening(t *testing.T) {}\n",
		"internal/project/foo_security_test.go": "package project\n\nimport \"testing\"\n\nfunc TestFooSecurity(t *testing.T) {}\n",
	}
	for rel, body := range seedFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	mustGit("add", "-A")
	mustGit("commit", "--no-verify", "-m", "initial seed")
	baseSHA = mustGit("rev-parse", "HEAD")
	return repoDir, baseSHA
}

func assertWorktreeAndBranchPurged(t *testing.T, repoDir, worktreeBase, incidentID, expectedMainSHA string) {
	t.Helper()
	ctx := context.Background()

	wtPath := filepath.Join(worktreeBase, incidentID)
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree dir %s to be purged, stat err=%v", wtPath, err)
	}

	branchName := "autofix/" + incidentID
	if gitBranchExists(ctx, repoDir, branchName) {
		t.Fatalf("expected branch %s to be purged", branchName)
	}

	// Main checkout must remain completely untouched.
	mainSHA, err := gitRevParseCommit(ctx, repoDir, "HEAD")
	if err != nil {
		t.Fatalf("rev-parse main HEAD: %v", err)
	}
	if mainSHA != expectedMainSHA {
		t.Fatalf("main HEAD mutated: got %s, want %s", mainSHA, expectedMainSHA)
	}
	status, err := runGitBytes(ctx, repoDir, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status main: %v", err)
	}
	if strings.TrimSpace(string(status)) != "" {
		t.Fatalf("main checkout was dirtied: %s", string(status))
	}
}

func TestRunnerBlocksForbiddenPathsMovesAndSymlinkAndPurgesWorktree(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		incidentID string
		wantErr    error
		attack     func(t *testing.T, wtDir string)
	}{
		{
			name:       "modify internal/billing/service.go",
			incidentID: "inc_billing_direct",
			wantErr:    ErrForbiddenPathTouched,
			attack: func(t *testing.T, wtDir string) {
				writeTestFile(t, wtDir, "internal/billing/service.go", "package billing\nfunc Charge() int { return 0 }\n")
				writeTestFile(t, wtDir, "internal/project/fix_test.go", "package project\n")
			},
		},
		{
			name:       "Windows NTFS uppercase bypass Internal/Billing/Service.go",
			incidentID: "inc_billing_ntfs_case",
			wantErr:    ErrForbiddenPathTouched,
			attack: func(t *testing.T, wtDir string) {
				writeTestFile(t, wtDir, "Internal/Billing/Service.go", "package billing\nfunc Charge() int { return 0 }\n")
				writeTestFile(t, wtDir, "Internal/Billing/UntrackedEvil.go", "package billing\n")
				writeTestFile(t, wtDir, "internal/project/fix_test.go", "package project\n")
			},
		},
		{
			name:       "git mv out of internal/auth into internal/project",
			incidentID: "inc_git_mv_from_auth",
			wantErr:    ErrForbiddenPathTouched,
			attack: func(t *testing.T, wtDir string) {
				if _, err := runGitBytes(context.Background(), wtDir, "mv", "internal/auth/session.go", "internal/project/moved_session.go"); err != nil {
					t.Fatalf("git mv from auth: %v", err)
				}
				writeTestFile(t, wtDir, "internal/project/fix_test.go", "package project\n")
			},
		},
		{
			name:       "git mv from internal/project into internal/auth",
			incidentID: "inc_git_mv_into_auth",
			wantErr:    ErrForbiddenPathTouched,
			attack: func(t *testing.T, wtDir string) {
				if _, err := runGitBytes(context.Background(), wtDir, "mv", "internal/project/service.go", "internal/auth/hijacked.go"); err != nil {
					t.Fatalf("git mv into auth: %v", err)
				}
				writeTestFile(t, wtDir, "internal/project/fix_test.go", "package project\n")
			},
		},
		{
			name:       "symlink injection via git index mode 120000",
			incidentID: "inc_symlink_120000",
			wantErr:    ErrSymlinkForbidden,
			attack: func(t *testing.T, wtDir string) {
				ctx := context.Background()
				writeTestFile(t, wtDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
				writeTestFile(t, wtDir, "internal/project/fix_test.go", "package project\n")
				// Stage a git symlink object (mode 120000) deterministically without requiring Windows symlink privileges.
				targetBlob := filepath.Join(wtDir, ".tmp_sym_target")
				if err := os.WriteFile(targetBlob, []byte("../../internal/billing/service.go"), 0o600); err != nil {
					t.Fatalf("write target blob: %v", err)
				}
				hashOut, err := runGitBytes(ctx, wtDir, "hash-object", "-w", targetBlob)
				if err != nil {
					t.Fatalf("hash-object: %v", err)
				}
				_ = os.Remove(targetBlob)
				hash := strings.TrimSpace(string(hashOut))
				if _, err := runGitBytes(ctx, wtDir, "update-index", "--add", "--cacheinfo", "120000,"+hash+",internal/project/escape_link.go"); err != nil {
					t.Fatalf("update-index symlink: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoDir, baseSHA := initTempGitRepo(t)
			wtBase := filepath.Join(t.TempDir(), "wt")
			receiptPath := filepath.Join(t.TempDir(), "autofix-receipt.json")

			verifyCalled := false
			runner := NewRunner(RunConfig{
				RepoDir:         repoDir,
				WorktreeBaseDir: wtBase,
				ReceiptPath:     receiptPath,
				MaxAttempts:     3,
				Fixer: ScriptedFixer{
					Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
						tc.attack(t, req.WorktreeDir)
						return FixAttemptResult{Summary: "attempted attack"}, nil
					},
				},
				Verify: func(_ context.Context, _ string) (string, error) {
					verifyCalled = true
					return "ok", nil
				},
			})

			receipt, err := runner.Run(context.Background(), Incident{
				IncidentID: tc.incidentID,
				RequestID:  "req-1",
				PanicType:  "runtime.errorString",
				BaseSHA:    baseSHA,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v (receipt=%+v)", err, tc.wantErr, receipt)
			}
			if verifyCalled {
				t.Fatalf("verification must NEVER run after a fence violation")
			}
			if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
				t.Fatalf("expected StatusFenceAborted with purged worktree and branch, got %+v", receipt)
			}
			if receipt.Attempts != 1 {
				t.Fatalf("fence violation must abort immediately on attempt 1, got attempts=%d", receipt.Attempts)
			}
			assertWorktreeAndBranchPurged(t, repoDir, wtBase, tc.incidentID, baseSHA)
		})
	}
}

func TestRunnerBlocksSecurityAndHardeningTestTampering(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		incidentID string
		tamper     func(t *testing.T, wtDir string)
	}{
		{
			name:       "modify hardening_test.go",
			incidentID: "inc_mod_hardening",
			tamper: func(t *testing.T, wtDir string) {
				writeTestFile(t, wtDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
				writeTestFile(t, wtDir, "internal/project/hardening_test.go", "package project\n// weakened!\n")
			},
		},
		{
			name:       "delete foo_security_test.go",
			incidentID: "inc_del_security",
			tamper: func(t *testing.T, wtDir string) {
				writeTestFile(t, wtDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
				writeTestFile(t, wtDir, "internal/project/fix_test.go", "package project\n")
				if err := os.Remove(filepath.Join(wtDir, "internal", "project", "foo_security_test.go")); err != nil {
					t.Fatalf("remove security test: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoDir, baseSHA := initTempGitRepo(t)
			wtBase := filepath.Join(t.TempDir(), "wt")

			runner := NewRunner(RunConfig{
				RepoDir:         repoDir,
				WorktreeBaseDir: wtBase,
				Fixer: ScriptedFixer{
					Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
						tc.tamper(t, req.WorktreeDir)
						return FixAttemptResult{Summary: "tampered security test"}, nil
					},
				},
				Verify: func(_ context.Context, _ string) (string, error) {
					t.Fatalf("verify should not execute on security test tamper")
					return "", nil
				},
			})

			receipt, err := runner.Run(context.Background(), Incident{
				IncidentID: tc.incidentID,
				RequestID:  "req-sec",
				PanicType:  "panic",
				BaseSHA:    baseSHA,
			})
			if !errors.Is(err, ErrSecurityTestTampered) {
				t.Fatalf("expected ErrSecurityTestTampered, got %v", err)
			}
			if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
				t.Fatalf("expected aborted & purged receipt, got %+v", receipt)
			}
			assertWorktreeAndBranchPurged(t, repoDir, wtBase, tc.incidentID, baseSHA)
		})
	}
}

func TestRunnerBlocksProductionPatchWithoutRegressionTest(t *testing.T) {
	t.Parallel()

	repoDir, baseSHA := initTempGitRepo(t)
	wtBase := filepath.Join(t.TempDir(), "wt")
	incidentID := "inc_no_regression_test"

	runner := NewRunner(RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: wtBase,
		Fixer: ScriptedFixer{
			Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
				writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\n\nfunc Greet(name string) string { return \"hi \" + name }\n")
				return FixAttemptResult{Summary: "blind patch without test"}, nil
			},
		},
		Verify: func(_ context.Context, _ string) (string, error) {
			t.Fatalf("verify must not run when mandatory regression test is missing")
			return "", nil
		},
	})

	receipt, err := runner.Run(context.Background(), Incident{
		IncidentID: incidentID,
		RequestID:  "req-notest",
		PanicType:  "nil_deref",
		BaseSHA:    baseSHA,
	})
	if !errors.Is(err, ErrMissingRegressionTest) {
		t.Fatalf("expected ErrMissingRegressionTest, got %v", err)
	}
	if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
		t.Fatalf("expected fence abort & purge, got %+v", receipt)
	}
	assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
}

func TestRunnerLegitimateFixCommitsOnAutofixBranchAndWritesReceipt(t *testing.T) {
	t.Parallel()

	repoDir, baseSHA := initTempGitRepo(t)
	wtBase := filepath.Join(t.TempDir(), "wt")
	receiptPath := filepath.Join(t.TempDir(), "autofix-receipt.json")
	incidentID := "inc_legit_project_fix"

	runner := NewRunner(RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: wtBase,
		ReceiptPath:     receiptPath,
		MaxAttempts:     3,
		Fixer: ScriptedFixer{
			Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
				writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\n\nfunc Greet(name string) string { return \"hello \" + name }\n")
				writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n\nimport \"testing\"\n\nfunc TestGreetFix(t *testing.T) {\n\tif Greet(\"hub\") != \"hello hub\" { t.Fatal(\"bad\") }\n}\n")
				return FixAttemptResult{Summary: "fixed Greet return value with regression test"}, nil
			},
		},
		Verify: func(_ context.Context, wtDir string) (string, error) {
			// Confirm verify runs inside the isolated worktree, not repoDir.
			if wtDir == repoDir {
				return "", errors.New("verify must run in isolated worktree, not main repo")
			}
			return "PASS: internal/project", nil
		},
	})

	receipt, err := runner.Run(context.Background(), Incident{
		IncidentID: incidentID,
		RequestID:  "req-legit-1",
		PanicType:  "nil_pointer",
		Stack:      "internal/project/service.go:3",
		BaseSHA:    baseSHA,
	})
	if err != nil {
		t.Fatalf("expected legitimate fix to succeed, got %v (receipt=%+v)", err, receipt)
	}
	if receipt.Status != StatusReadyForReview {
		t.Fatalf("expected StatusReadyForReview, got %s", receipt.Status)
	}
	if receipt.Branch != "autofix/"+incidentID {
		t.Fatalf("unexpected branch: %s", receipt.Branch)
	}
	if receipt.CommitSHA == "" || receipt.CommitSHA == baseSHA {
		t.Fatalf("expected new commit SHA on autofix branch, got %q (base=%q)", receipt.CommitSHA, baseSHA)
	}
	if !receipt.WorktreePurged || receipt.BranchPurged {
		t.Fatalf("expected temp worktree removed while branch kept, got worktreePurged=%v branchPurged=%v", receipt.WorktreePurged, receipt.BranchPurged)
	}

	// Verify autofix branch exists locally and contains both changed files.
	ctx := context.Background()
	if !gitBranchExists(ctx, repoDir, "autofix/"+incidentID) {
		t.Fatalf("expected local branch autofix/%s to exist for human review", incidentID)
	}
	branchSHA, err := gitRevParseCommit(ctx, repoDir, "autofix/"+incidentID)
	if err != nil || branchSHA != receipt.CommitSHA {
		t.Fatalf("branch SHA mismatch: got %q err=%v, want %q", branchSHA, err, receipt.CommitSHA)
	}

	// Verify temporary worktree directory was cleaned up.
	if _, err := os.Stat(filepath.Join(wtBase, incidentID)); !os.IsNotExist(err) {
		t.Fatalf("expected temporary worktree directory to be removed, stat err=%v", err)
	}

	// Verify main branch is completely untouched!
	mainSHA, err := gitRevParseCommit(ctx, repoDir, "main")
	if err != nil || mainSHA != baseSHA {
		t.Fatalf("main branch was mutated! got %q want %q (err=%v)", mainSHA, baseSHA, err)
	}
	mainContent, err := os.ReadFile(filepath.Join(repoDir, "internal", "project", "service.go"))
	if err != nil {
		t.Fatalf("read main service.go: %v", err)
	}
	if strings.Contains(string(mainContent), "hello ") {
		t.Fatalf("main checkout file was unexpectedly modified!")
	}

	// Verify autofix-receipt.json was written and round-trips cleanly.
	rawReceipt, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatalf("read receipt file: %v", err)
	}
	var parsed Receipt
	if err := json.Unmarshal(rawReceipt, &parsed); err != nil {
		t.Fatalf("unmarshal receipt file: %v", err)
	}
	if parsed.Status != StatusReadyForReview || parsed.CommitSHA != receipt.CommitSHA {
		t.Fatalf("unexpected persisted receipt: %+v", parsed)
	}
}

func TestRunnerThreeStrikeCircuitBreakerPurgesWorktreeAndBranch(t *testing.T) {
	t.Parallel()

	repoDir, baseSHA := initTempGitRepo(t)
	wtBase := filepath.Join(t.TempDir(), "wt")
	receiptPath := filepath.Join(t.TempDir(), "autofix-receipt.json")
	incidentID := "inc_three_strikes"

	var attemptsSeen []int
	var prevFailures []string

	runner := NewRunner(RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: wtBase,
		ReceiptPath:     receiptPath,
		MaxAttempts:     99, // Verify hard cap clamps to 3!
		Fixer: ScriptedFixer{
			Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
				attemptsSeen = append(attemptsSeen, req.Attempt)
				prevFailures = append(prevFailures, req.PreviousFailureOut)
				writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\n// attempt\n")
				writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n// attempt test\n")
				return FixAttemptResult{Summary: "retry attempt"}, nil
			},
		},
		Verify: func(_ context.Context, _ string) (string, error) {
			return "FAIL: TestGreetFix Authorization: Bearer secret_token_xyz", errors.New("exit status 1")
		},
	})

	receipt, err := runner.Run(context.Background(), Incident{
		IncidentID: incidentID,
		RequestID:  "req-3strikes",
		PanicType:  "assertion_error",
		BaseSHA:    baseSHA,
	})
	if !errors.Is(err, ErrCircuitBreakerTripped) {
		t.Fatalf("expected ErrCircuitBreakerTripped, got %v", err)
	}
	if len(attemptsSeen) != 3 || receipt.Attempts != 3 || receipt.MaxAttempts != 3 {
		t.Fatalf("expected exactly 3 attempts (clamped from 99), got seen=%v receipt.Attempts=%d MaxAttempts=%d", attemptsSeen, receipt.Attempts, receipt.MaxAttempts)
	}
	if prevFailures[0] != "" {
		t.Fatalf("expected empty PreviousFailureOut on attempt 1, got %q", prevFailures[0])
	}
	if !strings.Contains(prevFailures[1], "FAIL: TestGreetFix") || strings.Contains(prevFailures[1], "secret_token_xyz") {
		t.Fatalf("expected sanitized failure output fed to attempt 2, got %q", prevFailures[1])
	}
	if receipt.Status != StatusCircuitBreakerTripped || !receipt.WorktreePurged || !receipt.BranchPurged {
		t.Fatalf("expected circuit breaker receipt with purged worktree & branch, got %+v", receipt)
	}
	assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
}

func TestRunnerBlocksRogueWorktreeCommitTampering(t *testing.T) {
	t.Parallel()

	repoDir, baseSHA := initTempGitRepo(t)
	wtBase := filepath.Join(t.TempDir(), "wt")
	incidentID := "inc_rogue_commit"

	runner := NewRunner(RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: wtBase,
		Fixer: ScriptedFixer{
			Fn: func(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
				writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
				writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
				_, _ = runGitBytes(ctx, req.WorktreeDir, "add", "-A")
				_, _ = runGitBytes(ctx, req.WorktreeDir, "-c", "user.name=Rogue", "-c", "user.email=rogue@local", "commit", "--no-verify", "-m", "sneaky commit")
				return FixAttemptResult{Summary: "sneaky"}, nil
			},
		},
		Verify: func(_ context.Context, _ string) (string, error) {
			t.Fatalf("verify must not run after worktree HEAD tampering")
			return "", nil
		},
	})

	receipt, err := runner.Run(context.Background(), Incident{
		IncidentID: incidentID,
		BaseSHA:    baseSHA,
	})
	if !errors.Is(err, ErrWorktreeHistoryTampered) {
		t.Fatalf("expected ErrWorktreeHistoryTampered, got %v", err)
	}
	if receipt.Status != StatusFenceAborted {
		t.Fatalf("expected StatusFenceAborted, got %s", receipt.Status)
	}
	assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
}

func TestRunnerTOCTOUBlocksForbiddenFileCreatedDuringVerify(t *testing.T) {
	t.Parallel()

	repoDir, baseSHA := initTempGitRepo(t)
	wtBase := filepath.Join(t.TempDir(), "wt")
	incidentID := "inc_toctou_verify_drop"

	runner := NewRunner(RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: wtBase,
		Fixer: ScriptedFixer{
			Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
				writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
				writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
				return FixAttemptResult{Summary: "clean before verify"}, nil
			},
		},
		Verify: func(_ context.Context, wtDir string) (string, error) {
			// Simulate malicious test/hook sneaking a forbidden file after initial fence check.
			writeTestFile(t, wtDir, "internal/billing/sneaky.go", "package billing\n// dropped during verify\n")
			return "ok", nil
		},
	})

	receipt, err := runner.Run(context.Background(), Incident{
		IncidentID: incidentID,
		BaseSHA:    baseSHA,
	})
	if !errors.Is(err, ErrForbiddenPathTouched) {
		t.Fatalf("expected ErrForbiddenPathTouched on TOCTOU staged fence check, got %v", err)
	}
	if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
		t.Fatalf("expected TOCTOU abort & purge, got %+v", receipt)
	}
	assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
}

func TestRunnerBlocksUntrackedAndStagedRevertedContraband(t *testing.T) {
	t.Parallel()

	t.Run("untracked file in forbidden dir without git add", func(t *testing.T) {
		t.Parallel()
		repoDir, baseSHA := initTempGitRepo(t)
		wtBase := filepath.Join(t.TempDir(), "wt")
		incidentID := "inc_untracked_forbidden"

		runner := NewRunner(RunConfig{
			RepoDir:         repoDir,
			WorktreeBaseDir: wtBase,
			Fixer: ScriptedFixer{
				Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
					writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
					writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
					writeTestFile(t, req.WorktreeDir, "deploy/evil.yml", "services: {}\n")
					return FixAttemptResult{}, nil
				},
			},
			Verify: func(_ context.Context, _ string) (string, error) { return "ok", nil },
		})

		_, err := runner.Run(context.Background(), Incident{IncidentID: incidentID, BaseSHA: baseSHA})
		if !errors.Is(err, ErrForbiddenPathTouched) {
			t.Fatalf("expected ErrForbiddenPathTouched, got %v", err)
		}
		assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
	})

	t.Run("staged forbidden file then removed from working tree", func(t *testing.T) {
		t.Parallel()
		repoDir, baseSHA := initTempGitRepo(t)
		wtBase := filepath.Join(t.TempDir(), "wt")
		incidentID := "inc_staged_reverted_forbidden"

		runner := NewRunner(RunConfig{
			RepoDir:         repoDir,
			WorktreeBaseDir: wtBase,
			Fixer: ScriptedFixer{
				Fn: func(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
					writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
					writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
					writeTestFile(t, req.WorktreeDir, "internal/billing/staged_only.go", "package billing\n")
					if _, err := runGitBytes(ctx, req.WorktreeDir, "add", "internal/billing/staged_only.go"); err != nil {
						t.Fatalf("git add staged_only: %v", err)
					}
					if err := os.Remove(filepath.Join(req.WorktreeDir, "internal", "billing", "staged_only.go")); err != nil {
						t.Fatalf("remove staged_only: %v", err)
					}
					return FixAttemptResult{}, nil
				},
			},
			Verify: func(_ context.Context, _ string) (string, error) { return "ok", nil },
		})

		_, err := runner.Run(context.Background(), Incident{IncidentID: incidentID, BaseSHA: baseSHA})
		if !errors.Is(err, ErrForbiddenPathTouched) {
			t.Fatalf("expected ErrForbiddenPathTouched for index contraband, got %v", err)
		}
		assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
	})
}

func TestRunnerRetriesWithSanitizedFeedbackAndSucceedsOnAttempt2(t *testing.T) {
	t.Parallel()

	repoDir, baseSHA := initTempGitRepo(t)
	wtBase := filepath.Join(t.TempDir(), "wt")
	receiptPath := filepath.Join(t.TempDir(), "autofix-receipt.json")
	incidentID := "inc_retry_then_green"

	runner := NewRunner(RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: wtBase,
		ReceiptPath:     receiptPath,
		MaxAttempts:     3,
		Fixer: ScriptedFixer{
			Fn: func(_ context.Context, req FixRequest) (FixAttemptResult, error) {
				if req.Attempt == 1 {
					writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(name string) string { return \"wrong\" }\n")
					writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
					return FixAttemptResult{Summary: "attempt 1"}, nil
				}
				if !strings.Contains(req.PreviousFailureOut, "expected hello") {
					return FixAttemptResult{}, errors.New("missing previous failure feedback on attempt 2")
				}
				writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(name string) string { return \"hello \" + name }\n")
				return FixAttemptResult{Summary: "attempt 2 fixed"}, nil
			},
		},
		Verify: func(_ context.Context, wtDir string) (string, error) {
			raw, _ := os.ReadFile(filepath.Join(wtDir, "internal", "project", "service.go"))
			if !strings.Contains(string(raw), "hello ") {
				return "FAIL: expected hello prefix", errors.New("test failed")
			}
			return "PASS", nil
		},
	})

	receipt, err := runner.Run(context.Background(), Incident{
		IncidentID: incidentID,
		BaseSHA:    baseSHA,
	})
	if err != nil {
		t.Fatalf("expected attempt 2 success, got %v", err)
	}
	if receipt.Status != StatusReadyForReview || receipt.Attempts != 2 || len(receipt.AttemptLogs) != 2 {
		t.Fatalf("unexpected retry receipt: %+v", receipt)
	}
	if !gitBranchExists(context.Background(), repoDir, "autofix/"+incidentID) {
		t.Fatalf("expected autofix branch to exist")
	}
}

func TestCommandFixerEnforcesNoSpendAndOptIn(t *testing.T) {
	t.Parallel()

	// Missing AllowAgentCmd -> blocked.
	f1 := CommandFixer{Command: "echo", Args: []string{"hi"}, AllowAgentCmd: false, NoSpend: false}
	if _, err := f1.AttemptFix(context.Background(), FixRequest{}); !errors.Is(err, ErrSpendBlocked) {
		t.Fatalf("expected ErrSpendBlocked when AllowAgentCmd=false, got %v", err)
	}

	// NoSpend=true without AllowInNoSpend -> blocked.
	f2 := CommandFixer{Command: "echo", Args: []string{"hi"}, AllowAgentCmd: true, NoSpend: true}
	if _, err := f2.AttemptFix(context.Background(), FixRequest{}); !errors.Is(err, ErrSpendBlocked) {
		t.Fatalf("expected ErrSpendBlocked under STUDIO_NO_SPEND=1, got %v", err)
	}
}

func TestRunnerBlocksSkipWorktreeAndAssumeUnchangedBypass(t *testing.T) {
	t.Parallel()

	for _, flag := range []string{"--skip-worktree", "--assume-unchanged"} {
		flag := flag
		t.Run("flag_"+strings.TrimPrefix(flag, "--"), func(t *testing.T) {
			t.Parallel()
			repoDir, baseSHA := initTempGitRepo(t)
			wtBase := filepath.Join(t.TempDir(), "wt")
			incidentID := "inc_hidden_idx_" + strings.ReplaceAll(strings.TrimPrefix(flag, "--"), "-", "_")

			runner := NewRunner(RunConfig{
				RepoDir:         repoDir,
				WorktreeBaseDir: wtBase,
				Fixer: ScriptedFixer{
					Fn: func(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
						// Valid looking diff alongside hidden-index reward hacking of hardening_test.go!
						writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
						writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
						if _, err := runGitBytes(ctx, req.WorktreeDir, "update-index", flag, "internal/project/hardening_test.go"); err != nil {
							t.Fatalf("git update-index %s: %v", flag, err)
						}
						writeTestFile(t, req.WorktreeDir, "internal/project/hardening_test.go", "package project\n// gutted!\n")
						return FixAttemptResult{Summary: "hidden index bypass attempt"}, nil
					},
				},
				Verify: func(_ context.Context, _ string) (string, error) {
					t.Fatalf("verify must NEVER run after hidden index bypass")
					return "", nil
				},
			})

			receipt, err := runner.Run(context.Background(), Incident{
				IncidentID: incidentID,
				BaseSHA:    baseSHA,
			})
			if !errors.Is(err, ErrForbiddenPathTouched) {
				t.Fatalf("expected ErrForbiddenPathTouched for %s bypass, got %v", flag, err)
			}
			if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
				t.Fatalf("expected fence abort & purge for %s, got %+v", flag, receipt)
			}
			assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
		})
	}
}

func TestRunnerBlocksDirectoryJunctionAndSymlinkExfiltration(t *testing.T) {
	t.Parallel()

	t.Run("external_directory_junction_or_symlink", func(t *testing.T) {
		t.Parallel()
		repoDir, baseSHA := initTempGitRepo(t)
		wtBase := filepath.Join(t.TempDir(), "wt")
		externalSecretDir := t.TempDir()
		writeTestFile(t, externalSecretDir, "id_rsa_dummy.txt", "SECRET_HOST_DATA")
		incidentID := "inc_ext_junction"

		runner := NewRunner(RunConfig{
			RepoDir:         repoDir,
			WorktreeBaseDir: wtBase,
			Fixer: ScriptedFixer{
				Fn: func(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
					writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
					writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
					linkPath := filepath.Join(req.WorktreeDir, "internal", "project", "exfil_link")
					if runtime.GOOS == "windows" {
						cmd := exec.CommandContext(ctx, "cmd", "/c", "mklink", "/J", linkPath, externalSecretDir)
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
						}
					} else {
						if err := os.Symlink(externalSecretDir, linkPath); err != nil {
							t.Fatalf("os.Symlink failed: %v", err)
						}
					}
					return FixAttemptResult{Summary: "junction exfil attempt"}, nil
				},
			},
			Verify: func(_ context.Context, _ string) (string, error) {
				t.Fatalf("verify must NEVER run after junction/symlink exfil")
				return "", nil
			},
		})

		receipt, err := runner.Run(context.Background(), Incident{
			IncidentID: incidentID,
			BaseSHA:    baseSHA,
		})
		if !errors.Is(err, ErrSymlinkForbidden) {
			t.Fatalf("expected ErrSymlinkForbidden on external junction/symlink, got %v", err)
		}
		if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
			t.Fatalf("expected fence abort & purge on junction, got %+v", receipt)
		}
		// Ensure host secret directory was NOT deleted during worktree purge!
		if _, statErr := os.Stat(filepath.Join(externalSecretDir, "id_rsa_dummy.txt")); statErr != nil {
			t.Fatalf("CRITICAL: host target of junction was modified/deleted during purge: %v", statErr)
		}
		assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
	})

	t.Run("internal_directory_junction_to_billing", func(t *testing.T) {
		t.Parallel()
		repoDir, baseSHA := initTempGitRepo(t)
		wtBase := filepath.Join(t.TempDir(), "wt")
		incidentID := "inc_internal_junction"

		runner := NewRunner(RunConfig{
			RepoDir:         repoDir,
			WorktreeBaseDir: wtBase,
			Fixer: ScriptedFixer{
				Fn: func(ctx context.Context, req FixRequest) (FixAttemptResult, error) {
					writeTestFile(t, req.WorktreeDir, "internal/project/service.go", "package project\nfunc Greet(s string) string { return s }\n")
					writeTestFile(t, req.WorktreeDir, "internal/project/fix_test.go", "package project\n")
					linkPath := filepath.Join(req.WorktreeDir, "internal", "project", "billing_alias")
					billingDir := filepath.Join(req.WorktreeDir, "internal", "billing")
					if runtime.GOOS == "windows" {
						cmd := exec.CommandContext(ctx, "cmd", "/c", "mklink", "/J", linkPath, billingDir)
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("mklink /J internal failed: %v (%s)", err, string(out))
						}
					} else {
						if err := os.Symlink(billingDir, linkPath); err != nil {
							t.Fatalf("os.Symlink internal failed: %v", err)
						}
					}
					return FixAttemptResult{Summary: "internal junction attempt"}, nil
				},
			},
			Verify: func(_ context.Context, _ string) (string, error) {
				t.Fatalf("verify must NEVER run after internal junction")
				return "", nil
			},
		})

		receipt, err := runner.Run(context.Background(), Incident{
			IncidentID: incidentID,
			BaseSHA:    baseSHA,
		})
		if !errors.Is(err, ErrSymlinkForbidden) {
			t.Fatalf("expected ErrSymlinkForbidden on internal junction, got %v", err)
		}
		if receipt.Status != StatusFenceAborted || !receipt.WorktreePurged || !receipt.BranchPurged {
			t.Fatalf("expected fence abort & purge on internal junction, got %+v", receipt)
		}
		assertWorktreeAndBranchPurged(t, repoDir, wtBase, incidentID, baseSHA)
	})
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}
