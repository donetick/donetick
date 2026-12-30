package chore

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"donetick.com/core/internal/chore/adaptive"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	"donetick.com/core/logging"
)

const (
	adaptiveBacktests       = 8
	adaptiveRhythmGaps      = 5
	adaptiveDefaultInterval = 7 * 24 * time.Hour
)

type adaptivePattern struct {
	kind       chModel.AdaptivePatternType
	gaps       []time.Duration // upcoming gaps in order, one unless this is a cycle
	weekdays   [7]bool
	weekly     bool // visit each weekday, instead of snapping an interval to the nearest
	dayOfMonth int
	clock      time.Duration
}

type adaptiveSchedule struct {
	pattern adaptivePattern
	times   []time.Time // newest first, local to the chore
	loc     *time.Location
	skipped int
	score   adaptiveScore
}

// Only cycles need the number of skipped occurrences. A completion starts a
// new prediction from the latest observation, even if it was backdated.
func loadAdaptiveSchedule(ctx context.Context, repo *chRepo.ChoreRepository, chore *chModel.Chore, completed ...time.Time) (adaptiveSchedule, error) {
	times, err := repo.GetRecentCompletions(ctx, chore.ID)
	if err != nil {
		return adaptiveSchedule{}, err
	}
	name := ""
	if chore.FrequencyMetadataV2 != nil {
		name = chore.FrequencyMetadataV2.Timezone
	}
	if name == "" {
		name, err = repo.GetCreatorTimezone(ctx, chore.CreatedBy)
		if err != nil {
			return adaptiveSchedule{}, err
		}
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		logging.FromContext(ctx).Errorw("Invalid timezone for adaptive scheduling, using UTC", "error", err, "timezone", name, "choreID", chore.ID)
		loc = time.UTC
	}
	schedule := learnAdaptiveSchedule(append(times, completed...), loc)
	if len(completed) == 0 && schedule.pattern.kind == chModel.AdaptivePatternCycle {
		schedule.skipped, err = repo.SkipsSince(ctx, chore.ID, schedule.times[0])
		if err != nil {
			return adaptiveSchedule{}, err
		}
	}
	return schedule, nil
}

// Completion, API completion and approval must all use the same prediction.
func scheduleAfterCompletion(ctx context.Context, repo *chRepo.ChoreRepository, chore *chModel.Chore, completed time.Time) (*time.Time, error) {
	if chore.FrequencyType != chModel.FrequencyTypeAdaptive {
		return scheduleNextDueDate(ctx, chore, completed.UTC())
	}
	schedule, err := loadAdaptiveSchedule(ctx, repo, chore, completed)
	if err != nil {
		return nil, err
	}
	// Recording an older completion must not bring back an occurrence that was
	// skipped after the latest one.
	if chore.NextDueDate != nil && completed.Before(schedule.times[0]) {
		skips, err := repo.SkipsSince(ctx, chore.ID, schedule.times[0])
		if err != nil {
			return nil, err
		}
		if skips > 0 {
			chore.KeepsOccurrence = true
			due := chore.NextDueDate.UTC()
			return &due, nil
		}
	}
	return schedule.afterCompletion(ctx, chore)
}

func (s adaptiveSchedule) afterCompletion(ctx context.Context, chore *chModel.Chore) (*time.Time, error) {
	return applyScheduleBounds(ctx, chore, s.pattern.next(s.times[0], 0))
}

func (s adaptiveSchedule) afterSkip(ctx context.Context, chore *chModel.Chore, now time.Time) (*time.Time, error) {
	from := now
	if chore.NextDueDate != nil && chore.NextDueDate.After(now) {
		from = *chore.NextDueDate
	}
	return applyScheduleBounds(ctx, chore, s.pattern.next(from.In(s.loc), s.skipped+1))
}

