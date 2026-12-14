package project

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/storage"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

var (
	ErrProjectNotFound         = errors.New("project not found")
	ErrShotNotFound            = errors.New("project shot not found")
	ErrTakeNotFound            = errors.New("shot take not found")
	ErrLibraryItemNotFound     = errors.New("library item not found")
	ErrJobNotFound             = errors.New("project job not found")
	ErrLeaseMismatch           = errors.New("project job is not currently leased by this worker")
	ErrInvalidInput            = errors.New("invalid project input")
	ErrInvalidState            = errors.New("invalid project state")
	ErrSpendWebOnly            = errors.New("paid external provider dispatch requires web browser confirmation")
	ErrPaidProviderUnavailable = errors.New("paid provider billing is not enabled")
)

const (
	defaultLeaseSeconds   = 90
	maxLeaseSeconds       = 600
	defaultMaxAttempts    = 3
	MaxLibraryAssetIDs    = 50
	maxRawLibraryAssetIDs = 1024
)

type Service struct {
	composeCapability string
	db                *gorm.DB
	packs             *pack.Registry
	assets            *asset.Service
	store             storage.ObjectStore
	broker            *realtime.Broker
	noSpend           bool
	retryBackoffBase  time.Duration
}

type Deps struct {
	// Optional queue routing override for isolated embedded deployments/tests.
	ComposeCapability string
	DB                *gorm.DB
	Packs             *pack.Registry
	Assets            *asset.Service
	Store             storage.ObjectStore
	Broker            *realtime.Broker
	NoSpend           bool
	RetryBackoffBase  time.Duration
}

func NewService(d Deps) *Service {
	base := d.RetryBackoffBase
	if base == 0 {
		base = 2 * time.Second
	}
	return &Service{
		composeCapability: d.ComposeCapability,
		db:                d.DB,
		packs:             d.Packs,
		assets:            d.Assets,
		store:             d.Store,
		broker:            d.Broker,
		noSpend:           d.NoSpend,
		retryBackoffBase:  base,
	}
}

// ---------- Workspace Studio Libraries (Character, Voice, Hook/Style Cards, Brand Kits) ----------

type CreateLibraryItemInput struct {
	WorkspaceID    uuid.UUID
	Kind           string
	Name           string
	Summary        string
	Tags           []string
	Spec           map[string]any
	PrimaryAssetID *uuid.UUID
	AssetIDs       []uuid.UUID
}

type UpdateLibraryItemInput struct {
	WorkspaceID    uuid.UUID
	ItemID         uuid.UUID
	Name           *string
	Summary        *string
	Tags           *[]string
	Spec           map[string]any
	PrimaryAssetID *uuid.UUID
	ClearPrimary   bool
	AssetIDs       *[]uuid.UUID
}

func validLibraryKind(kind string) bool {
	switch kind {
	case LibraryKindCharacter, LibraryKindVoice, LibraryKindHookCard, LibraryKindStyleCard, LibraryKindBrandKit:
		return true
	default:
		return false
	}
}

func (s *Service) CreateLibraryItem(ctx context.Context, in CreateLibraryItemInput) (LibraryItemView, error) {
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	name := strings.TrimSpace(in.Name)
	if !validLibraryKind(kind) {
		return LibraryItemView{}, fmt.Errorf("%w: unsupported library kind %q", ErrInvalidInput, in.Kind)
	}
	if name == "" {
		return LibraryItemView{}, fmt.Errorf("%w: name is required", ErrInvalidInput)
	}

	assetIDs, err := normalizeLibraryAssetIDs(in.AssetIDs)
	if err != nil {
		return LibraryItemView{}, err
	}
	if err := s.verifyWorkspaceAssets(ctx, in.WorkspaceID, in.PrimaryAssetID, assetIDs); err != nil {
		return LibraryItemView{}, err
	}

	tags := in.Tags
	if tags == nil {
		tags = []string{}
	}
	spec := in.Spec
	if spec == nil {
		spec = map[string]any{}
	}
	tagsBytes, _ := json.Marshal(tags)
	specBytes, _ := json.Marshal(spec)
	assetIDsBytes, _ := json.Marshal(assetIDs)

	now := time.Now().UTC()
	item := LibraryItem{
		ID:             uuid.New(),
		WorkspaceID:    in.WorkspaceID,
		Kind:           kind,
		Name:           name,
		Summary:        strings.TrimSpace(in.Summary),
		TagsJSON:       tagsBytes,
		SpecJSON:       specBytes,
		PrimaryAssetID: in.PrimaryAssetID,
		AssetIDsJSON:   assetIDsBytes,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.db.WithContext(ctx).Create(&item).Error; err != nil {
		return LibraryItemView{}, err
	}
	return s.hydrateLibraryView(ctx, item), nil
}

func (s *Service) ListLibraryItems(ctx context.Context, workspaceID uuid.UUID, kind string) ([]LibraryItemView, error) {
	q := s.db.WithContext(ctx).Where("workspace_id = ?", workspaceID)
	if k := strings.ToLower(strings.TrimSpace(kind)); k != "" {
		q = q.Where("kind = ?", k)
	}
	var items []LibraryItem
	if err := q.Order("updated_at DESC").Find(&items).Error; err != nil {
		return nil, err
	}
	return s.hydrateLibraryViews(ctx, workspaceID, items), nil
}

func (s *Service) UpdateLibraryItem(ctx context.Context, in UpdateLibraryItemInput) (LibraryItemView, error) {
	var item LibraryItem
	if err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", in.ItemID, in.WorkspaceID).
		First(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return LibraryItemView{}, ErrLibraryItemNotFound
		}
		return LibraryItemView{}, err
	}

	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" {
			return LibraryItemView{}, fmt.Errorf("%w: name cannot be blank", ErrInvalidInput)
		}
		item.Name = n
	}
	if in.Summary != nil {
		item.Summary = strings.TrimSpace(*in.Summary)
	}
	if in.Tags != nil {
		b, _ := json.Marshal(*in.Tags)
		item.TagsJSON = b
	}
	if in.Spec != nil {
		b, _ := json.Marshal(in.Spec)
		item.SpecJSON = b
	}
	if in.ClearPrimary {
		item.PrimaryAssetID = nil
	} else if in.PrimaryAssetID != nil {
		item.PrimaryAssetID = in.PrimaryAssetID
	}
	var assetIDs []uuid.UUID
	if in.AssetIDs != nil {
		assetIDs = *in.AssetIDs
	} else if err := json.Unmarshal(item.AssetIDsJSON, &assetIDs); err != nil {
		return LibraryItemView{}, fmt.Errorf("%w: invalid stored asset references", ErrInvalidInput)
	}
	assetIDs, err := normalizeLibraryAssetIDs(assetIDs)
	if err != nil {
		return LibraryItemView{}, err
	}
	if err := s.verifyWorkspaceAssets(ctx, in.WorkspaceID, item.PrimaryAssetID, assetIDs); err != nil {
		return LibraryItemView{}, err
	}
	item.AssetIDsJSON, _ = json.Marshal(assetIDs)
	item.UpdatedAt = time.Now().UTC()

	if err := s.db.WithContext(ctx).Save(&item).Error; err != nil {
		return LibraryItemView{}, err
	}
	return s.hydrateLibraryView(ctx, item), nil
}

func (s *Service) DeleteLibraryItem(ctx context.Context, workspaceID, itemID uuid.UUID) error {
	for attempt := 0; attempt < 3; attempt++ {
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var item LibraryItem
			if err := tx.Select("id").Where("id = ? AND workspace_id = ?", itemID, workspaceID).Take(&item).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrLibraryItemNotFound
				}
				return err
			}
			refs := func() *gorm.DB {
				return tx.Model(&ProjectShot{}).Select("id").
					Where("workspace_id = ? AND (character_item_id = ? OR voice_item_id = ?)", workspaceID, itemID, itemID).
					Order("id ASC")
			}
			var shots []ProjectShot
			if err := refs().Clauses(clause.Locking{Strength: "UPDATE"}).Find(&shots).Error; err != nil {
				return err
			}
			// FK checks take a KEY SHARE lock on the library row. Never wait for
			// that row while holding shots: a concurrent updater can own the FK
			// lock and be waiting for one of those shots.
			if err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).
				Where("id = ? AND workspace_id = ?", itemID, workspaceID).Take(&item).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrLibraryItemNotFound
				}
				return err
			}
			locked := make(map[uuid.UUID]bool, len(shots))
			for _, shot := range shots {
				locked[shot.ID] = true
			}
			// A reference may have committed between the first scan and the
			// library lock. Recheck with a fresh READ COMMITTED snapshot, but do
			// not acquire any new shot locks after acquiring the library lock.
			var current []ProjectShot
			if err := refs().Find(&current).Error; err != nil {
				return err
			}
			for _, shot := range current {
				if !locked[shot.ID] {
					return errLibraryReferencesChanged
				}
			}
			if err := tx.Model(&ProjectShot{}).
				Where("workspace_id = ? AND (character_item_id = ? OR voice_item_id = ?)", workspaceID, itemID, itemID).
				Updates(map[string]any{
					"character_item_id": gorm.Expr("CASE WHEN character_item_id = ? THEN NULL ELSE character_item_id END", itemID),
					"voice_item_id":     gorm.Expr("CASE WHEN voice_item_id = ? THEN NULL ELSE voice_item_id END", itemID),
					"stale":             gorm.Expr("CASE WHEN active_take_id IS NOT NULL THEN TRUE ELSE stale END"),
					"updated_at":        time.Now().UTC(),
				}).Error; err != nil {
				return err
			}
			return tx.Where("id = ? AND workspace_id = ?", itemID, workspaceID).Delete(&LibraryItem{}).Error
		})
		if err == nil {
			return nil
		}
		var sqlState interface{ SQLState() string }
		if !errors.Is(err, errLibraryReferencesChanged) && !(errors.As(err, &sqlState) && sqlState.SQLState() == "55P03") {
			return err
		}
	}
	return fmt.Errorf("%w: library references are being edited; retry deletion", ErrInvalidState)
}

