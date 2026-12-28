package chore

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	"donetick.com/core/logging"
)

// Adaptive scheduling learns two things separately from past completions:
//
//   - the rhythm: how long it usually takes until the chore is done again
//   - the anchor: the weekdays or day of the month it usually lands on
//
// The next due date is one rhythm later, moved to the nearest anchor day. That
// covers "about every two weeks, on a weekend" without a rule of its own.
// Repeating sequences of gaps (4, 4, 10 days) are recognised as cycles instead.
const (
	// adaptiveHistoryLimit is how many past completions are looked at.
	adaptiveHistoryLimit = 24
	// adaptiveRhythmGaps is how many of the latest gaps make up the rhythm.
	adaptiveRhythmGaps = 5
	// adaptiveMinCompletions is needed before anything counts as learned.
	adaptiveMinCompletions = 3
	// adaptiveDefaultInterval is used until there are two completions.
	adaptiveDefaultInterval = 7 * 24 * time.Hour
	// adaptiveDuplicateWindow treats completions this close together as one, so
	// an accidental double tap is not learned as a tiny interval.
	adaptiveDuplicateWindow = 5 * time.Minute
	// adaptiveRecencyDecay weighs each older gap against the next newer one. At
	// 0.7 a single unusual gap cannot move the rhythm, but two in a row do, so
	// a holiday is ignored while a changed habit is followed.
	adaptiveRecencyDecay = 0.7
	// adaptiveMaxChance is how likely a set of weekdays may be to come up by
	// coincidence and still be accepted as an anchor.
	adaptiveMaxChance = 0.015
	// adaptiveBacktests is how many past completions a pattern is replayed on.
	adaptiveBacktests = 8
)

// adaptivePattern is what was learned about a chore.
type adaptivePattern struct {
	kind chModel.AdaptivePatternType
	// gaps lists the upcoming gaps in order. It has one entry unless kind is a cycle.
	gaps       []time.Duration
	weekdays   map[time.Weekday]bool
	dayOfMonth int
	// clock is the usual local time of day, for patterns that pick a date.
	clock time.Duration
}

// scheduleAdaptiveNextDueDate returns the due date following a completion.
func scheduleAdaptiveNextDueDate(ctx context.Context, chore *chModel.Chore, completedDate time.Time, history []*chModel.ChoreHistory, loc *time.Location) (*time.Time, error) {
	completions := adaptiveCompletions(history, loc, completedDate)
	// A backdated completion may be older than one already recorded. The next
	// occurrence always follows the most recent one.
	return applyScheduleBounds(ctx, chore, learnAdaptivePattern(completions).next(completions[0], 0))
}

// scheduleAdaptiveSkip returns the due date following a skip: one step after
// the skipped occurrence, or after now when that occurrence is already overdue
// or the chore has no due date.
func scheduleAdaptiveSkip(ctx context.Context, chore *chModel.Chore, now time.Time, history []*chModel.ChoreHistory, loc *time.Location) (*time.Time, error) {
	from := now
	if chore.NextDueDate != nil && chore.NextDueDate.After(now) {
		from = *chore.NextDueDate
	}
	// The skipped occurrence used up the first upcoming gap.
	return applyScheduleBounds(ctx, chore, learnAdaptivePattern(adaptiveCompletions(history, loc)).next(from.In(loc), 1))
}

// loadAdaptiveHistory fetches what adaptive scheduling learns from: the recent
// completions and the location their weekdays and dates are read in.
func loadAdaptiveHistory(ctx context.Context, repo *chRepo.ChoreRepository, choreID int) ([]*chModel.ChoreHistory, *time.Location, error) {
	history, err := repo.GetRecentCompletions(ctx, choreID, adaptiveHistoryLimit)
	if err != nil {
		return nil, nil, err
	}
	name, err := repo.GetChoreTimezone(ctx, choreID)
	if err != nil {
		return nil, nil, err
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		logging.FromContext(ctx).Errorw("Invalid timezone for adaptive scheduling, using UTC", "error", err, "timezone", name, "choreID", choreID)
		loc = time.UTC
	}
	return history, loc, nil
}

