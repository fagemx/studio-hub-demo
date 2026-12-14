package security

import (
	"bytes"
	"crypto/subtle"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	RequestIDHeader = "X-Request-Id"
	requestIDCtxKey = "studio.request_id"
)

func GetRequestID(c *gin.Context) string {
	if v, ok := c.Get(requestIDCtxKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// RequestIDAndLogger attaches a validated X-Request-Id and logs structured slog access events.
func RequestIDAndLogger(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		rid := sanitizeRequestID(c.GetHeader(RequestIDHeader))
		if rid == "" {
			rid = uuid.NewString()
		}
		c.Set(requestIDCtxKey, rid)
		c.Header(RequestIDHeader, rid)

		start := time.Now()
		c.Next()
		elapsed := time.Since(start)

		if log != nil {
			status := c.Writer.Status()
			attrs := []any{
				"request_id", rid,
				"method", c.Request.Method,
				"path", c.FullPath(),
				"raw_path", c.Request.URL.Path,
				"status", status,
				"latency_ms", elapsed.Milliseconds(),
				"client_ip", c.ClientIP(),
			}
			switch {
			case status >= 500:
				log.Error("http_request", attrs...)
			case status >= 400:
				log.Warn("http_request", attrs...)
			default:
				log.Info("http_request", attrs...)
			}
		}
	}
}

// SecurityHeaders adds baseline browser hardening headers (and HSTS in production).
func SecurityHeaders(isProd bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if isProd {
			c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		c.Next()
	}
}

// StrictCORS enforces an explicit Origin allowlist (never reflecting arbitrary origins
// alongside Access-Control-Allow-Credentials: true).
func StrictCORS(allowedOrigins []string) gin.HandlerFunc {
	allowed := make([]string, 0, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if norm, ok := normalizeOrigin(o); ok {
			allowed = append(allowed, norm)
		}
	}

	return func(c *gin.Context) {
		originRaw := strings.TrimSpace(c.GetHeader("Origin"))
		c.Header("Vary", "Origin")

		if originRaw != "" {
			originNorm, ok := normalizeOrigin(originRaw)
			if ok && originAllowed(originNorm, allowed) {
				c.Header("Access-Control-Allow-Origin", originNorm)
				c.Header("Access-Control-Allow-Credentials", "true")
				c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, X-CSRF-Token, X-Request-Id, X-Admin-Token")
				c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				c.Header("Access-Control-Max-Age", "600")
			} else if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
		}

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// BodySizeLimit rejects oversized JSON/API payloads (413) before decoding can exhaust RAM.
// Modeled after QuantumNous/new-api middleware/request_body_limit.go.
func BodySizeLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if maxBytes <= 0 || c.Request.Body == nil || c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
			c.Next()
			return
		}
		if c.Request.ContentLength > maxBytes {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
				"error":      "request_body_too_large",
				"max_bytes":  maxBytes,
				"request_id": GetRequestID(c),
			})
			return
		}

		orig := c.Request.Body
		data, err := io.ReadAll(io.LimitReader(orig, maxBytes+1))
		_ = orig.Close()
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
				"error":      "invalid_request_body",
				"request_id": GetRequestID(c),
			})
			return
		}
		if int64(len(data)) > maxBytes {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
				"error":      "request_body_too_large",
				"max_bytes":  maxBytes,
				"request_id": GetRequestID(c),
			})
			return
		}

		c.Request.Body = io.NopCloser(bytes.NewReader(data))
		c.Request.ContentLength = int64(len(data))
		c.Next()
	}
}

// ConcurrencyGate caps concurrent CPU-heavy calls (such as bcrypt login hashing) so a
// credential-stuffing burst cannot starve paying users.
func ConcurrencyGate(maxConcurrent int, waitTimeout time.Duration) gin.HandlerFunc {
	if maxConcurrent <= 0 {
		maxConcurrent = 8
	}
	if waitTimeout <= 0 {
		waitTimeout = 300 * time.Millisecond
	}
	sem := make(chan struct{}, maxConcurrent)

	return func(c *gin.Context) {
		timer := time.NewTimer(waitTimeout)
		select {
		case sem <- struct{}{}:
			timer.Stop()
			defer func() { <-sem }()
			c.Next()
		case <-c.Request.Context().Done():
			timer.Stop()
			c.AbortWithStatus(statusClientClosedRequest)
		case <-timer.C:
			c.Header("Retry-After", "1")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error":      "server_busy",
				"message":    "authentication capacity saturated; retry shortly",
				"request_id": GetRequestID(c),
			})
		}
	}
}

func normalizeOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

func originAllowed(origin string, allowed []string) bool {
	for _, a := range allowed {
		if subtle.ConstantTimeCompare([]byte(origin), []byte(a)) == 1 {
			return true
		}
	}
	return false
}

func sanitizeRequestID(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || len(s) > 64 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.'
		if !ok {
			return ""
		}
	}
	return s
}
