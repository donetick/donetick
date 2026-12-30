package chore

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	nModel "donetick.com/core/internal/notifier/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createAdaptiveReminderChore(t *testing.T, db *gorm.DB, due time.Time, completions ...time.Time) (chModel.Chore, []*chModel.ChoreHistory) {
	t.Helper()
	require.NoError(t, db.Create(&uModel.User{ID: 1, Username: "owner", CircleID: 1, Timezone: "UTC"}).Error)
	require.NoError(t, db.Create(&uModel.UserNotificationTarget{UserID: 1, Type: nModel.NotificationPlatformTelegram, TargetID: "123"}).Error)
	chore := chModel.Chore{Name: "Plants", FrequencyType: chModel.FrequencyTypeAdaptive, CircleID: 1, CreatedBy: 1, IsActive: true,
		AssignStrategy: chModel.AssignmentStrategyNoAssignee, Notification: true, NextDueDate: &due,
		NotificationMetadataV2: &chModel.NotificationMetadata{AdaptiveReminder: true}}
	require.NoError(t, db.Create(&chore).Error)
	history := completedAt(completions...)
	for _, e := range history {
		e.ChoreID = chore.ID
		e.CompletedBy = 1
		require.NoError(t, db.Create(e).Error)
	}
	return chore, history
}

func countReminders(t *testing.T, db *gorm.DB, choreID int) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&nModel.Notification{}).Where("chore_id = ?", choreID).Count(&count).Error)
	return count
}

func TestBackdatedCompletionKeepsLaterSkip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tt := range []struct {
		name      string
		skipped   bool
		completed time.Time
		keepsDue  bool
	}{
		{"older completion", true, now.Add(-4 * testDay), true},
		{"older completion without a skip", false, now.Add(-4 * testDay), false},
		{"new completion", true, now, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			router, db := newEditChoreTestRouter(t)
			due := now.Add(13 * testDay)
			chore, _ := createAdaptiveReminderChore(t, db, due, completedDaysAgo(now, 1, 8, 15, 22, 29)...)
			if tt.skipped {
				skip := historyEntry(chModel.ChoreHistoryStatusSkipped, now.Add(-time.Hour))
				skip.ChoreID = chore.ID
				require.NoError(t, db.Create(skip).Error)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/do", chore.ID),
				strings.NewReader(fmt.Sprintf(`{"completedTime":%q}`, tt.completed.Format(time.RFC3339)))))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var got chModel.Chore
			require.NoError(t, db.First(&got, chore.ID).Error)
			require.NotNil(t, got.NextDueDate)
			require.Equal(t, tt.keepsDue, got.NextDueDate.Equal(due), got.NextDueDate)
		})
	}
}

func TestCompletionFollowUpSurvivesDisconnect(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	now := time.Now().UTC()
	chore, _ := createAdaptiveReminderChore(t, db, now, completedDaysAgo(now, 7, 14, 21, 28)...)
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	// Disconnect as soon as the completion is written.
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:disconnect", func(*gorm.DB) { disconnect() }))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/do", chore.ID), strings.NewReader("{}")).WithContext(ctx))
	require.Error(t, ctx.Err())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.EqualValues(t, 1, countReminders(t, db, chore.ID))
}

func TestHistoryChangesReplanAdaptiveReminder(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	now := time.Now().UTC()
	chore, history := createAdaptiveReminderChore(t, db, now.Add(6*testDay), completedDaysAgo(now, 1, 8, 15)...)
	url := fmt.Sprintf("/chores/%d/history/%d", chore.ID, history[2].ID)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, url, strings.NewReader(`{"notes":"edited"}`)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.EqualValues(t, 1, countReminders(t, db, chore.ID))

	// Two completions are too few to estimate from.
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, url, nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Zero(t, countReminders(t, db, chore.ID))
}