// describeAdaptivePattern explains to clients what the schedule is based on.
func describeAdaptivePattern(history []*chModel.ChoreHistory, loc *time.Location) *chModel.AdaptivePattern {
	completions := adaptiveCompletions(history, loc)
	pattern := learnAdaptivePattern(completions)

	description := &chModel.AdaptivePattern{
		Type:         pattern.kind,
		IntervalDays: roundedDays(pattern.gaps[0]),
		Completions:  len(completions),
	}
	switch pattern.kind {
	case chModel.AdaptivePatternWeekdays:
		for day := time.Sunday; day <= time.Saturday; day++ {
			if pattern.weekdays[day] {
				description.Days = append(description.Days, strings.ToLower(day.String()))
			}
		}
	case chModel.AdaptivePatternDayOfMonth:
		description.DayOfMonth = &pattern.dayOfMonth
	case chModel.AdaptivePatternCycle:
		var total time.Duration
		for _, gap := range pattern.gaps {
			description.CycleDays = append(description.CycleDays, roundedDays(gap))
			total += gap
		}
		description.IntervalDays = roundedDays(total / time.Duration(len(pattern.gaps)))
	}
	return description
}

func roundedDays(d time.Duration) float64 {
	return math.Round(d.Hours()/24*10) / 10
}

// adaptiveCompletions returns when the chore was really done, newest first and
// in loc. Skips, reschedules, rejections, running timers and pending approvals
// say nothing about the rhythm of the chore and are left out.
func adaptiveCompletions(history []*chModel.ChoreHistory, loc *time.Location, extra ...time.Time) []time.Time {
	all := append([]time.Time{}, extra...)
	for _, entry := range history {
		if entry.Status == chModel.ChoreHistoryStatusCompleted && entry.PerformedAt != nil {
			all = append(all, *entry.PerformedAt)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].After(all[j]) })

	var completions []time.Time
	for _, at := range all {
		if n := len(completions); n > 0 && completions[n-1].Sub(at) < adaptiveDuplicateWindow {
			continue
		}
		completions = append(completions, at.In(loc))
	}
	return latest(completions, adaptiveHistoryLimit)
}

func latest[T any](items []T, n int) []T {
	if len(items) > n {
		return items[:n]
	}
	return items
}

// adaptiveLearner derives one kind of pattern, or reports that it is not there.
type adaptiveLearner func(completions []time.Time) (adaptivePattern, bool)

// learnAdaptivePattern returns the pattern that best explains completions,
// which must be ordered newest first. Candidates are replayed on the chore's own
// past; the plain rhythm wins unless another one holds up against it.
func learnAdaptivePattern(completions []time.Time) adaptivePattern {
	best, _ := learnRhythm(completions)
	if len(completions) < adaptiveMinCompletions {
		best.kind = chModel.AdaptivePatternLearning
		return best
	}
	bestLearner := adaptiveLearner(learnRhythm)

	// Anchors already had to be unlikely by chance, so they only have to be
	// about as accurate as the plain rhythm.
	for _, learn := range []adaptiveLearner{learnWeekdays, learnDayOfMonth} {
		pattern, ok := learn(completions)
		if !ok {
			continue
		}
		// Compare over the same completions: a new anchor has only a short past
		// to replay, or none at all, in which case it is accepted as is.
		miss, runs := backtestAdaptive(learn, completions, adaptiveBacktests)
		bestMiss, _ := backtestAdaptive(bestLearner, completions, runs)
		if runs == 0 || miss <= bestMiss*1.05 {
			best, bestLearner = pattern, learn
		}
	}

	// A cycle can be read into any noise, so it has to be clearly better.
	for _, length := range []int{2, 3} {
		learn := learnCycle(length)
		pattern, ok := learn(completions)
		if !ok {
			continue
		}
		miss, runs := backtestAdaptive(learn, completions, adaptiveBacktests)
		bestMiss, _ := backtestAdaptive(bestLearner, completions, runs)
		if runs >= 6 && miss < bestMiss*0.4 {
			best, bestLearner = pattern, learn
		}
	}
	return best
}

// backtestAdaptive replays learn on the past: it hides the latest completions
// one by one and predicts each from those before it. It returns the average
// miss in days, recent ones counting more, and the number of predictions made.
func backtestAdaptive(learn adaptiveLearner, completions []time.Time, maxRuns int) (float64, int) {
	var total, totalWeight float64
	weight, runs := 1.0, 0
	for i := 0; i < maxRuns && len(completions)-i-1 >= 2; i++ {
		before := completions[i+1:]
		pattern, ok := learn(before)
		if !ok {
			break
		}
		miss := math.Abs(pattern.next(before[0], 0).Sub(completions[i]).Hours() / 24)
		// One long absence says nothing about which pattern fits.
		miss = math.Min(miss, 14)
		total += miss * weight
		totalWeight += weight
		weight *= 0.85
		runs++
	}
	if runs == 0 {
		return math.Inf(1), 0
	}
	return total / totalWeight, runs
}