var errLibraryReferencesChanged = errors.New("library references changed while acquiring locks")

// ---------- Projects & Versioned Docs ----------

type CreateProjectInput struct {
	WorkspaceID uuid.UUID
	UserID      uuid.UUID
	PackSlug    string
	Title       string
	Aspect      string
	Settings    map[string]any
	Source      string // web | bridge_mcp | api
}

func (s *Service) CreateProject(ctx context.Context, in CreateProjectInput) (ProjectDetail, error) {
	if s.packs == nil {
		return ProjectDetail{}, errors.New("pack registry not configured")
	}
	pk, err := s.packs.Get(in.PackSlug)
	if err != nil {
		return ProjectDetail{}, err
	}
	seedParams := make([]json.RawMessage, len(pk.DefaultShots))
	for i, shot := range pk.DefaultShots {
		if err := validateShotKey(shot.ShotKey); err != nil {
			return ProjectDetail{}, err
		}
		seedParams[i], err = marshalShotParams(shot.Params)
		if err != nil {
			return ProjectDetail{}, err
		}
	}

	aspect := strings.TrimSpace(in.Aspect)
	if aspect == "" {
		aspect = pk.DefaultAspect
	}
	if !pk.SupportsAspect(aspect) {
		return ProjectDetail{}, fmt.Errorf("%w: pack %s supports %v, got %q", ErrInvalidInput, pk.Slug, pk.SupportedAspects, aspect)
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = pk.Name
	}

	settings := in.Settings
	if settings == nil {
		settings = map[string]any{}
	}
	settingsBytes, _ := json.Marshal(settings)

	docSource := normalizeSource(in.Source)
	now := time.Now().UTC()
	projID := uuid.New()

	proj := Project{
		ID:                projID,
		WorkspaceID:       in.WorkspaceID,
		CreatedByUserID:   in.UserID,
		PackSlug:          pk.Slug,
		Title:             title,
		Aspect:            aspect,
		Status:            ProjectStatusActive,
		SettingsJSON:      settingsBytes,
		LastComposeStatus: ComposeStatusIdle,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&proj).Error; err != nil {
			return err
		}

		// Seed starter docs declared by the workflow pack.
		for _, tab := range pk.DocTabs {
			if tab.Kind == DocKindStoryboard || tab.Kind == DocKindTimeline {
				continue
			}
			content := pk.DefaultDocs[tab.Kind]
			doc := ProjectDoc{
				ID:              uuid.New(),
				ProjectID:       projID,
				WorkspaceID:     in.WorkspaceID,
				DocKind:         tab.Kind,
				RevNo:           1,
				Title:           tab.Label,
				ContentMD:       content,
				StructuredJSON:  json.RawMessage(`{}`),
				UpdatedBySource: docSource,
				CreatedAt:       now,
			}
			if err := tx.Create(&doc).Error; err != nil {
				return err
			}
		}

		// Seed starter shots declared by the workflow pack.
		for idx, st := range pk.DefaultShots {
			paramsBytes := seedParams[idx]
			shot := ProjectShot{
				ID:           uuid.New(),
				ProjectID:    projID,
				WorkspaceID:  in.WorkspaceID,
				ShotKey:      st.ShotKey,
				SortOrder:    (idx + 1) * 10,
				Title:        st.Title,
				Track:        st.Track,
				DurationMs:   st.DurationMs,
				Capability:   st.Capability,
				Provider:     st.Provider,
				Prompt:       st.Prompt,
				Narration:    st.Narration,
				ParamsJSON:   paramsBytes,
				SourceDocRev: 1,
				Stale:        false,
				CreatedAt:    now,
				UpdatedAt:    now,
			}
			if err := tx.Create(&shot).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return ProjectDetail{}, err
	}

	return s.GetProject(ctx, in.WorkspaceID, projID)
}

func (s *Service) ListProjects(ctx context.Context, workspaceID uuid.UUID, limit int) ([]ProjectSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var projects []Project
	if err := s.db.WithContext(ctx).
		Where("workspace_id = ?", workspaceID).
		Order("updated_at DESC").
		Limit(limit).
		Find(&projects).Error; err != nil {
		return nil, err
	}
	if len(projects) == 0 {
		return []ProjectSummary{}, nil
	}

	projIDs := make([]uuid.UUID, 0, len(projects))
	for _, p := range projects {
		projIDs = append(projIDs, p.ID)
	}

	var shots []ProjectShot
	if err := s.db.WithContext(ctx).Where("project_id IN ?", projIDs).Find(&shots).Error; err != nil {
		return nil, err
	}
	shotsByProj := map[uuid.UUID][]ProjectShot{}
	for _, sh := range shots {
		shotsByProj[sh.ProjectID] = append(shotsByProj[sh.ProjectID], sh)
	}

	out := make([]ProjectSummary, 0, len(projects))
	for _, p := range projects {
		sum := ProjectSummary{Project: p}
		if s.packs != nil {
			if pk, err := s.packs.Get(p.PackSlug); err == nil {
				sum.PackName = pk.Name
			}
		}
		for _, sh := range shotsByProj[p.ID] {
			sum.ShotCount++
			sum.TotalDuration += sh.DurationMs
			if sh.ActiveTakeID != nil {
				sum.ReadyShots++
			}
			if sh.Stale {
				sum.StaleShots++
			}
		}
		if p.ActiveMasterStorageKey != "" && s.store != nil {
			if u, err := s.store.PresignGet(ctx, p.ActiveMasterStorageKey, 30*time.Minute); err == nil {
				sum.MasterURL = u
			}
		}
		out = append(out, sum)
	}
	return out, nil
}

func (s *Service) GetProject(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectDetail, error) {
	var proj Project
	if err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", projectID, workspaceID).
		First(&proj).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ProjectDetail{}, ErrProjectNotFound
		}
		return ProjectDetail{}, err
	}

	var pkPtr *pack.PackSpec
	if s.packs != nil {
		if pk, err := s.packs.Get(proj.PackSlug); err == nil {
			pkPtr = &pk
		}
	}

	// Return only the latest body per kind; historical body bytes must never be
	// loaded just to discard them. Counts are an independent bounded aggregate.
	latestDocs := make([]ProjectDoc, 0)
	if err := s.db.WithContext(ctx).
		Select("DISTINCT ON (doc_kind) *").
		Where("project_id = ? AND workspace_id = ?", proj.ID, workspaceID).
		Order("doc_kind ASC, rev_no DESC").
		Find(&latestDocs).Error; err != nil {
		return ProjectDetail{}, err
	}
	var counts []struct {
		DocKind       string
		RevisionCount int
	}
	if err := s.db.WithContext(ctx).Model(&ProjectDoc{}).
		Select("doc_kind, COUNT(*) AS revision_count").
		Where("project_id = ? AND workspace_id = ?", proj.ID, workspaceID).
		Group("doc_kind").Find(&counts).Error; err != nil {
		return ProjectDetail{}, err
	}
	docRevisionCounts := make(map[string]int, len(counts))
	for _, count := range counts {
		docRevisionCounts[count.DocKind] = count.RevisionCount
	}

	var shots []ProjectShot
	if err := s.db.WithContext(ctx).
		Where("project_id = ?", proj.ID).
		Order("sort_order ASC, created_at ASC").
		Find(&shots).Error; err != nil {
		return ProjectDetail{}, err
	}

	var takes []ShotTake
	if err := s.db.WithContext(ctx).
		Where("project_id = ?", proj.ID).
		Order("take_no DESC").
		Find(&takes).Error; err != nil {
		return ProjectDetail{}, err
	}

	takesByShot := map[uuid.UUID][]ShotTakeView{}
	for _, tk := range takes {
		tv := ShotTakeView{ShotTake: tk}
		if tk.StorageKey != "" && s.store != nil {
			if u, err := s.store.PresignGet(ctx, tk.StorageKey, 30*time.Minute); err == nil {
				tv.MediaURL = u
			}
		}
		takesByShot[tk.ShotID] = append(takesByShot[tk.ShotID], tv)
	}

	shotViews := make([]ProjectShotView, 0, len(shots))
	for _, sh := range shots {
		sv := ProjectShotView{
			ProjectShot: sh,
			Takes:       takesByShot[sh.ID],
		}
		if sv.Takes == nil {
			sv.Takes = []ShotTakeView{}
		}
		if sh.ActiveTakeID != nil {
			for i := range sv.Takes {
				if sv.Takes[i].ID == *sh.ActiveTakeID {
					cp := sv.Takes[i]
					sv.ActiveTake = &cp
					break
				}
			}
		}
		shotViews = append(shotViews, sv)
	}

	libItems, _ := s.ListLibraryItems(ctx, workspaceID, "")

	var recentJobs []ProjectJob
	_ = s.db.WithContext(ctx).
		Where("project_id = ?", proj.ID).
		Order("created_at DESC").
		Limit(20).
		Find(&recentJobs).Error
	if recentJobs == nil {
		recentJobs = []ProjectJob{}
	}

	detail := ProjectDetail{
		Project:           proj,
		Pack:              pkPtr,
		Docs:              latestDocs,
		DocRevisionCounts: docRevisionCounts,
		Shots:             shotViews,
		LibraryItems:      libItems,
		RecentJobs:        recentJobs,
	}
	if proj.ActiveMasterStorageKey != "" && s.store != nil {
		if u, err := s.store.PresignGet(ctx, proj.ActiveMasterStorageKey, 30*time.Minute); err == nil {
			detail.MasterURL = u
		}
	}
	if proj.ActiveMasterManifestKey != "" && s.store != nil {
		if u, err := s.store.PresignGet(ctx, proj.ActiveMasterManifestKey, 30*time.Minute); err == nil {
			detail.ManifestURL = u
		}
	}
	return detail, nil
}

