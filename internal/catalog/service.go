package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrLineNotFound     = errors.New("studio line not found")
	ErrTemplateNotFound = errors.New("template not found")
	ErrInvalidAspect    = errors.New("aspect not supported by studio line")
	ErrInvalidInputs    = errors.New("order inputs failed schema validation")
)

type StudioLine struct {
	Slug             string          `gorm:"primaryKey" json:"slug"`
	Name             string          `gorm:"not null" json:"name"`
	Category         string          `gorm:"not null" json:"category"`
	Description      string          `gorm:"not null" json:"description"`
	WorkerType       string          `gorm:"not null" json:"worker_type"`
	SupportedAspects json.RawMessage `gorm:"type:jsonb;not null" json:"supported_aspects"`
	InputSchemaJSON  json.RawMessage `gorm:"column:input_schema_json;type:jsonb;not null" json:"input_schema"`
	PricingRuleJSON  json.RawMessage `gorm:"column:pricing_rule_json;type:jsonb;not null" json:"pricing_rule"`
	PricingVersion   int             `gorm:"not null" json:"pricing_version"`
	Active           bool            `gorm:"not null" json:"active"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

type Template struct {
	ID                uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	Slug              string          `gorm:"uniqueIndex;not null" json:"slug"`
	LineSlug          string          `gorm:"not null" json:"line_slug"`
	Title             string          `gorm:"not null" json:"title"`
	Tagline           string          `gorm:"not null" json:"tagline"`
	Category          string          `gorm:"not null" json:"category"`
	Aspect            string          `gorm:"not null" json:"aspect"`
	PreviewVideoURL   string          `gorm:"not null" json:"preview_video_url"`
	ThumbnailURL      string          `gorm:"not null" json:"thumbnail_url"`
	DefaultInputsJSON json.RawMessage `gorm:"column:default_inputs_json;type:jsonb;not null" json:"default_inputs"`
	LockedParamsJSON  json.RawMessage `gorm:"column:locked_params_json;type:jsonb;not null" json:"locked_params"`
	EstimatedCredits  int64           `gorm:"not null" json:"estimated_credits"`
	Featured          bool            `gorm:"not null" json:"featured"`
	Active            bool            `gorm:"not null" json:"active"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

type PricingRule struct {
	BaseCredits      int64   `json:"base_credits"`
	PerSecondCredits float64 `json:"per_second_credits"`
	DefaultSeconds   int     `json:"default_seconds"`
	MarginMultiplier float64 `json:"margin_multiplier"`
}

type InputSchema struct {
	Required []string `json:"required"`
}

type Quote struct {
	Credits        int64     `json:"quote_credits"`
	PricingVersion int       `json:"pricing_version"`
	QuoteHash      string    `json:"quote_hash"`
	ExpiresAt      time.Time `json:"quote_expires_at"`
}

type Service struct {
	db *gorm.DB
}

func NewService(gdb *gorm.DB) *Service {
	return &Service{db: gdb}
}

func (s *Service) ListLines(ctx context.Context, category string) ([]StudioLine, error) {
	q := s.db.WithContext(ctx).Where("active = TRUE")
	if cat := strings.TrimSpace(category); cat != "" {
		q = q.Where("category = ?", cat)
	}
	var lines []StudioLine
	err := q.Order("slug ASC").Find(&lines).Error
	return lines, err
}

func (s *Service) GetLine(ctx context.Context, slug string) (StudioLine, error) {
	return GetLineTx(s.db.WithContext(ctx), slug)
}

// GetLineTx loads an active StudioLine using the caller's active transaction so nested
// queries never acquire a second connection from the pool (preventing pool self-deadlock).
func GetLineTx(tx *gorm.DB, slug string) (StudioLine, error) {
	var line StudioLine
	err := tx.Where("slug = ? AND active = TRUE", strings.TrimSpace(slug)).First(&line).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return StudioLine{}, ErrLineNotFound
		}
		return StudioLine{}, err
	}
	return line, nil
}

func (s *Service) ListTemplates(ctx context.Context, category string) ([]Template, error) {
	q := s.db.WithContext(ctx).Where("active = TRUE")
	if cat := strings.TrimSpace(category); cat != "" {
		q = q.Where("category = ?", cat)
	}
	var out []Template
	err := q.Order("featured DESC, created_at ASC").Find(&out).Error
	return out, err
}

func (s *Service) GetTemplateByID(ctx context.Context, id uuid.UUID) (Template, error) {
	var tmpl Template
	err := s.db.WithContext(ctx).Where("id = ? AND active = TRUE", id).First(&tmpl).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Template{}, ErrTemplateNotFound
		}
		return Template{}, err
	}
	return tmpl, nil
}

func (s *Service) GetTemplateBySlug(ctx context.Context, slug string) (Template, error) {
	var tmpl Template
	err := s.db.WithContext(ctx).Where("slug = ? AND active = TRUE", strings.TrimSpace(slug)).First(&tmpl).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Template{}, ErrTemplateNotFound
		}
		return Template{}, err
	}
	return tmpl, nil
}