func learnRhythm(completions []time.Time) (adaptivePattern, bool) {
	return adaptivePattern{
		kind: chModel.AdaptivePatternInterval,
		gaps: []time.Duration{adaptiveRhythm(completions)},
	}, true
}

// adaptiveRhythm returns the typical gap between completions.
func adaptiveRhythm(completions []time.Time) time.Duration {
	gaps := latest(adaptiveGaps(completions), adaptiveRhythmGaps)
	switch len(gaps) {
	case 0:
		return adaptiveDefaultInterval
	case 1:
		return gaps[0]
	case 2:
		// Too few gaps to tell which one is unusual, so average them.
		return (gaps[0] + gaps[1]) / 2
	}

	type weightedGap struct {
		gap    time.Duration
		weight float64
	}
	weighted := make([]weightedGap, len(gaps))
	var total float64
	for i, gap := range gaps {
		weighted[i] = weightedGap{gap, math.Pow(adaptiveRecencyDecay, float64(i))}
		total += weighted[i].weight
	}

	// Weighted median: unlike an average, one extreme gap does not drag it.
	sort.Slice(weighted, func(i, j int) bool { return weighted[i].gap < weighted[j].gap })
	var seen float64
	for _, w := range weighted {
		seen += w.weight
		if seen >= total/2 {
			return w.gap
		}
	}
	return weighted[len(weighted)-1].gap
}

func adaptiveGaps(completions []time.Time) []time.Duration {
	var gaps []time.Duration
	for i := 0; i+1 < len(completions); i++ {
		gaps = append(gaps, completions[i].Sub(completions[i+1]))
	}
	return gaps
}

// learnWeekdays looks for the weekdays the chore is done on.
func learnWeekdays(completions []time.Time) (adaptivePattern, bool) {
	rhythm := adaptiveRhythm(completions)
	if rhythm < 20*time.Hour {
		return adaptivePattern{}, false // done several times a day
	}
	// Short windows first, so a new habit is noticed before the old one has
	// left the history.
	for _, window := range []int{4, 6, 8, 12} {
		if len(completions) < window {
			break
		}
		if days := weekdayAnchor(completions[:window]); days != nil {
			return adaptivePattern{
				kind:     chModel.AdaptivePatternWeekdays,
				gaps:     []time.Duration{rhythm},
				weekdays: days,
				clock:    usualClock(completions),
			}, true
		}
	}
	return adaptivePattern{}, false
}

// weekdayAnchor returns the smallest set of weekdays that covers completions
// and is unlikely to do so by coincidence, or nil.
func weekdayAnchor(completions []time.Time) map[time.Weekday]bool {
	var counts [7]int
	for _, at := range completions {
		counts[at.Weekday()]++
	}
	byCount := []time.Weekday{0, 1, 2, 3, 4, 5, 6}
	sort.SliceStable(byCount, func(i, j int) bool { return counts[byCount[i]] > counts[byCount[j]] })

	for _, candidate := range []struct {
		days []time.Weekday
		// choices is how many sets of this size there were to pick from. The
		// more there are, the easier one of them fits by coincidence.
		choices float64
	}{
		{byCount[:1], 7},
		{[]time.Weekday{time.Saturday, time.Sunday}, 1},
		{byCount[:2], 21},
		{byCount[:3], 35},
		{[]time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday}, 1},
	} {
		set := map[time.Weekday]bool{}
		hits := 0
		for _, day := range candidate.days {
			set[day] = true
			hits += counts[day]
		}
		if float64(hits) < 0.8*float64(len(completions)) {
			continue
		}
		// One exception is a busy week, two in a row are a new habit.
		if !set[completions[0].Weekday()] && !set[completions[1].Weekday()] {
			continue
		}
		if candidate.choices*chanceOfAtLeast(hits, len(completions), float64(len(set))/7) <= adaptiveMaxChance {
			return set
		}
	}
	return nil
}

// chanceOfAtLeast is the binomial probability of hits or more out of n.
func chanceOfAtLeast(hits, n int, p float64) float64 {
	var sum float64
	for k := hits; k <= n; k++ {
		ways := 1.0
		for i := 0; i < k; i++ {
			ways = ways * float64(n-i) / float64(i+1)
		}
		sum += ways * math.Pow(p, float64(k)) * math.Pow(1-p, float64(n-k))
	}
	return sum
}