type UpdateProjectInput struct {
	WorkspaceID uuid.UUID
	ProjectID   uuid.UUID
	Title       *string
	Aspect      *string
	Status      *string
	Settings    map[string]any
}

func (s *Service) UpdateProject(ctx context.Context, in UpdateProjectInput) (Project, error) {
	var proj Project
	updates := map[string]any{}
	if err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).
		First(&proj).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Project{}, ErrProjectNotFound
		}
		return Project{}, err
	}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return Project{}, fmt.Errorf("%w: title cannot be blank", ErrInvalidInput)
		}
		proj.Title = t
		updates["title"] = proj.Title
	}
	if in.Aspect != nil {
		a := strings.TrimSpace(*in.Aspect)
		if a != "9:16" && a != "16:9" && a != "1:1" {
			return Project{}, fmt.Errorf("%w: unsupported aspect %q", ErrInvalidInput, a)
		}
		proj.Aspect = a
		updates["aspect"] = proj.Aspect
	}
	if in.Status != nil {
		st := strings.ToUpper(strings.TrimSpace(*in.Status))
		if st != ProjectStatusActive && st != ProjectStatusArchived {
			return Project{}, fmt.Errorf("%w: status must be ACTIVE or ARCHIVED", ErrInvalidInput)
		}
		proj.Status = st
		updates["status"] = proj.Status
	}
	if in.Settings != nil {
		b, _ := json.Marshal(in.Settings)
		proj.SettingsJSON = b
		updates["settings_json"] = proj.SettingsJSON
	}
	proj.UpdatedAt = time.Now().UTC()
	updates["updated_at"] = proj.UpdatedAt
	if err := s.db.WithContext(ctx).Model(&Project{}).Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).Updates(updates).Error; err != nil {
		return Project{}, err
	}
	if err := s.db.WithContext(ctx).Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).First(&proj).Error; err != nil {
		return Project{}, err
	}
	return proj, nil
}

type PutDocInput struct {
	WorkspaceID uuid.UUID
	ProjectID   uuid.UUID
	DocKind     string
	Title       string
	ContentMD   string
	Structured  map[string]any
	Source      string
}

type PutDocResult struct {
	Doc              ProjectDoc `json:"doc"`
	MarkedShotsStale int64      `json:"marked_shots_stale"`
}

func validDocKind(k string) bool {
	switch k {
	case DocKindResearch, DocKindBrief, DocKindOutline, DocKindScript, DocKindStoryboard, DocKindTimeline, DocKindNotes:
		return true
	default:
		return false
	}
}

func isUpstreamDocKind(k string) bool {
	switch k {
	case DocKindResearch, DocKindBrief, DocKindOutline, DocKindScript:
		return true
	default:
		return false
	}
}

func (s *Service) PutDoc(ctx context.Context, in PutDocInput) (PutDocResult, error) {
	kind := strings.ToLower(strings.TrimSpace(in.DocKind))
	if !validDocKind(kind) {
		return PutDocResult{}, fmt.Errorf("%w: invalid doc_kind %q", ErrInvalidInput, in.DocKind)
	}
	structured := in.Structured
	if structured == nil {
		structured = map[string]any{}
	}
	structBytes, _ := json.Marshal(structured)

	var out PutDocResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The shot lock must precede the project lock, including FK key-share locks
		// taken by concurrent take creation. Lock in stable order for multi-shot edits.
		if isUpstreamDocKind(kind) {
			var shots []ProjectShot
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).Order("id ASC").Find(&shots).Error; err != nil {
				return err
			}
		}
		var proj Project
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).
			First(&proj).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrProjectNotFound
			}
			return err
		}

		var maxRev int
		if err := tx.Model(&ProjectDoc{}).
			Where("project_id = ? AND doc_kind = ?", proj.ID, kind).
			Select("COALESCE(MAX(rev_no), 0)").
			Scan(&maxRev).Error; err != nil {
			return err
		}

		now := time.Now().UTC()
		doc := ProjectDoc{
			ID:              uuid.New(),
			ProjectID:       proj.ID,
			WorkspaceID:     in.WorkspaceID,
			DocKind:         kind,
			RevNo:           maxRev + 1,
			Title:           strings.TrimSpace(in.Title),
			ContentMD:       in.ContentMD,
			StructuredJSON:  structBytes,
			UpdatedBySource: normalizeSource(in.Source),
			CreatedAt:       now,
		}
		if err := tx.Create(&doc).Error; err != nil {
			return err
		}

		var marked int64
		if isUpstreamDocKind(kind) {
			res := tx.Model(&ProjectShot{}).
				Where("project_id = ?", proj.ID).
				Updates(map[string]any{"stale": true, "updated_at": now})
			if res.Error != nil {
				return res.Error
			}
			marked = res.RowsAffected
		}

		proj.UpdatedAt = now
		if err := tx.Save(&proj).Error; err != nil {
			return err
		}

		out = PutDocResult{Doc: doc, MarkedShotsStale: marked}
		return nil
	})
	return out, err
}

func (s *Service) ListDocHistory(ctx context.Context, workspaceID, projectID uuid.UUID, kind string) ([]ProjectDoc, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if !validDocKind(k) {
		return nil, fmt.Errorf("%w: invalid doc_kind %q", ErrInvalidInput, kind)
	}
	var docs []ProjectDoc
	if err := s.db.WithContext(ctx).
		Where("workspace_id = ? AND project_id = ? AND doc_kind = ?", workspaceID, projectID, k).
		Order("rev_no DESC").
		Limit(30).
		Find(&docs).Error; err != nil {
		return nil, err
	}
	if docs == nil {
		docs = []ProjectDoc{}
	}
	return docs, nil
}

// ---------- Composable Shots ----------

type CreateShotInput struct {
	WorkspaceID     uuid.UUID
	ProjectID       uuid.UUID
	ShotKey         string
	SortOrder       int
	Title           string
	Track           string
	DurationMs      int
	Capability      string
	Provider        string
	Prompt          string
	Narration       string
	CharacterItemID *uuid.UUID
	VoiceItemID     *uuid.UUID
	Params          map[string]any
}

func (s *Service) CreateShot(ctx context.Context, in CreateShotInput) (ProjectShot, error) {
	var proj Project
	if err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).
		First(&proj).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ProjectShot{}, ErrProjectNotFound
		}
		return ProjectShot{}, err
	}

	if in.CharacterItemID != nil {
		if err := s.verifyWorkspaceLibraryItem(ctx, in.WorkspaceID, *in.CharacterItemID); err != nil {
			return ProjectShot{}, err
		}
	}
	if in.VoiceItemID != nil {
		if err := s.verifyWorkspaceLibraryItem(ctx, in.WorkspaceID, *in.VoiceItemID); err != nil {
			return ProjectShot{}, err
		}
	}

	var count int64
	_ = s.db.WithContext(ctx).Model(&ProjectShot{}).Where("project_id = ?", proj.ID).Count(&count).Error

	shotKey := in.ShotKey
	if shotKey == "" {
		shotKey = fmt.Sprintf("S%02d_%s", count+1, uuid.NewString()[:4])
	}
	if err := validateShotKey(shotKey); err != nil {
		return ProjectShot{}, err
	}
	sortOrder := in.SortOrder
	if sortOrder <= 0 {
		sortOrder = int(count+1) * 10
	}
	track := strings.ToLower(strings.TrimSpace(in.Track))
	if track == "" {
		track = TrackVideo
	}
	if track != TrackVideo && track != TrackVoice && track != TrackOverlay && track != TrackSFX {
		return ProjectShot{}, fmt.Errorf("%w: invalid track %q", ErrInvalidInput, track)
	}
	dur := in.DurationMs
	if dur == 0 {
		dur = 3000
	}
	if dur < 500 || dur > 60000 {
		return ProjectShot{}, fmt.Errorf("%w: duration_ms must be 500..60000", ErrInvalidInput)
	}
	capName := strings.TrimSpace(in.Capability)
	if capName == "" {
		capName = workercontract.CapabilityStudioCard
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = "builtin_studio"
	}
	params := in.Params
	if params == nil {
		params = map[string]any{}
	}
	paramsBytes, err := marshalShotParams(params)
	if err != nil {
		return ProjectShot{}, err
	}

	now := time.Now().UTC()
	shot := ProjectShot{
		ID:              uuid.New(),
		ProjectID:       proj.ID,
		WorkspaceID:     in.WorkspaceID,
		ShotKey:         shotKey,
		SortOrder:       sortOrder,
		Title:           strings.TrimSpace(in.Title),
		Track:           track,
		DurationMs:      dur,
		Capability:      capName,
		Provider:        provider,
		Prompt:          strings.TrimSpace(in.Prompt),
		Narration:       strings.TrimSpace(in.Narration),
		CharacterItemID: in.CharacterItemID,
		VoiceItemID:     in.VoiceItemID,
		ParamsJSON:      paramsBytes,
		SourceDocRev:    1,
		Stale:           false,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.db.WithContext(ctx).Create(&shot).Error; err != nil {
		return ProjectShot{}, err
	}
	return shot, nil
}

