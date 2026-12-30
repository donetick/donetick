package chore

import (
	"context"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"donetick.com/core/logging"
)

// maxReturnSteps bounds the walk to the return day. An hourly task gets through
// more than ten years.
const maxReturnSteps = 100000

// ReturnDueDate decides when a task whose date passed while everybody was away is
// due: the next date of its own sequence when that is within a week, otherwise
// today at its usual time, or tomorrow when that time has already passed.
func ReturnDueDate(ctx context.Context, chore *chModel.Chore, now time.Time) time.Time {
	loc := choreLocation(ctx, chore)
	today := now.In(loc)
	usual := chore.NextDueDate.In(loc)
	at := func(day int) time.Time {
		return time.Date(today.Year(), today.Month(), today.Day()+day, usual.Hour(), usual.Minute(), usual.Second(), 0, loc)
	}
	if next := nextOccurrenceFrom(ctx, chore, now); next != nil && next.Before(at(7)) {
		return next.UTC()
	}
	if due := at(0); !due.Before(now) {
		return due.UTC()
	}
	return at(1).UTC()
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
