package service

import (
	"context"
	"errors"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	stModel "donetick.com/core/internal/subtask/model"
	stRepo "donetick.com/core/internal/subtask/repo"
	syncModel "donetick.com/core/internal/sync/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestChorePlanningRejectsOutOfOrderAssignment(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	first := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	second := &uModel.User{Username: "bob", CircleID: first.CircleID}
	require.NoError(t, db.Create(second).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: second.ID, CircleID: first.CircleID, IsActive: true}).Error)
	require.NoError(t, dr.RegisterDeviceToken(ctx, &uModel.UserDeviceToken{
		UserID: second.ID, DeviceID: "bob-device", Token: "bob-token", Platform: "ios",
	}))
	planner := NewNotificationPlanner(nRepo.NewNotificationRepository(db), cRepo.NewCircleRepository(db), ur, dr)
	old := &chModel.Chore{Name: "Assigned task", CircleID: first.CircleID, AssignedTo: &first.ID, IsActive: true}
	require.NoError(t, db.Create(old).Error)
	require.NoError(t, db.Model(&chModel.Chore{}).Where("id = ?", old.ID).Updates(map[string]interface{}{
		"assigned_to": second.ID, "sync_version": old.SyncVersion + 1,
	}).Error)
	var current chModel.Chore
	require.NoError(t, db.First(&current, old.ID).Error)

	// The newer request finishes planning before the older background job runs.
	require.True(t, planner.GenerateChoreNotifications(ctx, &current, &first.ID, 0))
	require.True(t, planner.GenerateChoreNotifications(ctx, old, nil, 0))
	// Reminder-only callers must not delete the newer assignment either.
	require.True(t, planner.GenerateNotifications(ctx, old))
	var rows []nModel.Notification
	require.NoError(t, db.Where("chore_id = ?", old.ID).Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, second.ID, rows[0].UserID)
	require.Equal(t, "bob-token", rows[0].TargetID)
}

