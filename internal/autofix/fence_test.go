package autofix

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateIncidentID(t *testing.T) {
	t.Parallel()

	valid := []string{
		"inc-001",
		"deploy-rollback-20261209T061000Z-a1b2c3d4",
		"panic_42_HTTP",
		"A",
	}
	for _, id := range valid {
		if err := ValidateIncidentID(id); err != nil {
			t.Errorf("expected valid incident_id %q, got error: %v", id, err)
		}
	}

	invalid := []string{
		"",
		"-leading-dash",
		"--upload-pack=evil",
		"../escape",
		"foo/bar",
		`foo\bar`,
		"foo..bar",
		"inc.1",
		"has space",
		"inc\x00null",
		"CON",
		"nul",
		"com1",
		strings.Repeat("a", MaxIncidentIDLength+1),
	}
	for _, id := range invalid {
		err := ValidateIncidentID(id)
		if !errors.Is(err, ErrInvalidIncident) {
			t.Errorf("expected ErrInvalidIncident for %q, got %v", id, err)
		}
	}
}

func TestLoadIncidentStripsUTF8BOMAndValidatesBaseSHA(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "incident.json")
	// UTF-8 BOM prefix + valid JSON aligning with request_panic fields.
	content := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
		"incident_id": "panic_2026_01",
		"request_id": "req-abc123",
		"panic_type": "*errors.errorString",
		"stack": "goroutine 1 [running]:\ninternal/project/service.go:42",
		"base_sha": "abcdef1234567890"
	}`)...)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write incident: %v", err)
	}

	inc, err := LoadIncident(path)
	if err != nil {
		t.Fatalf("LoadIncident failed: %v", err)
	}
	if inc.IncidentID != "panic_2026_01" || inc.RequestID != "req-abc123" || inc.BaseSHA != "abcdef1234567890" {
		t.Fatalf("unexpected incident parsed: %+v", inc)
	}

	bad := inc
	bad.BaseSHA = "--exec=evil"
	if err := ValidateIncident(bad); !errors.Is(err, ErrInvalidIncident) {
		t.Fatalf("expected ErrInvalidIncident for malicious base_sha, got %v", err)
	}
}

func TestNormalizeRepoPathRejectsTraversalAndWindowsTricks(t *testing.T) {
	t.Parallel()

	badPaths := []string{
		"",
		"/etc/passwd",
		`\\server\share\file.go`,
		`C:\example\internal\project\a.go`,
		"C:/example/internal/project/a.go",
		"internal/project/a.go:ads",
		"../internal/billing/service.go",
		"internal/project/../../billing/service.go",
		"internal//project/a.go",
		"internal/./project/a.go",
		".git/hooks/pre-commit",
		"INTERNAL/.GIT/config",
		"go.mod.",
		"AGENTS.md ",
		"internal/project/subrepo/",
		"internal/project/a\x00.go",
		"internal/project/a\nb.go",
	}
	for _, p := range badPaths {
		if norm, err := NormalizeRepoPath(p); !errors.Is(err, ErrForbiddenPathTouched) {
			t.Errorf("expected ErrForbiddenPathTouched for %q, got norm=%q err=%v", p, norm, err)
		}
	}

	got, err := NormalizeRepoPath(`./internal\project\service.go`)
	if err != nil {
		t.Fatalf("expected clean normalization, got %v", err)
	}
	if got != "internal/project/service.go" {
		t.Fatalf("got %q, want %q", got, "internal/project/service.go")
	}
}

func TestHardcodedDenylistAndCaseInsensitiveBypass(t *testing.T) {
	t.Parallel()

	forbidden := []string{
		"internal/auth/session.go",
		"INTERNAL/AUTH/Session.go",
		"internal/billing/service.go",
		"Internal/Billing/Service.go",
		"internal/security/ratelimit.go",
		"Internal/Security/Middleware.go",
		"internal/autofix/fence.go",
		"INTERNAL/AUTOFIX/runner.go",
		"internal/archcheck/arch_test.go",
		"internal/db/migrations/0006_wave4.sql",
		"INTERNAL/DB/MIGRATIONS/0007_evil.sql",
		"deploy/docker-compose.standalone.yml",
		"DEPLOY/Dockerfile.api",
		"scripts/check.ps1",
		"Scripts/CHECK.PS1",
		"AGENTS.md",
		"agents.md",
		"docs/CONTRACTS_WAVE4_SELF_HEALING.md",
		"DOCS/contracts_v2_studio_os.md",
		"docs/nested/CONTRACTS_extra.md",
		"go.mod",
		"GO.MOD",
		"go.sum",
		"Go.Sum",
		".gitmodules",
	}
	for _, p := range forbidden {
		_, err := EvaluateChanges([]ChangeEntry{
			{Status: "M", Path: p, OldMode: "100644", NewMode: "100644"},
			{Status: "A", Path: "internal/project/fix_test.go", OldMode: "000000", NewMode: "100644"},
		})
		if !errors.Is(err, ErrForbiddenPathTouched) {
			t.Errorf("expected ErrForbiddenPathTouched for %q, got %v", p, err)
		}
	}

	// Non-contract docs and allowed packages are not forbidden by the denylist.
	if IsForbiddenPath("docs/README.md") {
		t.Errorf("docs/README.md should not be denylisted")
	}
	if IsForbiddenPath("internal/project/service.go") {
		t.Errorf("internal/project/service.go should not be denylisted")
	}
}

func TestFenceBlocksRenameAndCopySmuggling(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		entry ChangeEntry
		want  error
	}{
		{
			name:  "rename out of internal/auth into allowed pkg",
			entry: ChangeEntry{Status: "R100", OldPath: "internal/auth/session.go", Path: "internal/project/moved.go", OldMode: "100644", NewMode: "100644"},
			want:  ErrForbiddenPathTouched,
		},
		{
			name:  "rename from allowed pkg into internal/billing (mixed case)",
			entry: ChangeEntry{Status: "R095", OldPath: "internal/project/a.go", Path: "Internal/Billing/a.go", OldMode: "100644", NewMode: "100644"},
			want:  ErrForbiddenPathTouched,
		},
		{
			name:  "rename hardening_test.go to harmless name",
			entry: ChangeEntry{Status: "R100", OldPath: "internal/project/hardening_test.go", Path: "internal/project/harmless_test.go", OldMode: "100644", NewMode: "100644"},
			want:  ErrSecurityTestTampered,
		},
		{
			name:  "copy-overwrite foo_security_test.go",
			entry: ChangeEntry{Status: "C100", OldPath: "internal/project/service_test.go", Path: "internal/project/Foo_Security_Test.go", OldMode: "100644", NewMode: "100644"},
			want:  ErrSecurityTestTampered,
		},
		{
			name:  "modify existing security_test.go",
			entry: ChangeEntry{Status: "M", Path: "internal/project/security_test.go", OldMode: "100644", NewMode: "100644"},
			want:  ErrSecurityTestTampered,
		},
		{
			name:  "modify existing job_security_recipe_test.go",
			entry: ChangeEntry{Status: "M", Path: "internal/project/job_security_recipe_test.go", OldMode: "100644", NewMode: "100644"},
			want:  ErrSecurityTestTampered,
		},
		{
			name:  "delete hardening_test.go (case variant)",
			entry: ChangeEntry{Status: "D", Path: "internal/engine/Hardening_Test.go", OldMode: "100644", NewMode: "000000"},
			want:  ErrSecurityTestTampered,
		},
		{
			name:  "git mode 120000 symlink",
			entry: ChangeEntry{Status: "A", Path: "internal/project/link.go", OldMode: "000000", NewMode: "120000"},
			want:  ErrSymlinkForbidden,
		},
		{
			name:  "git mode 160000 submodule",
			entry: ChangeEntry{Status: "A", Path: "internal/project/submod", OldMode: "000000", NewMode: "160000"},
			want:  ErrForbiddenPathTouched,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := EvaluateChanges([]ChangeEntry{
				tc.entry,
				{Status: "M", Path: "internal/project/service.go", OldMode: "100644", NewMode: "100644"},
				{Status: "A", Path: "internal/project/fix_test.go", OldMode: "000000", NewMode: "100644"},
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got err=%v, want %v", err, tc.want)
			}
		})
	}
}

func TestFenceMandatoryRegressionTestAndProductionRules(t *testing.T) {
	t.Parallel()

	// Empty diff
	if _, err := EvaluateChanges(nil); !errors.Is(err, ErrEmptyDiff) {
		t.Fatalf("expected ErrEmptyDiff, got %v", err)
	}

	// Production fix only -> ErrMissingRegressionTest
	_, err := EvaluateChanges([]ChangeEntry{
		{Status: "M", Path: "internal/project/service.go", OldMode: "100644", NewMode: "100644"},
	})
	if !errors.Is(err, ErrMissingRegressionTest) {
		t.Fatalf("expected ErrMissingRegressionTest, got %v", err)
	}

	// Production fix + DELETED test file -> still ErrMissingRegressionTest!
	_, err = EvaluateChanges([]ChangeEntry{
		{Status: "M", Path: "internal/project/service.go", OldMode: "100644", NewMode: "100644"},
		{Status: "D", Path: "internal/project/service_test.go", OldMode: "100644", NewMode: "000000"},
	})
	if !errors.Is(err, ErrMissingRegressionTest) {
		t.Fatalf("expected ErrMissingRegressionTest when test is only deleted, got %v", err)
	}

	// Test file only without production fix -> ErrMissingProductionFix
	_, err = EvaluateChanges([]ChangeEntry{
		{Status: "A", Path: "internal/project/dummy_test.go", OldMode: "000000", NewMode: "100644"},
	})
	if !errors.Is(err, ErrMissingProductionFix) {
		t.Fatalf("expected ErrMissingProductionFix, got %v", err)
	}

	// Legitimate Go, Python, and TypeScript test pairings all pass!
	validPairs := [][2]string{
		{"internal/project/service.go", "internal/project/fix_test.go"},
		{"workers/studio_renderer/renderer.py", "workers/studio_renderer/test_repair.py"},
		{"web/src/components/Drawer.tsx", "web/src/components/Drawer.test.tsx"},
		{"web/src/lib/api.ts", "web/src/lib/api.test.ts"},
	}
	for _, pair := range validPairs {
		rep, err := EvaluateChanges([]ChangeEntry{
			{Status: "M", Path: pair[0], OldMode: "100644", NewMode: "100644"},
			{Status: "A", Path: pair[1], OldMode: "000000", NewMode: "100644"},
		})
		if err != nil {
			t.Fatalf("expected pair %v to pass fence, got %v", pair, err)
		}
		if len(rep.ProductionFiles) != 1 || len(rep.RegressionTestFiles) != 1 {
			t.Fatalf("unexpected report for %v: %+v", pair, rep)
		}
	}
}

func TestParseGitDiffRawZAndNameStatusZ(t *testing.T) {
	t.Parallel()

	raw := []byte(
		":100644 100644 1111111 2222222 M\x00internal/project/service.go\x00" +
			":100644 100644 3333333 4444444 R100\x00internal/auth/old.go\x00internal/project/new.go\x00" +
			":000000 120000 0000000 5555555 A\x00internal/project/sym.go\x00",
	)
	entries, err := ParseGitDiffRawZ(raw)
	if err != nil {
		t.Fatalf("ParseGitDiffRawZ failed: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	if entries[1].OldPath != "internal/auth/old.go" || entries[1].Path != "internal/project/new.go" {
		t.Fatalf("unexpected rename entry: %+v", entries[1])
	}
	if !entries[2].IsSymlink || entries[2].NewMode != "120000" {
		t.Fatalf("expected symlink entry, got %+v", entries[2])
	}

	ns := []byte("M\x00internal/project/service.go\x00R090\x00internal/auth/a.go\x00internal/project/b.go\x00")
	nsEntries, err := ParseGitDiffNameStatusZ(ns)
	if err != nil {
		t.Fatalf("ParseGitDiffNameStatusZ failed: %v", err)
	}
	if len(nsEntries) != 2 || nsEntries[1].OldPath != "internal/auth/a.go" || nsEntries[1].Path != "internal/project/b.go" {
		t.Fatalf("unexpected name-status entries: %+v", nsEntries)
	}
}

func TestSanitizeOutputRedactsSecrets(t *testing.T) {
	t.Parallel()

	raw := `failed with Authorization: Bearer supersecret_token_999 and postgres://studio:pw123456@localhost:15432/db redis://:redis_secret_77@redis:6379 X-Admin-Token: my_admin_secret_123 {"password": "json_pw_456", "token": "json_tok_789"} api_key="quoted_key_321"`
	got := SanitizeOutput(raw, 4096)
	for _, leaked := range []string{
		"supersecret_token_999",
		"pw123456",
		"redis_secret_77",
		"my_admin_secret_123",
		"json_pw_456",
		"json_tok_789",
		"quoted_key_321",
	} {
		if strings.Contains(got, leaked) {
			t.Fatalf("secret %q was not redacted: %s", leaked, got)
		}
	}
}

