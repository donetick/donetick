package notifier

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database"
	"donetick.com/core/internal/database/sqlitedb"
	dRepo "donetick.com/core/internal/device/repo"
	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	nps "donetick.com/core/internal/notifier/service"
	"donetick.com/core/internal/notifier/service/fcm"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestReminderCompatibility(t *testing.T) {
	for _, tc := range []struct {
		platform, version string
		want              bool
	}{
		{"android", "1.2.90 (111)", true}, {"ios", "1.2.90 (111)", true},
		{"android", "1.2.100 (121)", true}, {"ios", "1.10.0 (200)", true},
		{"android", "1.2.89 (110)", false}, {"android", "1.2.9 (999)", false},
		{"ios", "1.2.90 (110)", false}, {"android", "1.2.90", false},
		{"android", "1.2.90-beta (111)", false}, {"android", "1.2.90 (111) extra", false},
		{"android", "", false}, {"ios", "web", false}, {"web", "1.2.90 (111)", false},
		{"", "1.2.90 (111)", false},
	} {
		require.Equal(t, tc.want, supportsReminderActions(tc.platform, tc.version), "%s %q", tc.platform, tc.version)
	}
}

func TestReminderPlannerToFCM(t *testing.T) {
	ctx := t.Context()
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "reminders.db"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))
	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	dr := dRepo.NewDeviceRepository(db, cfg)
	nr := nRepo.NewNotificationRepository(db)
	planner := nps.NewNotificationPlanner(nr, cRepo.NewCircleRepository(db), uRepo.NewUserRepository(db, cfg), dr)
	circle := &cModel.Circle{Name: "Home"}
	require.NoError(t, db.Create(circle).Error)
	user := &uModel.User{Username: "alice", CircleID: circle.ID}
	require.NoError(t, db.Create(user).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: user.ID, CircleID: circle.ID, IsActive: true}).Error)
	register := func(token, platform, version string) {
		require.NoError(t, dr.RegisterDeviceToken(ctx, &uModel.UserDeviceToken{
			UserID: user.ID, DeviceID: token, Token: token, Platform: platform, AppVersion: version,
		}))
	}
	register("upgrade", "android", "1.2.89 (110)")
	register("iphone", "ios", "1.2.90 (111)")
	register("legacy", "android", "")
	register("removed", "android", "1.2.90 (111)")
	due := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Millisecond)
	planned := due.Add(-24 * time.Hour)
	chore := &chModel.Chore{ID: 42, Name: "Recycling", CircleID: circle.ID, AssignedTo: &user.ID, IsActive: true, Notification: true,
		NextDueDate: &due, PlannedFor: &planned, SyncVersion: 123,
		NotificationMetadataV2: &chModel.NotificationMetadata{Templates: []*chModel.NotificationTemplate{
			{Value: -1, Unit: chModel.NotificationTemplateUnitHour},
			{Value: 0, Unit: chModel.NotificationTemplateUnitHour},
			{Value: 1, Unit: chModel.NotificationTemplateUnitHour},
		}},
	}
	require.NoError(t, db.Create(chore).Error)
	// A push-only account has no user_notification_targets row.
	require.True(t, planner.GenerateNotifications(ctx, chore))
	var count int64
	require.NoError(t, db.Model(&nModel.Notification{}).Count(&count).Error)
	require.EqualValues(t, 9, count) // Eight pushes and the original advance row.
	// An Anyone chore must also reach a member without a legacy target.
	require.NoError(t, db.Model(chore).Update("assigned_to", nil).Error)
	chore.AssignedTo = nil
	require.True(t, planner.GenerateNotifications(ctx, chore))
	require.NoError(t, db.Model(&nModel.Notification{}).Where("type = ?", nModel.NotificationPlatformFCM).Count(&count).Error)
	require.EqualValues(t, 8, count)

	// An existing legacy FCM target must not double the due reminders.
	require.NoError(t, db.Create(&uModel.UserNotificationTarget{UserID: user.ID, Type: nModel.NotificationPlatformFCM, TargetID: "iphone"}).Error)
	require.True(t, planner.GenerateNotifications(ctx, chore))
	register("upgrade", "android", "1.2.90 (111)")
	require.NoError(t, dr.UnregisterDeviceTokenByToken(ctx, user.ID, "removed"))
	// Make the queued rows visible to the scheduler without waiting or sending.
	require.NoError(t, db.Model(&nModel.Notification{}).Where("chore_id = ?", chore.ID).Update("scheduled_for", time.Now().UTC().Add(-time.Minute)).Error)
	rows, err := nr.GetPendingNotification(ctx, time.Hour)
	require.NoError(t, err)
	require.Len(t, rows, 9)
	seen := map[string]int{}
	for _, row := range rows {
		event := row.RawEvent["type"].(string)
		seen[row.TargetID+"/"+event]++
		if row.TargetID == "removed" {
			require.False(t, prepareReminder(row))
			continue
		}
		require.True(t, prepareReminder(row))
		msg, err := fcm.BuildMessage(row)
		require.NoError(t, err)
		require.Equal(t, row.TargetID, msg.Token)
		if row.TargetID == "legacy" || event == "pre_due" {
			require.NotNil(t, msg.Notification)
			require.Equal(t, row.Text, msg.Notification.Body)
			require.Equal(t, "donetick_notifications", msg.Android.Notification.ChannelID)
			require.Empty(t, msg.APNS.Payload.Aps.Category)
			require.Empty(t, msg.Data)
			continue
		}
		kind, body := "chore_due", "Due now"
		if event == "overdue" {
			kind, body = "overdue_followup", "Overdue"
		}
		require.Equal(t, map[string]string{
			"type": kind, "title": chore.Name, "body": body, "choreId": strconv.Itoa(chore.ID),
			"userId": strconv.Itoa(user.ID), "syncVersion": "123", "nextDueDate": due.Format(time.RFC3339Nano),
		}, msg.Data)
		wire, err := json.Marshal(msg)
		require.NoError(t, err)
		if row.TargetID == "upgrade" {
			require.Nil(t, msg.Notification)
			require.Nil(t, msg.Android.Notification)
			require.Equal(t, "high", msg.Android.Priority)
			require.NotContains(t, string(wire), `"notification":`)
			require.Nil(t, msg.APNS)
		} else {
			require.Contains(t, string(wire), `"category":"DONETICK_DUE"`)
			require.Equal(t, chore.Name, msg.APNS.Payload.Aps.Alert.Title)
			require.Equal(t, body, msg.APNS.Payload.Aps.Alert.Body)
			require.Equal(t, "default", msg.APNS.Payload.Aps.Sound)
		}
	}
	require.Equal(t, 1, seen["iphone/pre_due"])
	for _, token := range []string{"upgrade", "iphone", "removed", "legacy"} {
		require.Equal(t, 1, seen[token+"/due"])
		require.Equal(t, 1, seen[token+"/overdue"])
	}
}

