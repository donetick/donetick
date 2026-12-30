package notifier

import (
	"context"
	"time"

	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	nps "donetick.com/core/internal/notifier/service"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
)

// awayCheck decides, right before sending, whether somebody being away silences a
// notification.
type awayCheck struct {
	away   map[nRepo.CircleUser]bool
	onHold map[int]bool
}

// newAwayCheck loads what silences needs. What cannot be loaded silences nothing:
// dropping reminders over a transient database error would be worse.
func (s *Scheduler) newAwayCheck(c context.Context, notifications []*nModel.NotificationDetails) awayCheck {
	var check awayCheck
	if len(notifications) == 0 {
		return check
	}
	choreIDs := make([]int, 0, len(notifications))
	for _, notification := range notifications {
		choreIDs = append(choreIDs, notification.ChoreID)
	}
	var err error
	if check.away, err = s.notificationRepo.WhoIsAway(c, time.Now().UTC()); err != nil {
		logging.FromContext(c).Errorw("Error loading who is away, sending anyway", "error", err)
	}
	if check.onHold, err = s.notificationRepo.ChoresOnHold(c, choreIDs); err != nil {
		logging.FromContext(c).Errorw("Error loading tasks on hold, sending anyway", "error", err)
	}
	return check
}

func (a awayCheck) silences(notification *nModel.NotificationDetails, eventType string) bool {
	switch nps.EventType(eventType) {
	case nps.EventTypePreDue, nps.EventTypeDue, nps.EventTypeOverdue:
		if a.onHold[notification.ChoreID] {
			return true
		}
	case nps.EventTypeOnAssignment, nps.EventType(uModel.NotificationEventDailyDigest), nps.EventType(uModel.NotificationEventWeeklyDigest):
	default:
		return false // Approval requests, nudges and the like still arrive.
	}
	return a.away[nRepo.CircleUser{CircleID: notification.CircleID, UserID: notification.UserID}]
}