// learnDayOfMonth looks for a day of the month the completions cluster around.
func learnDayOfMonth(completions []time.Time) (adaptivePattern, bool) {
	rhythm := adaptiveRhythm(completions)
	recent := latest(completions, 8)
	if len(recent) < 5 || rhythm < 25*24*time.Hour {
		return adaptivePattern{}, false
	}
	// Average the days on a circle, so the 31st and the 1st are neighbours.
	var x, y float64
	for _, at := range recent {
		angle := 2 * math.Pi * float64(at.Day()-1) / float64(daysInMonth(at))
		x += math.Cos(angle)
		y += math.Sin(angle)
	}
	if math.Hypot(x, y)/float64(len(recent)) < 0.95 { // spread of about 1.5 days
		return adaptivePattern{}, false
	}
	// Days from the 1st, negative for the end of the month.
	offset := int(math.Round(math.Atan2(y, x) / (2 * math.Pi) * 30.44))
	if offset < 0 {
		offset += 31
	}
	return adaptivePattern{
		kind:       chModel.AdaptivePatternDayOfMonth,
		gaps:       []time.Duration{rhythm},
		dayOfMonth: offset + 1,
		clock:      usualClock(completions),
	}, true
}

// learnCycle looks for a repeating sequence of length gaps.
func learnCycle(length int) adaptiveLearner {
	return func(completions []time.Time) (adaptivePattern, bool) {
		gaps := adaptiveGaps(completions)
		if len(gaps) < 2*length {
			return adaptivePattern{}, false
		}
		pattern := adaptivePattern{kind: chModel.AdaptivePatternCycle}
		// The next gap repeats the one a full cycle ago, and so on.
		for start := length - 1; start >= 0; start-- {
			var same []time.Duration
			for i := start; i < len(gaps) && len(same) < 3; i += length {
				same = append(same, gaps[i])
			}
			pattern.gaps = append(pattern.gaps, medianDuration(same))
		}
		return pattern, true
	}
}

func medianDuration(values []time.Duration) time.Duration {
	sorted := append([]time.Duration{}, values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	middle := len(sorted) / 2
	if len(sorted)%2 == 0 {
		return (sorted[middle-1] + sorted[middle]) / 2
	}
	return sorted[middle]
}

// usualClock returns the usual local time of day of the recent completions.
func usualClock(completions []time.Time) time.Duration {
	var clocks []time.Duration
	// An odd number, so the result is a time the chore was really done at.
	for _, at := range latest(completions, 3) {
		clocks = append(clocks, time.Duration(at.Hour())*time.Hour+time.Duration(at.Minute())*time.Minute)
	}
	return medianDuration(clocks)
}

// next returns the occurrence following from. skipped is how many upcoming gaps
// were already used up without the chore being done.
func (p adaptivePattern) next(from time.Time, skipped int) time.Time {
	gap := p.gaps[skipped%len(p.gaps)]
	// Add whole days on the calendar to keep the local time across DST changes.
	days := int(gap / (24 * time.Hour))
	target := from.AddDate(0, 0, days).Add(gap - time.Duration(days)*24*time.Hour)

	switch p.kind {
	case chModel.AdaptivePatternWeekdays:
		for offset := 0; offset <= 7; offset++ {
			for _, day := range []time.Time{target.AddDate(0, 0, offset), target.AddDate(0, 0, -offset)} {
				if p.weekdays[day.Weekday()] && laterDay(day, from) {
					return p.at(day.Year(), day.Month(), day.Day(), from.Location())
				}
			}
		}
	case chModel.AdaptivePatternDayOfMonth:
		best := target
		closest := time.Duration(math.MaxInt64)
		for offset := -1; offset <= 1; offset++ {
			first := time.Date(target.Year(), target.Month()+time.Month(offset), 1, 0, 0, 0, 0, from.Location())
			day := p.at(first.Year(), first.Month(), min(p.dayOfMonth, daysInMonth(first)), from.Location())
			// Half a rhythm away at least: done a few days early, the same
			// month's date must not come up again.
			if distance := day.Sub(target).Abs(); distance < closest && day.Sub(from) > gap/2 {
				best, closest = day, distance
			}
		}
		return best
	}
	return target
}

// at returns the given date at the usual time of day.
func (p adaptivePattern) at(year int, month time.Month, day int, loc *time.Location) time.Time {
	return time.Date(year, month, day, int(p.clock/time.Hour), int(p.clock%time.Hour/time.Minute), 0, 0, loc)
}

// laterDay reports whether a falls on a later calendar day than b.
func laterDay(a, b time.Time) bool {
	return a.After(b) && (a.YearDay() != b.YearDay() || a.Year() != b.Year())
}

func daysInMonth(t time.Time) int {
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
