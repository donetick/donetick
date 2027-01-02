package notifier

import (
	"context"
	"testing"
	"time"

	awModel "donetick.com/core/internal/away/model"
	chModel "donetick.com/core/internal/chore/model"
	"donetick.com/core/internal/database/sqlitedb"
	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestQueuedNotificationsWhileAway(t *testing.T) {
	db, err := sqlitedb.Open("file:"+t.Name()+"?mode=memory&cache=shared", &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&awModel.Period{}, &chModel.Chore{}))
	const away, present, leaving, back = 1, 2, 3, 4
	now := time.Now().UTC()
	hour := func(n int) time.Time { return now.Add(time.Duration(n) * time.Hour) }
	returned := hour(-1)
	require.NoError(t, db.Create([]*awModel.Period{
		{CircleID: 1, UserID: away, StartAt: hour(-1), Status: awModel.StatusActive},
		{CircleID: 1, UserID: leaving, StartAt: hour(1), Status: awModel.StatusScheduled},
		{CircleID: 1, UserID: back, StartAt: hour(-2), ReturnAt: &returned, Status: awModel.StatusActive},
	}).Error)
	held := chModel.Chore{Name: "held", CircleID: 1, OnHold: true}
	require.NoError(t, db.Create(&held).Error)
	other := held.ID + 1

	s := &Scheduler{notificationRepo: nRepo.NewNotificationRepository(db)}
	for _, test := range []struct {
		event               string
		circle, user, chore int
		want                bool
	}{
		{"due", 1, away, other, true}, {"due", 1, present, other, false}, {"due", 1, present, held.ID, true},
		{"due", 1, leaving, other, false}, {"due", 1, back, other, false}, {"due", 2, away, other, false},
		{"on_assignment", 1, away, other, true}, {"daily_digest", 1, away, -1, true},
		{"nudge", 1, away, other, false}, {"on_pending_approval", 1, away, held.ID, false},
	} {
		notification := &nModel.NotificationDetails{Notification: nModel.Notification{CircleID: test.circle, UserID: test.user, ChoreID: test.chore}}
		check := s.newAwayCheck(context.Background(), []*nModel.NotificationDetails{notification})
		require.Equal(t, test.want, check.silences(notification, test.event), "%+v", test)
	}
}
