package project_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/storage"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func setupProjectTest(t *testing.T) (*project.Service, *asset.Service, storage.ObjectStore, auth.RegisterResult) {
	t.Helper()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
	}
	ctx := context.Background()
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	s3Endpoint := os.Getenv("STUDIO_S3_ENDPOINT")
	if s3Endpoint == "" {
		s3Endpoint = "http://127.0.0.1:19000"
	}
	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:  s3Endpoint,
		AccessKey: "studio_minio_admin",
		SecretKey: "studio_minio_secret_123456",
		Bucket:    "studio-hub-dev",
		UseSSL:    false,
	})
	if err != nil {
		t.Fatalf("init s3: %v", err)
	}
	_ = store.EnsureBucket(ctx)

	packsReg, err := pack.Load("")
	if err != nil {
		t.Fatalf("load packs: %v", err)
	}

	authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
	reg, err := authSvc.Register(ctx, auth.RegisterInput{
		Email:         "proj-" + uuid.NewString()[:8] + "@example.com",
		Password:      "TestPass123!",
		DisplayName:   "Director",
		WorkspaceName: "Director Studio",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	assetSvc := asset.NewService(gdb, store)
	projSvc := project.NewService(project.Deps{
		ComposeCapability: "test.compose." + uuid.NewString(),
		DB:                gdb,
		Packs:             packsReg,
		Assets:            assetSvc,
		Store:             store,
		Broker:            realtime.NewBroker(nil),
		NoSpend:           true,
		RetryBackoffBase:  -1,
	})
	return projSvc, assetSvc, store, reg
}

func TestProjectOS_FullLifecycle_Provenance_SpendGate_AndCompose(t *testing.T) {
	t.Parallel()
	svc, assetSvc, store, reg := setupProjectTest(t)
	ctx := context.Background()
	wsID := reg.Workspace.ID

	// 1. Seed a READY asset in workspace for Character ref & External Take attachment.
	mp4Bytes := []byte{
		0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm',
		0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'm', 'p', '4', '1',
		0x00, 0x00, 0x00, 0x08, 'm', 'd', 'a', 't',
	}
	sum := sha256.Sum256(mp4Bytes)
	initRes, err := assetSvc.InitUpload(ctx, asset.InitUploadInput{
		WorkspaceID: wsID,
		Kind:        "video",
		Name:        "jimeng_shot1.mp4",
		SHA256:      hex.EncodeToString(sum[:]),
		SizeBytes:   int64(len(mp4Bytes)),
	})
	if err != nil {
		t.Fatalf("init asset: %v", err)
	}
	if !initRes.Deduplicated {
		if err := store.PutBytes(ctx, initRes.Asset.StagingStorageKey, "video/mp4", mp4Bytes); err != nil {
			t.Fatalf("put asset bytes: %v", err)
		}
		if _, err := assetSvc.CommitUpload(ctx, wsID, initRes.Asset.ID); err != nil {
			t.Fatalf("commit asset: %v", err)
		}
	}

	// 2. Create Workspace Library items (Character + Voice).
	charItem, err := svc.CreateLibraryItem(ctx, project.CreateLibraryItemInput{
		WorkspaceID: wsID,
		Kind:        project.LibraryKindCharacter,
		Name:        "林清晏",
		Summary:     "冷靜反擊型女主",
		Tags:        []string{"短劇", "古風"},
		Spec:        map[string]any{"appearance_prompt": "墨綠色宋制披帛，清冷眼神，高馬尾"},
	})
	if err != nil {
		t.Fatalf("create character: %v", err)
	}
	voiceItem, err := svc.CreateLibraryItem(ctx, project.CreateLibraryItemInput{
		WorkspaceID: wsID,
		Kind:        project.LibraryKindVoice,
		Name:        "本機克隆女聲 A",
		Summary:     "低語速克制聲線",
		Spec:        map[string]any{"provider": "local_tts", "speed": 0.95},
	})
	if err != nil {
		t.Fatalf("create voice: %v", err)
	}

	// 3. Create Project from ad-short pack (verifies starter docs & 4 shots seeded).
	detail, err := svc.CreateProject(ctx, project.CreateProjectInput{
		WorkspaceID: wsID,
		UserID:      reg.User.ID,
		PackSlug:    "ad-short",
		Title:       "獨立工作台首支四格廣告",
		Aspect:      "9:16",
		Source:      "bridge_mcp",
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if len(detail.Shots) != 4 {
		t.Fatalf("expected 4 starter shots for ad-short, got %d", len(detail.Shots))
	}
	if len(detail.Docs) < 2 {
		t.Fatalf("expected >=2 starter docs, got %d", len(detail.Docs))
	}

	shot0 := detail.Shots[0]
	// Bind Character & Voice to Shot 1.
	_, err = svc.UpdateShot(ctx, project.UpdateShotInput{
		WorkspaceID:     wsID,
		ProjectID:       detail.Project.ID,
		ShotID:          shot0.ID,
		CharacterItemID: &charItem.ID,
		VoiceItemID:     &voiceItem.ID,
	})
	if err != nil {
		t.Fatalf("bind character/voice: %v", err)
	}

	// 4. Editing upstream brief creates rev 2 and marks shots stale without destroying takes.
	putRes, err := svc.PutDoc(ctx, project.PutDocInput{
		WorkspaceID: wsID,
		ProjectID:   detail.Project.ID,
		DocKind:     project.DocKindBrief,
		Title:       "四格企劃 v2",
		ContentMD:   "# 更新後賣點\n強調單鏡換供應商",
		Source:      "bridge_mcp",
	})
	if err != nil {
		t.Fatalf("put doc: %v", err)
	}
	if putRes.Doc.RevNo != 2 || putRes.MarkedShotsStale != 4 {
		t.Fatalf("expected rev=2 & stale=4, got rev=%d stale=%d", putRes.Doc.RevNo, putRes.MarkedShotsStale)
	}

	// 5. Spend-gate check: bridge_mcp (SpendAllowed=false) CANNOT dispatch paid provider runninghub.
	_, err = svc.DispatchShotTake(ctx, project.DispatchTakeInput{
		WorkspaceID:  wsID,
		ProjectID:    detail.Project.ID,
		ShotID:       shot0.ID,
		Provider:     "runninghub",
		SpendAllowed: false,
	})
	if !errors.Is(err, project.ErrSpendWebOnly) {
		t.Fatalf("expected ErrSpendWebOnly for bridge_mcp paid dispatch, got %v", err)
	}

	// 6. Dispatch 0-credit built-in Take v1 with unique test capability so parallel workers don't collide.
	uniqueCap := "test.cap." + uuid.NewString()[:8]
	dispatched, err := svc.DispatchShotTake(ctx, project.DispatchTakeInput{
		WorkspaceID:  wsID,
		ProjectID:    detail.Project.ID,
		ShotID:       shot0.ID,
		Provider:     "builtin_studio",
		Capability:   uniqueCap,
		SpendAllowed: false,
	})
	if err != nil {
		t.Fatalf("dispatch free take: %v", err)
	}
	if dispatched.Take.TakeNo != 1 {
		t.Fatalf("expected take_no=1, got %d", dispatched.Take.TakeNo)
	}
	var recipe map[string]any
	if err := json.Unmarshal(dispatched.Take.SourceRecipeJSON, &recipe); err != nil {
		t.Fatalf("parse source_recipe: %v", err)
	}
	if recipe["provider"] != "builtin_studio" || recipe["character"] == nil {
		t.Fatalf("expected provenance with character snapshot, got %+v", recipe)
	}

	// 7. Worker claims, heartbeats, and completes Take v1.
	env, err := svc.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{
		WorkerID:     "w-test-1",
		Capabilities: []string{uniqueCap},
		LeaseSeconds: 60,
	})
	if err != nil || env == nil || env.JobID != dispatched.Job.ID {
		t.Fatalf("claim shot job failed: env=%+v err=%v", env, err)
	}
	if _, err := svc.HeartbeatProjectJob(ctx, env.JobID, workercontract.HeartbeatRequest{LeaseToken: env.LeaseToken,
		WorkerID:        "w-test-1",
		ProgressPct:     60,
		ProgressMessage: "rendering card",
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if _, err := svc.CompleteProjectJob(ctx, env.JobID, workercontract.ProjectCompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, LeaseToken: env.LeaseToken,
		WorkerID:        "w-test-1",
		MediaStorageKey: env.OutputTargets.MediaStorageKey,
		DurationMs:      3000,
	}); err != nil {
		t.Fatalf("complete shot job: %v", err)
	}

	// 8. Export Handoff Pack (for Jimeng Web UI) & Attach returned asset as Take v2, then switch back to Take v1 (0 credits).
	hp, err := svc.ExportHandoffPack(ctx, wsID, detail.Project.ID, shot0.ID, "jimeng_pack")
	if err != nil {
		t.Fatalf("handoff pack: %v", err)
	}
	if hp.Character == nil || hp.Voice == nil || hp.DocRevisions["brief"] != 2 {
		t.Fatalf("unexpected handoff pack: %+v", hp)
	}

	take2, err := svc.AttachShotTake(ctx, project.AttachTakeInput{
		WorkspaceID:  wsID,
		ProjectID:    detail.Project.ID,
		ShotID:       shot0.ID,
		AssetID:      initRes.Asset.ID,
		IntakeMode:   project.IntakeModePackImport,
		Provider:     "jimeng_pack",
		Note:         "即夢 3.0 產出版本",
		SelectActive: true,
	})
	if err != nil {
		t.Fatalf("attach take2: %v", err)
	}
	if take2.TakeNo != 2 {
		t.Fatalf("expected take_no=2, got %d", take2.TakeNo)
	}

	switched, err := svc.SelectActiveTake(ctx, wsID, detail.Project.ID, shot0.ID, dispatched.Take.ID)
	if err != nil {
		t.Fatalf("switch back to take1: %v", err)
	}
	if switched.ActiveTakeID == nil || *switched.ActiveTakeID != dispatched.Take.ID {
		t.Fatalf("expected active take switched back to take1")
	}

	// 9. Queue 0-credit Timeline Compose & complete via worker.
	compJob, err := svc.ComposeProject(ctx, wsID, detail.Project.ID)
	if err != nil {
		t.Fatalf("compose project: %v", err)
	}
	if compJob.JobKind != workercontract.ProjectJobKindProjectCompose {
		t.Fatalf("unexpected job kind: %s", compJob.JobKind)
	}

	// This service has a unique compose capability; never claim another test's jobs.
	claimedComp, err := svc.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{WorkerID: "w-compose-test", Capabilities: []string{compJob.Capability}})
	if err != nil || claimedComp == nil || claimedComp.JobID != compJob.ID {
		t.Fatalf("isolated compose claim: %v %+v", err, claimedComp)
	}

	if _, err := svc.CompleteProjectJob(ctx, claimedComp.JobID, workercontract.ProjectCompleteRequest{LeaseToken: claimedComp.LeaseToken,
		WorkerID:           "w-compose-test",
		MediaStorageKey:    claimedComp.OutputTargets.MediaStorageKey,
		ManifestStorageKey: claimedComp.OutputTargets.ManifestStorageKey,
		DurationMs:         12000,
	}); err != nil {
		t.Fatalf("complete compose: %v", err)
	}

	after, err := svc.GetProject(ctx, wsID, detail.Project.ID)
	if err != nil {
		t.Fatalf("get project after compose: %v", err)
	}
	if after.Project.LastComposeStatus != project.ComposeStatusReady || after.Project.ActiveMasterRev != 1 {
		t.Fatalf("expected READY master rev 1, got status=%s rev=%d", after.Project.LastComposeStatus, after.Project.ActiveMasterRev)
	}
	if after.MasterURL == "" {
		t.Fatalf("expected presigned MasterURL")
	}
}
