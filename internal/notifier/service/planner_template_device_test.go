package service

import (
	"context"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	cRepo "donetick.com/core/internal/circle/repo"
	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
)

// templateChore is an assigned chore whose only reminder is a template at the
// due time. The due date stays in the future so the planner does not skip it.
func templateChore(user *uModel.User) *chModel.Chore {
	due := time.Now().UTC().Add(30 * time.Minute)
	return &chModel.Chore{
		Name:         "Template reminder",
		CircleID:     user.CircleID,
		AssignedTo:   &user.ID,
		CreatedBy:    user.ID,
		IsActive:     true,
		Notification: true,
		NextDueDate:  &due,
		NotificationMetadataV2: &chModel.NotificationMetadata{
			Templates: []*chModel.NotificationTemplate{
				{Value: 0, Unit: chModel.NotificationTemplateUnitMinute},
			},
		},
	}
}

func TestTemplateReminderReachesMobileOnlyDevice(t *testing.T) {
	// A phone registered with the app has a device token and no legacy
	// user_notification_targets row. Scheduling that reminder used to store
	// notification type 0, which the sender logs as unknown and never pushes.
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	planner := NewNotificationPlanner(nRepo.NewNotificationRepository(db), cRepo.NewCircleRepository(db), ur, dr)

	chore := templateChore(user)
	require.NoError(t, db.Create(chore).Error)
	require.NoError(t, db.First(chore, chore.ID).Error)

	require.True(t, planner.GenerateNotifications(ctx, chore))

	var rows []nModel.Notification
	require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, nModel.NotificationPlatformFCM, rows[0].TypeID)
	require.Equal(t, "fcm-token-1", rows[0].TargetID)
	require.Equal(t, user.ID, rows[0].UserID)
	require.Equal(t, "due", rows[0].RawEvent["type"])
}

func TestTemplateReminderKeepsThirdPartyChannelBesideDevices(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	require.NoError(t, db.Create(&uModel.UserNotificationTarget{
		UserID: user.ID, Type: nModel.NotificationPlatformTelegram, TargetID: "chat-9",
	}).Error)
	planner := NewNotificationPlanner(nRepo.NewNotificationRepository(db), cRepo.NewCircleRepository(db), ur, dr)

	chore := templateChore(user)
	require.NoError(t, db.Create(chore).Error)
	require.NoError(t, db.First(chore, chore.ID).Error)
	require.True(t, planner.GenerateNotifications(ctx, chore))

	var rows []nModel.Notification
	require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&rows).Error)
	require.Len(t, rows, 2)
	got := map[nModel.NotificationPlatform]string{}
	for _, row := range rows {
		got[row.TypeID] = row.TargetID
	}
	require.Equal(t, "fcm-token-1", got[nModel.NotificationPlatformFCM])
	require.Equal(t, "chat-9", got[nModel.NotificationPlatformTelegram])
}

func TestAnyoneTemplateReminderReachesMobileOnlyDevice(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	planner := NewNotificationPlanner(nRepo.NewNotificationRepository(db), cRepo.NewCircleRepository(db), ur, dr)

	chore := templateChore(user)
	chore.AssignedTo = nil
	chore.AssignStrategy = chModel.AssignmentStrategyNoAssignee
	require.NoError(t, db.Create(chore).Error)
	require.NoError(t, db.First(chore, chore.ID).Error)

	require.True(t, planner.GenerateNotifications(ctx, chore))

	var rows []nModel.Notification
	require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, nModel.NotificationPlatformFCM, rows[0].TypeID)
	require.Equal(t, "fcm-token-1", rows[0].TargetID)
}

func TestTemplateReminderWithoutDeviceOrLegacyTargetIsNotQueued(t *testing.T) {
	_, db, ur, dr := newDigestTestPlanner(t)
	ctx := context.Background()
	user := seedUserWithChores(t, db, ur, dr, time.Now().UTC())
	require.NoError(t, db.Where("user_id = ?", user.ID).Delete(&uModel.UserDeviceToken{}).Error)
	planner := NewNotificationPlanner(nRepo.NewNotificationRepository(db), cRepo.NewCircleRepository(db), ur, dr)

	chore := templateChore(user)
	require.NoError(t, db.Create(chore).Error)
	require.NoError(t, db.First(chore, chore.ID).Error)
	require.True(t, planner.GenerateNotifications(ctx, chore))

	var count int64
	require.NoError(t, db.Model(&nModel.Notification{}).Where("chore_id = ?", chore.ID).Count(&count).Error)
	require.Zero(t, count)
}
