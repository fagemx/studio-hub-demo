package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/studio-hub/studio-hub/internal/bridge"
)

var version = "0.1.0"

const (
	defaultAPIURL = "http://127.0.0.1:18080"
	defaultWebURL = "http://127.0.0.1:15173"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, string(os.PathListSeparator))
}

func (s *stringSliceFlag) Set(val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return errors.New("allow-dir cannot be empty")
	}
	*s = append(*s, trimmed)
	return nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "mcp":
		if err := runMCP(args[1:], stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "studio-bridge mcp: %v\n", err)
			return 1
		}
		return 0
	case "install-codex":
		if err := runInstallCodex(args[1:], stdout, stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "studio-bridge install-codex: %v\n", err)
			return 1
		}
		return 0
	case "version", "-v", "--version":
		_, _ = fmt.Fprintf(stdout, "studio-bridge %s\n", version)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `studio-bridge %s — Local sandboxed MCP bridge for Studio Hub

Usage:
  studio-bridge mcp --api-url <url> --web-url <url> --token <token> --allow-dir <dir> [--allow-dir <dir>...]
  studio-bridge install-codex --config-path <path> --api-url <url> --token <token> --allow-dir <dir> [--web-url <url>] [--binary-path <path>]
  studio-bridge version

Environment fallbacks for 'mcp':
  STUDIO_BRIDGE_API_URL     Studio Hub API base URL (default %s)
  STUDIO_BRIDGE_WEB_URL     Studio Hub public web URL (default %s)
  STUDIO_BRIDGE_TOKEN       bridge_mcp bearer token
  STUDIO_BRIDGE_ALLOW_DIRS  OS path-list separated allowed directories (%q separated)
`, version, defaultAPIURL, defaultWebURL, string(os.PathListSeparator))
}

func runMCP(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	apiURL := fs.String("api-url", envOrDefault("STUDIO_BRIDGE_API_URL", defaultAPIURL), "Studio Hub API base URL")
	webURL := fs.String("web-url", envOrDefault("STUDIO_BRIDGE_WEB_URL", defaultWebURL), "Studio Hub public web URL for human spend approval")
	token := fs.String("token", strings.TrimSpace(os.Getenv("STUDIO_BRIDGE_TOKEN")), "bridge_mcp bearer token")
	var allowDirs stringSliceFlag
	fs.Var(&allowDirs, "allow-dir", "Allowed local sandbox directory (repeatable)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	dirs := collectAllowDirs(allowDirs, os.Getenv("STUDIO_BRIDGE_ALLOW_DIRS"))
	sandbox, err := bridge.NewSandbox(dirs)
	if err != nil {
		return fmt.Errorf("init sandbox: %w", err)
	}
	defer func() { _ = sandbox.Close() }()

	client, err := bridge.NewClient(bridge.ClientConfig{
		APIURL:       *apiURL,
		PublicWebURL: *webURL,
		Token:        *token,
	})
	if err != nil {
		return fmt.Errorf("init client: %w", err)
	}

	server, err := bridge.NewMCPServer(client, sandbox, version)
	if err != nil {
		return fmt.Errorf("init mcp server: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func runInstallCodex(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("install-codex", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultCfg := defaultCodexConfigPath()
	defaultBin, _ := os.Executable()

	configPath := fs.String("config-path", defaultCfg, "Path to Codex MCP JSON config file")
	binaryPath := fs.String("binary-path", defaultBin, "Path to studio-bridge binary")
	apiURL := fs.String("api-url", envOrDefault("STUDIO_BRIDGE_API_URL", defaultAPIURL), "Studio Hub API base URL")
	webURL := fs.String("web-url", envOrDefault("STUDIO_BRIDGE_WEB_URL", defaultWebURL), "Studio Hub public web URL")
	token := fs.String("token", strings.TrimSpace(os.Getenv("STUDIO_BRIDGE_TOKEN")), "bridge_mcp bearer token")
	var allowDirs stringSliceFlag
	fs.Var(&allowDirs, "allow-dir", "Allowed local sandbox directory (repeatable)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	dirs := collectAllowDirs(allowDirs, os.Getenv("STUDIO_BRIDGE_ALLOW_DIRS"))
	res, err := bridge.InstallCodexMCPConfig(*configPath, *binaryPath, *apiURL, *webURL, *token, dirs)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(stdout, "Installed MCP server %q into %s\n", res.ServerName, res.ConfigPath)
	if res.BackupCreated {
		_, _ = fmt.Fprintf(stdout, "Created one-time backup at %s\n", res.BackupPath)
	}
	return nil
}

func collectAllowDirs(flagDirs []string, envDirs string) []string {
	out := make([]string, 0, len(flagDirs))
	out = append(out, flagDirs...)
	if strings.TrimSpace(envDirs) != "" {
		for _, p := range filepath.SplitList(envDirs) {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func defaultCodexConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "mcp.json"
	}
	return filepath.Join(home, ".codex", "mcp.json")
}
