package chore

import (
	"context"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
)

// Rejecting a pending completion must keep the rejection note on the
// history entry; previously RejectChore accepted the note and dropped it,
// so the reason never appeared in the chore's activity log.
func TestRejectChoreSavesRejectionNote(t *testing.T) {
	r, db := newTestChoreRepo(t)

	chore := createChore(t, db, "dishes", testOwnerID, false, nil, testOwnerID)
	chore.Status = chModel.ChoreStatusPendingApproval
	if err := db.Save(chore).Error; err != nil {
		t.Fatalf("failed to mark chore pending approval: %v", err)
	}

	performedAt := time.Now().UTC()
	completionNote := "done"
	history := &chModel.ChoreHistory{
		ChoreID:     chore.ID,
		PerformedAt: &performedAt,
		CompletedBy: testOwnerID,
		Note:        &completionNote,
		Status:      chModel.ChoreHistoryStatusPendingApproval,
	}
	if err := db.Create(history).Error; err != nil {
		t.Fatalf("failed to create pending history: %v", err)
	}

	rejectionNote := "still dirty, please redo"
	if err := r.RejectChore(context.Background(), chore.ID, testCircleID, &rejectionNote); err != nil {
		t.Fatalf("RejectChore failed: %v", err)
	}

	var stored chModel.ChoreHistory
	if err := db.First(&stored, history.ID).Error; err != nil {
		t.Fatalf("failed to reload history: %v", err)
	}
	if stored.Status != chModel.ChoreHistoryStatusRejected {
		t.Errorf("history status = %v, want rejected", stored.Status)
	}
	if stored.Note == nil || *stored.Note != rejectionNote {
		t.Errorf("history note = %v, want %q", stored.Note, rejectionNote)
	}

	var storedChore chModel.Chore
	if err := db.First(&storedChore, chore.ID).Error; err != nil {
		t.Fatalf("failed to reload chore: %v", err)
	}
	if storedChore.Status != chModel.ChoreStatusNoStatus {
		t.Errorf("chore status = %v, want no status after rejection", storedChore.Status)
	}
}

// Skipping a chore that was never started has no started-history row; that
// expected case must still record the skip instead of surfacing as a
// record-not-found error.
func TestSkipChoreWithoutStartedHistoryRecordsSkip(t *testing.T) {
	r, db := newTestChoreRepo(t)

	chore := createChore(t, db, "trash", testOwnerID, false, nil, testOwnerID)

	skippedAt := time.Now().UTC()
	if err := r.SkipChore(context.Background(), chore, testOwnerID, nil, nil, &skippedAt); err != nil {
		t.Fatalf("SkipChore failed: %v", err)
	}

	var histories []chModel.ChoreHistory
	if err := db.Where("chore_id = ?", chore.ID).Find(&histories).Error; err != nil {
		t.Fatalf("failed to load histories: %v", err)
	}
	if len(histories) != 1 {
		t.Fatalf("got %d history entries, want 1", len(histories))
	}
	if histories[0].Status != chModel.ChoreHistoryStatusSkipped {
		t.Errorf("history status = %v, want skipped", histories[0].Status)
	}
	if histories[0].CompletedBy != testOwnerID {
		t.Errorf("history completedBy = %d, want %d", histories[0].CompletedBy, testOwnerID)
	}
}
