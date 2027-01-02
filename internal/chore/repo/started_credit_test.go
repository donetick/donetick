package chore

import (
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	"github.com/stretchr/testify/require"
)

// Starting the timer creates the history entry that finishing reuses. The entry
// must credit the member who finished, not the one who started the timer, since
// approving and undoing move points by it.
func TestStartedChoreCreditsPerformer(t *testing.T) {
	now := time.Now().UTC()
	for _, approval := range []bool{true, false} {
		name := map[bool]string{true: "approved", false: "completed"}[approval]
		t.Run(name, func(t *testing.T) {
			r, db := newTestChoreRepo(t)
			for _, id := range []int{testOwnerID, testOtherID} {
				require.NoError(t, db.Create(&cModel.UserCircle{UserID: id, CircleID: testCircleID, IsActive: true}).Error)
			}
			requirePoints := func(userID, want int) {
				t.Helper()
				var member cModel.UserCircle
				require.NoError(t, db.Where("user_id = ? AND circle_id = ?", userID, testCircleID).First(&member).Error)
				require.Equal(t, want, member.Points, "points of user %d", userID)
			}
			points := 5
			chore := createChore(t, db, "chore", testOwnerID, false, nil)
			chore.Points = &points
			require.NoError(t, db.Save(chore).Error)

			_, err := r.CreateTimeSession(t.Context(), chore, testOwnerID)
			require.NoError(t, err)
			if approval {
				require.NoError(t, r.SetChorePendingApproval(t.Context(), reloadChore(t, r, chore.ID), nil, testOtherID, &now))
				require.NoError(t, r.ApproveChore(t.Context(), reloadChore(t, r, chore.ID), testOwnerID, nil, nil, true))
			} else {
				require.NoError(t, r.CompleteChore(t.Context(), reloadChore(t, r, chore.ID), nil, testOtherID, nil, &now, nil, true))
			}

			var history []chModel.ChoreHistory
			require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&history).Error)
			require.Len(t, history, 1)
			require.Equal(t, testOtherID, history[0].CompletedBy)
			requirePoints(testOwnerID, 0)
			requirePoints(testOtherID, points)

			require.NoError(t, r.UndoChoreAction(t.Context(), chore.ID, history[0].ID, testCircleID, nil, nil))
			requirePoints(testOwnerID, 0)
			requirePoints(testOtherID, 0)
		})
	}
}