func (s adaptiveSchedule) describe(due *time.Time) *chModel.AdaptivePattern {
	p := s.pattern
	d := &chModel.AdaptivePattern{
		Type: p.kind, IntervalDays: roundedDays(p.gaps[0]), Completions: len(s.times), Weekly: p.weekly,
		Backtests: s.score.runs, Confidence: s.score.confidence(), SuggestedReminderAt: adaptive.ReminderAt(s.times, due),
	}
	if len(s.times) >= 3 {
		// Inner half of recent gaps, including both ends for sparse histories.
		gaps := adaptiveGaps(s.times[:min(len(s.times), 13)])
		slices.Sort(gaps)
		trim := len(gaps) / 4
		d.TypicalMinDays = roundedDays(gaps[trim])
		d.TypicalMaxDays = roundedDays(gaps[len(gaps)-1-trim])
	}
	switch p.kind {
	case chModel.AdaptivePatternWeekdays:
		for day := time.Sunday; day <= time.Saturday; day++ {
			if p.weekdays[day] {
				d.Days = append(d.Days, strings.ToLower(day.String()))
			}
		}
	case chModel.AdaptivePatternDayOfMonth:
		d.DayOfMonth = &p.dayOfMonth
	case chModel.AdaptivePatternCycle:
		var total time.Duration
		for i := range p.gaps {
			gap := p.gaps[(s.skipped+i)%len(p.gaps)]
			d.CycleDays = append(d.CycleDays, roundedDays(gap))
			total += gap
		}
		d.IntervalDays = roundedDays(total / time.Duration(len(p.gaps)))
	}
	return d
}

func roundedDays(d time.Duration) float64 { return math.Round(d.Hours()/24*10) / 10 }

// Each replay window computes its gaps and rhythm once for all predictors.
type adaptiveSample struct {
	times  []time.Time
	gaps   []time.Duration
	rhythm time.Duration
}

type adaptiveLearner func(adaptiveSample) (adaptivePattern, bool)

type adaptiveScore struct {
	runs     int
	miss     [adaptiveBacktests]float64
	relative float64
	weight   float64
}

func (s adaptiveScore) confidence() string {
	// Errors are relative to the actual interval. Six good predictions carry
	// more evidence than one lucky match. These labels aren't probabilities.
	switch {
	case s.runs < 2:
		return "learning"
	case s.runs >= 6 && s.relative <= 0.12*s.weight:
		return "high"
	case s.runs >= 3 && s.relative <= 0.30*s.weight:
		return "medium"
	default:
		return "low"
	}
}

// Compare the same held-out completions even when an anchor is new. For
// flexible predictors require a strict improvement, including on perfect ties.
func (s adaptiveScore) beats(current adaptiveScore, minRuns int, factor float64) bool {
	runs := min(s.runs, current.runs)
	if runs < minRuns {
		return false
	}
	var candidateMiss, currentMiss float64
	for i := 0; i < runs; i++ {
		candidateMiss += s.miss[i]
		currentMiss += current.miss[i]
	}
	if factor < 1 {
		return candidateMiss < currentMiss*factor
	}
	return candidateMiss <= currentMiss*factor
}

// Replay each learner using only the samples available before the completion
// being predicted. Recent errors weigh more. Cap the influence of a long absence.
func replayAdaptive(learn adaptiveLearner, samples []adaptiveSample) adaptiveScore {
	var score adaptiveScore
	weight := 1.0
	for i, before := range samples[1:] {
		prior, ok := learn(before)
		if !ok {
			break
		}
		miss := prior.next(before.times[0], 0).Sub(samples[0].times[i]).Abs()
		score.relative += weight * min(1, float64(miss)/float64(samples[0].gaps[i]))
		score.weight += weight
		score.miss[i] = weight * min(miss.Hours(), 14*24)
		score.runs++
		weight *= 0.85
	}
	return score
}

func learnAdaptiveSchedule(times []time.Time, loc *time.Location) adaptiveSchedule {
	times = adaptive.Normalize(times, loc)
	gaps := adaptiveGaps(times)
	result := adaptiveSchedule{times: times, loc: loc}
	if len(times) < 3 {
		result.pattern = adaptivePattern{kind: chModel.AdaptivePatternLearning, gaps: []time.Duration{adaptiveRhythm(gaps)}}
		return result
	}
	var samples [adaptiveBacktests + 1]adaptiveSample
	n := min(len(times)-2, adaptiveBacktests)
	for i := 0; i <= n; i++ {
		samples[i] = adaptiveSample{times[i:], gaps[i:], adaptiveRhythm(gaps[i:])}
	}
	// Prefer simple rhythms. Calendar anchors must be about as accurate as the
	// current winner. Flexible weekly sets and cycles need evidence of a win.
	candidates := []struct {
		learn   adaptiveLearner
		minRuns int
		factor  float64
	}{
		{learnRhythm, 0, 1},
		{learnWeekdays, 0, 1.05},
		{learnDayOfMonth, 0, 1.05},
		{learnWeeklyCalendar, 4, 0.9},
		{learnCycle(2), 6, 0.4},
		{learnCycle(3), 6, 0.4},
	}
	for i, candidate := range candidates {
		pattern, ok := candidate.learn(samples[0])
		if !ok {
			continue
		}
		score := replayAdaptive(candidate.learn, samples[:n+1])
		if i > 0 && !score.beats(result.score, candidate.minRuns, candidate.factor) {
			continue
		}
		result.pattern, result.score = pattern, score
	}
	return result
}

