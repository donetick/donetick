package chore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	nModel "donetick.com/core/internal/notifier/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPlannedForUpdate(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	repo := chRepo.NewChoreRepository(db, &config.Config{})
	due, plan := noonIn(2), noonIn(5)
	uid := 1
	chore := storeChore(t, db, chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDaily, IsActive: true, NextDueDate: &due, AssignedTo: &uid,
		Notification: true, NotificationMetadataV2: &chModel.NotificationMetadata{Templates: []*chModel.NotificationTemplate{{Value: -15, Unit: chModel.NotificationTemplateUnitMinute}}},
	})
	path := fmt.Sprintf("/chores/%d", chore.ID)
	put := func(body map[string]any, want int) {
		t.Helper()
		rec := sendJSON(t, router, "PUT", path+"/plannedFor", body)
		require.Equal(t, want, rec.Code, rec.Body.String())
	}
	body := map[string]any{"updatedAt": chore.UpdatedAt, "nextDueDate": due}
	put(body, 400)
	body["plannedFor"] = "bad"
	put(body, 400)
	body["plannedFor"] = plan
	delete(body, "nextDueDate")
	put(body, 400)
	body["nextDueDate"] = noonIn(1)
	put(body, 409)
	body["nextDueDate"] = due
	body["updatedAt"] = chore.UpdatedAt.Add(-time.Second)
	put(body, 403)
	body["updatedAt"] = chore.UpdatedAt
	put(body, 200)
	updated := loadChore(t, db, chore.ID)
	requireDue(t, due, updated)
	require.Equal(t, &plan, updated.PlannedFor)
	require.Greater(t, updated.SyncVersion, chore.SyncVersion)
	_, staleErr := repo.UpdatePlannedFor(t.Context(), &chore, nil, uid)
	require.ErrorIs(t, staleErr, gorm.ErrRecordNotFound)
	for _, url := range []string{"/chores", path, path + "/details"} {
		rec := sendJSON(t, router, "GET", url, nil)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"updatedAt":"`+updated.UpdatedAt.Format(time.RFC3339Nano)+`"`)
		require.Contains(t, rec.Body.String(), `"plannedFor":"`+plan.Format(time.RFC3339)+`"`)
	}
	changes, err := repo.GetChores(t.Context(), 1, 1, true, &chRepo.SyncOptions{SyncVersion: &chore.SyncVersion, Limit: 10}, true)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Equal(t, &plan, changes[0].PlannedFor)
	digest, err := repo.GetChoresForDigest(t.Context(), 1, []int{1}, noonIn(3))
	require.NoError(t, err)
	require.Empty(t, digest)
	checkReminder := func(base time.Time) {
		t.Helper()
		var reminders []nModel.Notification
		require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&reminders).Error)
		require.Len(t, reminders, 1)
		require.Equal(t, due.Format(time.RFC3339), reminders[0].RawEvent["due_date"])
		if base.Equal(due) {
			require.Nil(t, reminders[0].RawEvent["planned_for"])
		} else {
			require.Equal(t, base.Format(time.RFC3339), reminders[0].RawEvent["planned_for"])
			require.NotContains(t, reminders[0].Text, "due today")
		}
		require.True(t, reminders[0].ScheduledFor.Equal(base.Add(-15*time.Minute)))
	}
	checkReminder(plan)
	moved := noonIn(6)
	body["plannedFor"] = moved
	body["updatedAt"] = updated.UpdatedAt
	put(body, 200)
	checkReminder(moved)
	require.Equal(t, 200, sendJSON(t, router, "PUT", path+"/archive", nil).Code)
	body["plannedFor"] = plan
	body["updatedAt"] = loadChore(t, db, chore.ID).UpdatedAt
	put(body, 200)
	var pending int64
	require.NoError(t, db.Model(&nModel.Notification{}).Where("chore_id = ?", chore.ID).Count(&pending).Error)
	require.Zero(t, pending)
	require.Equal(t, 200, sendJSON(t, router, "PUT", path+"/unarchive", nil).Code)
	checkReminder(plan)
	body["plannedFor"] = nil
	body["updatedAt"] = loadChore(t, db, chore.ID).UpdatedAt
	put(body, 200)
	cleared := loadChore(t, db, chore.ID)
	require.Nil(t, cleared.PlannedFor)
	checkReminder(due)
	var count int64
	require.NoError(t, db.Model(&chModel.ChoreHistory{}).Count(&count).Error)
	require.Zero(t, count)
	body["updatedAt"] = cleared.UpdatedAt
	body["plannedFor"] = plan
	put(body, 200)
	renamed := editChore(t, router, db, chore.ID, map[string]any{"name": "renamed"})
	require.Equal(t, &plan, renamed.PlannedFor)
	rec := sendJSON(t, router, "PUT", path+"/dueDate", map[string]any{"updatedAt": renamed.UpdatedAt, "dueDate": noonIn(4)})
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Nil(t, loadChore(t, db, chore.ID).PlannedFor)
}

func TestPlannedForOccurrenceTransition(t *testing.T) {
	_, db := newEditChoreTestRouter(t)
	repo := chRepo.NewChoreRepository(db, &config.Config{})
	due, plan, done := noonIn(-4), noonIn(3), noonIn(-1)
	for _, tc := range []struct {
		name          string
		rolling, skip bool
		want          time.Time
	}{
		{"fixed missed occurrences", false, false, noonIn(-3)},
		{"rolling", true, false, noonIn(0)},
		{"skip", false, true, noonIn(-3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, IsActive: true, NextDueDate: &due, PlannedFor: &plan, IsRolling: tc.rolling})
			next, err := scheduleNextDueDate(t.Context(), &chore, done)
			require.NoError(t, err)
			if tc.skip {
				err = repo.SkipChore(t.Context(), &chore, 1, next, nil, &done)
			} else {
				err = repo.CompleteChore(t.Context(), &chore, nil, 1, next, &done, nil, false)
			}
			require.NoError(t, err)
			updated := loadChore(t, db, chore.ID)
			requireDue(t, tc.want, updated)
			require.Nil(t, updated.PlannedFor)
			var history chModel.ChoreHistory
			require.NoError(t, db.Where("chore_id = ?", chore.ID).First(&history).Error)
			require.Equal(t, &due, history.DueDate)
		})
	}
}

func TestPlannedForPermissions(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	due := noonIn(2)
	chore := storeChore(t, db, chModel.Chore{NextDueDate: &due, IsActive: true})
	require.NoError(t, db.Model(&chore).Update("created_by", 2).Error)
	require.NoError(t, db.Exec("UPDATE user_circles SET role = 'member' WHERE user_id = 1").Error)
	path := fmt.Sprintf("/chores/%d/plannedFor", chore.ID)
	body := map[string]any{"nextDueDate": due, "updatedAt": loadChore(t, db, chore.ID).UpdatedAt, "plannedFor": noonIn(3)}
	require.Equal(t, 403, sendJSON(t, router, "PUT", path, body).Code)
	require.Nil(t, loadChore(t, db, chore.ID).PlannedFor)
	require.NoError(t, db.Exec("UPDATE user_circles SET role = 'admin' WHERE user_id = 1").Error)
	require.Equal(t, 200, sendJSON(t, router, "PUT", path, body).Code)
}

func TestUndoApprovalRefreshesReminders(t *testing.T) {
	due, plan, other := noonIn(2), noonIn(5), noonIn(3)
	for _, tc := range []struct {
		name         string
		status       chModel.ChoreHistoryStatus
		currentDue   time.Time
		wantPlan     *time.Time
		wantReminder time.Time
	}{
		{"submission", chModel.ChoreHistoryStatusPendingApproval, due, &plan, plan},
		{"rejection", chModel.ChoreHistoryStatusRejected, due, &plan, plan},
		{"changed occurrence", chModel.ChoreHistoryStatusPendingApproval, other, nil, due},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, db := newEditChoreTestRouter(t)
			uid := 1
			chore := chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, IsActive: true, AssignedTo: &uid, NextDueDate: &tc.currentDue, PlannedFor: &plan, Notification: true,
				NotificationMetadataV2: &chModel.NotificationMetadata{Templates: []*chModel.NotificationTemplate{{Unit: chModel.NotificationTemplateUnitMinute}}}}
			if tc.status == chModel.ChoreHistoryStatusPendingApproval {
				chore.Status = chModel.ChoreStatusPendingApproval
			}
			chore = storeChore(t, db, chore)
			now := time.Now().UTC()
			require.NoError(t, db.Create(&chModel.ChoreHistory{ChoreID: chore.ID, Status: tc.status, DueDate: &due, UpdatedAt: &now, PerformedAt: &now, CompletedBy: 1, AssignedTo: &uid}).Error)
			if tc.status == chModel.ChoreHistoryStatusPendingApproval {
				require.NoError(t, db.Create(&nModel.Notification{ChoreID: chore.ID, UserID: uid, RawEvent: nModel.JSONB{"type": "on_pending_approval"}}).Error)
			}
			rec := sendJSON(t, router, "POST", fmt.Sprintf("/chores/%d/undo", chore.ID), nil)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			saved := loadChore(t, db, chore.ID)
			require.Equal(t, tc.wantPlan, saved.PlannedFor)
			requireDue(t, due, saved)
			var rows []nModel.Notification
			require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&rows).Error)
			require.Len(t, rows, 1)
			require.True(t, rows[0].ScheduledFor.Equal(tc.wantReminder))
		})
	}
}

func TestScheduleEndpointsRejectConcurrentChange(t *testing.T) {
	for _, external := range []bool{false, true} {
		t.Run(map[bool]string{false: "dueDate", true: "external"}[external], func(t *testing.T) {
			due, advanced, plan := noonIn(1), noonIn(2), noonIn(3)
			var db *gorm.DB
			var submit func() int
			var id int
			if external {
				router, store := newAPIPermissionTest(t)
				db = store
				id = 47
				require.NoError(t, db.Model(&chModel.Chore{}).Where("id = ?", id).Update("next_due_date", due).Error)
				submit = func() int {
					body := fmt.Sprintf(`{"dueDate":"%s"}`, due.Format(time.RFC3339))
					return permissionRequest(router, "PUT", "/eapi/v1/chore/47", "test-token-1", body).Code
				}
			} else {
				router, store := newEditChoreTestRouter(t)
				db = store
				chore := storeChore(t, db, chModel.Chore{NextDueDate: &due, IsActive: true})
				id = chore.ID
				submit = func() int {
					return sendJSON(t, router, "PUT", fmt.Sprintf("/chores/%d/dueDate", id), map[string]any{"dueDate": due, "updatedAt": chore.UpdatedAt}).Code
				}
			}
			// Advance the occurrence after the handler loads its copy, before it writes.
			advancedOnce := false
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:advance", func(tx *gorm.DB) {
				if !advancedOnce && tx.Statement.Table == "chores" && len(tx.Statement.Preloads) > 0 {
					advancedOnce = true
					tx.AddError(db.Model(&chModel.Chore{}).Where("id = ?", id).Updates(map[string]any{
						"next_due_date": advanced, "planned_for": plan, "sync_version": gorm.Expr("sync_version + 1"),
					}).Error)
				}
			}))
			require.Equal(t, 409, submit())
			saved := loadChore(t, db, id)
			requireDue(t, advanced, saved)
			require.Equal(t, &plan, saved.PlannedFor)
			var count int64
			require.NoError(t, db.Model(&chModel.ChoreHistory{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestPlannedForReportsReminderFailure(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	uid := 1
	due, plan := noonIn(1), noonIn(2)
	chore := storeChore(t, db, chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDaily, IsActive: true, AssignedTo: &uid, NextDueDate: &due,
		Notification: true, NotificationMetadataV2: &chModel.NotificationMetadata{
			Templates: []*chModel.NotificationTemplate{{Unit: chModel.NotificationTemplateUnitMinute}},
		},
	})
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_reminders BEFORE INSERT ON notifications
		BEGIN SELECT RAISE(ABORT, 'reminder storage unavailable'); END`).Error)
	rec := sendJSON(t, router, "PUT", fmt.Sprintf("/chores/%d/plannedFor", chore.ID), map[string]any{
		"plannedFor": plan, "nextDueDate": due, "updatedAt": chore.UpdatedAt,
	})
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), `"warning":"Schedule saved, but reminders could not be updated"`)
	require.Equal(t, &plan, loadChore(t, db, chore.ID).PlannedFor)
}

func TestCancelledPlanDoesNotChangeSchedule(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	due, plan := noonIn(2), noonIn(3)
	chore := storeChore(t, db, chModel.Chore{IsActive: true, NextDueDate: &due, PlannedFor: &plan})
	body, err := json.Marshal(PlannedForReq{PlannedFor: json.RawMessage("null"), NextDueDate: &due, UpdatedAt: &chore.UpdatedAt})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, fmt.Sprintf("/chores/%d/plannedFor", chore.ID), bytes.NewReader(body))
	cancel()
	router.ServeHTTP(httptest.NewRecorder(), req)
	saved := loadChore(t, db, chore.ID)
	require.Equal(t, chore.SyncVersion, saved.SyncVersion)
	require.Equal(t, chore.PlannedFor, saved.PlannedFor)
}
