package project_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

type projectHardeningFixture struct {
	svc                        *project.Service
	db                         *gorm.DB
	workspace, projectID, shot uuid.UUID
	capability                 string
}

func newProjectHardeningFixture(t *testing.T) projectHardeningFixture {
	t.Helper()
	_, assets, store, reg := setupProjectTest(t)
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
	}
	gdb, err := db.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open isolated hardening connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	packs, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	capability := "test.hardening." + uuid.NewString()
	svc := project.NewService(project.Deps{
		DB: gdb, Packs: packs, Assets: assets, Store: store, NoSpend: true,
		ComposeCapability: capability + ".compose", RetryBackoffBase: -1,
	})
	detail, err := svc.CreateProject(context.Background(), project.CreateProjectInput{
		WorkspaceID: reg.Workspace.ID, UserID: reg.User.ID, PackSlug: "ad-short", Title: "hardening test", Aspect: "9:16",
	})
	if err != nil || len(detail.Shots) == 0 {
		t.Fatalf("create hardening project: %v", err)
	}
	return projectHardeningFixture{svc: svc, db: gdb, workspace: reg.Workspace.ID,
		projectID: detail.Project.ID, shot: detail.Shots[0].ID, capability: capability}
}

func (f projectHardeningFixture) dispatch(t *testing.T, ctx context.Context) project.DispatchTakeResult {
	t.Helper()
	result, err := f.svc.DispatchShotTake(ctx, project.DispatchTakeInput{
		WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: f.shot,
		Provider: "builtin_studio", Capability: f.capability,
	})
	if err != nil {
		t.Fatalf("dispatch isolated take: %v", err)
	}
	return result
}

func (f projectHardeningFixture) claim(t *testing.T, ctx context.Context, capability, workerID string) *workercontract.ProjectJobEnvelope {
	t.Helper()
	env, err := f.svc.ClaimProjectJob(ctx, workercontract.ProjectClaimRequest{
		WorkerID: workerID, Capabilities: []string{capability}, LeaseSeconds: 90,
	})
	if err != nil || env == nil {
		t.Fatalf("claim isolated job: env=%+v err=%v", env, err)
	}
	return env
}

func projectCompletion(env *workercontract.ProjectJobEnvelope, workerID string) workercontract.ProjectCompleteRequest {
	return workercontract.ProjectCompleteRequest{WorkerID: workerID, LeaseToken: env.LeaseToken,
		MediaStorageKey: env.OutputTargets.MediaStorageKey, ManifestStorageKey: env.OutputTargets.ManifestStorageKey, DurationMs: 3000}
}

func waitProjectOperation(t *testing.T, ctx context.Context, done <-chan error, operation string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
	case <-ctx.Done():
		t.Fatalf("%s did not complete: %v", operation, ctx.Err())
	}
}

func waitProjectBarrier(t *testing.T, ctx context.Context, reached <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatalf("%s: %v", description, ctx.Err())
	}
}

