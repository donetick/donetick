package chore

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"donetick.com/core/logging"
)

// scheduleNextDueDate returns the next occurrence of a chore's recurrence,
// narrowed by its schedule bounds. A nil date means there is no next
// occurrence, which the repository turns into an archived chore.
func scheduleNextDueDate(ctx context.Context, chore *chModel.Chore, completedDate time.Time) (*time.Time, error) {
	next, err := rawNextDueDate(ctx, chore, completedDate)
	if err != nil || next == nil {
		return next, err
	}
	return applyScheduleBounds(ctx, chore, *next)
}

// setRotationAdvanceSlots records how many real recurrence slots the engine
// crossed to reach next. Seasonal bounds may skip many slots; those slots count
// for scheduled-occurrence rotation even though only one new open occurrence is
// created.
func setRotationAdvanceSlots(ctx context.Context, chore *chModel.Chore, next *time.Time) {
	chore.RotationAdvanceSlots = 1
	if chore.AssignmentRotation == nil || chore.AssignmentRotation.Mode != chModel.AssignmentRotationModeScheduledOccurrences || chore.NextDueDate == nil || next == nil {
		return
	}
	candidate := *chore.NextDueDate
	slots := 0
	for slots < 10000 {
		advanced, err := rawNextDueDate(ctx, sequenceStep(chore, candidate), candidate)
		if err != nil || advanced == nil || !advanced.After(candidate) {
			return
		}
		slots++
		candidate = *advanced
		if !candidate.Before(*next) {
			chore.RotationAdvanceSlots = slots
			return
		}
	}
}

// applyScheduleBounds returns nil once the stop date has passed, and otherwise
// keeps advancing through the real recurrence sequence until a candidate falls
// inside the active period. Advancing through the sequence — rather than
// snapping to the window boundary — keeps intervals from restarting and
// monthly/weekday anchors from moving.
func applyScheduleBounds(ctx context.Context, chore *chModel.Chore, next time.Time) (*time.Time, error) {
	bounds := chore.FrequencyMetadataV2.Bounds()
	if bounds == nil || !chModel.SupportsRecurrenceBounds(chore.FrequencyType) {
		utc := next.UTC()
		return &utc, nil
	}

	loc := choreLocation(ctx, chore)
	stopDay, hasStopDay := bounds.StopDay()
	// Adaptive has no fixed sequence to walk, and adaptive plus seasonal is
	// meaningless, so only the stop condition applies to it.
	clampPeriod := chore.FrequencyType != chModel.FrequencyTypeAdaptive

	candidate := next
	horizon := next.AddDate(10, 0, 0)
	for {
		if hasStopDay && chModel.CivilDay(candidate.In(loc)) > stopDay {
			return nil, nil
		}
		if !clampPeriod || bounds.InActivePeriod(candidate.In(loc)) {
			utc := candidate.UTC()
			return &utc, nil
		}

		advanced, err := rawNextDueDate(ctx, sequenceStep(chore, candidate), candidate)
		if err != nil {
			return nil, err
		}
		if advanced == nil || !advanced.After(candidate) || advanced.After(horizon) {
			// Fail open: a chore whose window we cannot reach keeps its
			// unclamped date rather than being archived.
			logging.FromContext(ctx).Error("no in-window occurrence found for chore",
				"chore_id", chore.ID, "next_due_date", next)
			utc := next.UTC()
			return &utc, nil
		}
		candidate = *advanced
	}
}

// scheduleChanged reports whether an edit changes the recurrence or its bounds,
// as opposed to only the current due date.
func scheduleChanged(oldChore *chModel.Chore, choreReq *ChoreReq) bool {
	return choreReq.FrequencyType != oldChore.FrequencyType ||
		*choreReq.Frequency != oldChore.Frequency ||
		!choreReq.FrequencyMetadata.SameRecurrence(oldChore.FrequencyMetadataV2)
}

