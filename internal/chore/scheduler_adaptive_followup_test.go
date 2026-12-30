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
	cModel "donetick.com/core/internal/circle/model"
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

func TestCompletionDisconnect(t *testing.T) {
	for _, tt := range []struct {
		name      string
		committed bool
	}{{"before commit writes nothing", false}, {"after commit finishes follow-up work", true}} {
		t.Run(tt.name, func(t *testing.T) {
			router, db := newEditChoreTestRouter(t)
			now := time.Now().UTC()
			chore, _ := createAdaptiveReminderChore(t, db, now, completedDaysAgo(now, 7, 14, 21, 28)...)
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			written := false
			require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:written", func(tx *gorm.DB) {
				if tx.Statement.Table == "chores" {
					written = true
					if !tt.committed {
						disconnect()
					}
				}
			}))
			// The first query outside the transaction is the follow-up work.
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:disconnect", func(tx *gorm.DB) {
				if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); written && !inTx && ctx.Err() == nil {
					disconnect()
					deadline, ok := tx.Statement.Context.Deadline()
					require.True(t, ok, "follow-up work needs a deadline")
					require.WithinDuration(t, time.Now().Add(30*time.Second), deadline, 5*time.Second)
				}
			}))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/do", chore.ID), strings.NewReader("{}")).WithContext(ctx))
			require.Error(t, ctx.Err())
			var completions int64
			require.NoError(t, db.Model(&chModel.ChoreHistory{}).Where("chore_id = ?", chore.ID).Count(&completions).Error)
			if tt.committed {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.EqualValues(t, 5, completions)
				require.EqualValues(t, 1, countReminders(t, db, chore.ID))
			} else {
				require.Equal(t, http.StatusInternalServerError, w.Code)
				require.EqualValues(t, 4, completions)
			}
		})
	}
}

// The chore can be edited between loading it and changing its history.
func TestHistoryChangeReplansConcurrentlyEditedChore(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	now := time.Now().UTC()
	chore, history := createAdaptiveReminderChore(t, db, now.Add(6*testDay), completedDaysAgo(now, 1, 8, 15)...)
	edited := false
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:edit", func(tx *gorm.DB) {
		if tx.Statement.Table == "chore_histories" && !edited {
			edited = true
			require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE chores SET sync_version = sync_version + 1 WHERE id = ?", chore.ID).Error)
		}
	}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/chores/%d/history/%d", chore.ID, history[2].ID), strings.NewReader(`{"notes":"edited"}`)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.True(t, edited)
	require.EqualValues(t, 1, countReminders(t, db, chore.ID))
}

// A kept due date is still the same occurrence, so its plan and its turn in the
// rotation stay as they are.
func TestBackdatedCompletionKeepsPlanAndRotation(t *testing.T) {
	for _, action := range []string{"do", "approve"} {
		for _, skipped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s skipped=%t", action, skipped), func(t *testing.T) {
				router, db := newEditChoreTestRouter(t)
				now := time.Now().UTC().Truncate(time.Second)
				backdated := now.Add(-4 * testDay)
				chore, _ := createAdaptiveReminderChore(t, db, now.Add(13*testDay), completedDaysAgo(now, 1, 8, 15, 22, 29)...)
				require.NoError(t, db.Create(&cModel.UserCircle{UserID: 2, CircleID: 1, Role: cModel.UserRoleMember, IsActive: true}).Error)
				require.NoError(t, db.Create(&uModel.User{ID: 2, Username: "second", CircleID: 1}).Error)
				require.NoError(t, db.Create(&[]chModel.ChoreAssignees{{ChoreID: chore.ID, UserID: 1}, {ChoreID: chore.ID, UserID: 2}}).Error)
				count, assignee, planned := 1, 1, now.Add(12*testDay)
				chore.AssignedTo, chore.PlannedFor = &assignee, &planned
				chore.AssignStrategy = chModel.AssignmentStrategyRoundRobin
				chore.AssignmentRotation = &chModel.AssignmentRotation{Mode: chModel.AssignmentRotationModeScheduledOccurrences, Count: &count}
				if action == "approve" {
					chore.Status = chModel.ChoreStatusPendingApproval
					pending := historyEntry(chModel.ChoreHistoryStatusPendingApproval, backdated)
					pending.ChoreID, pending.CompletedBy = chore.ID, 1
					require.NoError(t, db.Create(pending).Error)
				}
				require.NoError(t, db.Save(&chore).Error)
				if skipped {
					skip := historyEntry(chModel.ChoreHistoryStatusSkipped, now.Add(-time.Hour))
					skip.ChoreID = chore.ID
					require.NoError(t, db.Create(skip).Error)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/%s", chore.ID, action),
					strings.NewReader(fmt.Sprintf(`{"completedTime":%q}`, backdated.Format(time.RFC3339)))))
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var got chModel.Chore
				require.NoError(t, db.First(&got, chore.ID).Error)
				require.NotNil(t, got.AssignedTo)
				if skipped {
					require.NotNil(t, got.PlannedFor)
					require.True(t, got.PlannedFor.Equal(planned))
					require.Equal(t, 1, *got.AssignedTo)
				} else {
					require.Nil(t, got.PlannedFor)
					require.Equal(t, 2, *got.AssignedTo)
				}
			})
		}
	}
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
