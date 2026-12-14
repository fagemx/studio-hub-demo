package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLI_VersionAndInstallCodex(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("version exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "studio-bridge ") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}

	tmp := t.TempDir()
	allow1 := filepath.Join(tmp, "dir1")
	allow2 := filepath.Join(tmp, "dir2")
	for _, d := range []string{allow1, allow2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	cfgPath := filepath.Join(tmp, "codex-mcp.json")

	stdout.Reset()
	stderr.Reset()
	code := run([]string{
		"install-codex",
		"--config-path", cfgPath,
		"--binary-path", `C:\example\bin\studio-bridge.exe`,
		"--api-url", "http://127.0.0.1:18080",
		"--web-url", "http://127.0.0.1:15173",
		"--token", "cli-test-token",
		"--allow-dir", allow1,
		"--allow-dir", allow2,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("install-codex exited %d: stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "cli-test-token") {
		t.Fatalf("install-codex must not echo raw token to stdout")
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	hub := parsed["mcpServers"].(map[string]any)["studio-hub"].(map[string]any)
	args := hub["args"].([]any)
	allowCount := 0
	for _, a := range args {
		if a == "--allow-dir" {
			allowCount++
		}
	}
	if allowCount != 2 {
		t.Fatalf("expected 2 --allow-dir flags in generated args, got %v", args)
	}
}

func TestCollectAllowDirs(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	flagDir := filepath.Join(tmp, "flag")
	dirA := filepath.Join(tmp, "a")
	dirB := filepath.Join(tmp, "b")

	envList := strings.Join([]string{dirA, dirB}, string(os.PathListSeparator))
	got := collectAllowDirs([]string{flagDir}, envList)
	if len(got) != 3 || got[0] != flagDir || got[1] != dirA || got[2] != dirB {
		t.Fatalf("unexpected collectAllowDirs result: %v", got)
	}
}
