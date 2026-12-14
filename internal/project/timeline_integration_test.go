package project_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/internal/storage"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func TestProjectTimeline_RejectsUnsafeKeysAndParamsBeforeWrite(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx := context.Background()
	var before int64
	if err := f.db.Model(&project.ProjectShot{}).Where("project_id = ?", f.projectID).Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"x/../../escape", `x\escape`, "has space", " trim ", strings.Repeat("x", 65)} {
		_, err := f.svc.CreateShot(ctx, project.CreateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID, ShotKey: key})
		if !errors.Is(err, project.ErrInvalidInput) {
			t.Fatalf("unsafe key %q accepted: %v", key, err)
		}
	}
	if _, err := f.svc.CreateShot(ctx, project.CreateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		ShotKey: "bad_params", Params: map[string]any{"start_ms": "100"}}); !errors.Is(err, project.ErrInvalidInput) {
		t.Fatalf("invalid create params accepted: %v", err)
	}
	if _, err := f.svc.UpdateShot(ctx, project.UpdateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		ShotID: f.shot, Params: map[string]any{"opacity": 2}}); !errors.Is(err, project.ErrInvalidInput) {
		t.Fatalf("invalid patch params accepted: %v", err)
	}
	var after int64
	if err := f.db.Model(&project.ProjectShot{}).Where("project_id = ?", f.projectID).Count(&after).Error; err != nil || after != before {
		t.Fatalf("rejected inputs wrote shots: before=%d after=%d err=%v", before, after, err)
	}
	created, err := f.svc.CreateShot(ctx, project.CreateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID})
	if err != nil || created.ShotKey == "" || strings.ContainsAny(created.ShotKey, `/\ .`) {
		t.Fatalf("generated key invalid: %+v %v", created, err)
	}
}

func TestProjectTimeline_UnsafePackSeedDoesNotCreateProject(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	registry, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := registry.Get("ad-short")
	if err != nil {
		t.Fatal(err)
	}
	spec.Slug = "unsafe-seed-test"
	spec.DefaultShots[0].ShotKey = "x/../../escape"
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "unsafe"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unsafe", "pack.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	registry, err = pack.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := project.NewService(project.Deps{DB: f.db, Packs: registry, NoSpend: true})
	var before int64
	if err := f.db.Model(&project.Project{}).Where("workspace_id = ?", f.workspace).Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateProject(context.Background(), project.CreateProjectInput{WorkspaceID: f.workspace, PackSlug: spec.Slug})
	if !errors.Is(err, project.ErrInvalidInput) {
		t.Fatalf("unsafe pack seed accepted: %v", err)
	}
	var after int64
	if err := f.db.Model(&project.Project{}).Where("workspace_id = ?", f.workspace).Count(&after).Error; err != nil || after != before {
		t.Fatalf("invalid seed left project behind: %d/%d %v", before, after, err)
	}
}

type timelineAudienceStore struct {
	storage.ObjectStore
	publicGets   atomic.Int32
	internalGets atomic.Int32
}

func (s *timelineAudienceStore) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	s.publicGets.Add(1)
	return "https://public.example.test/" + key, nil
}
func (s *timelineAudienceStore) PresignGetInternal(_ context.Context, key string, _ time.Duration) (string, error) {
	s.internalGets.Add(1)
	return "http://storage.internal.test/" + key, nil
}
func (s *timelineAudienceStore) PresignPut(_ context.Context, key string, _ time.Duration) (string, error) {
	return "http://storage.internal.test/" + key, nil
}