// ValidateInputs checks aspect compatibility and required fields defined by the StudioLine schema.
func ValidateInputs(line StudioLine, aspect string, inputs map[string]any) error {
	var aspects []string
	if err := json.Unmarshal(line.SupportedAspects, &aspects); err != nil {
		return fmt.Errorf("parse supported_aspects: %w", err)
	}
	aspectOK := false
	for _, a := range aspects {
		if a == aspect {
			aspectOK = true
			break
		}
	}
	if !aspectOK {
		return fmt.Errorf("%w: %s supports %v, got %q", ErrInvalidAspect, line.Slug, aspects, aspect)
	}

	var schema InputSchema
	if len(line.InputSchemaJSON) > 0 {
		_ = json.Unmarshal(line.InputSchemaJSON, &schema)
	}
	for _, reqKey := range schema.Required {
		v, ok := inputs[reqKey]
		if !ok || v == nil {
			return fmt.Errorf("%w: missing required field %q", ErrInvalidInputs, reqKey)
		}
		if str, isStr := v.(string); isStr && strings.TrimSpace(str) == "" {
			return fmt.Errorf("%w: required field %q cannot be blank", ErrInvalidInputs, reqKey)
		}
	}
	return nil
}

// ComputeQuote calculates a deterministic credit quote and canonical SHA-256 quote hash.
func ComputeQuote(line StudioLine, aspect string, inputs map[string]any, now time.Time) (Quote, error) {
	var rule PricingRule
	if err := json.Unmarshal(line.PricingRuleJSON, &rule); err != nil {
		return Quote{}, fmt.Errorf("parse pricing rule: %w", err)
	}
	if rule.MarginMultiplier <= 0 {
		rule.MarginMultiplier = 1.0
	}
	seconds := rule.DefaultSeconds
	if seconds <= 0 {
		seconds = 15
	}
	if rawDur, ok := inputs["duration_sec"]; ok {
		switch v := rawDur.(type) {
		case float64:
			if v >= 5 && v <= 600 {
				seconds = int(math.Round(v))
			}
		case int:
			if v >= 5 && v <= 600 {
				seconds = v
			}
		}
	}

	raw := (float64(rule.BaseCredits) + float64(seconds)*rule.PerSecondCredits) * rule.MarginMultiplier
	credits := int64(math.Ceil(raw))
	if credits < 1 {
		credits = 1
	}

	// json.Marshal on map[string]any sorts map keys deterministically in Go.
	canonicalPayload, err := json.Marshal(struct {
		LineSlug       string         `json:"line_slug"`
		Aspect         string         `json:"aspect"`
		PricingVersion int            `json:"pricing_version"`
		Credits        int64          `json:"credits"`
		Inputs         map[string]any `json:"inputs"`
	}{
		LineSlug:       line.Slug,
		Aspect:         aspect,
		PricingVersion: line.PricingVersion,
		Credits:        credits,
		Inputs:         inputs,
	})
	if err != nil {
		return Quote{}, fmt.Errorf("canonicalize quote: %w", err)
	}
	sum := sha256.Sum256(canonicalPayload)

	return Quote{
		Credits:        credits,
		PricingVersion: line.PricingVersion,
		QuoteHash:      hex.EncodeToString(sum[:]),
		ExpiresAt:      now.UTC().Add(24 * time.Hour),
	}, nil
}

