package project_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func TestPaidDispatchFailsClosedWithoutCreatingRows(t *testing.T) {
	t.Parallel()
	sim, _, _, reg := setupProjectTest(t)
	ctx := context.Background()
	detail, err := sim.CreateProject(ctx, project.CreateProjectInput{WorkspaceID: reg.Workspace.ID, UserID: reg.User.ID, PackSlug: "ad-short", Title: "billing disabled"})
	if err != nil {
		t.Fatal(err)
	}
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
	}
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	packs, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	live := project.NewService(project.Deps{DB: gdb, Packs: packs, NoSpend: false})
	input := project.DispatchTakeInput{WorkspaceID: reg.Workspace.ID, ProjectID: detail.Project.ID, ShotID: detail.Shots[0].ID, Provider: " RunningHub "}
	if _, err := live.DispatchShotTake(ctx, input); !errors.Is(err, project.ErrSpendWebOnly) {
		t.Fatalf("non-web must be denied first: %v", err)
	}
	input.SpendAllowed = true
	if _, err := live.DispatchShotTake(ctx, input); !errors.Is(err, project.ErrPaidProviderUnavailable) {
		t.Fatalf("web paid dispatch must fail closed: %v", err)
	}
	for _, model := range []any{&project.ShotTake{}, &project.ProjectJob{}} {
		var count int64
		if err := gdb.Model(model).Where("project_id = ?", detail.Project.ID).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("rejected dispatch wrote rows: count=%d err=%v", count, err)
		}
	}
	for _, provider := range []string{"builtin_studio", "local_tts", "local_worker", "mock", "jimeng_pack", "manual_upload", " MOCK ", "LoCaL_TtS"} {
		input.Provider = provider
		input.SpendAllowed = false
		input.Capability = "test.cloud-capability." + uuid.NewString()
		result, err := live.DispatchShotTake(ctx, input)
		if err != nil || !result.Job.NoSpend || result.Job.Capability != input.Capability {
			t.Fatalf("free %s must remain no-spend with a caller-selected capability: %+v %v", provider, result, err)
		}
	}
	freeJob, err := live.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{WorkerID: "free-job-security-test", Capabilities: []string{input.Capability}})
	if err != nil || freeJob == nil || !freeJob.NoSpend {
		t.Fatalf("worker envelope must preserve the free job spend boundary: %+v %v", freeJob, err)
	}
	input.Provider = "runninghub"
	input.SpendAllowed = true
	result, err := sim.DispatchShotTake(ctx, input)
	if err != nil || !result.Job.NoSpend || result.Job.Capability != workercontract.CapabilityStudioCard {
		t.Fatalf("no-spend simulation broken: %+v %v", result, err)
	}
}

func TestProjectCompletionRejectsForeignAndTraversalOutputKeys(t *testing.T) {
	t.Parallel()
	svc, _, _, reg := setupProjectTest(t)
	ctx := context.Background()
	detail, err := svc.CreateProject(ctx, project.CreateProjectInput{WorkspaceID: reg.Workspace.ID, UserID: reg.User.ID, PackSlug: "ad-short", Title: "output bounds"})
	if err != nil {
		t.Fatal(err)
	}
	capability := "test." + uuid.NewString()
	if _, err := svc.DispatchShotTake(ctx, project.DispatchTakeInput{WorkspaceID: reg.Workspace.ID, ProjectID: detail.Project.ID, ShotID: detail.Shots[0].ID, Capability: capability}); err != nil {
		t.Fatal(err)
	}
	env, err := svc.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{WorkerID: "bounds", Capabilities: []string{capability}})
	if err != nil || env == nil {
		t.Fatalf("claim: %v", err)
	}
	for _, key := range []string{"workspaces/" + uuid.NewString() + "/secret.mp4", env.OutputTargets.MediaStorageKey + "/../secret", env.OutputTargets.MediaStorageKey + "\\secret"} {
		if _, err := svc.CompleteProjectJob(ctx, env.JobID, workercontract.ProjectCompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, LeaseToken: env.LeaseToken, WorkerID: "bounds", MediaStorageKey: key}); !errors.Is(err, project.ErrInvalidInput) {
			t.Fatalf("accepted invalid key %q: %v", key, err)
		}
	}
	if _, err := svc.CompleteProjectJob(ctx, env.JobID, workercontract.ProjectCompleteRequest{LeaseToken: env.LeaseToken, WorkerID: "bounds", MediaStorageKey: env.OutputTargets.MediaStorageKey, ManifestStorageKey: "workspaces/foreign/manifest.json"}); !errors.Is(err, project.ErrInvalidInput) {
		t.Fatalf("accepted foreign manifest: %v", err)
	}
	if _, err := svc.CompleteProjectJob(ctx, env.JobID, workercontract.ProjectCompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, LeaseToken: env.LeaseToken, WorkerID: "bounds", MediaStorageKey: env.OutputTargets.MediaStorageKey}); err != nil {
		t.Fatal(err)
	}
}
