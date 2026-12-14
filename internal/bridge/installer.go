package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const codexServerKey = "studio-hub"

// InstallResult summarizes changes performed by InstallCodexMCPConfig.
type InstallResult struct {
	ConfigPath    string `json:"config_path"`
	BackupPath    string `json:"backup_path,omitempty"`
	BackupCreated bool   `json:"backup_created"`
	ServerName    string `json:"server_name"`
}

// InstallCodexMCPConfig safely creates or updates a Codex/MCP JSON configuration file,
// registering mcpServers["studio-hub"] while preserving all existing top-level keys and
// other MCP server entries. If configPath already existed, a one-time ".bak" backup is
// written before modifying it (preserving an existing ".bak" on subsequent updates).
func InstallCodexMCPConfig(configPath, binaryPath, apiURL, webURL, token string, allowDirs []string) (InstallResult, error) {
	configPath = strings.TrimSpace(configPath)
	binaryPath = strings.TrimSpace(binaryPath)
	apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
	webURL = strings.TrimRight(strings.TrimSpace(webURL), "/")
	token = strings.TrimSpace(token)

	if configPath == "" {
		return InstallResult{}, errors.New("configPath is required")
	}
	if binaryPath == "" {
		return InstallResult{}, errors.New("binaryPath is required")
	}
	if apiURL == "" {
		return InstallResult{}, errors.New("apiURL is required")
	}
	if token == "" {
		return InstallResult{}, errors.New("token is required")
	}

	cleanedDirs := make([]string, 0, len(allowDirs))
	for _, d := range allowDirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			return InstallResult{}, fmt.Errorf("resolve allowDir %q: %w", d, err)
		}
		cleanedDirs = append(cleanedDirs, filepath.Clean(abs))
	}
	if len(cleanedDirs) == 0 {
		return InstallResult{}, ErrEmptySandbox
	}

	absConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return InstallResult{}, fmt.Errorf("resolve configPath: %w", err)
	}
	absConfigPath = filepath.Clean(absConfigPath)

	root := make(map[string]any)
	result := InstallResult{
		ConfigPath: absConfigPath,
		ServerName: codexServerKey,
	}

	existingBytes, readErr := os.ReadFile(absConfigPath)
	switch {
	case readErr == nil:
		trimmed := strings.TrimSpace(string(existingBytes))
		if trimmed != "" {
			if err := json.Unmarshal(existingBytes, &root); err != nil {
				return InstallResult{}, fmt.Errorf("parse existing MCP config %q: %w", absConfigPath, err)
			}
			if root == nil {
				root = make(map[string]any)
			}
		}
		bakPath := absConfigPath + ".bak"
		result.BackupPath = bakPath
		if _, statErr := os.Stat(bakPath); errors.Is(statErr, os.ErrNotExist) {
			if err := os.WriteFile(bakPath, existingBytes, 0o600); err != nil {
				return InstallResult{}, fmt.Errorf("write one-time backup %q: %w", bakPath, err)
			}
			result.BackupCreated = true
		}
	case errors.Is(readErr, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(absConfigPath), 0o755); err != nil {
			return InstallResult{}, fmt.Errorf("create config directory: %w", err)
		}
	default:
		return InstallResult{}, fmt.Errorf("read existing config %q: %w", absConfigPath, readErr)
	}

	var servers map[string]any
	if rawServers, ok := root["mcpServers"]; ok && rawServers != nil {
		cast, ok := rawServers.(map[string]any)
		if !ok {
			return InstallResult{}, fmt.Errorf("existing mcpServers field in %q is not a JSON object", absConfigPath)
		}
		servers = cast
	} else {
		servers = make(map[string]any)
	}

	args := []string{
		"mcp",
		"--api-url", apiURL,
	}
	if webURL != "" {
		args = append(args, "--web-url", webURL)
	}
	for _, d := range cleanedDirs {
		args = append(args, "--allow-dir", d)
	}

	servers[codexServerKey] = map[string]any{
		"command": binaryPath,
		"args":    args,
		"env": map[string]string{
			"STUDIO_BRIDGE_TOKEN": token,
		},
	}
	root["mcpServers"] = servers

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return InstallResult{}, fmt.Errorf("marshal MCP config: %w", err)
	}
	encoded = append(encoded, '\n')

	if err := atomicWriteFile(absConfigPath, encoded, 0o600); err != nil {
		return InstallResult{}, fmt.Errorf("write MCP config: %w", err)
	}
	return result, nil
}

func atomicWriteFile(destPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, filepath.Base(destPath)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