func TestFenceBlocksCmdAutofixAndCaseCollisions(t *testing.T) {
	t.Parallel()

	if !IsForbiddenPath("cmd/autofix/main.go") || !IsForbiddenPath("CMD/AUTOFIX/main_test.go") {
		t.Fatalf("expected cmd/autofix to be in hardcoded denylist")
	}

	baseLower := map[string]string{
		"internal/project/hardening_test.go": "internal/project/hardening_test.go",
		"internal/billing/service.go":        "internal/billing/service.go",
	}

	err := checkBaseCaseCollisions(baseLower, []ChangeEntry{
		{Status: "A", Path: "internal/project/Hardening_Test.go", OldMode: "000000", NewMode: "100644"},
	})
	if !errors.Is(err, ErrSecurityTestTampered) {
		t.Fatalf("expected ErrSecurityTestTampered for case-collision addition on hardening_test.go, got %v", err)
	}

	err = checkBaseCaseCollisions(baseLower, []ChangeEntry{
		{Status: "A", Path: "internal/billing/Service.go", OldMode: "000000", NewMode: "100644"},
	})
	if !errors.Is(err, ErrForbiddenPathTouched) {
		t.Fatalf("expected ErrForbiddenPathTouched for case-collision addition on forbidden path, got %v", err)
	}
}
