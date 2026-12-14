package project

import (
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
	"gorm.io/gorm"
)

func projectOutputPrefix(job ProjectJob) (string, error) {
	if job.JobKind == workercontract.ProjectJobKindShotRender {
		if job.ShotID == nil || job.TakeID == nil {
			return "", ErrInvalidState
		}
		return fmt.Sprintf("workspaces/%s/projects/%s/shots/%s/takes/%s/", job.WorkspaceID, job.ProjectID, *job.ShotID, *job.TakeID), nil
	}
	return fmt.Sprintf("workspaces/%s/projects/%s/masters/", job.WorkspaceID, job.ProjectID), nil
}

func validProjectLease(job ProjectJob, workerID, token string) bool {
	return job.Status == JobStatusRunning && job.LeasedBy == workerID && token != "" && job.LeaseToken == token && job.LeaseExpiresAt != nil && job.LeaseExpiresAt.After(time.Now())
}

func recipeIsCurrent(tx *gorm.DB, projectID uuid.UUID, raw json.RawMessage) bool {
	var recipe struct {
		DocRevisions map[string]int `json:"doc_revisions"`
	}
	if json.Unmarshal(raw, &recipe) != nil || recipe.DocRevisions == nil {
		return false
	}
	for kind, rev := range latestDocRevsTx(tx, projectID) {
		if isUpstreamDocKind(kind) && recipe.DocRevisions[kind] != rev {
			return false
		}
	}
	return true
}

// Creative inputs are independent of upstream doc revision numbers: a prompt,
// duration or reference can change while a worker is running without a doc edit.
// Keep a separate snapshot because imported takes have their own source provider.
type shotCreativeRecipe struct {
	ShotKey         string     `json:"shot_key"`
	Title           string     `json:"shot_title"`
	Track           string     `json:"track"`
	DurationMs      int        `json:"duration_ms"`
	Capability      string     `json:"capability"`
	Provider        string     `json:"provider"`
	Prompt          string     `json:"prompt"`
	Narration       string     `json:"narration"`
	CharacterItemID *uuid.UUID `json:"character_item_id"`
	VoiceItemID     *uuid.UUID `json:"voice_item_id"`
	Params          any        `json:"params"`
}

func shotRecipeSnapshot(shot ProjectShot) shotCreativeRecipe {
	var params any
	_ = json.Unmarshal(shot.ParamsJSON, &params)
	return shotCreativeRecipe{
		ShotKey: shot.ShotKey, Title: shot.Title, Track: shot.Track, DurationMs: shot.DurationMs,
		Capability: shot.Capability, Provider: shot.Provider, Prompt: shot.Prompt, Narration: shot.Narration,
		CharacterItemID: shot.CharacterItemID, VoiceItemID: shot.VoiceItemID, Params: params,
	}
}

func recipeMatchesShot(raw json.RawMessage, shot ProjectShot) bool {
	var recipe struct {
		ShotRecipe *shotCreativeRecipe `json:"shot_recipe"`
		Character  *struct {
			ID *uuid.UUID `json:"id"`
		} `json:"character"`
		Voice *struct {
			ID *uuid.UUID `json:"id"`
		} `json:"voice"`
	}
	if json.Unmarshal(raw, &recipe) != nil {
		return false
	}
	if recipe.ShotRecipe != nil {
		return reflect.DeepEqual(*recipe.ShotRecipe, shotRecipeSnapshot(shot))
	}
	// Legacy worker recipes already carry these fields at top level. Missing
	// creative fields in older imported recipes conservatively remain stale.
	var legacy shotCreativeRecipe
	if json.Unmarshal(raw, &legacy) != nil {
		return false
	}
	if recipe.Character != nil {
		legacy.CharacterItemID = recipe.Character.ID
	}
	if recipe.Voice != nil {
		legacy.VoiceItemID = recipe.Voice.ID
	}
	return reflect.DeepEqual(legacy, shotRecipeSnapshot(shot))
}

func verifyWorkspaceLibraryItemTx(tx *gorm.DB, workspaceID, itemID uuid.UUID) error {
	var count int64
	if err := tx.Model(&LibraryItem{}).Where("id = ? AND workspace_id = ?", itemID, workspaceID).Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("%w: library item not found in workspace", ErrInvalidInput)
	}
	return nil
}

// Caller already holds project_jobs FOR UPDATE. Reapers use this directly,
// rather than impersonating a worker whose lease has expired.
func (s *Service) failProjectJobTx(tx *gorm.DB, job ProjectJob, retryable bool, message string) (ProjectJob, error) {
	now := time.Now().UTC()
	job.LastError = message
	job.LeasedBy = ""
	job.LeaseExpiresAt = nil
	job.LeaseToken = ""
	job.UpdatedAt = now
	if retryable && job.Attempts < job.MaxAttempts {
		job.Status = JobStatusQueued
		job.AvailableAt = now.Add(s.computeRetryDelay(job.Attempts))
		job.ProgressMessage = fmt.Sprintf("retrying (%d/%d): %s", job.Attempts, job.MaxAttempts, message)
		return job, tx.Save(&job).Error
	}
	job.Status = JobStatusFailed
	job.CompletedAt = &now
	if err := tx.Save(&job).Error; err != nil {
		return job, err
	}
	if job.TakeID != nil {
		if err := tx.Model(&ShotTake{}).Where("id = ?", *job.TakeID).Updates(map[string]any{"status": TakeStatusFailed, "error_message": message, "updated_at": now}).Error; err != nil {
			return job, err
		}
	}
	if job.JobKind == workercontract.ProjectJobKindProjectCompose {
		if err := tx.Model(&Project{}).Where("id = ?", job.ProjectID).Updates(map[string]any{"last_compose_status": ComposeStatusFailed, "last_compose_error": message, "updated_at": now}).Error; err != nil {
			return job, err
		}
	}
	return job, nil
}
