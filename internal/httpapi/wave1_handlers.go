package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func registerWave1Routes(r *gin.Engine, v1, authed, spendGated *gin.RouterGroup, deps Dependencies) {
	// 1. Public Catalog (Studio Lines & Template Wall)
	if deps.Catalog != nil {
		v1.GET("/catalog/lines", func(c *gin.Context) {
			lines, err := deps.Catalog.ListLines(c.Request.Context(), c.Query("category"))
			if err != nil {
				respondInternalError(c, deps, "catalog_load_failed", err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"lines": lines})
		})

		v1.GET("/catalog/templates", func(c *gin.Context) {
			tmpls, err := deps.Catalog.ListTemplates(c.Request.Context(), c.Query("category"))
			if err != nil {
				respondInternalError(c, deps, "templates_load_failed", err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"templates": tmpls})
		})
	}

	// 2. Tenant-Isolated Asset Vault (SHA-256 dedup + MIME magic-byte commit)
	if deps.Assets != nil {
		authed.POST("/assets/init", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			var req struct {
				Kind      string         `json:"kind"`
				Name      string         `json:"name"`
				SHA256    string         `json:"sha256"`
				SizeBytes int64          `json:"size_bytes"`
				Metadata  map[string]any `json:"metadata"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
				return
			}
			res, err := deps.Assets.InitUpload(c.Request.Context(), asset.InitUploadInput{
				WorkspaceID: p.WorkspaceID,
				Kind:        req.Kind,
				Name:        req.Name,
				SHA256:      req.SHA256,
				SizeBytes:   req.SizeBytes,
				Metadata:    req.Metadata,
			})
			if err != nil {
				switch {
				case errors.Is(err, asset.ErrInvalidInput):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
				case errors.Is(err, asset.ErrAssetTooLarge):
					c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "asset_too_large", "message": err.Error()})
				case errors.Is(err, asset.ErrTooManyPendingUploads):
					c.JSON(http.StatusTooManyRequests, gin.H{"error": "too_many_pending_uploads", "message": err.Error()})
				default:
					respondInternalError(c, deps, "asset_init_failed", err)
				}
				return
			}
			c.JSON(http.StatusOK, res)
		})

		authed.POST("/assets/:id/commit", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			aid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_asset_id"})
				return
			}
			rec, err := deps.Assets.CommitUpload(c.Request.Context(), p.WorkspaceID, aid)
			if err != nil {
				switch {
				case errors.Is(err, asset.ErrAssetNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "asset_not_found"})
				case errors.Is(err, asset.ErrUploadMissing):
					c.JSON(http.StatusBadRequest, gin.H{"error": "upload_missing", "message": err.Error()})
				case errors.Is(err, asset.ErrUnsupportedMIME):
					c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "unsupported_mime", "message": err.Error()})
				case errors.Is(err, asset.ErrAssetTooLarge):
					c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "asset_too_large", "message": err.Error()})
				default:
					respondInternalError(c, deps, "asset_commit_failed", err)
				}
				return
			}
			c.JSON(http.StatusOK, rec)
		})

		authed.GET("/assets", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			list, err := deps.Assets.ListAssets(c.Request.Context(), p.WorkspaceID, c.Query("kind"))
			if err != nil {
				respondInternalError(c, deps, "assets_list_failed", err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"assets": list})
		})
	}

	// 3. Orders, Immutable Revisions & Free Preview Animatic
	if deps.Engine != nil {
		authed.POST("/orders", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			var req struct {
				LineSlug     string         `json:"line_slug"`
				TemplateSlug string         `json:"template_slug"`
				Title        string         `json:"title"`
				Aspect       string         `json:"aspect"`
				Inputs       map[string]any `json:"inputs"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
				return
			}
			detail, err := deps.Engine.CreateOrder(c.Request.Context(), engine.CreateOrderInput{
				WorkspaceID:  p.WorkspaceID,
				UserID:       p.UserID,
				LineSlug:     req.LineSlug,
				TemplateSlug: req.TemplateSlug,
				Title:        req.Title,
				Aspect:       req.Aspect,
				Inputs:       req.Inputs,
			})
			if err != nil {
				switch {
				case errors.Is(err, catalog.ErrLineNotFound), errors.Is(err, catalog.ErrTemplateNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "catalog_not_found", "message": err.Error()})
				case errors.Is(err, catalog.ErrInvalidAspect), errors.Is(err, catalog.ErrInvalidInputs):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_inputs", "message": err.Error()})
				default:
					respondInternalError(c, deps, "order_create_failed", err)
				}
				return
			}
			c.JSON(http.StatusCreated, detail)
		})

		authed.GET("/orders", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			limit, _ := strconv.Atoi(c.DefaultQuery("limit", "30"))
			orders, err := deps.Engine.ListOrders(c.Request.Context(), p.WorkspaceID, limit)
			if err != nil {
				respondInternalError(c, deps, "orders_list_failed", err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"orders": orders})
		})

		authed.GET("/orders/:id", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			oid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
				return
			}
			detail, err := deps.Engine.GetOrder(c.Request.Context(), p.WorkspaceID, oid)
			if err != nil {
				if errors.Is(err, engine.ErrOrderNotFound) {
					c.JSON(http.StatusNotFound, gin.H{"error": "order_not_found"})
					return
				}
				respondInternalError(c, deps, "order_load_failed", err)
				return
			}
			c.JSON(http.StatusOK, detail)
		})

		authed.POST("/orders/:id/revisions", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			oid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
				return
			}
			var req struct {
				Kind   string         `json:"kind"`
				Inputs map[string]any `json:"inputs"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
				return
			}
			detail, err := deps.Engine.CreateRevision(c.Request.Context(), engine.CreateRevisionInput{
				WorkspaceID: p.WorkspaceID,
				OrderID:     oid,
				Kind:        req.Kind,
				Inputs:      req.Inputs,
			})
			if err != nil {
				switch {
				case errors.Is(err, engine.ErrOrderNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "order_not_found"})
				case errors.Is(err, engine.ErrInvalidState):
					c.JSON(http.StatusConflict, gin.H{"error": "invalid_state", "message": err.Error()})
				case errors.Is(err, engine.ErrInvalidInput), errors.Is(err, catalog.ErrInvalidInputs):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
				default:
					respondInternalError(c, deps, "revision_create_failed", err)
				}
				return
			}
			c.JSON(http.StatusCreated, detail)
		})

		authed.POST("/orders/:id/preview", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			oid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
				return
			}
			job, err := deps.Engine.RequestPreview(c.Request.Context(), p.WorkspaceID, oid)
			if err != nil {
				switch {
				case errors.Is(err, engine.ErrOrderNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "order_not_found"})
				case errors.Is(err, engine.ErrInvalidState):
					c.JSON(http.StatusConflict, gin.H{"error": "invalid_state", "message": err.Error()})
				case errors.Is(err, engine.ErrFreePreviewInProgress), errors.Is(err, engine.ErrDailyFreeQuotaReached):
					c.JSON(http.StatusTooManyRequests, gin.H{"error": "preview_quota_exceeded", "message": err.Error()})
				default:
					respondInternalError(c, deps, "preview_queue_failed", err)
				}
				return
			}
			c.JSON(http.StatusAccepted, job)
		})

		// Hard Spend-Gate: ONLY web_session + CSRF can approve paid render!
		spendGated.POST("/orders/:id/approve-spend", func(c *gin.Context) {
			p, _ := auth.CurrentPrincipal(c)
			oid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
				return
			}
			var req struct {
				QuoteHash      string `json:"quote_hash"`
				IdempotencyKey string `json:"idempotency_key"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
				return
			}
			res, err := deps.Engine.ApproveSpend(c.Request.Context(), engine.ApproveSpendInput{
				WorkspaceID:    p.WorkspaceID,
				OrderID:        oid,
				QuoteHash:      req.QuoteHash,
				IdempotencyKey: req.IdempotencyKey,
			})
			if err != nil {
				switch {
				case errors.Is(err, engine.ErrOrderNotFound), errors.Is(err, billing.ErrOrderOrRevisionNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "order_not_found"})
				case errors.Is(err, engine.ErrInvalidInput):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
				case errors.Is(err, engine.ErrInvalidState), errors.Is(err, engine.ErrQuoteMismatch), errors.Is(err, billing.ErrIdempotencyConflict):
					c.JSON(http.StatusConflict, gin.H{"error": "quote_or_state_conflict", "message": err.Error()})
				case errors.Is(err, engine.ErrQuoteExpired):
					c.JSON(http.StatusGone, gin.H{"error": "quote_expired", "message": err.Error()})
				case errors.Is(err, billing.ErrInsufficientCredits):
					c.JSON(http.StatusPaymentRequired, gin.H{"error": "insufficient_credits", "message": err.Error()})
				default:
					respondInternalError(c, deps, "approve_spend_failed", err)
				}
				return
			}
			status := http.StatusAccepted
			if res.Reservation.Replayed {
				status = http.StatusOK
			}
			c.JSON(status, res)
		})

		// 4. Internal Cross-Language Worker Lease HTTP API
		workers := r.Group("/internal/v1/workers")
		workers.Use(auth.RequireWorkerSecret(deps.Config.WorkerSecret))
		{
			workers.POST("/claim", func(c *gin.Context) {
				var req workercontract.ClaimRequest
				if err := c.ShouldBindJSON(&req); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
					return
				}
				env, err := deps.Engine.ClaimJob(c.Request.Context(), req)
				if err != nil {
					if errors.Is(err, engine.ErrInvalidInput) {
						c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
						return
					}
					respondInternalError(c, deps, "claim_failed", err)
					return
				}
				if env == nil {
					c.Status(http.StatusNoContent)
					return
				}
				c.JSON(http.StatusOK, env)
			})

			workers.POST("/jobs/:id/heartbeat", func(c *gin.Context) {
				jid, err := uuid.Parse(c.Param("id"))
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_job_id"})
					return
				}
				var req workercontract.HeartbeatRequest
				if err := c.ShouldBindJSON(&req); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
					return
				}
				job, err := deps.Engine.HeartbeatJob(c.Request.Context(), jid, req)
				if err != nil {
					switch {
					case errors.Is(err, engine.ErrJobNotFound):
						c.JSON(http.StatusNotFound, gin.H{"error": "job_not_found"})
					case errors.Is(err, engine.ErrLeaseMismatch):
						c.JSON(http.StatusConflict, gin.H{"error": "lease_mismatch"})
					case errors.Is(err, engine.ErrInvalidInput):
						c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
					default:
						respondInternalError(c, deps, "heartbeat_failed", err)
					}
					return
				}
				c.JSON(http.StatusOK, job)
			})

			workers.POST("/jobs/:id/complete", func(c *gin.Context) {
				jid, err := uuid.Parse(c.Param("id"))
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_job_id"})
					return
				}
				var req workercontract.CompleteRequest
				if err := c.ShouldBindJSON(&req); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
					return
				}
				detail, err := deps.Engine.CompleteJob(c.Request.Context(), jid, req)
				if err != nil {
					switch {
					case errors.Is(err, engine.ErrInvalidInput):
						c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_output"})
					case errors.Is(err, engine.ErrJobNotFound):
						c.JSON(http.StatusNotFound, gin.H{"error": "job_not_found"})
					case errors.Is(err, engine.ErrLeaseMismatch):
						c.JSON(http.StatusConflict, gin.H{"error": "lease_mismatch"})
					default:
						respondInternalError(c, deps, "complete_failed", err)
					}
					return
				}
				c.JSON(http.StatusOK, detail)
			})

			workers.POST("/jobs/:id/fail", func(c *gin.Context) {
				jid, err := uuid.Parse(c.Param("id"))
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_job_id"})
					return
				}
				var req workercontract.FailRequest
				if err := c.ShouldBindJSON(&req); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
					return
				}
				job, err := deps.Engine.FailJob(c.Request.Context(), jid, req)
				if err != nil {
					switch {
					case errors.Is(err, engine.ErrInvalidInput):
						c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
					case errors.Is(err, engine.ErrJobNotFound):
						c.JSON(http.StatusNotFound, gin.H{"error": "job_not_found"})
					case errors.Is(err, engine.ErrLeaseMismatch):
						c.JSON(http.StatusConflict, gin.H{"error": "lease_mismatch"})
					default:
						respondInternalError(c, deps, "fail_report_failed", err)
					}
					return
				}
				c.JSON(http.StatusOK, job)
			})
		}
	}

	registerEventStream(authed, deps)
}