// restartFinishedChore works out how a chore whose stop condition is already
// met continues once that condition is removed: on the next date of its own
// schedule that is not in the past. The due date is nil when the stop condition
// is not met and there is nothing to restart. history is newest first.
func restartFinishedChore(ctx context.Context, chore *chModel.Chore, completed int, history []*chModel.ChoreHistory, now time.Time) (*time.Time, error) {
	bounds := chore.FrequencyMetadataV2.Bounds()
	if bounds == nil || !chModel.SupportsRecurrenceBounds(chore.FrequencyType) {
		return nil, nil
	}
	limit := chore.FrequencyMetadataV2.CompletionLimit()
	stopDay, hasStopDay := bounds.StopDay()
	if limit == nil && !hasStopDay {
		return nil, nil
	}

	finished := limit != nil && completed >= *limit ||
		hasStopDay && chModel.CivilDay(now.In(choreLocation(ctx, chore))) > stopDay
	if !finished && (!hasStopDay || chore.NextDueDate != nil) {
		return nil, nil
	}
	pending, err := pendingOccurrence(ctx, chore, history, now)
	if err != nil {
		return nil, err
	}
	if !finished {
		// The stop date itself may still be ahead when the chore has already
		// had its last occurrence before it.
		next, err := applyScheduleBounds(ctx, chore, pending)
		if err != nil || next != nil {
			return nil, err
		}
	}

	if chore.NextDueDate != nil && pending.After(now) {
		return &pending, nil
	}
	for !pending.After(now) {
		advanced, err := rawNextDueDate(ctx, sequenceStep(chore, pending), pending)
		if err != nil {
			return nil, err
		}
		if advanced == nil || !advanced.After(pending) {
			// Adaptive has no fixed sequence to walk: once overdue, it is due now.
			pending = now
			break
		}
		pending = *advanced
	}
	restarted := *chore
	restarted.FrequencyMetadataV2 = chore.FrequencyMetadataV2.WithoutStop()
	return applyScheduleBounds(ctx, &restarted, pending)
}

// pendingOccurrence returns the occurrence a chore is waiting for, bounds aside.
// A finished chore no longer has a due date, so it is derived from the last time
// its schedule moved.
func pendingOccurrence(ctx context.Context, chore *chModel.Chore, history []*chModel.ChoreHistory, now time.Time) (time.Time, error) {
	if chore.NextDueDate != nil {
		return *chore.NextDueDate, nil
	}
	step := *chore
	performedAt := now
	for i, entry := range history {
		if entry.PerformedAt == nil {
			continue
		}
		if entry.Status == chModel.ChoreHistoryStatusRescheduled && entry.DueDate != nil {
			// An edit took this date away; it was never completed or skipped.
			return *entry.DueDate, nil
		}
		if entry.Status != chModel.ChoreHistoryStatusCompleted && entry.Status != chModel.ChoreHistoryStatusSkipped {
			continue
		}
		step.NextDueDate = entry.DueDate
		performedAt = *entry.PerformedAt
		if entry.Status == chModel.ChoreHistoryStatusSkipped && entry.DueDate != nil {
			performedAt = *entry.DueDate // as SkipChore schedules it
		}
		history = history[i+1:]
		break
	}

	var next *time.Time
	var err error
	if chore.FrequencyType == chModel.FrequencyTypeAdaptive {
		next, err = rawAdaptiveNextDueDate(&step, performedAt, history[:min(len(history), 5)])
	} else {
		next, err = rawNextDueDate(ctx, &step, performedAt)
	}
	if err != nil || next == nil {
		return now, err
	}
	return *next, nil
}

// sequenceStep anchors a copy of chore at candidate so the next raw occurrence
// continues the same sequence instead of restarting it from a completion.
func sequenceStep(chore *chModel.Chore, candidate time.Time) *chModel.Chore {
	step := *chore
	step.NextDueDate = &candidate
	step.IsRolling = false
	return &step
}

