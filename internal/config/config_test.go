package config

import (
	"strings"
	"testing"
)

func TestLoad_DevDefaultsSafeAndNoSpend(t *testing.T) {
	t.Setenv("STUDIO_ENV", "development")
	t.Setenv("STUDIO_NO_SPEND", "1")
	t.Setenv("STUDIO_HTTP_ADDR", "127.0.0.1:18080")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected dev defaults to load cleanly, got: %v", err)
	}
	if !cfg.NoSpend {
		t.Fatalf("expected NoSpend=true")
	}
	if cfg.HTTPAddr != "127.0.0.1:18080" {
		t.Fatalf("unexpected default HTTPAddr: %s", cfg.HTTPAddr)
	}
}

func TestLoad_S3AudienceDefaultsAndOverrides(t *testing.T) {
	// Load mutates no environment, but these test overrides do, so this test
	// intentionally does not run in parallel.
	t.Setenv("STUDIO_ENV", "development")
	t.Setenv("STUDIO_S3_ENDPOINT", "http://minio.invalid:9000")
	t.Setenv("STUDIO_S3_PUBLIC_ENDPOINT", "")
	t.Setenv("STUDIO_S3_REGION", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.S3PublicEndpoint != cfg.S3Endpoint || cfg.S3Region != "us-east-1" {
		t.Fatal("S3 public endpoint/region defaults were not applied")
	}
	t.Setenv("STUDIO_S3_PUBLIC_ENDPOINT", " https://browser.invalid:19000 ")
	t.Setenv("STUDIO_S3_REGION", " eu-west-1 ")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.S3Endpoint != "http://minio.invalid:9000" || cfg.S3PublicEndpoint != "https://browser.invalid:19000" || cfg.S3Region != "eu-west-1" {
		t.Fatal("S3 audience override changed the private endpoint or was not loaded")
	}
}

func TestValidate_ProductionRejectsWeakSecretsAndInsecureCookie(t *testing.T) {
	t.Parallel()
	cfg := validProductionConfig()
	cfg.CookieSecure = false
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected production validation error for insecure cookie")
	}

	cfg.CookieSecure = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid production config, got: %v", err)
	}
}

// Synthetic values exercise the production checks without embedding credentials.
func validProductionConfig() Config {
	return Config{
		Env:          EnvProduction,
		HTTPAddr:     "127.0.0.1:18080",
		DatabaseURL:  "postgres://fixture:" + strings.Repeat("p", 24) + "@db.example.invalid:5432/studio_test?sslmode=disable",
		CookieSecure: true,
		WorkerSecret: "fixture-worker-" + strings.Repeat("x", 17),
		AdminToken:   "fixture-admin-" + strings.Repeat("x", 18),
		S3AccessKey:  "fixture-access-" + strings.Repeat("x", 5),
		S3SecretKey:  "fixture-secret-" + strings.Repeat("x", 25),
	}
}

func TestValidate_ProductionRejectsPublicAndShortCredentials(t *testing.T) {
	t.Parallel()
	fields := []struct {
		name string
		set  func(*Config, string)
	}{
		{"worker", func(c *Config, value string) { c.WorkerSecret = value }},
		{"admin", func(c *Config, value string) { c.AdminToken = value }},
		{"s3_access", func(c *Config, value string) { c.S3AccessKey = value }},
		{"s3_secret", func(c *Config, value string) { c.S3SecretKey = value }},
	}
	credentials := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"short", "too-short"},
		{"compose_worker", "standalone_worker_secret_replace_me_32ch"},
		{"compose_admin", "standalone_admin_token_replace_me_32ch"},
		{"example", "replace_with_32_char_random_worker_secret"},
		{"case_variant", "LONG_CHANGE_ME_REPLACE_ME_PUBLIC_VALUE"},
		{"minio_access", "studio_minio_admin"},
		{"minio_secret", "studio_minio_secret_123456"},
		{"database_dev", "studio_dev_password"},
		{"database_standalone", "studio_standalone_change_me"},
	}
	for _, field := range fields {
		for _, credential := range credentials {
			t.Run(field.name+"/"+credential.name, func(t *testing.T) {
				t.Parallel()
				cfg := validProductionConfig()
				field.set(&cfg, credential.value)
				if err := cfg.Validate(); err == nil {
					t.Fatal("expected public/short credential to be rejected")
				} else if credential.value != "" && strings.Contains(err.Error(), credential.value) {
					t.Fatal("validation error exposed a credential")
				}
			})
		}
	}
}

func TestValidate_ProductionDatabaseURLAndDSN(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		dsn  string
		want bool
	}{
		{"strong_uri", "postgres://studio:D9mQ2vT7sR8xL5pK3nF6z@127.0.0.1:15432/studio?sslmode=disable", true},
		{"escaped_uri", "postgresql://studio:D9m%40Q2v%2FT7s%3AR8x%23L5p%21@127.0.0.1:15432/studio", true},
		{"strong_dsn", "host=127.0.0.1 port=15432 user=studio password='r7X! Q9vN8pC6sL4z' dbname=studio sslmode=disable", true},
		{"dev_uri", "postgres://studio:studio_dev_password@127.0.0.1:15432/studio", false},
		{"escaped_default", "postgres://studio:%73tudio_dev_password@127.0.0.1:15432/studio", false},
		{"standalone_dsn", "host=127.0.0.1 user=studio password='studio_standalone_change_me' dbname=studio", false},
		{"short_dsn", "host=127.0.0.1 user=studio password='short' dbname=studio", false},
		{"empty_password", "host=127.0.0.1 user=studio password='' dbname=studio", false},
		{"query_password_override", "postgres://studio:D9mQ2vT7sR8xL5pK3nF6z@127.0.0.1/studio?password=studio_dev_password", false},
		{"malformed_uri", "postgres://studio:SENSITIVE_password_do_not_echo%zz@127.0.0.1/studio", false},
		{"malformed_dsn", "host=127.0.0.1 password='SENSITIVE_password_do_not_echo", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := validProductionConfig()
			cfg.DatabaseURL = tc.dsn
			err := cfg.Validate()
			if (err == nil) != tc.want {
				t.Fatalf("validation accepted=%v; want %v", err == nil, tc.want)
			}
			if err != nil && (strings.Contains(err.Error(), tc.dsn) || strings.Contains(err.Error(), "SENSITIVE_password_do_not_echo")) {
				t.Fatal("validation error exposed database connection credentials")
			}
		})
	}
}
