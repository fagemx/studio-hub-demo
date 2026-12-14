package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/metrics"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/security"
)

const defaultMaxJSONBodyBytes int64 = 1 << 20 // 1 MiB

type Dependencies struct {
	Config       config.Config
	DB           *gorm.DB
	Redis        *redis.Client
	Auth         *auth.Service
	Billing      *billing.Service
	Catalog      *catalog.Service
	Assets       *asset.Service
	Engine       *engine.Service
	Packs        *pack.Registry
	Projects     *project.Service
	Broker       *realtime.Broker
	RateLimiter  *security.RateLimiter
	Metrics      *metrics.Registry
	Logger       *slog.Logger
	Orchestrator *router.Orchestrator
}

func NewRouter(deps Dependencies) *gin.Engine {
	if deps.Config.Env == config.EnvProduction || deps.Config.Env == config.EnvTest {
		gin.SetMode(gin.ReleaseMode)
	}

	rl := deps.RateLimiter
	if rl == nil {
		rl = security.NewRateLimiter(deps.Redis, "studio:rl:v1")
	}
	reg := deps.Metrics
	if reg == nil {
		reg = metrics.NewRegistry(deps.DB)
	}
	deps.RateLimiter = rl
	deps.Metrics = reg

	r := gin.New()
	if len(deps.Config.TrustedProxies) > 0 {
		_ = r.SetTrustedProxies(deps.Config.TrustedProxies)
	} else {
		_ = r.SetTrustedProxies(nil)
	}

	// Gin's default recovery dumps request headers; Cookie/CSRF values must
	// never be written to crash logs. Keep a stack without request contents.
	r.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, recovered any) {
		if deps.Logger != nil {
			deps.Logger.ErrorContext(c.Request.Context(), "request_panic", "request_id", security.GetRequestID(c), "panic_type", fmt.Sprintf("%T", recovered), "stack", string(debug.Stack()))
		}
		respondInternalError(c, deps, "internal_error", errors.New("unexpected request panic"))
	}))
	r.Use(security.RequestIDAndLogger(deps.Logger))
	r.Use(reg.Middleware())
	r.Use(security.SecurityHeaders(deps.Config.Env == config.EnvProduction))
	r.Use(security.StrictCORS(deps.Config.AllowedOrigins))
	r.Use(security.BodySizeLimit(defaultMaxJSONBodyBytes))

	r.GET("/healthz", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()

		checks := gin.H{}
		healthy := true

		sqlDB, err := deps.DB.DB()
		if err != nil || sqlDB.PingContext(ctx) != nil {
			checks["postgres"] = "down"
			healthy = false
		} else {
			checks["postgres"] = "ok"
		}

		if deps.Redis != nil {
			if err := deps.Redis.Ping(ctx).Err(); err != nil {
				checks["redis"] = "down"
				healthy = false
			} else {
				checks["redis"] = "ok"
			}
		} else {
			checks["redis"] = "disabled"
		}

		status := http.StatusOK
		state := "ok"
		if !healthy {
			status = http.StatusServiceUnavailable
			state = "degraded"
		}
		c.JSON(status, gin.H{
			"status":   state,
			"env":      deps.Config.Env,
			"no_spend": deps.Config.NoSpend,
			"checks":   checks,
		})
	})

	v1 := r.Group("/api/v1")

	// Protected Prometheus metrics endpoint (admin-only to avoid leaking operational telemetry)
	r.GET("/metrics", auth.RequireAdmin(deps.Config.AdminToken), reg.Handler())

	// CPU DoS protection gate around bcrypt password hashing (max 8 concurrent ops)
	bcryptGate := security.ConcurrencyGate(8, 300*time.Millisecond)

	// Public auth routes (strict IP rate limits + bcrypt concurrency cap)
	v1.POST("/auth/register", rl.Middleware("auth_register", 10, 60), bcryptGate, func(c *gin.Context) {
		var req struct {
			Email         string `json:"email"`
			Password      string `json:"password"`
			DisplayName   string `json:"display_name"`
			WorkspaceName string `json:"workspace_name"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		res, err := deps.Auth.Register(c.Request.Context(), auth.RegisterInput{
			Email:         req.Email,
			Password:      req.Password,
			DisplayName:   req.DisplayName,
			WorkspaceName: req.WorkspaceName,
		})
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			case errors.Is(err, auth.ErrEmailExists):
				c.JSON(http.StatusConflict, gin.H{"error": "email_exists", "message": err.Error()})
			default:
				respondInternalError(c, deps, "internal_error", err)
			}
			return
		}
		c.JSON(http.StatusCreated, res)
	})

	v1.POST("/auth/login", rl.Middleware("auth_login", 20, 60), bcryptGate, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		var req struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		res, err := deps.Auth.LoginWeb(c.Request.Context(), req.Email, req.Password)
		if err != nil {
			if errors.Is(err, auth.ErrInvalidCredentials) {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_credentials", "message": err.Error()})
				return
			}
			respondInternalError(c, deps, "internal_error", err)
			return
		}

		c.SetSameSite(http.SameSiteLaxMode)
		c.SetCookie(
			auth.SessionCookieName,
			res.SessionToken,
			int(time.Until(res.ExpiresAt).Seconds()),
			"/",
			"",
			deps.Config.CookieSecure,
			true, // HttpOnly
		)
		c.JSON(http.StatusOK, res)
	})

	// Authenticated routes (both web_session and bridge_mcp/api_key)
	authed := v1.Group("/")
	authed.Use(rl.Middleware("api_general", 300, 60))
	authed.Use(auth.RequireAuth(deps.Auth))
	{
		authed.GET("/auth/me", func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			p, _ := auth.CurrentPrincipal(c)
			wallet, err := deps.Billing.GetWallet(c.Request.Context(), p.WorkspaceID)
			if err != nil {
				respondInternalError(c, deps, "wallet_load_failed", err)
				return
			}
			payload := gin.H{
				"principal": p,
				"wallet":    wallet,
			}
			if p.TokenKind == auth.TokenKindWebSession {
				payload["csrf_token"] = p.CSRFToken
			}
			c.JSON(http.StatusOK, payload)
		})

		authed.POST("/auth/logout", func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			p, _ := auth.CurrentPrincipal(c)
			if err := deps.Auth.RevokeToken(c.Request.Context(), p, p.TokenID); err != nil {
				if errors.Is(err, auth.ErrAuthUnavailable) {
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable", "request_id": security.GetRequestID(c)})
					return
				}
				respondInternalError(c, deps, "logout_failed", err)
				return
			}
			if p.TokenKind == auth.TokenKindWebSession {
				c.SetSameSite(http.SameSiteLaxMode)
				c.SetCookie(auth.SessionCookieName, "", -1, "/", "", deps.Config.CookieSecure, true)
			}
			c.Status(http.StatusNoContent)
		})

		authed.POST("/auth/bridge-tokens", func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			p, _ := auth.CurrentPrincipal(c)
			var req struct {
				Label string `json:"label"`
			}
			_ = c.ShouldBindJSON(&req)
			issued, err := deps.Auth.IssueBridgeMCPToken(c.Request.Context(), p, req.Label)
			if err != nil {
				if errors.Is(err, auth.ErrForbidden) {
					c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "message": err.Error()})
					return
				}
				respondInternalError(c, deps, "internal_error", err)
				return
			}
			c.JSON(http.StatusCreated, issued)
		})

		authed.DELETE("/auth/tokens/:id", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			tid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_token_id"})
				return
			}
			if err := deps.Auth.RevokeToken(c.Request.Context(), p, tid); err != nil {
				if errors.Is(err, auth.ErrTokenNotFound) {
					c.JSON(http.StatusNotFound, gin.H{"error": "token_not_found"})
					return
				}
				respondInternalError(c, deps, "internal_error", err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"revoked": true})
		})

		authed.GET("/billing/wallet", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
			wallet, err := deps.Billing.GetWallet(c.Request.Context(), p.WorkspaceID)
			if err != nil {
				respondInternalError(c, deps, "wallet_load_failed", err)
				return
			}
			entries, err := deps.Billing.ListLedger(c.Request.Context(), p.WorkspaceID, limit)
			if err != nil {
				respondInternalError(c, deps, "ledger_load_failed", err)
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"wallet":  wallet,
				"entries": entries,
			})
		})

		authed.POST("/billing/redeem", rl.Middleware("billing_redeem", 15, 60), func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			var req struct {
				Code string `json:"code"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
				return
			}
			res, err := deps.Billing.RedeemCode(c.Request.Context(), p.WorkspaceID, req.Code)
			if err != nil {
				switch {
				case errors.Is(err, billing.ErrInvalidInput):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
				case errors.Is(err, billing.ErrRedeemCodeNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "redeem_code_not_found"})
				case errors.Is(err, billing.ErrRedeemCodeExpired):
					c.JSON(http.StatusGone, gin.H{"error": "redeem_code_expired"})
				case errors.Is(err, billing.ErrRedeemCodeExhausted):
					c.JSON(http.StatusConflict, gin.H{"error": "redeem_code_exhausted"})
				case errors.Is(err, billing.ErrRedeemCodeAlreadyClaimed):
					c.JSON(http.StatusConflict, gin.H{"error": "redeem_code_already_claimed"})
				default:
					respondInternalError(c, deps, "internal_error", err)
				}
				return
			}
			c.JSON(http.StatusOK, res)
		})

		// Hard Spend-Gate routes: STRICTLY web_session only (MCP/bridge always 403 + audited)
		spendGated := authed.Group("/")
		spendGated.Use(auth.RequireWebSpendGate(deps.Auth, deps.Config.PublicWebURL))
		{
			spendGated.POST("/billing/reservations", func(c *gin.Context) {
				p, _ := auth.CurrentPrincipal(c)
				var req struct {
					OrderID        string `json:"order_id"`
					RevisionID     string `json:"revision_id"`
					Credits        int64  `json:"credits"`
					IdempotencyKey string `json:"idempotency_key"`
					Note           string `json:"note"`
				}
				if err := c.ShouldBindJSON(&req); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
					return
				}
				oid, err := uuid.Parse(req.OrderID)
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
					return
				}
				rid, err := uuid.Parse(req.RevisionID)
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_revision_id"})
					return
				}

				if deps.Engine == nil {
					c.JSON(http.StatusNotImplemented, gin.H{"error": "reservation_orchestration_unavailable"})
					return
				}
				// Keep the legacy response shape, but never expose an independent
				// wallet freeze: approval, reservation and job are one transaction.
				detail, err := deps.Engine.GetOrder(c.Request.Context(), p.WorkspaceID, oid)
				if errors.Is(err, engine.ErrOrderNotFound) || err == nil && (detail.Order.CurrentRevisionID == nil || detail.CurrentRevision.ID != rid) {
					c.JSON(http.StatusNotFound, gin.H{"error": "order_or_revision_not_found"})
					return
				}
				if err != nil {
					respondInternalError(c, deps, "reservation_failed", err)
					return
				}
				res, err := deps.Engine.ApproveSpend(c.Request.Context(), engine.ApproveSpendInput{
					WorkspaceID:        p.WorkspaceID,
					OrderID:            oid,
					QuoteHash:          detail.CurrentRevision.QuoteHash,
					IdempotencyKey:     req.IdempotencyKey,
					ExpectedRevisionID: rid,
					ExpectedCredits:    &req.Credits,
				})
				if err != nil {
					switch {
					case errors.Is(err, billing.ErrOrderOrRevisionNotFound), errors.Is(err, engine.ErrOrderNotFound):
						c.JSON(http.StatusNotFound, gin.H{"error": "order_or_revision_not_found"})
					case errors.Is(err, billing.ErrInvalidAmount), errors.Is(err, billing.ErrInvalidInput), errors.Is(err, engine.ErrInvalidInput):
						c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
					case errors.Is(err, billing.ErrInsufficientCredits):
						c.JSON(http.StatusPaymentRequired, gin.H{"error": "insufficient_credits", "message": err.Error()})
					case errors.Is(err, billing.ErrIdempotencyConflict):
						c.JSON(http.StatusConflict, gin.H{"error": "idempotency_conflict", "message": err.Error()})
					case errors.Is(err, engine.ErrInvalidState), errors.Is(err, engine.ErrQuoteMismatch):
						c.JSON(http.StatusConflict, gin.H{"error": "quote_or_state_conflict"})
					case errors.Is(err, engine.ErrQuoteExpired):
						c.JSON(http.StatusGone, gin.H{"error": "quote_expired"})
					default:
						respondInternalError(c, deps, "internal_error", err)
					}
					return
				}
				status := http.StatusCreated
				if res.Reservation.Replayed {
					status = http.StatusOK
				}
				c.JSON(status, res.Reservation)
			})
		}

		registerWave1Routes(r, v1, authed, spendGated, deps)
		registerProjectRoutes(r, v1, authed, deps)
	}

	// Admin routes
	admin := v1.Group("/admin")
	admin.Use(auth.RequireAdmin(deps.Config.AdminToken))
	{
		admin.POST("/redeem-codes", func(c *gin.Context) {
			var req struct {
				Code      string     `json:"code"`
				Credits   int64      `json:"credits"`
				MaxUses   int        `json:"max_uses"`
				ExpiresAt *time.Time `json:"expires_at"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
				return
			}
			rc, err := deps.Billing.CreateRedeemCode(c.Request.Context(), billing.CreateRedeemCodeInput{
				Code:      req.Code,
				Credits:   req.Credits,
				MaxUses:   req.MaxUses,
				ExpiresAt: req.ExpiresAt,
			})
			if err != nil {
				if errors.Is(err, billing.ErrInvalidInput) || errors.Is(err, billing.ErrInvalidAmount) {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
				} else {
					respondInternalError(c, deps, "create_failed", err)
				}
				return
			}
			c.JSON(http.StatusCreated, rc)
		})

		admin.POST("/topup", func(c *gin.Context) {
			var req struct {
				WorkspaceID    string `json:"workspace_id"`
				Credits        int64  `json:"credits"`
				IdempotencyKey string `json:"idempotency_key"`
				Note           string `json:"note"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
				return
			}
			wsID, err := uuid.Parse(req.WorkspaceID)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_workspace_id"})
				return
			}
			res, err := deps.Billing.TopUp(c.Request.Context(), billing.TopUpInput{
				WorkspaceID:    wsID,
				Credits:        req.Credits,
				IdempotencyKey: req.IdempotencyKey,
				Note:           req.Note,
			})
			if err != nil {
				switch {
				case errors.Is(err, billing.ErrWalletNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "wallet_not_found"})
				case errors.Is(err, billing.ErrIdempotencyConflict):
					c.JSON(http.StatusConflict, gin.H{"error": "idempotency_conflict"})
				case errors.Is(err, billing.ErrInvalidInput), errors.Is(err, billing.ErrInvalidAmount):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
				default:
					respondInternalError(c, deps, "topup_failed", err)
				}
				return
			}
			c.JSON(http.StatusOK, res)
		})
	}

	registerOpsRoutes(v1, deps)

	return r
}
