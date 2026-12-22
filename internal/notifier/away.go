package notifier

import (
	"context"
	"time"

	awModel "donetick.com/core/internal/away/model"
	nModel "donetick.com/core/internal/notifier/model"
	nps "donetick.com/core/internal/notifier/service"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
)

// awayCheck decides, right before sending, whether somebody being away silences a
// notification that was queued earlier.
type awayCheck struct {
	now       time.Time
	calendars map[int]*awModel.Calendar
	onHold    map[int]bool
}

// newAwayCheck loads what silences needs. What cannot be loaded silences nothing:
// dropping reminders over a transient database error would be worse.
func (s *Scheduler) newAwayCheck(c context.Context, notifications []*nModel.NotificationDetails) awayCheck {
	check := awayCheck{now: time.Now().UTC(), calendars: map[int]*awModel.Calendar{}}
	choreIDs := make([]int, 0, len(notifications))
	for _, notification := range notifications {
		if notification.ChoreID > 0 {
			choreIDs = append(choreIDs, notification.ChoreID)
		}
		if _, loaded := check.calendars[notification.CircleID]; loaded {
			continue
		}
		calendar, err := s.notificationRepo.WhoIsAway(c, notification.CircleID)
		if err != nil {
			logging.FromContext(c).Errorw("Error loading who is away, sending anyway", "error", err, "circle_id", notification.CircleID)
		}
		check.calendars[notification.CircleID] = calendar
	}
	onHold, err := s.notificationRepo.ChoresOnHold(c, choreIDs)
	if err != nil {
		logging.FromContext(c).Errorw("Error loading tasks on hold, sending anyway", "error", err)
	}
	check.onHold = onHold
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
	calendar := a.calendars[notification.CircleID]
	return calendar != nil && calendar.AwayFor(notification.UserID, notification.ChoreID, nil, a.now) != nil
}