func TestChorePlanningSerializesMutationDuringPlanning(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	nr := nRepo.NewNotificationRepository(db)
	planner := NewNotificationPlanner(nr, cRepo.NewCircleRepository(db), ur, dr)
	old := &chModel.Chore{Name: "Assigned task", CircleID: user.CircleID, AssignedTo: &user.ID, IsActive: true}
	require.NoError(t, db.Create(old).Error)

	entered := make(chan struct{})
	release := make(chan struct{})
	oldDone := make(chan bool, 1)
	go func() {
		oldDone <- planner.planCurrentChore(ctx, old, func() bool {
			close(entered)
			<-release
			return planner.generateAssignmentNotification(ctx, old, nil, 0)
		})
	}()
	<-entered
	// The task changes after the old job's revision check, but before insertion.
	err := db.Model(&chModel.Chore{}).Where("id = ?", old.ID).Updates(map[string]interface{}{
		"assigned_to": nil, "sync_version": old.SyncVersion + 1,
	}).Error
	var current chModel.Chore
	if err == nil {
		err = db.First(&current, old.ID).Error
	}
	newDone := make(chan bool, 1)
	go func() { newDone <- planner.GenerateChoreNotifications(ctx, &current, &user.ID, 0) }()
	var finishedEarly bool
	select {
	case <-newDone:
		finishedEarly = true
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	require.True(t, <-oldDone)
	require.NoError(t, err)
	require.False(t, finishedEarly, "the newer job must wait for the older plan to finish")
	require.True(t, <-newDone)
	var rows []nModel.Notification
	require.NoError(t, db.Where("chore_id = ?", old.ID).Find(&rows).Error)
	require.Empty(t, rows, "the newer job must clean up the old assignment after it finishes")
}

func TestChorePlanningPreservesApprovalOnEditAndClearsOnResolution(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	nr := nRepo.NewNotificationRepository(db)
	planner := NewNotificationPlanner(nr, cRepo.NewCircleRepository(db), ur, dr)
	require.NoError(t, db.Model(&cModel.UserCircle{}).Where("user_id = ? AND circle_id = ?", user.ID, user.CircleID).
		Update("role", cModel.UserRoleAdmin).Error)
	chore := &chModel.Chore{Name: "Awaiting approval", CircleID: user.CircleID, IsActive: true,
		Status: chModel.ChoreStatusPendingApproval}
	require.NoError(t, db.Create(chore).Error)
	require.NoError(t, nr.BatchInsertNotifications([]*nModel.Notification{{
		ChoreID: chore.ID, UserID: user.ID, TypeID: nModel.NotificationPlatformTelegram,
		RawEvent: nModel.JSONB{"type": "on_pending_approval"},
	}}))
	require.NoError(t, db.Model(chore).Update("name", "Edited while awaiting approval").Error)
	require.NoError(t, db.First(chore, chore.ID).Error)
	require.True(t, planner.GenerateChoreNotifications(ctx, chore, nil, 0))
	var count int64
	require.NoError(t, db.Model(&nModel.Notification{}).Where("chore_id = ?", chore.ID).Count(&count).Error)
	require.EqualValues(t, 1, count)

	require.NoError(t, db.Model(chore).Update("status", chModel.ChoreStatusNoStatus).Error)
	require.NoError(t, db.First(chore, chore.ID).Error)
	require.True(t, planner.GenerateChoreNotifications(ctx, chore, nil, 0))
	require.NoError(t, db.Model(&nModel.Notification{}).Where("chore_id = ?", chore.ID).Count(&count).Error)
	require.Zero(t, count)
}

func TestReminderFailureDoesNotLoseAssignmentOrPreviousQueue(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{"success", false}, {"failure", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db, ur, dr := newDigestTestPlanner(t)
			user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
			planner := NewNotificationPlanner(nRepo.NewNotificationRepository(db), cRepo.NewCircleRepository(db), ur, dr)
			chore := choreDueTomorrow()
			chore.ID = 0
			chore.IsActive = true
			chore.CircleID = user.CircleID
			chore.AssignedTo = &user.ID
			require.NoError(t, db.Create(chore).Error)
			old := &nModel.Notification{ChoreID: chore.ID, UserID: user.ID, Text: "old", RawEvent: nModel.JSONB{"type": "due"}}
			require.NoError(t, db.Create(old).Error)
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail_reminders", func(tx *gorm.DB) {
				rows, ok := tx.Statement.Dest.(*[]*nModel.Notification)
				if !ok || len(*rows) == 0 || (*rows)[0].RawEvent["type"] != EventTypeDue {
					return
				}
				if tc.fail {
					tx.AddError(errors.New("failed reminder insert"))
				}
			}))
			ok := planner.GenerateChoreNotifications(t.Context(), chore, nil, 0)
			require.Equal(t, !tc.fail, ok)
			var rows []nModel.Notification
			require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&rows).Error)
			require.Len(t, rows, 2)
			var assignments, reminders int
			for _, row := range rows {
				switch row.RawEvent["type"] {
				case "on_assignment":
					assignments++
				case "due":
					reminders++
					if ok {
						require.True(t, row.ScheduledFor.Equal(*chore.NextDueDate))
					} else {
						require.Equal(t, old.ID, row.ID)
					}
				}
			}
			require.Equal(t, 1, assignments)
			require.Equal(t, 1, reminders)
		})
	}
}

// Ticking a subtask moves the chore's sync version but plans nothing itself, so it
// must not make a plan that is about to run look outdated.
func TestChorePlanningSurvivesSubtaskChange(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	require.NoError(t, db.AutoMigrate(&stModel.SubTask{}, &syncModel.SyncCursor{}))
	nr := nRepo.NewNotificationRepository(db)
	chore := &chModel.Chore{Name: "Task", CircleID: user.CircleID, AssignedTo: &user.ID, IsActive: true}
	require.NoError(t, db.Create(chore).Error)
	step := &stModel.SubTask{ChoreID: chore.ID, Name: "step"}
	require.NoError(t, db.Create(step).Error)

	now := time.Now().UTC()
	version, err := stRepo.NewSubTasksRepository(db).UpdateSubTaskStatus(ctx, user.ID, chore.ID, step.ID, &now)
	require.NoError(t, err)
	require.Greater(t, version, chore.SyncVersion)
	current, err := nr.IsCurrentChore(ctx, chore)
	require.NoError(t, err)
	require.True(t, current)
}