func TestProjectTimeline_AudioTakeAndWorkerURLsUseInternalAudience(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx := context.Background()
	registry, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	store := &timelineAudienceStore{}
	svc := project.NewService(project.Deps{DB: f.db, Packs: registry, NoSpend: true,
		Assets: asset.NewService(f.db, store), Store: store, ComposeCapability: f.capability + ".timeline"})
	// This fixture represents an already committed WAV asset; no decoder or large
	// media is needed to verify the Go/Python contract and signing audience.
	wav := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\xbb\x00\x00\x00\x77\x01\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	digest := sha256.Sum256(wav)
	ast := asset.SubjectAsset{ID: uuid.New(), WorkspaceID: f.workspace, Kind: "audio", Name: "voice.wav",
		SHA256:   hex.EncodeToString(digest[:]),
		MIMEType: "audio/wav", SizeBytes: int64(len(wav)), Status: asset.StatusReady, MetadataJSON: json.RawMessage(`{}`)}
	ast.StorageKey = asset.TenantBlobKey(f.workspace, ast.SHA256)
	if err := f.db.Create(&ast).Error; err != nil {
		t.Fatal(err)
	}
	voice, err := svc.CreateShot(ctx, project.CreateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		ShotKey: "voice_track", Track: project.TrackVoice, DurationMs: 1000, Params: map[string]any{"start_ms": 500, "volume": 0.5}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AttachShotTake(ctx, project.AttachTakeInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		ShotID: voice.ID, AssetID: ast.ID, IntakeMode: project.IntakeModeLocalUpload, SelectActive: true, DurationMs: 4000}); err != nil {
		t.Fatal(err)
	}
	job, err := svc.ComposeProject(ctx, f.workspace, f.projectID)
	if err != nil {
		t.Fatalf("compose with audio-only take: %v", err)
	}
	var payload struct {
		Clips    []map[string]any `json:"clips"`
		Duration int              `json:"timeline_duration_ms"`
	}
	if err := json.Unmarshal(job.PayloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, clip := range payload.Clips {
		if clip["shot_id"] == voice.ID.String() {
			found = true
			if clip["track"] != "voice" || clip["storage_key"] != ast.StorageKey || clip["start_ms"] != float64(500) || clip["duration_ms"] != float64(1000) || clip["source_duration_ms"] != float64(4000) || clip["volume"] != 0.5 {
				t.Fatalf("audio-only contract lost: %+v", clip)
			}
		}
	}
	if !found || payload.Duration <= 0 {
		t.Fatalf("audio track/timeline missing: %+v", payload)
	}
	env, err := svc.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{WorkerID: "timeline-worker", Capabilities: []string{job.Capability}})
	if err != nil || env == nil {
		t.Fatalf("claim compose: %+v %v", env, err)
	}
	if u, err := url.Parse(env.AssetURLs[ast.StorageKey]); err != nil || u.Host != "storage.internal.test" {
		t.Fatalf("worker got public input URL: %+v %v", env.AssetURLs, err)
	}
	detail, err := svc.GetProject(ctx, f.workspace, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, shot := range detail.Shots {
		if shot.ID == voice.ID && (shot.ActiveTake == nil || !strings.HasPrefix(shot.ActiveTake.MediaURL, "https://public.example.test/")) {
			t.Fatalf("browser got internal take URL: %+v", shot)
		}
	}
	// Character/voice reference IDs use the internal asset resolver as well.
	item, err := svc.CreateLibraryItem(ctx, project.CreateLibraryItemInput{WorkspaceID: f.workspace,
		Kind: project.LibraryKindVoice, Name: "voice ref", PrimaryAssetID: &ast.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateShot(ctx, project.UpdateShotInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		ShotID: f.shot, VoiceItemID: &item.ID}); err != nil {
		t.Fatal(err)
	}
	take, err := svc.DispatchShotTake(ctx, project.DispatchTakeInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
		ShotID: f.shot, Provider: "builtin_studio", Capability: f.capability})
	if err != nil {
		t.Fatal(err)
	}
	references, err := svc.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{WorkerID: "reference-worker", Capabilities: []string{take.Job.Capability}})
	if err != nil || references == nil {
		t.Fatalf("claim reference take: %+v %v", references, err)
	}
	if !strings.HasPrefix(references.AssetURLs[ast.ID.String()], "http://storage.internal.test/") || store.publicGets.Load() == 0 || store.internalGets.Load() < 2 {
		t.Fatalf("reference URL audience incorrect: %+v", references.AssetURLs)
	}
}

func TestProjectTimeline_DeleteShotRejectsForeignAndActiveJobs(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx := context.Background()
	queued := f.dispatch(t, ctx)
	if err := f.svc.DeleteShot(ctx, uuid.New(), f.projectID, f.shot); !errors.Is(err, project.ErrShotNotFound) {
		t.Fatalf("foreign workspace may delete/discover shot: %v", err)
	}
	if err := f.svc.DeleteShot(ctx, f.workspace, uuid.New(), f.shot); !errors.Is(err, project.ErrShotNotFound) {
		t.Fatalf("different project may delete/discover shot: %v", err)
	}
	if err := f.svc.DeleteShot(ctx, f.workspace, f.projectID, f.shot); !errors.Is(err, project.ErrInvalidState) {
		t.Fatalf("queued job was cascade-deleted: %v", err)
	}
	env := f.claim(t, ctx, f.capability, "delete-test-worker")
	if err := f.svc.DeleteShot(ctx, f.workspace, f.projectID, f.shot); !errors.Is(err, project.ErrInvalidState) {
		t.Fatalf("running job was cascade-deleted: %v", err)
	}
	if _, err := f.svc.FailProjectJob(ctx, env.JobID, workercontract.FailRequest{WorkerID: "delete-test-worker",
		LeaseToken: env.LeaseToken, Message: "terminal test failure", Retryable: false}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteShot(ctx, f.workspace, f.projectID, f.shot); err != nil {
		t.Fatalf("terminal shot cannot be deleted: %v", err)
	}
	for model, id := range map[any]uuid.UUID{&project.ProjectJob{}: queued.Job.ID, &project.ShotTake{}: queued.Take.ID, &project.ProjectShot{}: f.shot} {
		var count int64
		if err := f.db.Model(model).Where("id = ?", id).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("terminal child cascade incomplete: %T count=%d err=%v", model, count, err)
		}
	}
}
