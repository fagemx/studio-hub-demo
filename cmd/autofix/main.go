package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/studio-hub/studio-hub/internal/autofix"
)

func main() {
	var (
		incidentPath  string
		repoDir       string
		worktreeBase  string
		receiptOut    string
		maxAttempts   int
		allowAgentCmd bool
		agentCmd      string
		verifyCmd     string
	)

	flag.StringVar(&incidentPath, "incident", "", "Path to structured incident JSON file (required)")
	flag.StringVar(&repoDir, "repo", ".", "Path to git repository root")
	flag.StringVar(&worktreeBase, "worktree-base", ".cache/autofix-wt", "Base directory for isolated autofix git worktrees")
	flag.StringVar(&receiptOut, "receipt-out", "", "Path to write autofix-receipt.json (default inside worktree-base)")
	flag.IntVar(&maxAttempts, "max-attempts", autofix.DefaultMaxAttempts, "Maximum verification attempts (1..3)")
	flag.BoolVar(&allowAgentCmd, "allow-agent-cmd", false, "Explicitly opt-in to running an external fixer command")
	flag.StringVar(&agentCmd, "agent-cmd", "", "External fixer command to run inside the isolated worktree")
	flag.StringVar(&verifyCmd, "verify-cmd", "", "Custom verification command inside the isolated worktree (default: scripts/check.ps1 -Fast then -All)")
	flag.Parse()

	if strings.TrimSpace(incidentPath) == "" {
		fmt.Fprintln(os.Stderr, "error: --incident <path.json> is required")
		os.Exit(2)
	}
	if maxAttempts < 1 || maxAttempts > autofix.MaxAllowedAttempts {
		fmt.Fprintf(os.Stderr, "error: --max-attempts must be between 1 and %d\n", autofix.MaxAllowedAttempts)
		os.Exit(2)
	}

	inc, err := autofix.LoadIncident(incidentPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	noSpend := parseNoSpendEnv(os.Getenv("STUDIO_NO_SPEND"))

	var fixer autofix.FixerAgent
	if strings.TrimSpace(agentCmd) != "" {
		cmdParts, parseErr := splitCommandArgs(agentCmd)
		if parseErr != nil || len(cmdParts) == 0 {
			fmt.Fprintf(os.Stderr, "error: invalid --agent-cmd: %v\n", parseErr)
			os.Exit(2)
		}
		if !allowAgentCmd {
			fmt.Fprintf(os.Stderr, "error: %v\n", fmt.Errorf("%w: pass --allow-agent-cmd to enable --agent-cmd", autofix.ErrSpendBlocked))
			os.Exit(1)
		}
		if noSpend {
			fmt.Fprintf(os.Stderr, "error: %v\n", fmt.Errorf("%w: external --agent-cmd is blocked while STUDIO_NO_SPEND is enabled (set STUDIO_NO_SPEND=0 to opt in)", autofix.ErrSpendBlocked))
			os.Exit(1)
		}
		fixer = autofix.CommandFixer{
			Command:       cmdParts[0],
			Args:          cmdParts[1:],
			AllowAgentCmd: allowAgentCmd,
			NoSpend:       noSpend,
		}
	} else {
		fixer = autofix.ScriptedFixer{
			Fn: func(_ context.Context, _ autofix.FixRequest) (autofix.FixAttemptResult, error) {
				return autofix.FixAttemptResult{}, errors.New("no fixer configured: pass --allow-agent-cmd --agent-cmd <cmd> (with STUDIO_NO_SPEND=0) or invoke internal/autofix.Runner with ScriptedFixer")
			},
		}
	}

	var verifyFn autofix.VerifyFunc = autofix.DefaultVerifyFunc
	if strings.TrimSpace(verifyCmd) != "" {
		vParts, parseErr := splitCommandArgs(verifyCmd)
		if parseErr != nil || len(vParts) == 0 {
			fmt.Fprintf(os.Stderr, "error: invalid --verify-cmd: %v\n", parseErr)
			os.Exit(2)
		}
		verifyFn = autofix.CommandVerifyFunc(vParts[0], vParts[1:]...)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runner := autofix.NewRunner(autofix.RunConfig{
		RepoDir:         repoDir,
		WorktreeBaseDir: worktreeBase,
		ReceiptPath:     receiptOut,
		MaxAttempts:     maxAttempts,
		Fixer:           fixer,
		Verify:          verifyFn,
	})

	receipt, runErr := runner.Run(ctx, inc)
	outBytes, _ := json.MarshalIndent(receipt, "", "  ")
	fmt.Println(string(outBytes))

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "autofix failed: %v\n", runErr)
		os.Exit(1)
	}
}

// splitCommandArgs splits a command string into argv without invoking a shell.
func splitCommandArgs(input string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inQuote := rune(0)
	hasToken := false

	for _, r := range input {
		switch {
		case inQuote != 0:
			if r == inQuote {
				inQuote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			inQuote = r
			hasToken = true
		case r == ' ' || r == '\t':
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteRune(r)
			hasToken = true
		}
	}
	if inQuote != 0 {
		return nil, errors.New("unterminated quote in command string")
	}
	if hasToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// parseNoSpendEnv parses STUDIO_NO_SPEND with fail-closed semantics matching
// internal/config.parseBool(..., true): unset, empty, whitespace, "1", "true",
// "yes", "on", or any unrecognized value returns true (no spend enforced).
// Only explicit "0", "false", "no", or "off" (case-insensitive, trimmed) returns false.
func parseNoSpendEnv(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}
