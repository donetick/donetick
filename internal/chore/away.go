package chore

import (
	"context"
	"time"

	"donetick.com/core/internal/away"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	nps "donetick.com/core/internal/notifier/service"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
)

// maxReturnSteps bounds the walk to the return day. An hourly task gets through
// more than ten years.
const maxReturnSteps = 100000

// ReturnDueDate decides when a task that waited for somebody is due once they are
// back: the next date of its own sequence when that is within the first week,
// otherwise the return day at its usual time, or the day after when that time has
// already passed.
func ReturnDueDate(ctx context.Context, chore *chModel.Chore, returnAt, returnDay time.Time) time.Time {
	if next := nextOccurrenceFrom(ctx, chore, returnAt); next != nil && next.Before(returnDay.AddDate(0, 0, 7)) {
		return next.UTC()
	}
	loc := returnDay.Location()
	if chore.FrequencyMetadataV2 != nil && chore.FrequencyMetadataV2.Timezone != "" {
		loc = choreLocation(ctx, chore)
	}
	usual := chore.NextDueDate.In(loc)
	for day := 0; ; day++ {
		due := time.Date(returnDay.Year(), returnDay.Month(), returnDay.Day()+day, usual.Hour(), usual.Minute(), usual.Second(), 0, loc)
		if !due.Before(returnAt) {
			return due.UTC()
		}
	}
}

// nextOccurrenceFrom walks the real sequence, so intervals and month days keep
// their anchor, and returns nil when there is no fixed sequence or it has ended.
func nextOccurrenceFrom(ctx context.Context, chore *chModel.Chore, from time.Time) *time.Time {
	if chore.FrequencyType == chModel.FrequencyTypeAdaptive {
		return nil
	}
	candidate := *chore.NextDueDate
	for step := 0; step < maxReturnSteps; step++ {
		next, err := scheduleNextDueDate(ctx, sequenceStep(chore, candidate), candidate)
		if err != nil {
			logging.FromContext(ctx).Errorw("Failed to find the next occurrence after a return", "error", err, "chore_id", chore.ID)
			return nil
		}
		if next == nil || !next.After(candidate) {
			return nil
		}
		if !next.Before(from) {
			return next
		}
		candidate = *next
	}
	return nil
}

// settleAway applies who is away to a task that was just changed. It returns the
// task as userID should now see it, and whether anything about it changed.
func settleAway(ctx context.Context, service *away.Service, repo *chRepo.ChoreRepository, current *chModel.Chore, previousAssignee *int, user *uModel.User) (*chModel.Chore, bool) {
	if !service.Settle(ctx, current.CircleID, current.ID) {
		return current, false
	}
	settled, err := repo.GetChore(ctx, current.ID, user.ID, current.CircleID)
	if err != nil {
		// Finishing a task ends a cover's temporary access to it, so they get the
		// task as they left it and everybody else hears about the rest.
		service.Announce(ctx, current.ID, previousAssignee, user)
		return current, false
	}
	return settled, true
}

// settleReminders is settleAway for changes that do not plan notifications
// themselves: it does so only when somebody being away made a difference.
func settleReminders(ctx context.Context, service *away.Service, repo *chRepo.ChoreRepository, planner *nps.NotificationPlanner, current *chModel.Chore, previousAssignee *int, user *uModel.User) *chModel.Chore {
	settled, changed := settleAway(ctx, service, repo, current, previousAssignee, user)
	if changed {
		planner.GenerateChoreNotifications(ctx, settled, previousAssignee, user.ID)
	}
	return settled
}