func TestProjectHardening_ReclaimedLeaseFencesSameWorkerAndOutputs(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queued := f.dispatch(t, ctx)
	old := f.claim(t, ctx, f.capability, "same-worker")
	if err := f.db.Model(&project.ProjectJob{}).Where("id = ?", queued.Job.ID).
		Update("lease_expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	requeued, failed, err := f.svc.ReapExpiredProjectJobs(ctx, 1, f.capability)
	if err != nil || requeued != 1 || failed != 0 {
		t.Fatalf("reclaim: queued=%d failed=%d err=%v", requeued, failed, err)
	}
	current := f.claim(t, ctx, f.capability, "same-worker")
	if current.JobID != old.JobID || old.LeaseToken == "" || old.LeaseToken == current.LeaseToken ||
		old.OutputTargets.MediaStorageKey == current.OutputTargets.MediaStorageKey ||
		old.OutputTargets.ManifestStorageKey == current.OutputTargets.ManifestStorageKey {
		t.Fatalf("reclaimed lease/output target not isolated: old=%+v current=%+v", old, current)
	}
	_, heartbeatErr := f.svc.HeartbeatProjectJob(ctx, old.JobID, workercontract.HeartbeatRequest{
		WorkerID: "same-worker", LeaseToken: old.LeaseToken, ExtendSeconds: 90,
	})
	_, completeErr := f.svc.CompleteProjectJob(ctx, old.JobID, projectCompletion(old, "same-worker"))
	_, failErr := f.svc.FailProjectJob(ctx, old.JobID, workercontract.FailRequest{
		WorkerID: "same-worker", LeaseToken: old.LeaseToken, Message: "late failure", Retryable: false,
	})
	for name, err := range map[string]error{"heartbeat": heartbeatErr, "complete": completeErr, "fail": failErr} {
		if !errors.Is(err, project.ErrLeaseMismatch) {
			t.Fatalf("old %s accepted: %v", name, err)
		}
	}
	if _, err := f.svc.CompleteProjectJob(ctx, current.JobID, projectCompletion(current, "same-worker")); err != nil {
		t.Fatal(err)
	}
	// An idempotent success belongs only to the winning lease.
	if _, err := f.svc.CompleteProjectJob(ctx, old.JobID, projectCompletion(old, "same-worker")); !errors.Is(err, project.ErrLeaseMismatch) {
		t.Fatalf("old lease replay accepted after success: %v", err)
	}
	var take project.ShotTake
	if err := f.db.Where("id = ?", queued.Take.ID).First(&take).Error; err != nil || take.StorageKey != current.OutputTargets.MediaStorageKey {
		t.Fatalf("old callback polluted selected output: %+v %v", take, err)
	}
}

func TestProjectHardening_ExpiredCallbacksRejectedBeforeReaper(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx := context.Background()
	f.dispatch(t, ctx)
	env := f.claim(t, ctx, f.capability, "expired-worker")
	if err := f.db.Model(&project.ProjectJob{}).Where("id = ?", env.JobID).
		Update("lease_expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	_, hb := f.svc.HeartbeatProjectJob(ctx, env.JobID, workercontract.HeartbeatRequest{WorkerID: "expired-worker", LeaseToken: env.LeaseToken})
	_, complete := f.svc.CompleteProjectJob(ctx, env.JobID, projectCompletion(env, "expired-worker"))
	_, fail := f.svc.FailProjectJob(ctx, env.JobID, workercontract.FailRequest{WorkerID: "expired-worker", LeaseToken: env.LeaseToken})
	for name, err := range map[string]error{"heartbeat": hb, "complete": complete, "fail": fail} {
		if !errors.Is(err, project.ErrLeaseMismatch) {
			t.Fatalf("expired %s accepted: %v", name, err)
		}
	}
}

func TestProjectHardening_ReaperSkipsLockedRenewal(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	f.dispatch(t, ctx)
	env := f.claim(t, ctx, f.capability, "renewing-worker")
	if err := f.db.Model(&project.ProjectJob{}).Where("id = ?", env.JobID).
		Update("lease_expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	tx := f.db.WithContext(ctx).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer func() { _ = tx.Rollback().Error }()
	var locked project.ProjectJob
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", env.JobID).First(&locked).Error; err != nil {
		t.Fatal(err)
	}
	renewedUntil := time.Now().Add(time.Minute)
	if err := tx.Model(&locked).Update("lease_expires_at", renewedUntil).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		requeued, failed, err := f.svc.ReapExpiredProjectJobs(ctx, 1, f.capability)
		if err == nil && (requeued != 0 || failed != 0) {
			err = fmt.Errorf("reaped locked renewal: %d/%d", requeued, failed)
		}
		done <- err
	}()
	// The reaper must finish while the renewal still holds the row lock.
	waitProjectOperation(t, ctx, done, "SKIP LOCKED reaper")
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if requeued, failed, err := f.svc.ReapExpiredProjectJobs(ctx, 1, f.capability); err != nil || requeued != 0 || failed != 0 {
		t.Fatalf("committed renewal was reaped: %d/%d %v", requeued, failed, err)
	}
	var after project.ProjectJob
	if err := f.db.Where("id = ?", env.JobID).First(&after).Error; err != nil || after.Status != project.JobStatusRunning || after.LeaseToken != env.LeaseToken || after.LeaseExpiresAt == nil || !after.LeaseExpiresAt.After(time.Now()) {
		t.Fatalf("renewal state changed: %+v %v", after, err)
	}
}

type projectPhaseKey struct{}

func TestProjectHardening_PutDocAndDispatchDoNotInvertLocks(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shotLocked, docAttempt, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseDispatch := sync.OnceFunc(func() { close(release) })
	defer releaseDispatch()
	var dispatchPause, docSignal sync.Once
	if err := f.db.Callback().Query().Before("gorm:query").Register("test:doc-shot-attempt", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(projectPhaseKey{}) == "doc" && tx.Statement.Table == "project_shots" {
			docSignal.Do(func() { close(docAttempt) })
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Callback().Query().After("gorm:query").Register("test:dispatch-shot-locked", func(tx *gorm.DB) {
		phase := tx.Statement.Context.Value(projectPhaseKey{})
		if phase == "dispatch" && tx.Statement.Table == "project_shots" {
			dispatchPause.Do(func() {
				close(shotLocked)
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
		}
		// If project-first locking regresses, arrange the old deadlock precisely:
		// dispatch owns the shot and the document writer now owns the project.
		if phase == "doc" && tx.Statement.Table == "projects" {
			docSignal.Do(func() { close(docAttempt) })
		}
	}); err != nil {
		t.Fatal(err)
	}
	dispatchDone, docDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.svc.DispatchShotTake(context.WithValue(ctx, projectPhaseKey{}, "dispatch"), project.DispatchTakeInput{
			WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: f.shot, Provider: "builtin_studio", Capability: f.capability,
		})
		dispatchDone <- err
	}()
	waitProjectBarrier(t, ctx, shotLocked, "dispatch shot lock")
	go func() {
		_, err := f.svc.PutDoc(context.WithValue(ctx, projectPhaseKey{}, "doc"), project.PutDocInput{
			WorkspaceID: f.workspace, ProjectID: f.projectID, DocKind: project.DocKindBrief, ContentMD: "edited concurrently", Source: "web",
		})
		docDone <- err
	}()
	waitProjectBarrier(t, ctx, docAttempt, "document writer lock attempt")
	releaseDispatch()
	waitProjectOperation(t, ctx, dispatchDone, "dispatch beside document edit")
	waitProjectOperation(t, ctx, docDone, "document edit beside dispatch")
}

func TestProjectHardening_LateTakePreservesSelectionAndUpstreamStale(t *testing.T) {
	t.Parallel()
	for _, selectNewer := range []bool{false, true} {
		t.Run(fmt.Sprintf("selected_newer_%v", selectNewer), func(t *testing.T) {
			t.Parallel()
			f := newProjectHardeningFixture(t)
			ctx := context.Background()
			first := f.dispatch(t, ctx)
			old := f.claim(t, ctx, f.capability, "slow-worker")
			expectedTake := first.Take.ID
			if selectNewer {
				second := f.dispatch(t, ctx)
				newer := f.claim(t, ctx, f.capability, "fast-worker")
				if _, err := f.svc.CompleteProjectJob(ctx, newer.JobID, projectCompletion(newer, "fast-worker")); err != nil {
					t.Fatal(err)
				}
				if _, err := f.svc.SelectActiveTake(ctx, f.workspace, f.projectID, f.shot, second.Take.ID); err != nil {
					t.Fatal(err)
				}
				expectedTake = second.Take.ID
			}
			if _, err := f.svc.PutDoc(ctx, project.PutDocInput{WorkspaceID: f.workspace, ProjectID: f.projectID,
				DocKind: project.DocKindBrief, ContentMD: "new upstream revision", Source: "web"}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.CompleteProjectJob(ctx, old.JobID, projectCompletion(old, "slow-worker")); err != nil {
				t.Fatal(err)
			}
			var after project.ProjectShot
			if err := f.db.Where("id = ?", f.shot).First(&after).Error; err != nil || after.ActiveTakeID == nil || *after.ActiveTakeID != expectedTake || !after.Stale {
				t.Fatalf("late completion changed selection or hid upstream edit: %+v %v", after, err)
			}
		})
	}
}

func TestProjectHardening_ProjectPatchCannotRollBackCompletedMaster(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	compose, err := f.svc.ComposeProject(ctx, f.workspace, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	env := f.claim(t, ctx, compose.Capability, "compose-worker")
	read, release := make(chan struct{}), make(chan struct{})
	releasePatch := sync.OnceFunc(func() { close(release) })
	defer releasePatch()
	var pause sync.Once
	if err := f.db.Callback().Query().After("gorm:query").Register("test:project-patch-read", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(projectPhaseKey{}) == "patch" && tx.Statement.Table == "projects" {
			pause.Do(func() {
				close(read)
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	newTitle := "title updated during compose"
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.UpdateProject(context.WithValue(ctx, projectPhaseKey{}, "patch"), project.UpdateProjectInput{
			WorkspaceID: f.workspace, ProjectID: f.projectID, Title: &newTitle,
		})
		done <- err
	}()
	waitProjectBarrier(t, ctx, read, "project patch read")
	if _, err := f.svc.CompleteProjectJob(ctx, env.JobID, projectCompletion(env, "compose-worker")); err != nil {
		t.Fatal(err)
	}
	releasePatch()
	waitProjectOperation(t, ctx, done, "project patch after compose completion")
	var after project.Project
	if err := f.db.Where("id = ?", f.projectID).First(&after).Error; err != nil || after.Title != newTitle || after.ActiveMasterStorageKey != env.OutputTargets.MediaStorageKey || after.ActiveMasterManifestKey != env.OutputTargets.ManifestStorageKey || after.ActiveMasterRev != 1 || after.LastComposeStatus != project.ComposeStatusReady {
		t.Fatalf("PATCH rolled back master state: %+v %v", after, err)
	}
}

func TestProjectHardening_ShotPatchCannotRollBackCompletedTake(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queued := f.dispatch(t, ctx)
	env := f.claim(t, ctx, f.capability, "take-worker")
	read, completeAttempt, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releasePatch := sync.OnceFunc(func() { close(release) })
	defer releasePatch()
	var pause, completeSignal sync.Once
	var readLocked bool
	if err := f.db.Callback().Query().After("gorm:query").Register("test:shot-patch-read", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(projectPhaseKey{}) == "patch" && tx.Statement.Table == "project_shots" {
			pause.Do(func() {
				_, readLocked = tx.Statement.Clauses["FOR"]
				close(read)
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Callback().Query().Before("gorm:query").Register("test:take-complete-attempt", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(projectPhaseKey{}) == "complete" && tx.Statement.Table == "project_shots" {
			completeSignal.Do(func() { close(completeAttempt) })
		}
	}); err != nil {
		t.Fatal(err)
	}
	newTitle := "shot title updated during render"
	patchDone, completeDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.svc.UpdateShot(context.WithValue(ctx, projectPhaseKey{}, "patch"), project.UpdateShotInput{
			WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: f.shot, Title: &newTitle,
		})
		patchDone <- err
	}()
	waitProjectBarrier(t, ctx, read, "shot patch read")
	go func() {
		_, err := f.svc.CompleteProjectJob(context.WithValue(ctx, projectPhaseKey{}, "complete"), env.JobID,
			projectCompletion(env, "take-worker"))
		completeDone <- err
	}()
	waitProjectBarrier(t, ctx, completeAttempt, "take completion shot lock attempt")
	if !readLocked {
		// An unlocked implementation may still be correct with column updates; let
		// completion finish first to expose whole-row stale writes deterministically.
		waitProjectOperation(t, ctx, completeDone, "take completion before unlocked PATCH")
	}
	releasePatch()
	waitProjectOperation(t, ctx, patchDone, "shot PATCH")
	if readLocked {
		waitProjectOperation(t, ctx, completeDone, "take completion after locked PATCH")
	}
	var after project.ProjectShot
	if err := f.db.Where("id = ?", f.shot).First(&after).Error; err != nil || after.Title != newTitle || after.ActiveTakeID == nil || *after.ActiveTakeID != queued.Take.ID {
		t.Fatalf("PATCH rolled back completed active take: %+v %v", after, err)
	}
}
