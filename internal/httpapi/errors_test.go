package httpapi

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/studio-hub/studio-hub/internal/security"
)

func TestInternalErrorRedactsClientDetailsAndCorrelatesLog(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	deps := Dependencies{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	router := gin.New()
	router.Use(security.RequestIDAndLogger(nil))
	router.GET("/failure", func(c *gin.Context) {
		respondInternalError(c, deps, "operation_failed", errors.New("driver: internal_private_table connection error SQLSTATE XX000"))
	})
	router.GET("/conflict", func(c *gin.Context) {
		respondInternalError(c, deps, "operation_failed", &pgconn.PgError{Code: "23505", Message: "internal_unique_constraint"})
	})
	for _, p := range []struct {
		path   string
		status int
	}{{"/failure", 500}, {"/conflict", 409}} {
		req := httptest.NewRequest(http.MethodGet, p.path, nil)
		req.Header.Set(security.RequestIDHeader, "review-request-id")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != p.status || !strings.Contains(rec.Body.String(), "review-request-id") {
			t.Fatalf("status/correlation: %d %s", rec.Code, rec.Body.String())
		}
		for _, secret := range []string{"internal_private_table", "internal_unique_constraint", "SQLSTATE"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("internal detail leaked: %s", rec.Body.String())
			}
		}
	}
	if !strings.Contains(logs.String(), "review-request-id") || !strings.Contains(logs.String(), "internal_private_table") {
		t.Fatal("server error log lacks correlation/cause")
	}
}

func TestPanicRecoveryDoesNotDumpCredentialsOrRequestBody(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	// A missing auth dependency deterministically exercises the real router's
	// recovery path after JSON decoding, with sensitive request fields present.
	router := NewRouter(Dependencies{Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"panic@example.test","password":"body-password-must-stay-private"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "studio_session=cookie-must-stay-private")
	req.Header.Set("X-CSRF-Token", "csrf-must-stay-private")
	req.Header.Set("Authorization", "Bearer bearer-must-stay-private")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get(security.RequestIDHeader) == "" {
		t.Fatalf("panic recovery: %d %s", rec.Code, rec.Body.String())
	}
	for _, secret := range []string{"body-password-must-stay-private", "cookie-must-stay-private", "csrf-must-stay-private", "bearer-must-stay-private"} {
		if strings.Contains(logs.String(), secret) || strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("panic leaked credential %q", secret)
		}
	}
}