func learnRhythm(s adaptiveSample) (adaptivePattern, bool) {
	return adaptivePattern{kind: chModel.AdaptivePatternInterval, gaps: []time.Duration{s.rhythm}}, true
}

func adaptiveGaps(times []time.Time) []time.Duration {
	gaps := make([]time.Duration, max(0, len(times)-1))
	for i := range gaps {
		gap := times[i].Sub(times[i+1])
		// Calendar-sized intervals recur at the same local time across DST.
		if gap >= 20*time.Hour {
			_, newOffset := times[i].Zone()
			_, oldOffset := times[i+1].Zone()
			gap += time.Duration(newOffset-oldOffset) * time.Second
		}
		gaps[i] = gap
	}
	return gaps
}

func adaptiveRhythm(gaps []time.Duration) time.Duration {
	gaps = gaps[:min(len(gaps), adaptiveRhythmGaps)]
	switch len(gaps) {
	case 0:
		return adaptiveDefaultInterval
	case 1:
		return gaps[0]
	case 2:
		return (gaps[0] + gaps[1]) / 2
	}
	// Recency-weighted median. Two recent changes outweigh the old routine,
	// while one unusually long absence cannot pull the estimate away.
	type weightedGap struct {
		gap    time.Duration
		weight float64
	}
	var sorted [adaptiveRhythmGaps]weightedGap
	total, w := 0.0, 1.0
	for i, gap := range gaps {
		sorted[i] = weightedGap{gap, w}
		total += w
		w *= 0.7
	}
	slices.SortFunc(sorted[:len(gaps)], func(a, b weightedGap) int { return cmp.Compare(a.gap, b.gap) })
	for _, v := range sorted[:len(gaps)] {
		total -= 2 * v.weight
		if total <= 0 {
			return v.gap
		}
	}
	return gaps[0]
}

// A weekly routine visits every learned weekday. Require repeated evidence
// on distinct local dates within three weeks, and ignore isolated exceptions.
func learnWeeklyCalendar(s adaptiveSample) (adaptivePattern, bool) {
	if s.rhythm < 20*time.Hour || s.rhythm >= 7*24*time.Hour {
		return adaptivePattern{}, false
	}
	today := s.times[0]
	if chModel.CivilDay(s.times[len(s.times)-1]) > chModel.CivilDay(today.AddDate(0, 0, -13)) {
		return adaptivePattern{}, false
	}
	cutoff := chModel.CivilDay(today.AddDate(0, 0, -20))
	var counts [7]int
	last := 0
	for _, at := range s.times {
		date := chModel.CivilDay(at)
		if date < cutoff {
			break
		}
		if date != last {
			counts[at.Weekday()]++
			last = date
		}
	}
	var days [7]bool
	total, covered, num := 0, 0, 0
	for i, count := range counts {
		total += count
		if count >= 2 {
			days[i] = true
			covered += count
			num++
		}
	}
	if num < 2 || covered*5 < total*4 {
		return adaptivePattern{}, false
	}
	return adaptivePattern{kind: chModel.AdaptivePatternWeekdays, weekly: true, weekdays: days, clock: usualClock(s.times), gaps: []time.Duration{s.rhythm}}, true
}

