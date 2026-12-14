package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func registerProjectRoutes(r *gin.Engine, v1, authed *gin.RouterGroup, deps Dependencies) {
	// 1. Public Pluggable Packs Catalog
	if deps.Packs != nil {
		v1.GET("/packs", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"packs": deps.Packs.List(c.Query("category"))})
		})

		v1.GET("/packs/:slug", func(c *gin.Context) {
			p, err := deps.Packs.Get(c.Param("slug"))
			if err != nil {
				if errors.Is(err, pack.ErrPackNotFound) {
					c.JSON(http.StatusNotFound, gin.H{"error": "pack_not_found"})
					return
				}
				respondInternalError(c, deps, "pack_load_failed", err)
				return
			}
			c.JSON(http.StatusOK, p)
		})
	}

	if deps.Projects == nil {
		return
	}

	// 2. Workspace Reusable Studio Libraries (Characters, Voices, Hook/Style Cards, Brand Kits)
	authed.GET("/library", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		items, err := deps.Projects.ListLibraryItems(c.Request.Context(), p.WorkspaceID, c.Query("kind"))
		if err != nil {
			respondInternalError(c, deps, "library_list_failed", err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	})

	authed.POST("/library", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		var req struct {
			Kind           string         `json:"kind"`
			Name           string         `json:"name"`
			Summary        string         `json:"summary"`
			Tags           []string       `json:"tags"`
			Spec           map[string]any `json:"spec"`
			PrimaryAssetID *string        `json:"primary_asset_id"`
			AssetIDs       []string       `json:"asset_ids"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		var primaryID *uuid.UUID
		if req.PrimaryAssetID != nil && strings.TrimSpace(*req.PrimaryAssetID) != "" {
			parsed, err := uuid.Parse(strings.TrimSpace(*req.PrimaryAssetID))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_primary_asset_id"})
				return
			}
			primaryID = &parsed
		}
		assetIDs := make([]uuid.UUID, 0, len(req.AssetIDs))
		for _, raw := range req.AssetIDs {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			parsed, err := uuid.Parse(strings.TrimSpace(raw))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_asset_id"})
				return
			}
			assetIDs = append(assetIDs, parsed)
		}

		item, err := deps.Projects.CreateLibraryItem(c.Request.Context(), project.CreateLibraryItemInput{
			WorkspaceID:    p.WorkspaceID,
			Kind:           req.Kind,
			Name:           req.Name,
			Summary:        req.Summary,
			Tags:           req.Tags,
			Spec:           req.Spec,
			PrimaryAssetID: primaryID,
			AssetIDs:       assetIDs,
		})
		if err != nil {
			if errors.Is(err, project.ErrInvalidInput) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
				return
			}
			respondInternalError(c, deps, "library_create_failed", err)
			return
		}
		c.JSON(http.StatusCreated, item)
	})

	authed.PATCH("/library/:id", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_library_item_id"})
			return
		}
		var req struct {
			Name           *string        `json:"name"`
			Summary        *string        `json:"summary"`
			Tags           *[]string      `json:"tags"`
			Spec           map[string]any `json:"spec"`
			PrimaryAssetID *string        `json:"primary_asset_id"`
			ClearPrimary   bool           `json:"clear_primary_asset"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		var primaryID *uuid.UUID
		if req.PrimaryAssetID != nil && strings.TrimSpace(*req.PrimaryAssetID) != "" {
			parsed, err := uuid.Parse(strings.TrimSpace(*req.PrimaryAssetID))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_primary_asset_id"})
				return
			}
			primaryID = &parsed
		}
		item, err := deps.Projects.UpdateLibraryItem(c.Request.Context(), project.UpdateLibraryItemInput{
			WorkspaceID:    p.WorkspaceID,
			ItemID:         id,
			Name:           req.Name,
			Summary:        req.Summary,
			Tags:           req.Tags,
			Spec:           req.Spec,
			PrimaryAssetID: primaryID,
			ClearPrimary:   req.ClearPrimary,
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrLibraryItemNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "library_item_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "library_update_failed", err)
			}
			return
		}
		c.JSON(http.StatusOK, item)
	})

	authed.DELETE("/library/:id", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_library_item_id"})
			return
		}
		if err := deps.Projects.DeleteLibraryItem(c.Request.Context(), p.WorkspaceID, id); err != nil {
			if errors.Is(err, project.ErrInvalidState) {
				c.JSON(http.StatusConflict, gin.H{"error": "library_item_busy"})
				return
			}
			if errors.Is(err, project.ErrLibraryItemNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "library_item_not_found"})
				return
			}
			respondInternalError(c, deps, "library_delete_failed", err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"deleted": true})
	})

	// 3. Projects, Versioned Docs, Shots, Takes, Handoff Packs & Editing Desk Compose
	authed.GET("/projects", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "30"))
		list, err := deps.Projects.ListProjects(c.Request.Context(), p.WorkspaceID, limit)
		if err != nil {
			respondInternalError(c, deps, "projects_list_failed", err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"projects": list})
	})

	authed.POST("/projects", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		var req struct {
			PackSlug string         `json:"pack_slug"`
			Title    string         `json:"title"`
			Aspect   string         `json:"aspect"`
			Settings map[string]any `json:"settings"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		src := "web"
		if p.TokenKind == auth.TokenKindBridgeMCP {
			src = "bridge_mcp"
		} else if p.TokenKind == auth.TokenKindAPIKey {
			src = "api"
		}
		detail, err := deps.Projects.CreateProject(c.Request.Context(), project.CreateProjectInput{
			WorkspaceID: p.WorkspaceID,
			UserID:      p.UserID,
			PackSlug:    req.PackSlug,
			Title:       req.Title,
			Aspect:      req.Aspect,
			Settings:    req.Settings,
			Source:      src,
		})
		if err != nil {
			switch {
			case errors.Is(err, pack.ErrPackNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "pack_not_found", "message": err.Error()})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "project_create_failed", err)
			}
			return
		}
		c.JSON(http.StatusCreated, detail)
	})

	authed.GET("/projects/:id", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		detail, err := deps.Projects.GetProject(c.Request.Context(), p.WorkspaceID, pid)
		if err != nil {
			if errors.Is(err, project.ErrProjectNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "project_not_found"})
				return
			}
			respondInternalError(c, deps, "project_load_failed", err)
			return
		}
		c.JSON(http.StatusOK, detail)
	})

	authed.PATCH("/projects/:id", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		var req struct {
			Title    *string        `json:"title"`
			Aspect   *string        `json:"aspect"`
			Status   *string        `json:"status"`
			Settings map[string]any `json:"settings"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		updated, err := deps.Projects.UpdateProject(c.Request.Context(), project.UpdateProjectInput{
			WorkspaceID: p.WorkspaceID,
			ProjectID:   pid,
			Title:       req.Title,
			Aspect:      req.Aspect,
			Status:      req.Status,
			Settings:    req.Settings,
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrProjectNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "project_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "project_update_failed", err)
			}
			return
		}
		c.JSON(http.StatusOK, updated)
	})

	authed.PUT("/projects/:id/docs/:kind", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		var req struct {
			Title      string         `json:"title"`
			ContentMD  string         `json:"content_md"`
			Structured map[string]any `json:"structured"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		src := "web"
		if p.TokenKind == auth.TokenKindBridgeMCP {
			src = "bridge_mcp"
		} else if p.TokenKind == auth.TokenKindAPIKey {
			src = "api"
		}
		res, err := deps.Projects.PutDoc(c.Request.Context(), project.PutDocInput{
			WorkspaceID: p.WorkspaceID,
			ProjectID:   pid,
			DocKind:     c.Param("kind"),
			Title:       req.Title,
			ContentMD:   req.ContentMD,
			Structured:  req.Structured,
			Source:      src,
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrProjectNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "project_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "doc_save_failed", err)
			}
			return
		}
		c.JSON(http.StatusOK, res)
	})

	authed.GET("/projects/:id/docs/:kind/history", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		docs, err := deps.Projects.ListDocHistory(c.Request.Context(), p.WorkspaceID, pid, c.Param("kind"))
		if err != nil {
			if errors.Is(err, project.ErrInvalidInput) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
				return
			}
			respondInternalError(c, deps, "doc_history_failed", err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"docs": docs})
	})

	authed.POST("/projects/:id/shots", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		var req struct {
			ShotKey         string         `json:"shot_key"`
			SortOrder       int            `json:"sort_order"`
			Title           string         `json:"title"`
			Track           string         `json:"track"`
			DurationMs      int            `json:"duration_ms"`
			Capability      string         `json:"capability"`
			Provider        string         `json:"provider"`
			Prompt          string         `json:"prompt"`
			Narration       string         `json:"narration"`
			CharacterItemID *string        `json:"character_item_id"`
			VoiceItemID     *string        `json:"voice_item_id"`
			Params          map[string]any `json:"params"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		charID, err := parseOptionalUUID(req.CharacterItemID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_character_item_id"})
			return
		}
		voiceID, err := parseOptionalUUID(req.VoiceItemID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_voice_item_id"})
			return
		}
		shot, err := deps.Projects.CreateShot(c.Request.Context(), project.CreateShotInput{
			WorkspaceID:     p.WorkspaceID,
			ProjectID:       pid,
			ShotKey:         req.ShotKey,
			SortOrder:       req.SortOrder,
			Title:           req.Title,
			Track:           req.Track,
			DurationMs:      req.DurationMs,
			Capability:      req.Capability,
			Provider:        req.Provider,
			Prompt:          req.Prompt,
			Narration:       req.Narration,
			CharacterItemID: charID,
			VoiceItemID:     voiceID,
			Params:          req.Params,
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrProjectNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "project_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "shot_create_failed", err)
			}
			return
		}
		c.JSON(http.StatusCreated, shot)
	})

	authed.PATCH("/projects/:id/shots/:shotId", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		sid, err := uuid.Parse(c.Param("shotId"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_shot_id"})
			return
		}
		var req struct {
			Title           *string        `json:"title"`
			SortOrder       *int           `json:"sort_order"`
			DurationMs      *int           `json:"duration_ms"`
			Capability      *string        `json:"capability"`
			Provider        *string        `json:"provider"`
			Prompt          *string        `json:"prompt"`
			Narration       *string        `json:"narration"`
			CharacterItemID *string        `json:"character_item_id"`
			ClearCharacter  bool           `json:"clear_character"`
			VoiceItemID     *string        `json:"voice_item_id"`
			ClearVoice      bool           `json:"clear_voice"`
			Params          map[string]any `json:"params"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		charID, err := parseOptionalUUID(req.CharacterItemID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_character_item_id"})
			return
		}
		voiceID, err := parseOptionalUUID(req.VoiceItemID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_voice_item_id"})
			return
		}
		shot, err := deps.Projects.UpdateShot(c.Request.Context(), project.UpdateShotInput{
			WorkspaceID:     p.WorkspaceID,
			ProjectID:       pid,
			ShotID:          sid,
			Title:           req.Title,
			SortOrder:       req.SortOrder,
			DurationMs:      req.DurationMs,
			Capability:      req.Capability,
			Provider:        req.Provider,
			Prompt:          req.Prompt,
			Narration:       req.Narration,
			CharacterItemID: charID,
			ClearCharacter:  req.ClearCharacter,
			VoiceItemID:     voiceID,
			ClearVoice:      req.ClearVoice,
			Params:          req.Params,
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrShotNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "shot_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "shot_update_failed", err)
			}
			return
		}
		c.JSON(http.StatusOK, shot)
	})

	authed.DELETE("/projects/:id/shots/:shotId", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		sid, err := uuid.Parse(c.Param("shotId"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_shot_id"})
			return
		}
		if err := deps.Projects.DeleteShot(c.Request.Context(), p.WorkspaceID, pid, sid); err != nil {
			if errors.Is(err, project.ErrInvalidState) {
				c.JSON(http.StatusConflict, gin.H{"error": "shot_has_active_jobs"})
				return
			}
			if errors.Is(err, project.ErrShotNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "shot_not_found"})
				return
			}
			respondInternalError(c, deps, "shot_delete_failed", err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"deleted": true})
	})

	authed.POST("/projects/:id/shots/:shotId/takes", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		sid, err := uuid.Parse(c.Param("shotId"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_shot_id"})
			return
		}
		var req struct {
			Provider   string `json:"provider"`
			Capability string `json:"capability"`
			Prompt     string `json:"prompt"`
			Narration  string `json:"narration"`
		}
		_ = c.ShouldBindJSON(&req)

		res, err := deps.Projects.DispatchShotTake(c.Request.Context(), project.DispatchTakeInput{
			WorkspaceID:  p.WorkspaceID,
			ProjectID:    pid,
			ShotID:       sid,
			Provider:     req.Provider,
			Capability:   req.Capability,
			Prompt:       req.Prompt,
			Narration:    req.Narration,
			SpendAllowed: p.CanApproveWebSpend(),
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrPaidProviderUnavailable):
				c.JSON(http.StatusNotImplemented, gin.H{"error": "paid_provider_billing_not_enabled"})
			case errors.Is(err, project.ErrSpendWebOnly):
				if deps.Auth != nil {
					_ = deps.Auth.RecordAudit(c.Request.Context(), auth.AuditInput{
						WorkspaceID: &p.WorkspaceID,
						UserID:      &p.UserID,
						TokenID:     &p.TokenID,
						TokenKind:   p.TokenKind,
						Action:      "dispatch_paid_shot_take",
						Outcome:     "DENIED_403",
						HTTPStatus:  http.StatusForbidden,
						RemoteIP:    c.ClientIP(),
						Detail: map[string]any{
							"project_id": pid.String(),
							"shot_id":    sid.String(),
							"provider":   req.Provider,
						},
					})
				}
				c.JSON(http.StatusForbidden, gin.H{
					"error":         "spend_confirmation_web_only",
					"message":       "Paid external provider dispatch requires human confirmation in the web browser workbench.",
					"workbench_url": strings.TrimRight(deps.Config.PublicWebURL, "/") + "/projects/" + pid.String(),
				})
			case errors.Is(err, project.ErrShotNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "shot_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			default:
				respondInternalError(c, deps, "take_dispatch_failed", err)
			}
			return
		}
		c.JSON(http.StatusAccepted, res)
	})

	authed.POST("/projects/:id/shots/:shotId/takes/attach", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		sid, err := uuid.Parse(c.Param("shotId"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_shot_id"})
			return
		}
		var req struct {
			AssetID      string `json:"asset_id"`
			IntakeMode   string `json:"intake_mode"`
			Provider     string `json:"provider"`
			DurationMs   int    `json:"duration_ms"`
			Note         string `json:"note"`
			SelectActive *bool  `json:"select_active"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json", "message": err.Error()})
			return
		}
		aid, err := uuid.Parse(strings.TrimSpace(req.AssetID))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_asset_id"})
			return
		}
		selectActive := true
		if req.SelectActive != nil {
			selectActive = *req.SelectActive
		}
		tv, err := deps.Projects.AttachShotTake(c.Request.Context(), project.AttachTakeInput{
			WorkspaceID:  p.WorkspaceID,
			ProjectID:    pid,
			ShotID:       sid,
			AssetID:      aid,
			IntakeMode:   req.IntakeMode,
			Provider:     req.Provider,
			DurationMs:   req.DurationMs,
			Note:         req.Note,
			SelectActive: selectActive,
		})
		if err != nil {
			switch {
			case errors.Is(err, project.ErrShotNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "shot_not_found"})
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input", "message": err.Error()})
			case errors.Is(err, project.ErrInvalidState):
				c.JSON(http.StatusConflict, gin.H{"error": "invalid_state", "message": err.Error()})
			default:
				respondInternalError(c, deps, "take_attach_failed", err)
			}
			return
		}
		c.JSON(http.StatusCreated, tv)
	})

	authed.GET("/projects/:id/shots/:shotId/handoff-pack", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		sid, err := uuid.Parse(c.Param("shotId"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_shot_id"})
			return
		}
		hp, err := deps.Projects.ExportHandoffPack(c.Request.Context(), p.WorkspaceID, pid, sid, c.Query("provider"))
		if err != nil {
			switch {
			case errors.Is(err, project.ErrProjectNotFound), errors.Is(err, project.ErrShotNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "message": err.Error()})
			default:
				respondInternalError(c, deps, "handoff_pack_failed", err)
			}
			return
		}
		c.JSON(http.StatusOK, hp)
	})

	authed.POST("/projects/:id/shots/:shotId/select-take", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		sid, err := uuid.Parse(c.Param("shotId"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_shot_id"})
			return
		}
		var req struct {
			TakeID string `json:"take_id"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return
		}
		tid, err := uuid.Parse(strings.TrimSpace(req.TakeID))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_take_id"})
			return
		}
		shot, err := deps.Projects.SelectActiveTake(c.Request.Context(), p.WorkspaceID, pid, sid, tid)
		if err != nil {
			switch {
			case errors.Is(err, project.ErrShotNotFound), errors.Is(err, project.ErrTakeNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "message": err.Error()})
			case errors.Is(err, project.ErrInvalidState):
				c.JSON(http.StatusConflict, gin.H{"error": "invalid_state", "message": err.Error()})
			default:
				respondInternalError(c, deps, "select_take_failed", err)
			}
			return
		}
		c.JSON(http.StatusOK, shot)
	})

	authed.POST("/projects/:id/compose", func(c *gin.Context) {
		p, _ := auth.CurrentPrincipal(c)
		pid, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
			return
		}
		job, err := deps.Projects.ComposeProject(c.Request.Context(), p.WorkspaceID, pid)
		if err != nil {
			switch {
			case errors.Is(err, project.ErrInvalidInput):
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_timeline", "message": err.Error()})
			case errors.Is(err, project.ErrProjectNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "project_not_found"})
			case errors.Is(err, project.ErrInvalidState):
				c.JSON(http.StatusConflict, gin.H{"error": "invalid_state", "message": err.Error()})
			default:
				respondInternalError(c, deps, "compose_queue_failed", err)
			}
			return
		}
		c.JSON(http.StatusAccepted, job)
	})

	// 4. Internal Worker Lease HTTP API for Project OS Jobs (X-Worker-Secret)
	pjobs := r.Group("/internal/v1/project-jobs")
	pjobs.Use(auth.RequireWorkerSecret(deps.Config.WorkerSecret))
	{
		pjobs.POST("/claim", func(c *gin.Context) {
			var req workercontract.ProjectClaimRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
				return
			}
			env, err := deps.Projects.ClaimProjectJob(c.Request.Context(), req)
			if err != nil {
				if errors.Is(err, project.ErrInvalidInput) {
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

		pjobs.POST("/:id/heartbeat", func(c *gin.Context) {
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
			job, err := deps.Projects.HeartbeatProjectJob(c.Request.Context(), jid, req)
			if err != nil {
				switch {
				case errors.Is(err, project.ErrJobNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "job_not_found"})
				case errors.Is(err, project.ErrLeaseMismatch):
					c.JSON(http.StatusConflict, gin.H{"error": "lease_mismatch"})
				case errors.Is(err, project.ErrInvalidInput):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
				default:
					respondInternalError(c, deps, "heartbeat_failed", err)
				}
				return
			}
			c.JSON(http.StatusOK, job)
		})

		pjobs.POST("/:id/complete", func(c *gin.Context) {
			jid, err := uuid.Parse(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_job_id"})
				return
			}
			var req workercontract.ProjectCompleteRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
				return
			}
			job, err := deps.Projects.CompleteProjectJob(c.Request.Context(), jid, req)
			if err != nil {
				switch {
				case errors.Is(err, project.ErrJobNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "job_not_found"})
				case errors.Is(err, project.ErrLeaseMismatch):
					c.JSON(http.StatusConflict, gin.H{"error": "lease_mismatch"})
				case errors.Is(err, project.ErrInvalidInput):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_output"})
				case errors.Is(err, project.ErrInvalidState):
					c.JSON(http.StatusConflict, gin.H{"error": "invalid_state"})
				default:
					respondInternalError(c, deps, "complete_failed", err)
				}
				return
			}
			c.JSON(http.StatusOK, job)
		})

		pjobs.POST("/:id/fail", func(c *gin.Context) {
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
			job, err := deps.Projects.FailProjectJob(c.Request.Context(), jid, req)
			if err != nil {
				switch {
				case errors.Is(err, project.ErrJobNotFound):
					c.JSON(http.StatusNotFound, gin.H{"error": "job_not_found"})
				case errors.Is(err, project.ErrLeaseMismatch):
					c.JSON(http.StatusConflict, gin.H{"error": "lease_mismatch"})
				case errors.Is(err, project.ErrInvalidInput):
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
				default:
					respondInternalError(c, deps, "fail_failed", err)
				}
				return
			}
			c.JSON(http.StatusOK, job)
		})
	}
}

func parseOptionalUUID(raw *string) (*uuid.UUID, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	parsed, err := uuid.Parse(strings.TrimSpace(*raw))
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}
