package chore

import (
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	"github.com/stretchr/testify/require"
)

// Two requests can read the same revision of a chore before either writes. Only the
// first may finish the occurrence; the second must leave no points or history behind.
func TestStaleActionsAreRejected(t *testing.T) {
	now := time.Now().UTC()
	next := now.AddDate(0, 0, 1)
	complete := func(r *ChoreRepository, chore *chModel.Chore) error {
		return r.CompleteChore(t.Context(), chore, nil, testOwnerID, &next, &now, nil, true)
	}
	submit := func(r *ChoreRepository, chore *chModel.Chore) error {
		return r.SetChorePendingApproval(t.Context(), chore, nil, testOwnerID, &now)
	}
	for _, tc := range []struct {
		name            string
		prepare, action func(r *ChoreRepository, chore *chModel.Chore) error
		points          int
		history         int64
	}{
		{"complete", nil, complete, 5, 1},
		{"submit for approval", nil, submit, 0, 1},
		{"approve", submit, func(r *ChoreRepository, chore *chModel.Chore) error {
			return r.ApproveChore(t.Context(), chore, testOwnerID, &next, nil, true)
		}, 5, 1},
		{"skip", nil, func(r *ChoreRepository, chore *chModel.Chore) error {
			return r.SkipChore(t.Context(), chore, testOwnerID, &next, nil, &now)
		}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db := newTestChoreRepo(t)
			require.NoError(t, db.Create(&cModel.UserCircle{UserID: testOwnerID, CircleID: testCircleID, IsActive: true}).Error)
			points := 5
			chore := createChore(t, db, "chore", testOwnerID, false, nil)
			chore.FrequencyType = chModel.FrequencyTypeDaily
			chore.Points = &points
			require.NoError(t, db.Save(chore).Error)
			if tc.prepare != nil {
				require.NoError(t, tc.prepare(r, reloadChore(t, r, chore.ID)))
			}

			first, second := reloadChore(t, r, chore.ID), reloadChore(t, r, chore.ID)
			require.NoError(t, tc.action(r, first))
			require.Error(t, tc.action(r, second))

			var member cModel.UserCircle
			require.NoError(t, db.Where("user_id = ? AND circle_id = ?", testOwnerID, testCircleID).First(&member).Error)
			require.Equal(t, tc.points, member.Points)
			var history int64
			require.NoError(t, db.Model(&chModel.ChoreHistory{}).Where("chore_id = ?", chore.ID).Count(&history).Error)
			require.Equal(t, tc.history, history)
		})
	}
}

// Undoing twice at once must not take the points back twice. The trigger stands in
// for the other undo, removing the entry after this one has read it.
func TestUndoRollsBackWhenEntryIsAlreadyGone(t *testing.T) {
	r, db := newTestChoreRepo(t)
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: testOwnerID, CircleID: testCircleID, IsActive: true, Points: 5}).Error)
	chore := createChore(t, db, "chore", testOwnerID, false, nil)
	points := 5
	entry := chModel.ChoreHistory{ChoreID: chore.ID, CompletedBy: testOwnerID, Status: chModel.ChoreHistoryStatusCompleted, Points: &points}
	require.NoError(t, db.Create(&entry).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER other_undo AFTER UPDATE OF points ON user_circles
		BEGIN DELETE FROM chore_histories; END`).Error)

	require.ErrorIs(t, r.UndoChoreAction(t.Context(), chore.ID, entry.ID, testCircleID, nil, nil), ErrChoreChanged)

	var member cModel.UserCircle
	require.NoError(t, db.Where("user_id = ?", testOwnerID).First(&member).Error)
	require.Equal(t, 5, member.Points)
}