func rawNextDueDate(ctx context.Context, chore *chModel.Chore, completedDate time.Time) (*time.Time, error) {
	if chore.FrequencyType == "once" || chore.FrequencyType == "no_repeat" || chore.FrequencyType == "trigger" || chore.FrequencyType == "always" {
		return nil, nil
	}

	// Evaluate the whole schedule in the chore's own timezone. Doing the
	// arithmetic in UTC pins every recurrence to a fixed UTC hour, so the
	// local time of a chore shifts by an hour on daylight saving transitions
	// and stays wrong afterwards.
	// choreLocation falls back to time.UTC when no timezone is configured,
	// which keeps the behavior unchanged for chores created before
	// timezones were stored.
	loc := choreLocation(ctx, chore)

	var baseDate time.Time
	if chore.NextDueDate != nil {
		baseDate = chore.NextDueDate.In(loc)
	} else {
		baseDate = completedDate.In(loc)
	}
	if chore.IsRolling {
		baseDate = completedDate.In(loc)
	}

	// Handle time-based frequencies, ensure time is in the future
	if chore.FrequencyType == "day_of_the_month" || chore.FrequencyType == "days_of_the_week" || chore.FrequencyType == "interval" {
		t, err := time.Parse(time.RFC3339, chore.FrequencyMetadataV2.Time)
		if err != nil {
			log := logging.FromContext(ctx)
			log.Error("error parsing time in frequency metadata", "error", err, "chore_id", chore.ID)
			log.Warn("falling back to current time for next due date calculation")

			// fallback to use the next due date time if available:
			if chore.NextDueDate != nil {
				t = *chore.NextDueDate
			} else {
				t = time.Now().UTC()
			}

		}
		t = t.In(loc)
		// Note: for the one hour that a DST transition skips or repeats,
		// time.Date normalises to a neighboring instant. Go does not
		// guarantee which one, but it does not error either, so a chore
		// scheduled inside that hour still gets a valid due date.
		baseDate = time.Date(baseDate.Year(), baseDate.Month(), baseDate.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
	}

	// A non-rolling chore keeps its fixed schedule, so occurrences that were
	// already past when it was completed are passed over. A rolling one counts
	// from the completion and always moves a single period.
	passesOver := func(next time.Time) bool {
		return !chore.IsRolling && !next.After(completedDate)
	}

	switch chore.FrequencyType {
	case "daily", "weekly", "monthly", "yearly", "interval":
		unit, frequency := "", 1
		switch chore.FrequencyType {
		case "daily":
			unit = "days"
		case "weekly":
			unit = "weeks"
		case "monthly":
			unit = "months"
		case "yearly":
			unit = "years"
		default:
			unit, frequency = *chore.FrequencyMetadataV2.Unit, chore.Frequency
		}
		next, err := addInterval(baseDate, unit, frequency)
		if err != nil {
			return nil, err
		}
		// Each candidate is computed from the base date so month arithmetic
		// doesn't add up. Stop if one doesn't advance, as with a frequency of 0.
		for n := 2; passesOver(next); n++ {
			later, err := addInterval(baseDate, unit, n*frequency)
			if err != nil {
				return nil, err
			}
			if !later.After(next) {
				break
			}
			next = later
		}
		baseDate = next
	case "adaptive":
		// TODO: Implement a more sophisticated adaptive logic
		diff := completedDate.UTC().Sub(chore.NextDueDate.UTC())
		baseDate = completedDate.UTC().Add(diff)
	case "days_of_the_week":
		if len(chore.FrequencyMetadataV2.Days) == 0 {
			return nil, fmt.Errorf("days_of_the_week requires at least one day")
		}

		// Handle different week patterns
		weekPattern := chore.FrequencyMetadataV2.WeekPattern

		// Default to every_week if no pattern specified
		if weekPattern == nil || *weekPattern == "" || *weekPattern == "every_week" {
			// Find the next valid day of the week in the chore's timezone,
			// looking one more week ahead for each match that is passed over
			lastMatch := 0
			for i := 1; i <= lastMatch+7; i++ {
				nextDueDate := baseDate.AddDate(0, 0, i)
				nextDay := strings.ToLower(nextDueDate.Weekday().String())
				for _, day := range chore.FrequencyMetadataV2.Days {
					if strings.ToLower(*day) == nextDay {
						if passesOver(nextDueDate) {
							lastMatch = i
							break
						}
						// Convert back to UTC for storage
						nextDueDateUTC := nextDueDate.UTC()
						return &nextDueDateUTC, nil
					}
				}
			}
			return nil, fmt.Errorf("no matching day of the week found")
		}

		// Handle week_of_month pattern
		if *weekPattern == chModel.WeekPatternWeekOfMonth {
			occurrences := getOccurrences(chore.FrequencyMetadataV2)
			if len(occurrences) == 0 {
				return nil, fmt.Errorf("week_of_month requires at least one occurrence")
			}
			nextDueDate, err := findNextDueDateForOccurrencePattern(baseDate, chore.FrequencyMetadataV2.Days, occurrences, true)
			for err == nil && passesOver(*nextDueDate) {
				nextDueDate, err = findNextDueDateForOccurrencePattern(*nextDueDate, chore.FrequencyMetadataV2.Days, occurrences, true)
			}
			return toUTC(nextDueDate, err)
		}

		// Handle week_of_quarter pattern
		if *weekPattern == chModel.WeekPatternWeekOfQuarter {
			occurrences := getOccurrences(chore.FrequencyMetadataV2)
			if len(occurrences) == 0 {
				return nil, fmt.Errorf("week_of_quarter requires at least one occurrence")
			}
			nextDueDate, err := findNextDueDateForOccurrencePattern(baseDate, chore.FrequencyMetadataV2.Days, occurrences, false)
			for err == nil && passesOver(*nextDueDate) {
				nextDueDate, err = findNextDueDateForOccurrencePattern(*nextDueDate, chore.FrequencyMetadataV2.Days, occurrences, false)
			}
			return toUTC(nextDueDate, err)
		}

		return nil, fmt.Errorf("invalid week pattern: %s", *weekPattern)
	case "day_of_the_month":
		// for day of the month we need to pick the highest between completed date and next due date
		// when the chore is rolling. i keep forgetting so am writing a detail comment here:
		// if task due every 15 of jan, and you completed it on the 13 of jan( before the due date ) if we schedule from due date
		// we will go back to 15 of jan. so we need to pick the highest between the two dates specifically for day of the month
		if chore.IsRolling && chore.NextDueDate != nil {
			secondAfterDueDate := chore.NextDueDate.In(loc).Add(time.Second)
			if completedDate.Before(secondAfterDueDate) {
				baseDate = secondAfterDueDate
			}
		}
		if len(chore.FrequencyMetadataV2.Months) == 0 {
			return nil, fmt.Errorf("day_of_the_month requires at least one month")
		}
		// Ensure the day of the month is valid
		if chore.Frequency <= 0 || chore.Frequency > 31 {
			return nil, fmt.Errorf("invalid day of the month: %d", chore.Frequency)
		}

		// Find the next valid day of the month, considering the year
		currentMonth := int(baseDate.Month())

		var startFrom int
		if chore.NextDueDate != nil {
			due := chore.NextDueDate.In(loc)
			// The month it was due in is done, but only that year's: a rolling
			// chore can be completed in the same month a year or more later.
			if baseDate.Year() == due.Year() && baseDate.Month() == due.Month() {
				startFrom = 1
			}
		}

		// Start from 0 to check the current month first. The same month a year
		// on is included, for when this year's date is already behind us.
		for i := startFrom; i <= 12+startFrom; i++ {
			nextDueDate := baseDate.AddDate(0, i, 0)
			nextMonth := (currentMonth + i) % 12 // Use modulo to cycle through months
			if nextMonth == 0 {
				nextMonth = 12 // Adjust for December
			}

			// Ensure the target day exists in the month (e.g., Feb 30th is invalid)
			lastDayOfMonth := time.Date(nextDueDate.Year(), time.Month(nextMonth+1), 0, 0, 0, 0, 0, time.UTC).Day()
			targetDay := chore.Frequency
			if targetDay > lastDayOfMonth {
				targetDay = lastDayOfMonth
			}

			nextDueDate = time.Date(nextDueDate.Year(), time.Month(nextMonth), targetDay, nextDueDate.Hour(), nextDueDate.Minute(), 0, 0, loc)

			// Rolling skips the dates missed while the chore was open. As with
			// days_of_the_week, one on the day of completion counts as done.
			if chore.IsRolling && chModel.CivilDay(nextDueDate) <= chModel.CivilDay(baseDate) {
				continue
			}

			for _, month := range chore.FrequencyMetadataV2.Months {
				if strings.EqualFold(*month, time.Month(nextMonth).String()) {
					// Convert back to UTC for storage
					nextDueDateUTC := nextDueDate.UTC()
					return &nextDueDateUTC, nil
				}
			}
		}
		return nil, fmt.Errorf("no matching month found")
	default:
		return nil, fmt.Errorf("invalid frequency type: %s", chore.FrequencyType)
	}

	// Convert back to UTC for storage
	baseDateUTC := baseDate.UTC()
	return &baseDateUTC, nil
}

// choreLocation returns the time.Location a chore's schedule should be
// evaluated in. It falls back to UTC when no timezone is configured or when
// the configured timezone cannot be loaded, which preserves the previous
// behavior for chores created before timezones were stored.
func choreLocation(ctx context.Context, chore *chModel.Chore) *time.Location {
	if chore.FrequencyMetadataV2 == nil || chore.FrequencyMetadataV2.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(chore.FrequencyMetadataV2.Timezone)
	if err != nil {
		log := logging.FromContext(ctx)
		log.Error("error loading timezone from frequency metadata",
			"error", err,
			"timezone", chore.FrequencyMetadataV2.Timezone,
			"chore_id", chore.ID)
		return time.UTC
	}
	return loc
}

// toUTC normalises a computed due date to UTC for storage, passing through
// any error unchanged.
func toUTC(t *time.Time, err error) (*time.Time, error) {
	if err != nil || t == nil {
		return t, err
	}
	utc := t.UTC()
	return &utc, nil
}

// addInterval moves date forward by count units of an interval repeat.
func addInterval(date time.Time, unit string, count int) (time.Time, error) {
	switch unit {
	case "hours":
		return date.Add(time.Duration(count) * time.Hour), nil
	case "days":
		return date.AddDate(0, 0, count), nil
	case "weeks":
		return date.AddDate(0, 0, count*7), nil
	case "months":
		return date.AddDate(0, count, 0), nil
	case "years":
		return date.AddDate(count, 0, 0), nil
	default:
		return time.Time{}, fmt.Errorf("invalid frequency unit: %s", unit)
	}
}

// getOccurrences returns the occurrences from metadata, supporting both new and legacy formats
func getOccurrences(metadata *chModel.FrequencyMetadata) []string {
	// Prefer new Occurrences field
	if len(metadata.Occurrences) > 0 {
		occurrences := make([]string, len(metadata.Occurrences))
		for i, occ := range metadata.Occurrences {
			if *occ == -1 {
				occurrences[i] = "last"
			} else {
				occurrences[i] = fmt.Sprintf("%d", *occ)
			}
		}
		return occurrences
	}

	// Fall back to legacy WeekNumbers for backward compatibility
	if len(metadata.WeekNumbers) > 0 {
		occurrences := make([]string, len(metadata.WeekNumbers))
		for i, week := range metadata.WeekNumbers {
			occurrences[i] = fmt.Sprintf("%d", week)
		}
		return occurrences
	}

	return []string{}
}

// findNextDueDateForOccurrencePattern finds the next due date for occurrence-based patterns
// isMonthly: true for week_of_month, false for week_of_quarter
func findNextDueDateForOccurrencePattern(baseDate time.Time, days []*string, occurrences []string, isMonthly bool) (*time.Time, error) {
	// Convert days to a map for faster lookup
	dayMap := make(map[string]bool)
	for _, day := range days {
		dayMap[strings.ToLower(*day)] = true
	}

	// Convert occurrences to a map for faster lookup
	occurrenceMap := make(map[string]bool)
	for _, occ := range occurrences {
		occurrenceMap[strings.ToLower(occ)] = true
	}

	// Start searching from the next day
	currentDate := baseDate.AddDate(0, 0, 1)

	// Limit search to avoid infinite loops (search for up to 2 years)
	maxSearchDays := 730

	for i := 0; i < maxSearchDays; i++ {
		dayName := strings.ToLower(currentDate.Weekday().String())

		// Check if this day matches one of our target days
		if dayMap[dayName] {
			if isMonthly {
				// Calculate occurrence within month
				occurrence := getNthOccurrenceInMonth(currentDate, currentDate.Weekday())
				if occurrenceMap[fmt.Sprintf("%d", occurrence)] ||
					(occurrenceMap["last"] && isLastOccurrenceInMonth(currentDate, currentDate.Weekday())) {
					return &currentDate, nil
				}
			} else {
				// Calculate occurrence within quarter
				occurrence := getNthOccurrenceInQuarter(currentDate, currentDate.Weekday())
				if occurrenceMap[fmt.Sprintf("%d", occurrence)] ||
					(occurrenceMap["last"] && isLastOccurrenceInQuarter(currentDate, currentDate.Weekday())) {
					return &currentDate, nil
				}
			}
		}

		currentDate = currentDate.AddDate(0, 0, 1)
	}

	return nil, fmt.Errorf("no matching date found for the specified occurrence pattern")
}

// getNthOccurrenceInMonth returns which occurrence this is within the month (1-based)
func getNthOccurrenceInMonth(date time.Time, weekday time.Weekday) int {
	// Start from the first day of the month
	firstOfMonth := time.Date(date.Year(), date.Month(), 1, 0, 0, 0, 0, date.Location())

	// Count occurrences of this weekday up to the given date
	occurrence := 0
	for d := firstOfMonth; d.Before(date) || d.Equal(date); d = d.AddDate(0, 0, 1) {
		if d.Weekday() == weekday {
			occurrence++
		}
	}

	return occurrence
}

// isLastOccurrenceInMonth checks if this is the last occurrence of the weekday in the month
func isLastOccurrenceInMonth(date time.Time, weekday time.Weekday) bool {
	// Check if there's another occurrence of this weekday in the same month
	nextWeek := date.AddDate(0, 0, 7)
	return nextWeek.Month() != date.Month()
}

// getNthOccurrenceInQuarter returns which occurrence this is within the quarter (1-based)
func getNthOccurrenceInQuarter(date time.Time, weekday time.Weekday) int {
	// Get the first day of the quarter
	year := date.Year()
	month := int(date.Month())

	var quarterStartMonth int
	switch {
	case month <= 3:
		quarterStartMonth = 1 // Q1: Jan-Mar
	case month <= 6:
		quarterStartMonth = 4 // Q2: Apr-Jun
	case month <= 9:
		quarterStartMonth = 7 // Q3: Jul-Sep
	default:
		quarterStartMonth = 10 // Q4: Oct-Dec
	}

	firstOfQuarter := time.Date(year, time.Month(quarterStartMonth), 1, 0, 0, 0, 0, date.Location())

	// Count occurrences of this weekday up to the given date
	occurrence := 0
	for d := firstOfQuarter; d.Before(date) || d.Equal(date); d = d.AddDate(0, 0, 1) {
		if d.Weekday() == weekday {
			occurrence++
		}
	}

	return occurrence
}

// isLastOccurrenceInQuarter checks if this is the last occurrence of the weekday in the quarter
func isLastOccurrenceInQuarter(date time.Time, weekday time.Weekday) bool {
	// Check if there's another occurrence of this weekday in the same quarter
	nextWeek := date.AddDate(0, 0, 7)
	if nextWeek.Year() != date.Year() {
		return true
	}

	month := int(date.Month())
	nextMonth := int(nextWeek.Month())

	switch {
	case month <= 3 && nextMonth > 3:
		return true
	case month <= 6 && nextMonth > 6:
		return true
	case month <= 9 && nextMonth > 9:
		return true
	case month <= 12 && nextMonth > 12:
		return true
	}

	return false
}
func scheduleAdaptiveNextDueDate(ctx context.Context, chore *chModel.Chore, completedDate time.Time, history []*chModel.ChoreHistory) (*time.Time, error) {
	next, err := rawAdaptiveNextDueDate(chore, completedDate, history)
	if err != nil || next == nil {
		return next, err
	}
	return applyScheduleBounds(ctx, chore, *next)
}

func rawAdaptiveNextDueDate(chore *chModel.Chore, completedDate time.Time, history []*chModel.ChoreHistory) (*time.Time, error) {

	history = append([]*chModel.ChoreHistory{
		{
			PerformedAt: &completedDate,
		},
	}, history...)

	if len(history) < 2 {
		if chore.NextDueDate != nil {
			diff := completedDate.UTC().Sub(chore.NextDueDate.UTC())
			nextDueDate := completedDate.UTC().Add(diff)
			return &nextDueDate, nil
		}
		return nil, nil
	}

	var totalDelay float64
	var totalWeight float64
	decayFactor := 0.5 // Adjust this value to control the decay rate

	for i := 0; i < len(history)-1; i++ {
		// Skip entries with nil PerformedAt
		if history[i].PerformedAt == nil || history[i+1].PerformedAt == nil {
			continue
		}
		delay := history[i].PerformedAt.UTC().Sub(history[i+1].PerformedAt.UTC()).Seconds()
		weight := math.Pow(decayFactor, float64(i))
		totalDelay += delay * weight
		totalWeight += weight
	}

	// If no valid history entries, fall back to default behavior
	if totalWeight == 0 {
		if chore.NextDueDate != nil {
			diff := completedDate.UTC().Sub(chore.NextDueDate.UTC())
			nextDueDate := completedDate.UTC().Add(diff)
			return &nextDueDate, nil
		}
		return nil, nil
	}

	averageDelay := totalDelay / totalWeight
	nextDueDate := completedDate.UTC().Add(time.Duration(averageDelay) * time.Second)

	return &nextDueDate, nil
}
func RemoveAssigneeAndReassign(chore *chModel.Chore, userID int) {
	for i, assignee := range chore.Assignees {
		if assignee.UserID == userID {
			chore.Assignees = append(chore.Assignees[:i], chore.Assignees[i+1:]...)
			break
		}
	}

	// Handle no assignee strategy
	switch {
	case chore.AssignStrategy == chModel.AssignmentStrategyNoAssignee:
		chore.AssignedTo = nil // Set to nil to indicate no assignee
	case len(chore.Assignees) == 0:
		createdBy := chore.CreatedBy
		chore.AssignedTo = &createdBy
	default:
		userID := chore.Assignees[rand.Intn(len(chore.Assignees))].UserID
		chore.AssignedTo = &userID
	}
	chore.UpdatedAt = time.Now().UTC()
}

// firstDueDateOnSelectedWeekday returns due if it falls on one of days in loc,
// the chore's location, otherwise the first later selected day at the same
// wall-clock time.
func firstDueDateOnSelectedWeekday(due time.Time, days []*string, loc *time.Location) time.Time {
	dueInTimezone := due.In(loc)
	for i := 0; i < 7; i++ {
		candidate := dueInTimezone.AddDate(0, 0, i)
		weekday := strings.ToLower(candidate.Weekday().String())
		for _, day := range days {
			if day != nil && strings.ToLower(*day) == weekday {
				return candidate.UTC()
			}
		}
	}
	return due.UTC()
}

// HandOverToProjectOwner is used when the creator of a chore leaves the circle
// while the chore sits in a project that is private to or shared with selected
// members: the chore stays with the project and its owner takes over authorship
// and the leaving user's assignment, so it neither vanishes nor follows the
// leaving user into a circle where the project does not exist.
func HandOverToProjectOwner(chore *chModel.Chore, leavingUserID int, ownerID int) {
	kept := make([]chModel.ChoreAssignees, 0, len(chore.Assignees))
	for _, assignee := range chore.Assignees {
		if assignee.UserID != leavingUserID {
			kept = append(kept, assignee)
		}
	}
	chore.Assignees = kept
	if chore.AssignStrategy == chModel.AssignmentStrategyNoAssignee {
		chore.AssignedTo = nil
	} else {
		if len(chore.Assignees) == 0 {
			chore.Assignees = append(chore.Assignees, chModel.ChoreAssignees{ChoreID: chore.ID, UserID: ownerID})
		}
		if chore.AssignedTo == nil || *chore.AssignedTo == leavingUserID {
			owner := ownerID
			chore.AssignedTo = &owner
		}
	}
	// Completion actions may only change Things of the chore's owner, and the
	// leaving user's Things don't carry over to the new one.
	chore.CompletionActions = nil
	chore.CreatedBy = ownerID
	chore.UpdatedBy = ownerID
	chore.UpdatedAt = time.Now().UTC()
}
