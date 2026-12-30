package chore

import (
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"github.com/stretchr/testify/require"
)

// Bulk actions send one request per chore. Each one reads and then writes in a
// transaction, which must queue behind other writers rather than fail.
func TestConcurrentDueDateUpdates(t *testing.T) {
	repo, db := newTestChoreRepo(t)
	const count = 8
	due := time.Now().UTC().Add(24 * time.Hour)
	chores := make([]*chModel.Chore, count)
	for i := range chores {
		chores[i] = createChore(t, db, "Due", testOwnerID, false, nil)
	}
	start := make(chan struct{})
	results := make(chan error, count)
	for _, chore := range chores {
		go func() {
			<-start
			results <- repo.SetDueDate(t.Context(), chore.ID, due)
		}()
	}
	close(start)
	for range chores {
		require.NoError(t, <-results)
	}

	versions := map[int64]bool{}
	for _, chore := range chores {
		var saved chModel.Chore
		require.NoError(t, db.First(&saved, chore.ID).Error)
		require.NotNil(t, saved.NextDueDate)
		require.True(t, saved.NextDueDate.Equal(due))
		require.False(t, versions[saved.SyncVersion], "sync versions must be unique")
		versions[saved.SyncVersion] = true
	}
}