// SeedDefaults idempotently registers the four flagship Studio Lines and starter Templates.
func (s *Service) SeedDefaults(ctx context.Context) error {
	now := time.Now().UTC()

	lines := []StudioLine{
		{
			Slug:             "meme-puppet-v1",
			Name:             "迷因反轉短劇工作室",
			Category:         "meme",
			Description:      "確定性 3D 偶戲角色對嘴 ＋ 動態字卡與拍點音效，極低算力成本，適合 Reels / Shorts / TikTok 病毒短片。",
			WorkerType:       "channel_studio",
			SupportedAspects: json.RawMessage(`["9:16"]`),
			InputSchemaJSON:  json.RawMessage(`{"required":["script_or_topic"]}`),
			PricingRuleJSON:  json.RawMessage(`{"base_credits":6,"per_second_credits":0.2,"default_seconds":15,"margin_multiplier":1.0}`),
			PricingVersion:   1,
			Active:           true,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		{
			Slug:             "yt-explainer-v1",
			Name:             "YouTube 商業與知識講解工作室",
			Category:         "youtube",
			Description:      "去背 3D 主講人同框 Remotion 折線圖、時間軸與重點字卡，支援 16:9 橫片與 9:16 短切。",
			WorkerType:       "channel_studio",
			SupportedAspects: json.RawMessage(`["16:9","9:16"]`),
			InputSchemaJSON:  json.RawMessage(`{"required":["script_or_topic"]}`),
			PricingRuleJSON:  json.RawMessage(`{"base_credits":12,"per_second_credits":0.3,"default_seconds":30,"margin_multiplier":1.0}`),
			PricingVersion:   1,
			Active:           true,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		{
			Slug:             "ecom-short-v1",
			Name:             "電商帶貨短影音工作室",
			Category:         "ecom",
			Description:      "商品圖去背換景 ＋ 四格賣點鉤子 ＋ 動態促銷字卡與拍點剪輯，支援輸出成片與剪映草稿包。",
			WorkerType:       "mock_router",
			SupportedAspects: json.RawMessage(`["9:16","1:1"]`),
			InputSchemaJSON:  json.RawMessage(`{"required":["product_name","selling_points"]}`),
			PricingRuleJSON:  json.RawMessage(`{"base_credits":15,"per_second_credits":0.5,"default_seconds":15,"margin_multiplier":1.2}`),
			PricingVersion:   1,
			Active:           true,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		{
			Slug:             "short-drama-v1",
			Name:             "AI 短劇與漫劇工作室",
			Category:         "drama",
			Description:      "鎖定角色主體與場景，多模型自動路由生成高張力分鏡並母帶混音。",
			WorkerType:       "mock_router",
			SupportedAspects: json.RawMessage(`["9:16","16:9"]`),
			InputSchemaJSON:  json.RawMessage(`{"required":["episode_script"]}`),
			PricingRuleJSON:  json.RawMessage(`{"base_credits":30,"per_second_credits":1.5,"default_seconds":30,"margin_multiplier":1.3}`),
			PricingVersion:   1,
			Active:           true,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
	}

	for _, l := range lines {
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "slug"}},
			DoNothing: true,
		}).Create(&l).Error; err != nil {
			return fmt.Errorf("seed line %s: %w", l.Slug, err)
		}
	}

	templates := []Template{
		{
			ID:                uuid.MustParse("11111111-1111-4111-8111-111111111001"),
			Slug:              "meme-office-counter-twist",
			LineSlug:          "meme-puppet-v1",
			Title:             "職場反轉三拍迷因短片",
			Tagline:           "一句離譜需求 → 三秒神反轉，零生片費極速出片",
			Category:          "meme",
			Aspect:            "9:16",
			DefaultInputsJSON: json.RawMessage(`{"script_or_topic":"老闆半夜傳訊息說這個功能明天上線很簡單吧","duration_sec":15,"theme":"warm_paper"}`),
			LockedParamsJSON:  json.RawMessage(`{"channel_pack":"drama-short","fps":24}`),
			EstimatedCredits:  9,
			Featured:          true,
			Active:            true,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		{
			ID:                uuid.MustParse("11111111-1111-4111-8111-111111111002"),
			Slug:              "yt-biz-chip-war-explainer",
			LineSlug:          "yt-explainer-v1",
			Title:             "商業數據拆解（主講人＋動態折線圖）",
			Tagline:           "16:9 YouTube 深度解析，自動對齊語音時間軸與數據字卡",
			Category:          "youtube",
			Aspect:            "16:9",
			DefaultInputsJSON: json.RawMessage(`{"script_or_topic":"為什麼 AI 算力大戰真正賺錢的是賣鏟子的人","duration_sec":24,"theme":"warm_paper"}`),
			LockedParamsJSON:  json.RawMessage(`{"channel_pack":"business-analysis","fps":24}`),
			EstimatedCredits:  20,
			Featured:          true,
			Active:            true,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		{
			ID:                uuid.MustParse("11111111-1111-4111-8111-111111111003"),
			Slug:              "ecom-3sec-hook-showcase",
			LineSlug:          "ecom-short-v1",
			Title:             "電商 3 秒強鉤子帶貨短片",
			Tagline:           "丟進商品圖與 3 個賣點，自動生成四格快節奏投廣片",
			Category:          "ecom",
			Aspect:            "9:16",
			DefaultInputsJSON: json.RawMessage(`{"product_name":"極光保濕精華","selling_points":"3秒吸收、敏感肌友善、買一送一","duration_sec":15}`),
			LockedParamsJSON:  json.RawMessage(`{"hook_style":"polaroid_snap"}`),
			EstimatedCredits:  27,
			Featured:          true,
			Active:            true,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		{
			ID:                uuid.MustParse("11111111-1111-4111-8111-111111111004"),
			Slug:              "drama-cliffhanger-ep1",
			LineSlug:          "short-drama-v1",
			Title:             "高張力斷崖反轉微短劇",
			Tagline:           "固定角色主體＋多模型自動降級調度，穩出 30 秒高張力分鏡",
			Category:          "drama",
			Aspect:            "9:16",
			DefaultInputsJSON: json.RawMessage(`{"episode_script":"宴會廳大門被推開，所有人都以為她已經出局...","duration_sec":30}`),
			LockedParamsJSON:  json.RawMessage(`{"anti_3d_anchor":true}`),
			EstimatedCredits:  98,
			Featured:          false,
			Active:            true,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
	}

	for _, t := range templates {
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
			DoNothing: true,
		}).Create(&t).Error; err != nil {
			return fmt.Errorf("seed template %s: %w", t.Slug, err)
		}
	}

	return nil
}