// Preferred weekdays are softer than a weekly schedule. For example, a chore
// may happen every other weekend, on either Saturday or Sunday.
func learnWeekdays(s adaptiveSample) (adaptivePattern, bool) {
	if s.rhythm < 20*time.Hour {
		return adaptivePattern{}, false
	}
	// Minimum hits for >=80% coverage and binomial tail <=1.5% after
	// multiplying by the number of sets tried (7, 1, 21, 35). Zero disables
	// a set size. Short windows notice a changed habit first.
	for _, rule := range []struct {
		window  int
		minHits [4]int
	}{
		{4, [4]int{4, 4, 0, 0}}, {6, [4]int{5, 5, 6, 0}}, {8, [4]int{7, 7, 8, 0}}, {12, [4]int{10, 10, 10, 12}},
	} {
		if len(s.times) < rule.window {
			break
		}
		var counts [7]int
		for _, at := range s.times[:rule.window] {
			counts[at.Weekday()]++
		}
		order := [7]time.Weekday{0, 1, 2, 3, 4, 5, 6}
		slices.SortStableFunc(order[:], func(a, b time.Weekday) int { return counts[b] - counts[a] })
		for i, group := range [][]time.Weekday{order[:1], {time.Saturday, time.Sunday}, order[:2], order[:3]} {
			if rule.minHits[i] == 0 {
				continue
			}
			var days [7]bool
			hits := 0
			for _, day := range group {
				days[day] = true
				hits += counts[day]
			}
			if hits < rule.minHits[i] || (!days[s.times[0].Weekday()] && !days[s.times[1].Weekday()]) {
				continue
			}
			return adaptivePattern{kind: chModel.AdaptivePatternWeekdays, gaps: []time.Duration{s.rhythm}, weekdays: days, clock: usualClock(s.times)}, true
		}
	}
	return adaptivePattern{}, false
}

// Fit actual dates, including the adjacent month near a boundary. Normalizing
// by month length would shift fixed dates in the second half of the month.
func learnDayOfMonth(s adaptiveSample) (adaptivePattern, bool) {
	if len(s.times) < 5 || s.rhythm < 25*24*time.Hour {
		return adaptivePattern{}, false
	}
	recent := s.times[:min(8, len(s.times))]
	var losses [32]int
	for _, at := range recent {
		day, length := at.Day(), daysInMonth(at)
		prev := time.Date(at.Year(), at.Month(), 0, 0, 0, 0, 0, time.UTC).Day()
		for d := 1; d <= 31; d++ {
			delta := day - min(d, length)
			// Distance to this month's clamped date, or to its nearest neighbour.
			delta = min(max(delta, -delta), day+max(0, prev-d), length-day+d)
			losses[d] += delta * delta
		}
	}
	best := 1
	for d := 2; d <= 31; d++ {
		if losses[d] < losses[best] {
			best = d
		}
	}
	// Reject clusters with a root mean squared error above 1.5 days.
	if 4*losses[best] > 9*len(recent) {
		return adaptivePattern{}, false
	}
	return adaptivePattern{kind: chModel.AdaptivePatternDayOfMonth, gaps: []time.Duration{s.rhythm}, dayOfMonth: best, clock: usualClock(s.times)}, true
}

func learnCycle(length int) adaptiveLearner {
	return func(s adaptiveSample) (adaptivePattern, bool) {
		if len(s.gaps) < 2*length {
			return adaptivePattern{}, false
		}
		gaps := make([]time.Duration, length)
		for i := range gaps {
			var samples [3]time.Duration
			n := 0
			for j := length - 1 - i; j < len(s.gaps) && n < len(samples); j += length {
				samples[n] = s.gaps[j]
				n++
			}
			slices.Sort(samples[:n])
			gaps[i] = samples[1]
			if n == 2 {
				gaps[i] = (samples[0] + samples[1]) / 2
			}
		}
		return adaptivePattern{kind: chModel.AdaptivePatternCycle, gaps: gaps}, true
	}
}

func usualClock(times []time.Time) time.Duration {
	var clocks [3]time.Duration
	for i, at := range times[:3] {
		clocks[i] = time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute
	}
	slices.Sort(clocks[:])
	return clocks[1]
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
		if p.weekly {
			for i := 1; i <= 7; i++ {
				day := from.AddDate(0, 0, i)
				if p.weekdays[day.Weekday()] {
					return p.at(day.Year(), day.Month(), day.Day(), from.Location())
				}
			}
		}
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
