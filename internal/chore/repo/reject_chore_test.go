package chore

import (
	"context"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
)

// Rejecting a pending completion must keep the rejection note on the
// history entry without deleting the submitter's completion note;
// previously RejectChore accepted the note and dropped it, so the reason
// never appeared in the chore's activity log.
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
	wantNote := completionNote + "\n\nRejection note: " + rejectionNote
	if stored.Note == nil || *stored.Note != wantNote {
		t.Errorf("history note = %v, want %q (completion and rejection notes both kept)", stored.Note, wantNote)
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

// Starting a chore creates a Started history row with no PerformedAt and
// ties the time session to that row. Skipping must reuse that same row:
// creating a second skipped row would leave the Started row behind, and a
// later completion would then overwrite it as Completed, losing the skip
// and inheriting the skipped session's duration.
func TestSkipAfterStartReusesStartedHistory(t *testing.T) {
	r, db := newTestChoreRepo(t)
	ctx := context.Background()

	chore := createChore(t, db, "laundry", testOwnerID, false, nil, testOwnerID)

	session, err := r.CreateTimeSession(ctx, chore, testOwnerID)
	if err != nil {
		t.Fatalf("CreateTimeSession failed: %v", err)
	}
	originalID := session.ChoreHistoryID
	if originalID == 0 {
		t.Fatal("time session is not tied to a history entry")
	}

	var started chModel.ChoreHistory
	if err := db.First(&started, originalID).Error; err != nil {
		t.Fatalf("failed to load started history: %v", err)
	}
	if started.Status != chModel.ChoreHistoryStatusStarted {
		t.Fatalf("history status = %v, want started", started.Status)
	}
	if started.PerformedAt != nil {
		t.Fatalf("started history PerformedAt = %v, want nil", started.PerformedAt)
	}

	// Backdate the session so the finished duration is measurable.
	if len(session.PauseLog) == 0 {
		t.Fatal("time session has no pause log entry")
	}
	session.PauseLog[0].StartTime = time.Now().UTC().Add(-2 * time.Minute)
	if err := db.Save(session).Error; err != nil {
		t.Fatalf("failed to backdate time session: %v", err)
	}

	// A different user skips the chore the owner started: the reused
	// row must credit the skipper, not the timer starter.
	skippedAt := time.Now().UTC()
	if err := r.SkipChore(ctx, chore, testOtherID, nil, nil, &skippedAt); err != nil {
		t.Fatalf("SkipChore failed: %v", err)
	}

	var histories []chModel.ChoreHistory
	if err := db.Where("chore_id = ?", chore.ID).Find(&histories).Error; err != nil {
		t.Fatalf("failed to load histories: %v", err)
	}
	if len(histories) != 1 {
		t.Fatalf("got %d history entries after skip, want 1 (started row reused)", len(histories))
	}
	skipped := histories[0]
	if skipped.ID != originalID {
		t.Errorf("skipped history ID = %d, want original started ID %d", skipped.ID, originalID)
	}
	if skipped.Status != chModel.ChoreHistoryStatusSkipped {
		t.Errorf("history status = %v, want skipped", skipped.Status)
	}
	if skipped.PerformedAt == nil || skipped.PerformedAt.Unix() != skippedAt.Unix() {
		t.Errorf("history PerformedAt = %v, want %v", skipped.PerformedAt, skippedAt)
	}
	if skipped.CompletedBy != testOtherID {
		t.Errorf("history completedBy = %d, want %d (the user who skipped, not who started)", skipped.CompletedBy, testOtherID)
	}

	var storedSession chModel.TimeSession
	if err := db.First(&storedSession, session.ID).Error; err != nil {
		t.Fatalf("failed to reload time session: %v", err)
	}
	if storedSession.ChoreHistoryID != originalID {
		t.Errorf("session history ID = %d, want %d", storedSession.ChoreHistoryID, originalID)
	}
	if storedSession.Status != chModel.TimeSessionStatusCompleted {
		t.Errorf("session status = %v, want completed", storedSession.Status)
	}
	if storedSession.Duration < 60 {
		t.Errorf("session duration = %ds, want at least 60s from the backdated start", storedSession.Duration)
	}
	skipDuration := storedSession.Duration

	// Completing the chore afterwards is the next occurrence: it must get
	// its own row and leave the skipped row (and its session) untouched,
	// with no stale Started row for it to overwrite.
	completedAt := time.Now().UTC()
	if err := r.CompleteChore(ctx, reloadChore(t, r, chore.ID), nil, testOwnerID, nil, &completedAt, nil, false); err != nil {
		t.Fatalf("CompleteChore failed: %v", err)
	}

	histories = nil
	if err := db.Where("chore_id = ?", chore.ID).Order("id").Find(&histories).Error; err != nil {
		t.Fatalf("failed to reload histories: %v", err)
	}
	if len(histories) != 2 {
		t.Fatalf("got %d history entries after completion, want 2 (skip + completion)", len(histories))
	}
	if histories[0].ID != originalID || histories[0].Status != chModel.ChoreHistoryStatusSkipped {
		t.Errorf("original history = ID %d status %v, want ID %d still skipped",
			histories[0].ID, histories[0].Status, originalID)
	}
	if histories[0].PerformedAt == nil || histories[0].PerformedAt.Unix() != skippedAt.Unix() {
		t.Errorf("original history PerformedAt = %v, want unchanged %v", histories[0].PerformedAt, skippedAt)
	}
	if histories[1].ID == originalID || histories[1].Status != chModel.ChoreHistoryStatusCompleted {
		t.Errorf("completion history = ID %d status %v, want a new completed row",
			histories[1].ID, histories[1].Status)
	}
	for _, h := range histories {
		if h.Status == chModel.ChoreHistoryStatusStarted {
			t.Errorf("history %d is still in started status", h.ID)
		}
	}

	if err := db.First(&storedSession, session.ID).Error; err != nil {
		t.Fatalf("failed to reload time session after completion: %v", err)
	}
	if storedSession.ChoreHistoryID != originalID || storedSession.Duration != skipDuration {
		t.Errorf("session = history %d duration %ds, want history %d duration %ds unchanged",
			storedSession.ChoreHistoryID, storedSession.Duration, originalID, skipDuration)
	}
}
