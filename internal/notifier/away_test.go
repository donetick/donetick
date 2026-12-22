package notifier

import (
	"testing"
	"time"

	awModel "donetick.com/core/internal/away/model"
	nModel "donetick.com/core/internal/notifier/model"
	"github.com/stretchr/testify/require"
)

func TestQueuedNotificationsWhileAway(t *testing.T) {
	const away, present, kept, held = 1, 2, 10, 11
	now := time.Now().UTC()
	check := awayCheck{now: now, onHold: map[int]bool{held: true}, calendars: map[int]*awModel.Calendar{
		1: awModel.NewCalendar([]*awModel.Period{{UserID: away, StartAt: now.Add(-time.Hour), Status: awModel.StatusActive,
			Choices: []awModel.Choice{{ChoreID: kept, UserID: away, Action: awModel.ActionKeep}}}}),
	}}
	for _, test := range []struct {
		event       string
		user, chore int
		want        bool
	}{
		{"due", away, 12, true}, {"due", away, kept, false}, {"due", present, 12, false}, {"due", present, held, true},
		{"on_assignment", away, 12, true}, {"daily_digest", away, -1, true}, {"nudge", away, 12, false}, {"on_pending_approval", away, held, false},
	} {
		got := check.silences(&nModel.NotificationDetails{Notification: nModel.Notification{CircleID: 1, UserID: test.user, ChoreID: test.chore}}, test.event)
		require.Equal(t, test.want, got, "%+v", test)
	}
}