func TestUnrelatedPushAndIncompleteReminderStayVisible(t *testing.T) {
	for _, event := range []string{"on_assignment", "pre_due", "due", "overdue"} {
		id := 1
		row := &nModel.NotificationDetails{DeviceRegistrationID: &id, DevicePlatform: "android", DeviceAppVersion: "1.2.90 (111)",
			Notification: nModel.Notification{TypeID: nModel.NotificationPlatformFCM, ChoreID: 42, UserID: 7, TargetID: "token",
				RawEvent: nModel.JSONB{"type": event, "name": "Recycle", "registered_device": true, "sync_version": "123", "due_date": "invalid",
					"payload": map[string]any{"title": "Original", "body": "Body", "data": map[string]string{"type": event}}},
			}}
		if event == "on_assignment" || event == "pre_due" {
			row.RawEvent["due_date"] = "2026-12-29T18:00:00Z"
		}
		require.True(t, prepareReminder(row))
		msg, err := fcm.BuildMessage(row)
		require.NoError(t, err)
		require.Equal(t, "Original", msg.Notification.Title)
		require.Equal(t, map[string]string{"type": event}, msg.Data)
		require.NotNil(t, msg.Android.Notification)
		require.Empty(t, msg.APNS.Payload.Aps.Category)
	}
}