type UpdateShotInput struct {
	WorkspaceID     uuid.UUID
	ProjectID       uuid.UUID
	ShotID          uuid.UUID
	Title           *string
	SortOrder       *int
	DurationMs      *int
	Capability      *string
	Provider        *string
	Prompt          *string
	Narration       *string
	CharacterItemID *uuid.UUID
	ClearCharacter  bool
	VoiceItemID     *uuid.UUID
	ClearVoice      bool
	Params          map[string]any
}

func (s *Service) UpdateShot(ctx context.Context, in UpdateShotInput) (ProjectShot, error) {
	var out ProjectShot
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var shot ProjectShot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND project_id = ? AND workspace_id = ?", in.ShotID, in.ProjectID, in.WorkspaceID).
			First(&shot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrShotNotFound
			}
			return err
		}

		creativeChanged := false
		if in.Title != nil {
			shot.Title = strings.TrimSpace(*in.Title)
		}
		if in.SortOrder != nil {
			shot.SortOrder = *in.SortOrder
		}
		if in.DurationMs != nil {
			if *in.DurationMs < 500 || *in.DurationMs > 60000 {
				return fmt.Errorf("%w: duration_ms must be 500..60000", ErrInvalidInput)
			}
			if shot.DurationMs != *in.DurationMs {
				shot.DurationMs = *in.DurationMs
				creativeChanged = true
			}
		}
		if in.Capability != nil && strings.TrimSpace(*in.Capability) != "" {
			c := strings.TrimSpace(*in.Capability)
			if shot.Capability != c {
				shot.Capability = c
				creativeChanged = true
			}
		}
		if in.Provider != nil && strings.TrimSpace(*in.Provider) != "" {
			p := strings.TrimSpace(*in.Provider)
			if shot.Provider != p {
				shot.Provider = p
				creativeChanged = true
			}
		}
		if in.Prompt != nil {
			p := strings.TrimSpace(*in.Prompt)
			if shot.Prompt != p {
				shot.Prompt = p
				creativeChanged = true
			}
		}
		if in.Narration != nil {
			n := strings.TrimSpace(*in.Narration)
			if shot.Narration != n {
				shot.Narration = n
				creativeChanged = true
			}
		}
		if in.ClearCharacter {
			shot.CharacterItemID = nil
			creativeChanged = true
		} else if in.CharacterItemID != nil {
			if err := verifyWorkspaceLibraryItemTx(tx, in.WorkspaceID, *in.CharacterItemID); err != nil {
				return err
			}
			shot.CharacterItemID = in.CharacterItemID
			creativeChanged = true
		}
		if in.ClearVoice {
			shot.VoiceItemID = nil
			creativeChanged = true
		} else if in.VoiceItemID != nil {
			if err := verifyWorkspaceLibraryItemTx(tx, in.WorkspaceID, *in.VoiceItemID); err != nil {
				return err
			}
			shot.VoiceItemID = in.VoiceItemID
			creativeChanged = true
		}
		if in.Params != nil {
			b, err := marshalShotParams(in.Params)
			if err != nil {
				return err
			}
			shot.ParamsJSON = b
			creativeChanged = true
		}
		if creativeChanged && shot.ActiveTakeID != nil {
			shot.Stale = true
		}
		shot.UpdatedAt = time.Now().UTC()
		updates := map[string]any{"updated_at": shot.UpdatedAt}
		if in.Title != nil {
			updates["title"] = shot.Title
		}
		if in.SortOrder != nil {
			updates["sort_order"] = shot.SortOrder
		}
		if in.DurationMs != nil {
			updates["duration_ms"] = shot.DurationMs
		}
		if in.Capability != nil {
			updates["capability"] = shot.Capability
		}
		if in.Provider != nil {
			updates["provider"] = shot.Provider
		}
		if in.Prompt != nil {
			updates["prompt"] = shot.Prompt
		}
		if in.Narration != nil {
			updates["narration"] = shot.Narration
		}
		if in.ClearCharacter || in.CharacterItemID != nil {
			updates["character_item_id"] = shot.CharacterItemID
		}
		if in.ClearVoice || in.VoiceItemID != nil {
			updates["voice_item_id"] = shot.VoiceItemID
		}
		if in.Params != nil {
			updates["params_json"] = shot.ParamsJSON
		}
		if creativeChanged && shot.ActiveTakeID != nil {
			updates["stale"] = true
		}
		if err := tx.Model(&ProjectShot{}).Where("id = ? AND workspace_id = ?", shot.ID, in.WorkspaceID).Updates(updates).Error; err != nil {
			return err
		}
		out = shot
		return nil

	})
	return out, err
}

func (s *Service) DeleteShot(ctx context.Context, workspaceID, projectID, shotID uuid.UUID) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Cascades acquire locks too: take child locks before the parent, matching
		// claim/complete/fail rather than letting DELETE invert their lock order.
		var jobs []ProjectJob
		if err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("shot_id = ? AND project_id = ? AND workspace_id = ?", shotID, projectID, workspaceID).
			Order("id ASC").Find(&jobs).Error; err != nil {
			return err
		}
		var takes []ShotTake
		if err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("shot_id = ? AND project_id = ? AND workspace_id = ?", shotID, projectID, workspaceID).
			Order("id ASC").Find(&takes).Error; err != nil {
			return err
		}
		var shot ProjectShot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND project_id = ? AND workspace_id = ?", shotID, projectID, workspaceID).
			First(&shot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrShotNotFound
			}
			return err
		}
		// Dispatch can have inserted children before our shot lock was acquired.
		// Recheck under that lock; never cascade-delete a newly queued/running job.
		var active int64
		if err := tx.Model(&ProjectJob{}).
			Where("shot_id = ? AND project_id = ? AND workspace_id = ? AND status IN ?",
				shotID, projectID, workspaceID, []string{JobStatusQueued, JobStatusRunning}).Count(&active).Error; err != nil {
			return err
		}
		if active != 0 {
			return fmt.Errorf("%w: shot has queued or running jobs", ErrInvalidState)
		}
		return tx.Delete(&shot).Error
	})
}

// ---------- Takes, Provenance, Handoff Pack & Timeline Composition ----------

func providerRequiresSpendApproval(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "builtin_studio", "local_tts", "local_worker", "mock", "jimeng_pack", "manual_upload":
		return false
	default:
		// External cloud paid providers (e.g., runninghub, jimeng_api, etc.) require web human spend gate.
		return true
	}
}

type DispatchTakeInput struct {
	WorkspaceID  uuid.UUID
	ProjectID    uuid.UUID
	ShotID       uuid.UUID
	Provider     string // optional override
	Capability   string // optional override
	Prompt       string // optional override
	Narration    string // optional override
	SpendAllowed bool   // true ONLY for web_session + CSRF; false for bridge_mcp
}

type DispatchTakeResult struct {
	Take ShotTake   `json:"take"`
	Job  ProjectJob `json:"job"`
}

