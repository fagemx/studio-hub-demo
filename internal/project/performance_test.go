package project_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/project"
)

type projectQueryMeasureKey struct{}

type projectQueryCounts struct {
	total, assets, docs, docBodies, docBodyBytes atomic.Int64
}

func measureProjectQueries(t *testing.T, db *gorm.DB) *projectQueryCounts {
	t.Helper()
	counts := &projectQueryCounts{}
	if err := db.Callback().Query().After("gorm:query").Register("test:query-measure:"+uuid.NewString(), func(tx *gorm.DB) {
		if tx.Statement.Context.Value(projectQueryMeasureKey{}) != true {
			return
		}
		counts.total.Add(1)
		if tx.Statement.Table == "subject_assets" {
			counts.assets.Add(1)
		}
		if tx.Statement.Table == "project_docs" {
			counts.docs.Add(1)
			if rows, ok := tx.Statement.Dest.(*[]project.ProjectDoc); ok {
				counts.docBodies.Add(int64(len(*rows)))
				for _, row := range *rows {
					counts.docBodyBytes.Add(int64(len(row.ContentMD)))
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	return counts
}

func (q *projectQueryCounts) reset() {
	q.total.Store(0)
	q.assets.Store(0)
	q.docs.Store(0)
	q.docBodies.Store(0)
	q.docBodyBytes.Store(0)
}

func seedLibraryAssets(t *testing.T, db *gorm.DB, workspace uuid.UUID, count int, status string) []uuid.UUID {
	t.Helper()
	rows := make([]asset.SubjectAsset, count)
	ids := make([]uuid.UUID, count)
	for i := range rows {
		id := uuid.New()
		sum := strings.ReplaceAll(uuid.NewString(), "-", "") + strings.Repeat("0", 32)
		rows[i] = asset.SubjectAsset{ID: id, WorkspaceID: workspace, Kind: "product", Name: "small fixture",
			SHA256: sum, StorageKey: asset.TenantBlobKey(workspace, sum), MIMEType: "image/png", SizeBytes: 33,
			Status: status, MetadataJSON: json.RawMessage(`{}`)}
		ids[i] = id
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestLibraryReferencesUseOneBoundedReadyTenantQuery(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	// URL hydration is independent of validation and is disabled here so the
	// counter observes the complete reference-validation query budget.
	svc := project.NewService(project.Deps{DB: f.db})
	ids := seedLibraryAssets(t, f.db, f.workspace, project.MaxLibraryAssetIDs+1, asset.StatusReady)
	pending := seedLibraryAssets(t, f.db, f.workspace, 1, asset.StatusPending)[0]
	peer, err := auth.NewService(f.db).WithBcryptCost(bcrypt.MinCost).Register(context.Background(), auth.RegisterInput{
		Email: "library-peer-" + uuid.NewString() + "@example.test", Password: "library-test-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	foreign := seedLibraryAssets(t, f.db, peer.Workspace.ID, 1, asset.StatusReady)[0]
	counts := measureProjectQueries(t, f.db)
	ctx := context.WithValue(context.Background(), projectQueryMeasureKey{}, true)
	duplicates := append(append([]uuid.UUID(nil), ids[:project.MaxLibraryAssetIDs]...), ids[:project.MaxLibraryAssetIDs]...)
	item, err := svc.CreateLibraryItem(ctx, project.CreateLibraryItemInput{
		WorkspaceID: f.workspace, Kind: project.LibraryKindCharacter, Name: "batched", PrimaryAssetID: &ids[0], AssetIDs: duplicates,
	})
	if err != nil {
		t.Fatal(err)
	}
	if counts.assets.Load() != 1 {
		t.Fatalf("create reference queries=%d; want 1", counts.assets.Load())
	}
	var stored []uuid.UUID
	if err := json.Unmarshal(item.AssetIDsJSON, &stored); err != nil || len(stored) != project.MaxLibraryAssetIDs {
		t.Fatalf("stored references were not deduplicated: count=%d err=%v", len(stored), err)
	}
	counts.reset()
	updated, err := svc.UpdateLibraryItem(ctx, project.UpdateLibraryItemInput{
		WorkspaceID: f.workspace, ItemID: item.ID, PrimaryAssetID: &ids[project.MaxLibraryAssetIDs], AssetIDs: &duplicates,
	})
	if err != nil || updated.PrimaryAssetID == nil || *updated.PrimaryAssetID != ids[project.MaxLibraryAssetIDs] || counts.assets.Load() != 1 {
		t.Fatalf("update did not batch primary plus references: queries=%d err=%v", counts.assets.Load(), err)
	}
	// Rejections share the same initialized item/counter and run sequentially.
	// Neither oversized nor repeated raw input may amplify validation queries.
	tooManyRaw := make([]uuid.UUID, 1025)
	for i := range tooManyRaw {
		tooManyRaw[i] = ids[0]
	}
	for _, tc := range []struct {
		name    string
		primary *uuid.UUID
		ids     []uuid.UUID
		queries int64
	}{
		{"too_many_unique", nil, ids, 0},
		{"too_many_raw_duplicates", nil, tooManyRaw, 0},
		{"empty_uuid", nil, []uuid.UUID{uuid.Nil}, 0},
		{"foreign_primary", &foreign, []uuid.UUID{ids[0]}, 1},
		{"foreign_reference", &ids[0], []uuid.UUID{foreign}, 1},
		{"pending_primary", &pending, []uuid.UUID{ids[0]}, 1},
		{"pending_reference", &ids[0], []uuid.UUID{pending}, 1},
		{"missing", nil, []uuid.UUID{uuid.New()}, 1},
	} {
		counts.reset()
		_, err := svc.CreateLibraryItem(ctx, project.CreateLibraryItemInput{WorkspaceID: f.workspace,
			Kind: project.LibraryKindCharacter, Name: tc.name, PrimaryAssetID: tc.primary, AssetIDs: tc.ids})
		if !errors.Is(err, project.ErrInvalidInput) || counts.assets.Load() != tc.queries {
			t.Fatalf("%s create: err=%v validation queries=%d; want %d", tc.name, err, counts.assets.Load(), tc.queries)
		}
		counts.reset()
		_, err = svc.UpdateLibraryItem(ctx, project.UpdateLibraryItemInput{WorkspaceID: f.workspace,
			ItemID: item.ID, PrimaryAssetID: tc.primary, AssetIDs: &tc.ids})
		if !errors.Is(err, project.ErrInvalidInput) || counts.assets.Load() != tc.queries {
			t.Fatalf("%s update: err=%v validation queries=%d; want %d", tc.name, err, counts.assets.Load(), tc.queries)
		}
	}
	var after project.LibraryItem
	if err := f.db.First(&after, "id = ?", item.ID).Error; err != nil || after.PrimaryAssetID == nil || *after.PrimaryAssetID != ids[project.MaxLibraryAssetIDs] {
		t.Fatalf("rejected patch changed stored references: err=%v", err)
	}
}

func TestGetProjectLoadsLatestBodiesAndAggregatesRevisionCounts(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	counts := measureProjectQueries(t, f.db)
	ctx := context.WithValue(context.Background(), projectQueryMeasureKey{}, true)
	baseline, err := f.svc.GetProject(ctx, f.workspace, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	initialQueries := counts.total.Load()
	if counts.docs.Load() != 2 || len(baseline.Docs) != 2 {
		t.Fatal("expected one latest-body query plus one revision-count query")
	}
	var docs []project.ProjectDoc
	for rev := 2; rev <= 80; rev++ {
		docs = append(docs, project.ProjectDoc{ID: uuid.New(), ProjectID: f.projectID, WorkspaceID: f.workspace,
			DocKind: project.DocKindBrief, RevNo: rev, Title: "historical", ContentMD: strings.Repeat("OLD-BODY", 128),
			StructuredJSON: json.RawMessage(`{}`), UpdatedBySource: "system"})
	}
	docs = append(docs,
		project.ProjectDoc{ID: uuid.New(), ProjectID: f.projectID, WorkspaceID: f.workspace, DocKind: project.DocKindBrief,
			RevNo: 81, ContentMD: "LATEST-BRIEF", StructuredJSON: json.RawMessage(`{}`), UpdatedBySource: "system"},
		project.ProjectDoc{ID: uuid.New(), ProjectID: f.projectID, WorkspaceID: f.workspace, DocKind: project.DocKindScript,
			RevNo: 2, ContentMD: "LATEST-SCRIPT", StructuredJSON: json.RawMessage(`{}`), UpdatedBySource: "system"},
	)
	if err := f.db.Create(&docs).Error; err != nil {
		t.Fatal(err)
	}
	counts.reset()
	detail, err := f.svc.GetProject(ctx, f.workspace, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if counts.total.Load() != initialQueries || counts.docs.Load() != 2 || counts.docBodies.Load() != 2 || counts.docBodyBytes.Load() != int64(len("LATEST-BRIEF")+len("LATEST-SCRIPT")) {
		t.Fatalf("history inflated reads: total=%d baseline=%d docQueries=%d bodies=%d bytes=%d", counts.total.Load(), initialQueries, counts.docs.Load(), counts.docBodies.Load(), counts.docBodyBytes.Load())
	}
	if len(detail.Docs) != 2 || detail.DocRevisionCounts[project.DocKindBrief] != 81 || detail.DocRevisionCounts[project.DocKindScript] != 2 {
		t.Fatalf("wrong latest documents/revision counts: %+v", detail.DocRevisionCounts)
	}
	encoded, err := json.Marshal(detail)
	if err != nil || strings.Contains(string(encoded), "OLD-BODY") || !strings.Contains(string(encoded), `"doc_revision_counts"`) {
		t.Fatal("detail leaked historical bodies or omitted revision counts")
	}
	counts.reset()
	if _, err := f.svc.GetProject(ctx, uuid.New(), f.projectID); !errors.Is(err, project.ErrProjectNotFound) || counts.docs.Load() != 0 {
		t.Fatalf("foreign workspace reached project documents: docQueries=%d err=%v", counts.docs.Load(), err)
	}
}

func TestFirstUpstreamDocumentMarksExistingShotsStale(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx := context.Background()
	result, err := f.svc.PutDoc(ctx, project.PutDocInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		DocKind: project.DocKindResearch, ContentMD: "first research after shots exist", Source: "web"})
	if err != nil || result.Doc.RevNo != 1 || result.MarkedShotsStale != 4 {
		t.Fatalf("first upstream doc did not invalidate shots: rev=%d marked=%d err=%v", result.Doc.RevNo, result.MarkedShotsStale, err)
	}
	var stale int64
	if err := f.db.Model(&project.ProjectShot{}).Where("project_id = ? AND workspace_id = ? AND stale = true", f.projectID, f.workspace).Count(&stale).Error; err != nil || stale != 4 {
		t.Fatalf("persisted stale shots=%d err=%v", stale, err)
	}
}

func TestTakeCompletionDoesNotHideCreativeShotEdits(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	for _, field := range []string{"unchanged", "prompt", "narration", "duration", "provider", "capability", "params", "character", "voice", "title"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			capability := f.capability + "." + field
			shot, err := f.svc.CreateShot(ctx, project.CreateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
				Title: "original title", DurationMs: 3000, Capability: capability, Provider: "builtin_studio", Prompt: "original prompt", Narration: "original narration"})
			if err != nil {
				t.Fatal(err)
			}
			current := f
			current.shot, current.capability = shot.ID, capability
			take := current.dispatch(t, ctx)
			env := current.claim(t, ctx, capability, "creative-worker")
			patch := project.UpdateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: shot.ID}
			changed := "changed " + field
			switch field {
			case "prompt":
				patch.Prompt = &changed
			case "narration":
				patch.Narration = &changed
			case "duration":
				duration := 4500
				patch.DurationMs = &duration
			case "provider":
				provider := "mock"
				patch.Provider = &provider
			case "capability":
				other := capability + ".new"
				patch.Capability = &other
			case "params":
				patch.Params = map[string]any{"badge": "new badge"}
			case "character", "voice":
				kind := project.LibraryKindCharacter
				if field == "voice" {
					kind = project.LibraryKindVoice
				}
				item, err := f.svc.CreateLibraryItem(ctx, project.CreateLibraryItemInput{WorkspaceID: f.workspace, Kind: kind, Name: "new " + field})
				if err != nil {
					t.Fatal(err)
				}
				if field == "voice" {
					patch.VoiceItemID = &item.ID
				} else {
					patch.CharacterItemID = &item.ID
				}
			case "title":
				patch.Title = &changed
			}
			if field != "unchanged" {
				if _, err := f.svc.UpdateShot(ctx, patch); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.svc.CompleteProjectJob(ctx, env.JobID, projectCompletion(env, "creative-worker")); err != nil {
				t.Fatal(err)
			}
			var after project.ProjectShot
			if err := f.db.First(&after, "id = ?", shot.ID).Error; err != nil {
				t.Fatal(err)
			}
			if after.ActiveTakeID == nil || *after.ActiveTakeID != take.Take.ID || after.Stale != (field != "unchanged") {
				t.Fatalf("%s completion: active=%v stale=%v", field, after.ActiveTakeID, after.Stale)
			}
		})
	}
}
