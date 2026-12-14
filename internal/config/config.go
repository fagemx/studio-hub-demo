package config

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	EnvDevelopment = "development"
	EnvTest        = "test"
	EnvProduction  = "production"
)

// Config holds validated runtime configuration for Studio Hub services.
type Config struct {
	Env          string
	HTTPAddr     string
	PublicWebURL string
	NoSpend      bool

	DatabaseURL string
	RedisAddr   string
	RedisPass   string

	S3Endpoint       string
	S3PublicEndpoint string
	S3Region         string
	S3AccessKey      string
	S3SecretKey      string
	S3Bucket         string
	S3UseSSL         bool

	CookieSecure   bool
	WorkerSecret   string
	AdminToken     string
	AllowedOrigins []string
	TrustedProxies []string
	PprofAddr      string
	PacksDir       string
}

// Load reads configuration from environment variables and fails fast when
// required production values are missing or unsafe.
func Load() (Config, error) {
	env := strings.ToLower(strings.TrimSpace(getEnv("STUDIO_ENV", EnvDevelopment)))
	if env != EnvDevelopment && env != EnvTest && env != EnvProduction {
		return Config{}, fmt.Errorf("invalid STUDIO_ENV %q: must be development, test, or production", env)
	}

	isProd := env == EnvProduction
	s3Endpoint := strings.TrimSpace(getEnv("STUDIO_S3_ENDPOINT", defaultIfNonProd(isProd, "http://127.0.0.1:19000")))
	s3PublicEndpoint := strings.TrimSpace(getEnv("STUDIO_S3_PUBLIC_ENDPOINT", ""))
	if s3PublicEndpoint == "" {
		s3PublicEndpoint = s3Endpoint
	}
	s3Region := strings.TrimSpace(getEnv("STUDIO_S3_REGION", "us-east-1"))
	if s3Region == "" {
		s3Region = "us-east-1"
	}

	cfg := Config{
		Env:          env,
		HTTPAddr:     getEnv("STUDIO_HTTP_ADDR", "127.0.0.1:18080"),
		PublicWebURL: strings.TrimRight(getEnv("STUDIO_PUBLIC_WEB_URL", "http://127.0.0.1:15173"), "/"),
		NoSpend:      parseBool(getEnv("STUDIO_NO_SPEND", "1"), true),

		DatabaseURL: getEnv("STUDIO_DATABASE_URL", defaultIfNonProd(isProd, "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub?sslmode=disable")),
		RedisAddr:   getEnv("STUDIO_REDIS_ADDR", defaultIfNonProd(isProd, "127.0.0.1:16379")),
		RedisPass:   os.Getenv("STUDIO_REDIS_PASSWORD"),

		S3Endpoint:       s3Endpoint,
		S3PublicEndpoint: s3PublicEndpoint,
		S3Region:         s3Region,
		S3AccessKey:      getEnv("STUDIO_S3_ACCESS_KEY", defaultIfNonProd(isProd, "studio_minio_admin")),
		S3SecretKey:      getEnv("STUDIO_S3_SECRET_KEY", defaultIfNonProd(isProd, "studio_minio_secret_123456")),
		S3Bucket:         getEnv("STUDIO_S3_BUCKET", "studio-hub-dev"),
		S3UseSSL:         parseBool(getEnv("STUDIO_S3_USE_SSL", defaultIfNonProd(isProd, "false")), isProd),

		CookieSecure:   parseBool(getEnv("STUDIO_COOKIE_SECURE", defaultIfNonProd(isProd, "false")), isProd),
		WorkerSecret:   getEnv("STUDIO_WORKER_SECRET", defaultIfNonProd(isProd, "dev_worker_secret_change_me")),
		AdminToken:     getEnv("STUDIO_ADMIN_TOKEN", defaultIfNonProd(isProd, "dev_admin_token_change_me")),
		AllowedOrigins: splitCSV(getEnv("STUDIO_ALLOWED_ORIGINS", strings.TrimRight(getEnv("STUDIO_PUBLIC_WEB_URL", "http://127.0.0.1:15173"), "/"))),
		TrustedProxies: splitCSV(getEnv("STUDIO_TRUSTED_PROXIES", "127.0.0.1,::1")),
		PprofAddr:      strings.TrimSpace(getEnv("STUDIO_PPROF_ADDR", "")),
		PacksDir:       strings.TrimSpace(getEnv("STUDIO_PACKS_DIR", "./packs")),
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks required settings and prevents insecure defaults in production.
func (c Config) Validate() error {
	var errs []string
	if strings.TrimSpace(c.DatabaseURL) == "" {
		errs = append(errs, "STUDIO_DATABASE_URL is required")
	}
	if strings.TrimSpace(c.HTTPAddr) == "" {
		errs = append(errs, "STUDIO_HTTP_ADDR is required")
	}
	if strings.TrimSpace(c.WorkerSecret) == "" {
		errs = append(errs, "STUDIO_WORKER_SECRET is required")
	}
	if strings.TrimSpace(c.AdminToken) == "" {
		errs = append(errs, "STUDIO_ADMIN_TOKEN is required")
	}
	if c.Env == EnvProduction {
		if !c.CookieSecure {
			errs = append(errs, "STUDIO_COOKIE_SECURE must be true in production")
		}
		for _, credential := range []struct {
			name      string
			value     string
			minLength int
		}{
			{"STUDIO_WORKER_SECRET", c.WorkerSecret, 24},
			{"STUDIO_ADMIN_TOKEN", c.AdminToken, 24},
			{"STUDIO_S3_ACCESS_KEY", c.S3AccessKey, 16},
			{"STUDIO_S3_SECRET_KEY", c.S3SecretKey, 24},
		} {
			if !safeProductionCredential(credential.value, credential.minLength) {
				errs = append(errs, credential.name+" must be a non-default credential of sufficient length in production")
			}
		}
		// Parse exactly the URI/DSN formats used by the PostgreSQL driver. Never
		// return the parser error: it can contain the complete DSN and password.
		dbConfig, err := pgconn.ParseConfig(c.DatabaseURL)
		if err != nil || !safeProductionCredential(dbPassword(dbConfig), 16) {
			errs = append(errs, "STUDIO_DATABASE_URL must contain a valid non-default database password of sufficient length in production")
		}
	}
	if len(errs) > 0 {
		return errors.New("config validation failed: " + strings.Join(errs, "; "))
	}
	return nil
}

func dbPassword(cfg *pgconn.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Password
}

func safeProductionCredential(value string, minLength int) bool {
	value = strings.TrimSpace(value)
	if len(value) < minLength {
		return false
	}
	normalized := strings.ToLower(value)
	for _, placeholder := range []string{
		"change_me", "change-me", "changeme", "replace_me", "replaceme", "replace_with",
		"placeholder", "your_password", "your_secret", "your_token", "your_access_key",
		"studio_minio_admin", "studio_minio_secret_123456", "studio_standalone_change_me", "studio_dev_password",
	} {
		if strings.Contains(normalized, placeholder) {
			return false
		}
	}
	return true
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func defaultIfNonProd(isProd bool, devDefault string) string {
	if isProd {
		return ""
	}
	return devDefault
}

func parseBool(raw string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func splitCSV(raw string) []string {
	if strings.EqualFold(strings.TrimSpace(raw), "none") {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimRight(strings.TrimSpace(part), "/")
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