func (s *Service) DispatchShotTake(ctx context.Context, in DispatchTakeInput) (DispatchTakeResult, error) {
	var out DispatchTakeResult
	var wakeupCap string

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock order: project_shots -> projects
		var shot ProjectShot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND project_id = ? AND workspace_id = ?", in.ShotID, in.ProjectID, in.WorkspaceID).
			First(&shot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrShotNotFound
			}
			return err
		}

		var proj Project
		if err := tx.Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).First(&proj).Error; err != nil {
			return err
		}

		provider := strings.TrimSpace(in.Provider)
		if provider == "" {
			provider = shot.Provider
		}
		capability := strings.TrimSpace(in.Capability)
		if capability == "" {
			capability = shot.Capability
		}
		if providerRequiresSpendApproval(provider) && !in.SpendAllowed {
			return ErrSpendWebOnly
		}
		if providerRequiresSpendApproval(provider) && !s.noSpend {
			return ErrPaidProviderUnavailable
		}

		prompt := shot.Prompt
		if strings.TrimSpace(in.Prompt) != "" {
			prompt = strings.TrimSpace(in.Prompt)
			shot.Prompt = prompt
		}
		narration := shot.Narration
		if strings.TrimSpace(in.Narration) != "" {
			narration = strings.TrimSpace(in.Narration)
			shot.Narration = narration
		}
		shot.Provider = provider
		shot.Capability = capability

		docRevs := latestDocRevsTx(tx, proj.ID)
		charSnap, voiceSnap, refAssetIDs := s.loadShotLibrarySnapshotsTx(tx, in.WorkspaceID, shot)

		var maxTake int
		if err := tx.Model(&ShotTake{}).
			Where("shot_id = ?", shot.ID).
			Select("COALESCE(MAX(take_no), 0)").
			Scan(&maxTake).Error; err != nil {
			return err
		}

		now := time.Now().UTC()
		recipe := map[string]any{
			"pack_slug":     proj.PackSlug,
			"aspect":        proj.Aspect,
			"doc_revisions": docRevs,
			"shot_recipe":   shotRecipeSnapshot(shot),
			"shot_key":      shot.ShotKey,
			"shot_title":    shot.Title,
			"track":         shot.Track,
			"duration_ms":   shot.DurationMs,
			"capability":    capability,
			"provider":      provider,
			"prompt":        prompt,
			"narration":     narration,
			"character":     charSnap,
			"voice":         voiceSnap,
			"params":        json.RawMessage(shot.ParamsJSON),
			"ref_asset_ids": refAssetIDs,
			"dispatched_at": now.Format(time.RFC3339),
		}
		recipeBytes, _ := json.Marshal(recipe)

		jobID := uuid.New()
		takeID := uuid.New()
		take := ShotTake{
			ID:               takeID,
			ProjectID:        proj.ID,
			ShotID:           shot.ID,
			WorkspaceID:      in.WorkspaceID,
			TakeNo:           maxTake + 1,
			IntakeMode:       IntakeModeWorker,
			Capability:       capability,
			Provider:         provider,
			Status:           TakeStatusQueued,
			DurationMs:       shot.DurationMs,
			CostCredits:      0,
			SourceRecipeJSON: recipeBytes,
			JobID:            &jobID,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := tx.Create(&take).Error; err != nil {
			return err
		}

		// For standalone reliability: if provider is runninghub/jimeng under STUDIO_NO_SPEND=1,
		// route to studio.card so built-in renderer generates a clear simulated take instead of hanging.
		effectiveCap := capability
		if s.noSpend && providerRequiresSpendApproval(provider) {
			effectiveCap = workercontract.CapabilityStudioCard
		}

		payload := map[string]any{
			"project_title": proj.Title,
			"pack_slug":     proj.PackSlug,
			"shot_key":      shot.ShotKey,
			"shot_title":    shot.Title,
			"track":         shot.Track,
			"duration_ms":   shot.DurationMs,
			"prompt":        prompt,
			"narration":     narration,
			"provider":      provider,
			"take_no":       take.TakeNo,
			"character":     charSnap,
			"voice":         voiceSnap,
			"params":        json.RawMessage(shot.ParamsJSON),
			"asset_ids":     refAssetIDs,
		}
		payloadBytes, _ := json.Marshal(payload)

		job := ProjectJob{
			ID:          jobID,
			WorkspaceID: in.WorkspaceID,
			ProjectID:   proj.ID,
			ShotID:      &shot.ID,
			TakeID:      &takeID,
			JobKind:     workercontract.ProjectJobKindShotRender,
			Capability:  effectiveCap,
			Provider:    provider,
			Priority:    20,
			// Paid dispatch is fail-closed until billing exists. Every admitted
			// project job is free/simulated, even if a caller supplies a cloud capability.
			NoSpend:     true,
			Status:      JobStatusQueued,
			AvailableAt: now,
			MaxAttempts: defaultMaxAttempts,
			PayloadJSON: payloadBytes,
			ResultJSON:  json.RawMessage(`{}`),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}

		shot.UpdatedAt = now
		if err := tx.Save(&shot).Error; err != nil {
			return err
		}

		wakeupCap = effectiveCap
		out = DispatchTakeResult{Take: take, Job: job}
		return nil
	})
	if err != nil {
		return DispatchTakeResult{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        "project.take_queued",
		WorkspaceID: in.WorkspaceID,
		ProjectID:   &in.ProjectID,
		ShotID:      &in.ShotID,
		TakeID:      &out.Take.ID,
		JobID:       &out.Job.ID,
		Status:      TakeStatusQueued,
		ProgressPct: 0,
		Message:     fmt.Sprintf("queued Take v%d (%s)", out.Take.TakeNo, out.Take.Provider),
	})
	s.wakeup(ctx, wakeupCap)
	return out, nil
}

type AttachTakeInput struct {
	WorkspaceID  uuid.UUID
	ProjectID    uuid.UUID
	ShotID       uuid.UUID
	AssetID      uuid.UUID
	IntakeMode   string // pack_import | local_upload
	Provider     string // e.g., jimeng_pack, local_upload, local_tts
	DurationMs   int
	Note         string
	SelectActive bool
}

// AttachShotTake imports an externally generated or locally uploaded READY asset as a versioned ShotTake
// with full source provenance, enabling zero-friction mixing of Jimeng/ComfyUI/local files into the Editing Desk.
func (s *Service) AttachShotTake(ctx context.Context, in AttachTakeInput) (ShotTakeView, error) {
	mode := strings.ToLower(strings.TrimSpace(in.IntakeMode))
	if mode == "" {
		mode = IntakeModeLocalUpload
	}
	if mode != IntakeModePackImport && mode != IntakeModeLocalUpload {
		return ShotTakeView{}, fmt.Errorf("%w: intake_mode must be pack_import or local_upload", ErrInvalidInput)
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		if mode == IntakeModePackImport {
			provider = "jimeng_pack"
		} else {
			provider = "local_upload"
		}
	}

	var created ShotTake
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var shot ProjectShot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND project_id = ? AND workspace_id = ?", in.ShotID, in.ProjectID, in.WorkspaceID).
			First(&shot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrShotNotFound
			}
			return err
		}

		var proj Project
		if err := tx.Where("id = ? AND workspace_id = ?", in.ProjectID, in.WorkspaceID).First(&proj).Error; err != nil {
			return err
		}

		var ast asset.SubjectAsset
		if err := tx.Where("id = ? AND workspace_id = ?", in.AssetID, in.WorkspaceID).First(&ast).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: asset not found in workspace", ErrInvalidInput)
			}
			return err
		}
		if ast.Status != asset.StatusReady {
			return fmt.Errorf("%w: asset must be READY before attaching as take", ErrInvalidState)
		}

		var maxTake int
		if err := tx.Model(&ShotTake{}).
			Where("shot_id = ?", shot.ID).
			Select("COALESCE(MAX(take_no), 0)").
			Scan(&maxTake).Error; err != nil {
			return err
		}

		dur := in.DurationMs
		if dur <= 0 {
			dur = shot.DurationMs
		}
		now := time.Now().UTC()
		docRevs := latestDocRevsTx(tx, proj.ID)
		charSnap, voiceSnap, _ := s.loadShotLibrarySnapshotsTx(tx, in.WorkspaceID, shot)

		recipe := map[string]any{
			"pack_slug":     proj.PackSlug,
			"aspect":        proj.Aspect,
			"doc_revisions": docRevs,
			"shot_key":      shot.ShotKey,
			"shot_title":    shot.Title,
			"intake_mode":   mode,
			"shot_recipe":   shotRecipeSnapshot(shot),
			"provider":      provider,
			"prompt":        shot.Prompt,
			"narration":     shot.Narration,
			"character":     charSnap,
			"voice":         voiceSnap,
			"asset_sha256":  ast.SHA256,
			"asset_mime":    ast.MIMEType,
			"asset_name":    ast.Name,
			"note":          strings.TrimSpace(in.Note),
			"attached_at":   now.Format(time.RFC3339),
		}
		recipeBytes, _ := json.Marshal(recipe)

		aid := ast.ID
		tk := ShotTake{
			ID:               uuid.New(),
			ProjectID:        proj.ID,
			ShotID:           shot.ID,
			WorkspaceID:      in.WorkspaceID,
			TakeNo:           maxTake + 1,
			IntakeMode:       mode,
			Capability:       shot.Capability,
			Provider:         provider,
			Status:           TakeStatusReady,
			AssetID:          &aid,
			StorageKey:       ast.StorageKey,
			DurationMs:       dur,
			CostCredits:      0,
			SourceRecipeJSON: recipeBytes,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := tx.Create(&tk).Error; err != nil {
			return err
		}

		if in.SelectActive || shot.ActiveTakeID == nil {
			tid := tk.ID
			shot.ActiveTakeID = &tid
			shot.Stale = false
			shot.UpdatedAt = now
			if err := tx.Save(&shot).Error; err != nil {
				return err
			}
		}

		created = tk
		return nil
	})
	if err != nil {
		return ShotTakeView{}, err
	}

	view := ShotTakeView{ShotTake: created}
	if created.StorageKey != "" && s.store != nil {
		if u, err := s.store.PresignGet(ctx, created.StorageKey, 30*time.Minute); err == nil {
			view.MediaURL = u
		}
	}

	s.publish(ctx, realtime.Event{
		Type:        "project.take_ready",
		WorkspaceID: in.WorkspaceID,
		ProjectID:   &in.ProjectID,
		ShotID:      &in.ShotID,
		TakeID:      &created.ID,
		Status:      TakeStatusReady,
		ProgressPct: 100,
		Message:     fmt.Sprintf("attached Take v%d (%s)", created.TakeNo, created.Provider),
	})
	return view, nil
}

func (s *Service) SelectActiveTake(ctx context.Context, workspaceID, projectID, shotID, takeID uuid.UUID) (ProjectShot, error) {
	var updated ProjectShot
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var shot ProjectShot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND project_id = ? AND workspace_id = ?", shotID, projectID, workspaceID).
			First(&shot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrShotNotFound
			}
			return err
		}

		var take ShotTake
		if err := tx.Where("id = ? AND shot_id = ? AND workspace_id = ?", takeID, shotID, workspaceID).First(&take).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTakeNotFound
			}
			return err
		}
		if take.Status != TakeStatusReady {
			return fmt.Errorf("%w: only READY takes can be selected, got %s", ErrInvalidState, take.Status)
		}

		tid := take.ID
		shot.ActiveTakeID = &tid
		var parent Project
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", projectID).First(&parent).Error; err != nil {
			return err
		}
		shot.Stale = !recipeIsCurrent(tx, projectID, take.SourceRecipeJSON) || !recipeMatchesShot(take.SourceRecipeJSON, shot)
		shot.UpdatedAt = time.Now().UTC()
		if err := tx.Save(&shot).Error; err != nil {
			return err
		}
		updated = shot
		return nil
	})
	return updated, err
}

