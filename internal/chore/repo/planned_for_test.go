package chore

import (
	"errors"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestConcurrentPlannedForUpdates(t *testing.T) {
	repo, db := newTestChoreRepo(t)
	const count = 8
	var tasks []*chModel.Chore
	for range count {
		tasks = append(tasks, createChore(t, db, "Plan", testOwnerID, false, nil))
	}
	start := make(chan struct{})
	results := make(chan error, count)
	plan := time.Now().UTC().Add(24 * time.Hour)
	for _, task := range tasks {
		go func() {
			<-start
			_, err := repo.UpdatePlannedFor(t.Context(), task, &plan, testOwnerID)
			results <- err
		}()
	}
	close(start)
	for range tasks {
		if err := <-results; err != nil {
			t.Errorf("concurrent plan: %v", err)
		}
	}
	if t.Failed() {
		return
	}
	versions := map[int64]bool{}
	for _, task := range tasks {
		var saved chModel.Chore
		if err := db.First(&saved, task.ID).Error; err != nil {
			t.Fatal(err)
		}
		if saved.PlannedFor == nil || !saved.PlannedFor.Equal(plan) || saved.SyncVersion <= task.SyncVersion || versions[saved.SyncVersion] {
			t.Fatalf("invalid plan or sync version for task %d", task.ID)
		}
		versions[saved.SyncVersion] = true
	}
	if _, err := repo.UpdatePlannedFor(t.Context(), tasks[0], nil, testOwnerID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("stale plan should be rejected, got %v", err)
	}
}

func TestScheduleReloadFailureRollsBack(t *testing.T) {
	repo, db := newTestChoreRepo(t)
	chore := createChore(t, db, "Original", testOwnerID, false, nil)
	plan := time.Now().UTC().Add(time.Hour)
	failure := errors.New("reload failed")
	failOnce := true
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:fail_reload", func(tx *gorm.DB) {
		if failOnce && tx.Statement.Table == "chores" && len(tx.Statement.Preloads) > 0 {
			failOnce = false
			tx.AddError(failure)
		}
	}))
	_, err := repo.UpdatePlannedFor(t.Context(), chore, &plan, testOwnerID)
	require.ErrorIs(t, err, failure)
	var saved chModel.Chore
	require.NoError(t, db.First(&saved, chore.ID).Error)
	require.Nil(t, saved.PlannedFor)
	require.Equal(t, chore.SyncVersion, saved.SyncVersion)
	_, err = repo.UpdatePlannedFor(t.Context(), chore, &plan, testOwnerID)
	require.NoError(t, err)
}
