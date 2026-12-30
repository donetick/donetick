package chore

import (
	"errors"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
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
			results <- repo.UpdatePlannedFor(t.Context(), task, &plan, testOwnerID)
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
	if err := repo.UpdatePlannedFor(t.Context(), tasks[0], nil, testOwnerID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("stale plan should be rejected, got %v", err)
	}
}