func (s *Service) ExportHandoffPack(ctx context.Context, workspaceID, projectID, shotID uuid.UUID, targetProvider string) (HandoffPack, error) {
	var proj Project
	if err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", projectID, workspaceID).
		First(&proj).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return HandoffPack{}, ErrProjectNotFound
		}
		return HandoffPack{}, err
	}

	var shot ProjectShot
	if err := s.db.WithContext(ctx).
		Where("id = ? AND project_id = ? AND workspace_id = ?", shotID, projectID, workspaceID).
		First(&shot).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return HandoffPack{}, ErrShotNotFound
		}
		return HandoffPack{}, err
	}

	provider := strings.TrimSpace(targetProvider)
	if provider == "" {
		provider = shot.Provider
	}
	if provider == "" || provider == "builtin_studio" {
		provider = "jimeng_pack"
	}

	docRevs := latestDocRevsTx(s.db.WithContext(ctx), proj.ID)

	var charView, voiceView *LibraryItemView
	refIDs := make([]uuid.UUID, 0)
	var compiledParts []string
	if shot.Prompt != "" {
		compiledParts = append(compiledParts, shot.Prompt)
	}

	if shot.CharacterItemID != nil {
		var item LibraryItem
		if err := s.db.WithContext(ctx).Where("id = ? AND workspace_id = ?", *shot.CharacterItemID, workspaceID).First(&item).Error; err == nil {
			v := s.hydrateLibraryView(ctx, item)
			charView = &v
			if item.PrimaryAssetID != nil {
				refIDs = append(refIDs, *item.PrimaryAssetID)
			}
			var spec map[string]any
			if json.Unmarshal(item.SpecJSON, &spec) == nil {
				if app, ok := spec["appearance_prompt"].(string); ok && strings.TrimSpace(app) != "" {
					compiledParts = append(compiledParts, fmt.Sprintf("[角色 %s] %s", item.Name, strings.TrimSpace(app)))
				}
			}
		}
	}
	if shot.VoiceItemID != nil {
		var item LibraryItem
		if err := s.db.WithContext(ctx).Where("id = ? AND workspace_id = ?", *shot.VoiceItemID, workspaceID).First(&item).Error; err == nil {
			v := s.hydrateLibraryView(ctx, item)
			voiceView = &v
			if item.PrimaryAssetID != nil {
				refIDs = append(refIDs, *item.PrimaryAssetID)
			}
		}
	}

	refURLs := map[string]string{}
	if len(refIDs) > 0 && s.assets != nil {
		if resolved, err := s.assets.ResolvePresignedURLs(ctx, workspaceID, refIDs); err == nil {
			refURLs = resolved
		}
	}

	return HandoffPack{
		Version:        "1.0",
		ProjectID:      proj.ID,
		ProjectTitle:   proj.Title,
		PackSlug:       proj.PackSlug,
		Aspect:         proj.Aspect,
		ShotID:         shot.ID,
		ShotKey:        shot.ShotKey,
		ShotTitle:      shot.Title,
		TargetProvider: provider,
		Capability:     shot.Capability,
		DurationMs:     shot.DurationMs,
		CompiledPrompt: strings.Join(compiledParts, "\n"),
		Narration:      shot.Narration,
		DocRevisions:   docRevs,
		Character:      charView,
		Voice:          voiceView,
		ReferenceURLs:  refURLs,
		Params:         shot.ParamsJSON,
		ReturnHint:     fmt.Sprintf("在外部平台（%s）生成完成後，將檔案上傳至素材庫並呼叫 POST /api/v1/projects/%s/shots/%s/takes/attach 掛載為新版本 Take。", provider, proj.ID.String(), shot.ID.String()),
		GeneratedAt:    time.Now().UTC(),
	}, nil
}

// ComposeProject queues a 0-credit timeline composition job assembling all project shots' active takes
// (and auto-rendering missing built-in cards on the fly) into the project's master MP4.
func (s *Service) ComposeProject(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectJob, error) {
	var job ProjectJob
	var composeCap string

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var proj Project
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", projectID, workspaceID).
			First(&proj).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrProjectNotFound
			}
			return err
		}

		var shots []ProjectShot
		if err := tx.Where("project_id = ?", proj.ID).Order("sort_order ASC, created_at ASC").Limit(maxTimelineClips + 1).Find(&shots).Error; err != nil {
			return err
		}
		if len(shots) == 0 {
			return fmt.Errorf("%w: project has no shots to compose", ErrInvalidState)
		}

		takeIDs := make([]uuid.UUID, 0, len(shots))
		for _, sh := range shots {
			if sh.ActiveTakeID != nil {
				takeIDs = append(takeIDs, *sh.ActiveTakeID)
			}
		}
		takesMap := map[uuid.UUID]ShotTake{}
		if len(takeIDs) > 0 {
			var tks []ShotTake
			if err := tx.Where("id IN ?", takeIDs).Find(&tks).Error; err != nil {
				return err
			}
			for _, t := range tks {
				takesMap[t.ID] = t
			}
		}

		timelineClips, timelineDuration, err := normalizeTimeline(shots, takesMap)
		if err != nil {
			return err
		}

		composeCap = workercontract.CapabilityStudioCompose
		if s.packs != nil {
			if pk, err := s.packs.Get(proj.PackSlug); err == nil && pk.ComposeCapability != "" {
				composeCap = pk.ComposeCapability
			}
		}
		if s.composeCapability != "" {
			composeCap = s.composeCapability
		}

		now := time.Now().UTC()
		payloadBytes, _ := json.Marshal(map[string]any{
			"project_id":           proj.ID.String(),
			"project_title":        proj.Title,
			"pack_slug":            proj.PackSlug,
			"aspect":               proj.Aspect,
			"master_rev":           proj.ActiveMasterRev + 1,
			"doc_revisions":        latestDocRevsTx(tx, proj.ID),
			"clips":                timelineClips,
			"timeline_duration_ms": timelineDuration,
		})

		job = ProjectJob{
			ID:          uuid.New(),
			WorkspaceID: workspaceID,
			ProjectID:   proj.ID,
			JobKind:     workercontract.ProjectJobKindProjectCompose,
			Capability:  composeCap,
			Provider:    "builtin_studio",
			Priority:    30,
			NoSpend:     true,
			Status:      JobStatusQueued,
			AvailableAt: now,
			MaxAttempts: defaultMaxAttempts,
			PayloadJSON: payloadBytes,
			ResultJSON:  json.RawMessage(`{}`),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}

		proj.LastComposeStatus = ComposeStatusQueued
		proj.LastComposeError = ""
		proj.UpdatedAt = now
		return tx.Save(&proj).Error
	})
	if err != nil {
		return ProjectJob{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        "project.compose_queued",
		WorkspaceID: workspaceID,
		ProjectID:   &projectID,
		JobID:       &job.ID,
		Status:      ComposeStatusQueued,
		ProgressPct: 0,
		Message:     "0-credit timeline composition queued",
	})
	s.wakeup(ctx, composeCap)
	return job, nil
}

// ---------- Cross-Language Worker Lease API for Project OS Jobs ----------

func (s *Service) ClaimProjectJob(ctx context.Context, req workercontract.ProjectClaimRequest) (*workercontract.ProjectJobEnvelope, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" || len(req.Capabilities) == 0 {
		return nil, fmt.Errorf("%w: worker_id and capabilities are required", ErrInvalidInput)
	}
	leaseSec := req.LeaseSeconds
	if leaseSec <= 0 {
		leaseSec = defaultLeaseSeconds
	}
	if leaseSec > maxLeaseSeconds {
		leaseSec = maxLeaseSeconds
	}

	var (
		claimed *ProjectJob
		proj    Project
	)

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job ProjectJob
		// Lock order: project_jobs -> shot_takes -> projects
		res := tx.Raw(`
			SELECT * FROM project_jobs
			WHERE status = 'QUEUED' AND available_at <= NOW() AND capability IN ?
			ORDER BY priority DESC, available_at ASC, created_at ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		`, req.Capabilities).Scan(&job)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 || job.ID == uuid.Nil {
			return nil
		}

		now := time.Now().UTC()
		exp := now.Add(time.Duration(leaseSec) * time.Second)
		job.Status = JobStatusRunning
		job.LeasedBy = workerID
		job.LeaseToken = uuid.NewString()
		prefix, err := projectOutputPrefix(job)
		if err != nil {
			return err
		}
		base := prefix + job.ID.String() + "/" + job.LeaseToken
		job.ExpectedMediaKey = base + "/video.mp4"
		job.ExpectedManifestKey = base + "/manifest.json"
		job.LeaseExpiresAt = &exp
		job.Attempts++
		job.UpdatedAt = now
		if err := tx.Save(&job).Error; err != nil {
			return err
		}

		if job.TakeID != nil {
			_ = tx.Model(&ShotTake{}).
				Where("id = ?", *job.TakeID).
				Updates(map[string]any{"status": TakeStatusRendering, "updated_at": now}).Error
		}

		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", job.ProjectID).First(&proj).Error; err != nil {
			return err
		}
		if job.JobKind == workercontract.ProjectJobKindProjectCompose {
			proj.LastComposeStatus = ComposeStatusComposing
			proj.UpdatedAt = now
			if err := tx.Save(&proj).Error; err != nil {
				return err
			}
		}

		claimed = &job
		return nil
	})
	if err != nil || claimed == nil {
		return nil, err
	}

	targets := workercontract.ProjectOutputTargets{
		MediaStorageKey:    claimed.ExpectedMediaKey,
		ManifestStorageKey: claimed.ExpectedManifestKey,
	}
	if s.store != nil {
		if u, err := s.store.PresignPut(ctx, targets.MediaStorageKey, 30*time.Minute); err == nil {
			targets.MediaPutURL = u
		}
		if u, err := s.store.PresignPut(ctx, targets.ManifestStorageKey, 30*time.Minute); err == nil {
			targets.ManifestPutURL = u
		}
	}

	assetURLs := s.resolveJobPayloadURLs(ctx, claimed.WorkspaceID, claimed.PayloadJSON)

	return &workercontract.ProjectJobEnvelope{
		LeaseToken:     claimed.LeaseToken,
		JobID:          claimed.ID,
		WorkspaceID:    claimed.WorkspaceID,
		ProjectID:      claimed.ProjectID,
		ShotID:         claimed.ShotID,
		TakeID:         claimed.TakeID,
		JobKind:        claimed.JobKind,
		Capability:     claimed.Capability,
		Provider:       claimed.Provider,
		Aspect:         proj.Aspect,
		NoSpend:        claimed.NoSpend,
		Attempt:        claimed.Attempts,
		MaxAttempts:    claimed.MaxAttempts,
		LeaseExpiresAt: *claimed.LeaseExpiresAt,
		Payload:        claimed.PayloadJSON,
		AssetURLs:      assetURLs,
		OutputTargets:  targets,
	}, nil
}

