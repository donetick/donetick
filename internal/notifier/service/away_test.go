package service

import (
	"context"
	"testing"
	"time"

	awModel "donetick.com/core/internal/away/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
)

func TestNoDigestWhileAway(t *testing.T) {
	planner, db, ur, dr := newDigestTestPlanner(t)
	ctx, now := context.Background(), time.Now().UTC()
	user := seedUserWithChores(t, db, ur, dr, now)
	require.NoError(t, ur.UpsertNotificationPreference(ctx, &uModel.UserNotificationPreference{
		UserID: user.ID, Profile: uModel.NotificationProfileCustom,
		Overrides: uModel.NotificationOverrides{uModel.NotificationEventDailyDigest: true, uModel.NotificationEventWeeklyDigest: false},
	}))
	require.NoError(t, db.Table("user_notification_preferences").Where("user_id = ?", user.ID).Update("digest_hour", now.Hour()).Error)
	period := awModel.Period{CircleID: user.CircleID, UserID: user.ID, StartDate: "2026-01-01", Timezone: "UTC", StartAt: now.Add(-time.Hour), Status: awModel.StatusActive}
	require.NoError(t, db.Create(&period).Error)

	sent, err := planner.GenerateDueDigests(ctx, now)
	require.NoError(t, err)
	require.Zero(t, sent)
	require.NoError(t, db.Model(&period).Update("status", awModel.StatusEnded).Error)
	sent, err = planner.GenerateDueDigests(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, sent)
}
