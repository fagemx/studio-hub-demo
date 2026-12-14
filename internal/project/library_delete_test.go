package project_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/studio-hub/studio-hub/internal/project"
)

type libraryDeleteContextKey struct{}

func newDeleteLibraryItem(t *testing.T, f projectHardeningFixture) uuid.UUID {
	t.Helper()
	item, err := f.svc.CreateLibraryItem(context.Background(), project.CreateLibraryItemInput{
		WorkspaceID: f.workspace, Kind: project.LibraryKindCharacter, Name: "delete reference fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	return item.ID
}

func assertLibraryDetached(t *testing.T, f projectHardeningFixture, itemID, shotID uuid.UUID) project.ProjectShot {
	t.Helper()
	var shot project.ProjectShot
	if err := f.db.First(&shot, "id = ?", shotID).Error; err != nil {
		t.Fatal(err)
	}
	if shot.CharacterItemID != nil && *shot.CharacterItemID == itemID || shot.VoiceItemID != nil && *shot.VoiceItemID == itemID {
		t.Fatalf("deleted item is still referenced: %+v", shot)
	}
	var count int64
	if err := f.db.Model(&project.LibraryItem{}).Where("id = ?", itemID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("item was not deleted: count=%d err=%v", count, err)
	}
	return shot
}

func TestDeleteLibraryItemDetachesBothReferencesAndPreservesTake(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	itemID := newDeleteLibraryItem(t, f)
	otherID := newDeleteLibraryItem(t, f)
	take := f.dispatch(t, context.Background()).Take
	if err := f.db.Model(&project.ProjectShot{}).Where("id = ?", f.shot).Updates(map[string]any{
		"character_item_id": itemID, "voice_item_id": itemID, "active_take_id": take.ID,
		"prompt": "preserved prompt", "stale": false,
	}).Error; err != nil {
		t.Fatal(err)
	}
	var second project.ProjectShot
	if err := f.db.Where("project_id = ? AND id <> ?", f.projectID, f.shot).First(&second).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&second).Updates(map[string]any{"character_item_id": itemID, "voice_item_id": otherID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteLibraryItem(context.Background(), f.workspace, itemID); err != nil {
		t.Fatal(err)
	}
	shot := assertLibraryDetached(t, f, itemID, f.shot)
	if shot.ActiveTakeID == nil || *shot.ActiveTakeID != take.ID || !shot.Stale || shot.Prompt != "preserved prompt" {
		t.Fatalf("detach changed the selected take or lost stale: %+v", shot)
	}
	shot = assertLibraryDetached(t, f, itemID, second.ID)
	if shot.VoiceItemID == nil || *shot.VoiceItemID != otherID || shot.Stale {
		t.Fatalf("detach changed an unrelated reference: %+v", shot)
	}
}

func TestDeleteLibraryItemAndSecondReferenceUpdateDoNotDeadlock(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	itemID := newDeleteLibraryItem(t, f)
	if _, err := f.svc.UpdateShot(context.Background(), project.UpdateShotInput{
		WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: f.shot, CharacterItemID: &itemID,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	locked, resume := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	tag := "library-delete-" + uuid.NewString()
	if err := f.db.Callback().Query().After("gorm:query").Register("test:library-shot-lock:"+tag, func(tx *gorm.DB) {
		if tx.Statement.Context.Value(libraryDeleteContextKey{}) != "update" || tx.Statement.Table != "project_shots" {
			return
		}
		if _, ok := tx.Statement.Clauses["FOR"]; ok && paused.CompareAndSwap(false, true) {
			close(locked)
			select {
			case <-resume:
			case <-ctx.Done():
				tx.AddError(ctx.Err())
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	tagDelete := func(tx *gorm.DB) {
		if tx.Statement.Context.Value(libraryDeleteContextKey{}) == "delete" {
			if err := tx.Session(&gorm.Session{NewDB: true}).Exec("SELECT set_config('application_name', ?, true)", tag).Error; err != nil {
				tx.AddError(err)
			}
		}
	}
	if err := f.db.Callback().Query().Before("gorm:query").Register("test:library-delete-tag:"+tag, tagDelete); err != nil {
		t.Fatal(err)
	}
	// Also tag the legacy single DELETE so restoring that implementation makes
	// this test observe the actual wait cycle, then fail on the deadlock error.
	if err := f.db.Callback().Delete().Before("gorm:delete").Register("test:library-delete-tag:"+tag, tagDelete); err != nil {
		t.Fatal(err)
	}
	updated, deleted := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.svc.UpdateShot(context.WithValue(ctx, libraryDeleteContextKey{}, "update"), project.UpdateShotInput{
			WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: f.shot, VoiceItemID: &itemID,
		})
		updated <- err
	}()
	waitProjectBarrier(t, ctx, locked, "updater owns the shot")
	go func() {
		deleted <- f.svc.DeleteLibraryItem(context.WithValue(ctx, libraryDeleteContextKey{}, "delete"), f.workspace, itemID)
	}()
	// Wait until DELETE is actually blocked by the updater. The old cascade
	// implementation owns the library here, so adding the second FK deadlocks.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked int64
		if err := f.db.WithContext(ctx).Raw("SELECT COUNT(*) FROM pg_stat_activity WHERE application_name = ? AND cardinality(pg_blocking_pids(pid)) > 0", tag).Scan(&blocked).Error; err != nil {
			t.Fatal(err)
		}
		if blocked != 0 {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("delete never waited for the locked shot")
		}
	}
	close(resume)
	waitProjectOperation(t, ctx, updated, "second FK update")
	waitProjectOperation(t, ctx, deleted, "delete after updater")
	assertLibraryDetached(t, f, itemID, f.shot)
}

func TestDeleteLibraryItemRetriesReferenceAddedAfterScan(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	itemID := newDeleteLibraryItem(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	scanned, resume := make(chan struct{}), make(chan struct{})
	var scans atomic.Int64
	if err := f.db.Callback().Query().After("gorm:query").Register("test:library-new-ref:"+uuid.NewString(), func(tx *gorm.DB) {
		if tx.Statement.Context.Value(libraryDeleteContextKey{}) != "delete" || tx.Statement.Table != "project_shots" {
			return
		}
		if _, ok := tx.Statement.Clauses["FOR"]; !ok {
			return
		}
		if scans.Add(1) == 1 {
			close(scanned)
			select {
			case <-resume:
			case <-ctx.Done():
				tx.AddError(ctx.Err())
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.svc.DeleteLibraryItem(context.WithValue(ctx, libraryDeleteContextKey{}, "delete"), f.workspace, itemID)
	}()
	waitProjectBarrier(t, ctx, scanned, "initial reference scan")
	if _, err := f.svc.UpdateShot(ctx, project.UpdateShotInput{
		WorkspaceID: f.workspace, ProjectID: f.projectID, ShotID: f.shot, CharacterItemID: &itemID,
	}); err != nil {
		t.Fatal(err)
	}
	close(resume)
	waitProjectOperation(t, ctx, done, "delete retries the changed reference set")
	if scans.Load() != 2 {
		t.Fatalf("reference change should restart the transaction once; scans=%d", scans.Load())
	}
	assertLibraryDetached(t, f, itemID, f.shot)
}

func TestDeleteLibraryItemBoundsLibraryLockContention(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	itemID := newDeleteLibraryItem(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx := f.db.WithContext(ctx).Begin()
	defer tx.Rollback()
	var item project.LibraryItem
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&item, "id = ?", itemID).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteLibraryItem(ctx, f.workspace, itemID); !errors.Is(err, project.ErrInvalidState) {
		t.Fatalf("held library lock should return bounded conflict: %v", err)
	}
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteLibraryItem(ctx, f.workspace, itemID); err != nil {
		t.Fatalf("delete did not recover after lock release: %v", err)
	}
}

func TestDeleteLibraryItemHidesForeignAndMissingItems(t *testing.T) {
	t.Parallel()
	f := newProjectHardeningFixture(t)
	itemID := newDeleteLibraryItem(t, f)
	for _, pair := range [][2]uuid.UUID{{uuid.New(), itemID}, {f.workspace, uuid.New()}} {
		if err := f.svc.DeleteLibraryItem(context.Background(), pair[0], pair[1]); !errors.Is(err, project.ErrLibraryItemNotFound) {
			t.Fatalf("foreign/missing item was not hidden: %v", err)
		}
	}
	var item project.LibraryItem
	if err := f.db.First(&item, "id = ?", itemID).Error; err != nil {
		t.Fatalf("foreign deletion changed the item: %v", err)
	}
}