func (s *Service) HeartbeatProjectJob(ctx context.Context, jobID uuid.UUID, req workercontract.HeartbeatRequest) (ProjectJob, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return ProjectJob{}, fmt.Errorf("%w: worker_id is required", ErrInvalidInput)
	}
	extend := req.ExtendSeconds
	if extend <= 0 {
		extend = defaultLeaseSeconds
	}
	if extend > maxLeaseSeconds {
		extend = maxLeaseSeconds
	}

	var job ProjectJob
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", jobID).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrJobNotFound
			}
			return err
		}
		if !validProjectLease(job, workerID, req.LeaseToken) {
			return ErrLeaseMismatch
		}
		now := time.Now().UTC()
		exp := now.Add(time.Duration(extend) * time.Second)
		job.LeaseExpiresAt = &exp
		if req.ProgressPct >= 0 && req.ProgressPct <= 100 {
			job.ProgressPct = req.ProgressPct
		}
		if msg := strings.TrimSpace(req.ProgressMessage); msg != "" {
			job.ProgressMessage = msg
		}
		job.UpdatedAt = now
		return tx.Save(&job).Error
	})
	if err != nil {
		return ProjectJob{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        "project.job_progress",
		WorkspaceID: job.WorkspaceID,
		ProjectID:   &job.ProjectID,
		ShotID:      job.ShotID,
		TakeID:      job.TakeID,
		JobID:       &job.ID,
		Status:      job.Status,
		ProgressPct: job.ProgressPct,
		Message:     job.ProgressMessage,
	})
	return job, nil
}

func (s *Service) CompleteProjectJob(ctx context.Context, jobID uuid.UUID, req workercontract.ProjectCompleteRequest) (ProjectJob, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	mediaKey := strings.TrimSpace(req.MediaStorageKey)
	if workerID == "" || mediaKey == "" {
		return ProjectJob{}, fmt.Errorf("%w: worker_id and media_storage_key are required", ErrInvalidInput)
	}

	var job ProjectJob
	var eventType, eventStatus, eventMsg string

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock order: project_jobs -> shot_takes -> project_shots -> projects
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", jobID).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrJobNotFound
			}
			return err
		}
		if job.Status == JobStatusSucceeded && req.LeaseToken != "" && job.LeasedBy == workerID && job.LeaseToken == req.LeaseToken && mediaKey == job.ExpectedMediaKey && req.ManifestStorageKey == job.ExpectedManifestKey {
			return nil
		}
		if !validProjectLease(job, workerID, req.LeaseToken) {
			return ErrLeaseMismatch
		}

		now := time.Now().UTC()
		job.Status = JobStatusSucceeded
		prefix, err := projectOutputPrefix(job)
		if err != nil {
			return err
		}
		if mediaKey != job.ExpectedMediaKey || job.ExpectedMediaKey == "" || req.ManifestStorageKey != job.ExpectedManifestKey || job.ExpectedManifestKey == "" {
			return fmt.Errorf("%w: output does not match this lease", ErrInvalidInput)
		}
		if err := storage.ValidateOutputKey(mediaKey, prefix); err != nil {
			return fmt.Errorf("%w: invalid output storage key", ErrInvalidInput)
		}
		if req.ManifestStorageKey != "" {
			if err := storage.ValidateOutputKey(req.ManifestStorageKey, prefix); err != nil {
				return fmt.Errorf("%w: invalid manifest storage key", ErrInvalidInput)
			}
		}
		job.ProgressPct = 100
		job.ProgressMessage = "completed"
		job.LeaseExpiresAt = nil
		job.CompletedAt = &now
		job.UpdatedAt = now
		if len(req.Result) > 0 {
			job.ResultJSON = req.Result
		}
		if err := tx.Save(&job).Error; err != nil {
			return err
		}

		if job.JobKind == workercontract.ProjectJobKindShotRender && job.TakeID != nil && job.ShotID != nil {
			var take ShotTake
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", *job.TakeID).First(&take).Error; err != nil {
				return err
			}
			take.Status = TakeStatusReady
			take.StorageKey = mediaKey
			take.ManifestStorageKey = strings.TrimSpace(req.ManifestStorageKey)
			if req.DurationMs > 0 {
				take.DurationMs = req.DurationMs
			}
			take.ErrorMessage = ""
			take.UpdatedAt = now
			if err := tx.Save(&take).Error; err != nil {
				return err
			}

			var shot ProjectShot
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", *job.ShotID).First(&shot).Error; err != nil {
				return err
			}
			if shot.ActiveTakeID == nil {
				tid := take.ID
				shot.ActiveTakeID = &tid
			}
			if *shot.ActiveTakeID == take.ID {
				var parent Project
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", job.ProjectID).First(&parent).Error; err != nil {
					return err
				}
				shot.Stale = !recipeIsCurrent(tx, job.ProjectID, take.SourceRecipeJSON) || !recipeMatchesShot(take.SourceRecipeJSON, shot)
			}
			shot.UpdatedAt = now
			if err := tx.Save(&shot).Error; err != nil {
				return err
			}

			eventType = "project.take_ready"
			eventStatus = TakeStatusReady
			eventMsg = fmt.Sprintf("%s Take v%d ready", shot.ShotKey, take.TakeNo)
		} else {
			var proj Project
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", job.ProjectID).First(&proj).Error; err != nil {
				return err
			}
			proj.ActiveMasterStorageKey = mediaKey
			proj.ActiveMasterManifestKey = strings.TrimSpace(req.ManifestStorageKey)
			proj.ActiveMasterRev++
			proj.LastComposeStatus = ComposeStatusReady
			proj.LastComposeError = ""
			proj.UpdatedAt = now
			if err := tx.Save(&proj).Error; err != nil {
				return err
			}

			eventType = "project.compose_ready"
			eventStatus = ComposeStatusReady
			eventMsg = fmt.Sprintf("master v%d composed (0 credits)", proj.ActiveMasterRev)
		}
		return nil
	})
	if err != nil {
		return ProjectJob{}, err
	}

	if eventType != "" {
		s.publish(ctx, realtime.Event{
			Type:        eventType,
			WorkspaceID: job.WorkspaceID,
			ProjectID:   &job.ProjectID,
			ShotID:      job.ShotID,
			TakeID:      job.TakeID,
			JobID:       &job.ID,
			Status:      eventStatus,
			ProgressPct: 100,
			Message:     eventMsg,
		})
	}
	return job, nil
}

func (s *Service) FailProjectJob(ctx context.Context, jobID uuid.UUID, req workercontract.FailRequest) (ProjectJob, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return ProjectJob{}, fmt.Errorf("%w: worker_id is required", ErrInvalidInput)
	}
	errMsg := strings.TrimSpace(req.Message)
	if errMsg == "" {
		errMsg = strings.TrimSpace(req.ErrorCode)
	}
	if errMsg == "" {
		errMsg = "project worker failed"
	}

	var job ProjectJob
	var terminal bool

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", jobID).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrJobNotFound
			}
			return err
		}
		if !validProjectLease(job, workerID, req.LeaseToken) {
			return ErrLeaseMismatch
		}
		var err error
		job, err = s.failProjectJobTx(tx, job, req.Retryable, errMsg)
		terminal = job.Status == JobStatusFailed
		return err
	})
	if err != nil {
		return ProjectJob{}, err
	}

	if terminal {
		s.publish(ctx, realtime.Event{
			Type:        "project.job_failed",
			WorkspaceID: job.WorkspaceID,
			ProjectID:   &job.ProjectID,
			ShotID:      job.ShotID,
			TakeID:      job.TakeID,
			JobID:       &job.ID,
			Status:      JobStatusFailed,
			ProgressPct: job.ProgressPct,
			Message:     errMsg,
		})
	} else {
		s.wakeup(ctx, job.Capability)
	}
	return job, nil
}

