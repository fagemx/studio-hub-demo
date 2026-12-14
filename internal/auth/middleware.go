package auth

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const principalContextKey = "studio.principal"

// CurrentPrincipal retrieves the authenticated principal from Gin context.
func CurrentPrincipal(c *gin.Context) (Principal, bool) {
	v, ok := c.Get(principalContextKey)
	if !ok {
		return Principal{}, false
	}
	p, ok := v.(Principal)
	return p, ok
}

// RequireAuth authenticates callers via either Bearer token (bridge_mcp/api_key)
// or web_session Cookie (with mandatory X-CSRF-Token check on mutating methods).
func RequireAuth(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			raw := strings.TrimSpace(authHeader[7:])
			p, err := svc.AuthenticateBearer(c.Request.Context(), raw)
			if err != nil {
				if errors.Is(err, ErrAuthUnavailable) {
					c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
					return
				}
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
					"error":   "unauthorized",
					"message": "invalid or expired bearer token",
				})
				return
			}
			c.Set(principalContextKey, p)
			c.Next()
			return
		}

		cookieVal, err := c.Cookie(SessionCookieName)
		if err != nil || strings.TrimSpace(cookieVal) == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "unauthorized",
				"message": "authentication required",
			})
			return
		}

		p, err := svc.AuthenticateWebCookie(c.Request.Context(), cookieVal)
		if err != nil {
			if errors.Is(err, ErrAuthUnavailable) {
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
				return
			}
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "unauthorized",
				"message": "invalid or expired web session",
			})
			return
		}

		if isMutatingMethod(c.Request.Method) {
			gotCSRF := strings.TrimSpace(c.GetHeader(CSRFHeaderName))
			if gotCSRF == "" || subtle.ConstantTimeCompare([]byte(gotCSRF), []byte(p.CSRFToken)) != 1 {
				_ = svc.RecordAudit(c.Request.Context(), AuditInput{
					WorkspaceID: &p.WorkspaceID,
					UserID:      &p.UserID,
					TokenID:     &p.TokenID,
					TokenKind:   p.TokenKind,
					Action:      "csrf_check",
					Outcome:     "DENIED_403",
					HTTPStatus:  http.StatusForbidden,
					RemoteIP:    c.ClientIP(),
					Detail: map[string]any{
						"method": c.Request.Method,
						"path":   c.Request.URL.Path,
					},
				})
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"error":   "csrf_invalid",
					"message": "missing or invalid X-CSRF-Token header for web session",
				})
				return
			}
		}

		c.Set(principalContextKey, p)
		c.Next()
	}
}

// RequireWebSpendGate enforces the hard security boundary:
// ONLY an authenticated browser web_session (with CSRF already verified by RequireAuth)
// may confirm paid spend. bridge_mcp and non-spending API keys are always rejected with 403
// and recorded in audit_events.
func RequireWebSpendGate(svc *Service, publicWebURL string) gin.HandlerFunc {
	workbenchBase := strings.TrimRight(publicWebURL, "/")
	return func(c *gin.Context) {
		p, ok := CurrentPrincipal(c)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		if !p.CanApproveWebSpend() {
			_ = svc.RecordAudit(c.Request.Context(), AuditInput{
				WorkspaceID: &p.WorkspaceID,
				UserID:      &p.UserID,
				TokenID:     &p.TokenID,
				TokenKind:   p.TokenKind,
				Action:      "approve_spend",
				Outcome:     "DENIED_403",
				HTTPStatus:  http.StatusForbidden,
				RemoteIP:    c.ClientIP(),
				Detail: map[string]any{
					"method": c.Request.Method,
					"path":   c.Request.URL.Path,
					"reason": "non_web_session_spend_attempt",
				},
			})
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error":         "spend_confirmation_web_only",
				"message":       "Paid confirmation is strictly restricted to the authenticated web workbench; MCP/bridge tokens cannot confirm spend.",
				"workbench_url": workbenchBase + "/workbench",
			})
			return
		}
		c.Next()
	}
}

// RequireAdmin verifies the X-Admin-Token header using constant-time comparison.
func RequireAdmin(adminToken string) gin.HandlerFunc {
	expected := []byte(adminToken)
	return func(c *gin.Context) {
		got := []byte(strings.TrimSpace(c.GetHeader("X-Admin-Token")))
		if len(expected) == 0 || subtle.ConstantTimeCompare(got, expected) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "admin_unauthorized",
				"message": "valid X-Admin-Token header required",
			})
			return
		}
		c.Next()
	}
}

// RequireWorkerSecret verifies the X-Worker-Secret header for internal cross-language workers.
func RequireWorkerSecret(workerSecret string) gin.HandlerFunc {
	expected := []byte(workerSecret)
	return func(c *gin.Context) {
		got := []byte(strings.TrimSpace(c.GetHeader("X-Worker-Secret")))
		if len(expected) == 0 || subtle.ConstantTimeCompare(got, expected) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "worker_unauthorized",
				"message": "valid X-Worker-Secret header required",
			})
			return
		}
		c.Next()
	}
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}