// ReapExpiredProjectJobs reclaims crashed worker leases and retries or terminally fails exhausted project jobs.
func (s *Service) ReapExpiredProjectJobs(ctx context.Context, limit int, capabilities ...string) (requeued int, failed int, err error) {
	if limit <= 0 {
		limit = 20
	}
	for i := 0; i < limit; i++ {
		var result ProjectJob
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var job ProjectJob
			query := `SELECT * FROM project_jobs WHERE status = 'RUNNING' AND lease_expires_at IS NOT NULL AND lease_expires_at < NOW()`
			var args []any
			if len(capabilities) > 0 {
				query += " AND capability IN ? "
				args = append(args, capabilities)
			}
			query += ` ORDER BY lease_expires_at ASC FOR UPDATE SKIP LOCKED LIMIT 1`
			res := tx.Raw(query, args...).Scan(&job)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil
			}
			var e error
			result, e = s.failProjectJobTx(tx, job, true, "lease_expired: worker stopped sending heartbeats")
			return e
		})
		if err != nil || result.ID == uuid.Nil {
			return
		}
		if result.Status == JobStatusQueued {
			requeued++
			s.wakeup(ctx, result.Capability)
		} else {
			failed++
		}
		s.publish(ctx, realtime.Event{Type: "project.job_failed", WorkspaceID: result.WorkspaceID, ProjectID: &result.ProjectID, JobID: &result.ID, Status: result.Status, Message: result.LastError})
	}
	return
}

// ---------- Helpers ----------

func normalizeLibraryAssetIDs(raw []uuid.UUID) ([]uuid.UUID, error) {
	if len(raw) > maxRawLibraryAssetIDs {
		return nil, fmt.Errorf("%w: too many raw asset references", ErrInvalidInput)
	}
	ids := make([]uuid.UUID, 0, min(len(raw), MaxLibraryAssetIDs))
	seen := make(map[uuid.UUID]struct{}, min(len(raw), MaxLibraryAssetIDs))
	for _, id := range raw {
		if id == uuid.Nil {
			return nil, fmt.Errorf("%w: asset references cannot be empty UUIDs", ErrInvalidInput)
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		if len(ids) > MaxLibraryAssetIDs {
			return nil, fmt.Errorf("%w: at most %d asset references are allowed", ErrInvalidInput, MaxLibraryAssetIDs)
		}
	}
	return ids, nil
}

func (s *Service) verifyWorkspaceAssets(ctx context.Context, workspaceID uuid.UUID, primary *uuid.UUID, ids []uuid.UUID) error {
	all := make([]uuid.UUID, 0, len(ids)+1)
	seen := make(map[uuid.UUID]struct{}, len(ids)+1)
	for _, id := range ids {
		seen[id] = struct{}{}
		all = append(all, id)
	}
	if primary != nil {
		if *primary == uuid.Nil {
			return fmt.Errorf("%w: primary asset cannot be an empty UUID", ErrInvalidInput)
		}
		if _, duplicate := seen[*primary]; !duplicate {
			all = append(all, *primary)
		}
	}
	if len(all) == 0 {
		return nil
	}
	var cnt int64
	if err := s.db.WithContext(ctx).Model(&asset.SubjectAsset{}).
		Where("workspace_id = ? AND status = ? AND id IN ?", workspaceID, asset.StatusReady, all).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt != int64(len(all)) {
		return fmt.Errorf("%w: asset references must be READY in this workspace", ErrInvalidInput)
	}
	return nil
}

func (s *Service) verifyWorkspaceLibraryItem(ctx context.Context, workspaceID, itemID uuid.UUID) error {
	var cnt int64
	if err := s.db.WithContext(ctx).Model(&LibraryItem{}).
		Where("id = ? AND workspace_id = ?", itemID, workspaceID).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt == 0 {
		return fmt.Errorf("%w: library item %s not found in workspace", ErrInvalidInput, itemID)
	}
	return nil
}

func (s *Service) hydrateLibraryView(ctx context.Context, item LibraryItem) LibraryItemView {
	views := s.hydrateLibraryViews(ctx, item.WorkspaceID, []LibraryItem{item})
	return views[0]
}

func (s *Service) hydrateLibraryViews(ctx context.Context, workspaceID uuid.UUID, items []LibraryItem) []LibraryItemView {
	ids := make([]uuid.UUID, 0, len(items))
	for _, it := range items {
		if it.PrimaryAssetID != nil {
			ids = append(ids, *it.PrimaryAssetID)
		}
	}
	urls := map[string]string{}
	if len(ids) > 0 && s.assets != nil {
		if resolved, err := s.assets.ResolvePresignedURLs(ctx, workspaceID, ids); err == nil {
			urls = resolved
		}
	}
	out := make([]LibraryItemView, 0, len(items))
	for _, it := range items {
		v := LibraryItemView{LibraryItem: it}
		if it.PrimaryAssetID != nil {
			v.PrimaryAssetURL = urls[it.PrimaryAssetID.String()]
		}
		out = append(out, v)
	}
	return out
}

func latestDocRevsTx(tx *gorm.DB, projectID uuid.UUID) map[string]int {
	type row struct {
		DocKind string
		MaxRev  int
	}
	var rows []row
	_ = tx.Model(&ProjectDoc{}).
		Select("doc_kind, MAX(rev_no) AS max_rev").
		Where("project_id = ?", projectID).
		Group("doc_kind").
		Scan(&rows).Error
	out := map[string]int{}
	for _, r := range rows {
		out[r.DocKind] = r.MaxRev
	}
	return out
}

func (s *Service) loadShotLibrarySnapshotsTx(tx *gorm.DB, workspaceID uuid.UUID, shot ProjectShot) (map[string]any, map[string]any, []string) {
	var charSnap, voiceSnap map[string]any
	refIDs := make([]string, 0)

	if shot.CharacterItemID != nil {
		var item LibraryItem
		if err := tx.Where("id = ? AND workspace_id = ?", *shot.CharacterItemID, workspaceID).First(&item).Error; err == nil {
			charSnap = map[string]any{
				"id":      item.ID.String(),
				"name":    item.Name,
				"summary": item.Summary,
				"spec":    json.RawMessage(item.SpecJSON),
			}
			if item.PrimaryAssetID != nil {
				charSnap["primary_asset_id"] = item.PrimaryAssetID.String()
				refIDs = append(refIDs, item.PrimaryAssetID.String())
			}
		}
	}
	if shot.VoiceItemID != nil {
		var item LibraryItem
		if err := tx.Where("id = ? AND workspace_id = ?", *shot.VoiceItemID, workspaceID).First(&item).Error; err == nil {
			voiceSnap = map[string]any{
				"id":      item.ID.String(),
				"name":    item.Name,
				"summary": item.Summary,
				"spec":    json.RawMessage(item.SpecJSON),
			}
			if item.PrimaryAssetID != nil {
				voiceSnap["primary_asset_id"] = item.PrimaryAssetID.String()
				refIDs = append(refIDs, item.PrimaryAssetID.String())
			}
		}
	}
	return charSnap, voiceSnap, refIDs
}

func (s *Service) resolveJobPayloadURLs(ctx context.Context, workspaceID uuid.UUID, raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return out
	}

	// 1. Resolve workspace asset UUIDs (character/voice refs).
	if s.assets != nil {
		var assetIDs []uuid.UUID
		if rawIDs, ok := payload["asset_ids"].([]any); ok {
			for _, item := range rawIDs {
				if str, ok := item.(string); ok {
					if id, err := uuid.Parse(str); err == nil {
						assetIDs = append(assetIDs, id)
					}
				}
			}
		}
		if len(assetIDs) > 0 {
			if resolved, err := s.assets.ResolvePresignedURLsInternal(ctx, workspaceID, assetIDs); err == nil {
				for k, v := range resolved {
					out[k] = v
				}
			}
		}
	}

	// 2. Resolve per-clip storage_keys for timeline composition.
	if s.store != nil {
		if clips, ok := payload["clips"].([]any); ok {
			for _, item := range clips {
				if m, ok := item.(map[string]any); ok {
					if sk, ok := m["storage_key"].(string); ok && strings.TrimSpace(sk) != "" {
						if u, err := s.store.PresignGetInternal(ctx, sk, 30*time.Minute); err == nil {
							out[sk] = u
						}
					}
				}
			}
		}
	}
	return out
}

func (s *Service) computeRetryDelay(attempt int) time.Duration {
	if s.retryBackoffBase <= 0 {
		return 0
	}
	if attempt < 1 {
		attempt = 1
	}
	mult := math.Pow(float64(attempt), 4)
	base := time.Duration(mult) * s.retryBackoffBase
	if base > 30*time.Minute {
		base = 30 * time.Minute
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		frac := float64(binary.LittleEndian.Uint64(b[:])%2001)/10000.0 - 0.10
		return time.Duration(float64(base) * (1.0 + frac))
	}
	return base
}

func (s *Service) publish(ctx context.Context, ev realtime.Event) {
	if s.broker != nil {
		s.broker.Publish(ctx, ev)
	}
}

func (s *Service) wakeup(ctx context.Context, capability string) {
	if s.broker != nil && capability != "" {
		s.broker.PublishJobWakeup(ctx, "project:"+capability)
	}
}

func normalizeSource(src string) string {
	switch strings.ToLower(strings.TrimSpace(src)) {
	case "web", "bridge_mcp", "api", "system":
		return strings.ToLower(strings.TrimSpace(src))
	default:
		return "web"
	}
}
