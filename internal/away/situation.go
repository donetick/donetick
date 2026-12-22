package away

import (
	"context"
	"time"

	awModel "donetick.com/core/internal/away/model"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
)

// lookahead is how far ahead an open-ended period already moves tasks around.
const lookahead = 7 * 24 * time.Hour

// ReturnDateFunc finds the new due date of a task that waited for somebody who
// came back at returnAt. returnDay is the start of that day in their timezone.
type ReturnDateFunc func(ctx context.Context, chore *chModel.Chore, returnAt, returnDay time.Time) time.Time

// situation is everything that decides what happens to a circle's tasks at one
// moment. It only reads, so a preview and the real thing cannot disagree.
type situation struct {
	now        time.Time
	lookahead  time.Duration
	calendar   *awModel.Calendar
	returns    map[int]*awModel.Period // the last period each person came back from
	members    []*cModel.UserCircleDetail
	covers     map[int]awModel.Cover
	grants     map[int]map[int]bool
	returnDate ReturnDateFunc
}

// outcome is how a task should be.
type outcome struct {
	assignedTo *int
	due        *time.Time
	onHold     bool
	until      *time.Time
	cover      *awModel.Cover
	grant      *int // who needs temporary access
}

// resolve decides how a task should be now. A task that waited for somebody who is
// back also gets its new due date here.
func (s *situation) resolve(ctx context.Context, chore *chModel.Chore) outcome {
	out := s.decide(chore, chore.NextDueDate)
	if !chore.OnHold || out.onHold || !chore.IsActive || chore.NextDueDate == nil {
		return out
	}
	back := s.cameBackFor(chore, out)
	if back == nil || !chore.NextDueDate.Before(*back.EndedAt) {
		return out
	}
	due := s.returnDate(ctx, chore, *back.EndedAt, returnDay(back))
	return s.decide(chore, &due)
}

func (s *situation) decide(chore *chModel.Chore, due *time.Time) outcome {
	cover := s.coverOf(chore)
	unchanged := outcome{assignedTo: chore.AssignedTo, due: due, cover: cover}
	if cover != nil && s.grants[chore.ID][cover.CoverUserID] {
		unchanged.grant = &cover.CoverUserID
	}
	if !chore.IsActive {
		return outcome{assignedTo: chore.AssignedTo, due: due}
	}
	if due == nil {
		return unchanged
	}
	if chore.AssignedTo == nil || *chore.AssignedTo == 0 {
		return s.decideUnassigned(chore, due)
	}

	owner := *chore.AssignedTo
	if cover != nil {
		owner = cover.OwnerID
		if s.member(owner) == nil {
			// The owner left the circle while somebody was covering for them.
			next := s.candidates(chore, owner)
			switch {
			case unchanged.grant == nil:
				owner = cover.CoverUserID
			case len(next) > 0:
				owner = next[0]
			default:
				return unchanged
			}
			cover = nil
		}
	}

	period := s.calendar.AwayFor(owner, chore.ID, due, s.now)
	if period == nil {
		if cover != nil && s.coverFinishes(owner, due) && s.available(chore, cover.CoverUserID, due) {
			return unchanged
		}
		return outcome{assignedTo: &owner, due: due}
	}
	if !s.engaged(period, due) {
		if cover != nil && s.available(chore, cover.CoverUserID, due) {
			return unchanged
		}
		return outcome{assignedTo: &owner, due: due}
	}

	if cover != nil {
		// The person covering can go away too, with their own wishes for the task.
		if theirs := s.calendar.AwayFor(cover.CoverUserID, chore.ID, due, s.now); theirs != nil && s.engaged(theirs, due) {
			if choice, ok := s.calendar.Choice(cover.CoverUserID, chore.ID); ok {
				switch {
				case choice.Action == awModel.ActionWait:
					held := unchanged
					held.onHold = true
					held.until = earliest(period.End(), theirs.End())
					return held
				case s.canDo(chore, choice, due):
					return s.handOver(chore, due, period, *choice.CoverUserID, true)
				}
			}
		}
	}
	if choice, ok := s.calendar.Choice(owner, chore.ID); ok {
		switch {
		case choice.Action == awModel.ActionWait:
			return outcome{assignedTo: &owner, due: due, onHold: true, until: period.End()}
		case s.canDo(chore, choice, due):
			return s.handOver(chore, due, period, *choice.CoverUserID, true)
		}
	}

	candidates := s.candidates(chore, owner)
	if cover != nil && !cover.ByChoice && contains(candidates, cover.CoverUserID) && s.available(chore, cover.CoverUserID, due) {
		return unchanged // Whoever covers already goes on doing so.
	}
	until := period.End()
	for _, userID := range candidates {
		if s.available(chore, userID, due) {
			return s.handOver(chore, due, period, userID, false)
		}
		if theirs := s.calendar.AwayFor(userID, chore.ID, due, s.now); theirs != nil {
			until = earliest(until, theirs.End())
		}
	}
	return outcome{assignedTo: &owner, due: due, onHold: true, until: until}
}

// decideUnassigned holds a task anybody can pick up only while everybody who can
// see it is away.
func (s *situation) decideUnassigned(chore *chModel.Chore, due *time.Time) outcome {
	out := outcome{assignedTo: chore.AssignedTo, due: due}
	viewers := s.viewers(chore)
	if len(viewers) == 0 {
		return out
	}
	var until *time.Time
	for _, userID := range viewers {
		period := s.calendar.AwayFor(userID, chore.ID, due, s.now)
		if period == nil || !s.engaged(period, due) {
			return out
		}
		until = earliest(until, period.End())
	}
	out.onHold, out.until = true, until
	return out
}

func (s *situation) handOver(chore *chModel.Chore, due *time.Time, period *awModel.Period, to int, byChoice bool) outcome {
	out := outcome{assignedTo: &to, due: due, cover: &awModel.Cover{
		ChoreID: chore.ID, CircleID: chore.CircleID, PeriodID: period.ID,
		OwnerID: period.UserID, CoverUserID: to, ByChoice: byChoice,
	}}
	original := s.original(chore)
	for _, assignee := range original.Assignees {
		if assignee.UserID == to {
			return out
		}
	}
	if len(original.Assignees) > 0 || !original.CanView(to, s.members) {
		out.grant = &to
	}
	return out
}

// engaged reports whether a period already affects a task due then: it has begun,
// and an open-ended one only reaches a week ahead.
func (s *situation) engaged(period *awModel.Period, due *time.Time) bool {
	if period.StartAt.After(s.now) {
		return false
	}
	return period.End() != nil || !due.After(s.now.Add(s.lookahead))
}

// coverFinishes reports whether a task was due before its owner came back, which
// leaves it with whoever covered it.
func (s *situation) coverFinishes(owner int, due *time.Time) bool {
	back := s.returns[owner]
	return back != nil && !s.awayNow(owner) && due.Before(*back.EndedAt)
}

func (s *situation) awayNow(userID int) bool {
	period := s.calendar.Period(userID)
	return period != nil && period.Contains(s.now)
}

// cameBackFor finds whose return ended a hold, or nil when it ended otherwise, for
// example because the task was given to somebody who never left.
func (s *situation) cameBackFor(chore *chModel.Chore, out outcome) *awModel.Period {
	people := s.viewers(chore)
	if out.assignedTo != nil && *out.assignedTo != 0 {
		people = []int{*out.assignedTo}
	}
	var latest *awModel.Period
	for _, userID := range people {
		if back := s.returns[userID]; back != nil && !s.awayNow(userID) &&
			(latest == nil || back.EndedAt.After(*latest.EndedAt)) {
			latest = back
		}
	}
	return latest
}

func (s *situation) coverOf(chore *chModel.Chore) *awModel.Cover {
	cover, ok := s.covers[chore.ID]
	if !ok || chore.AssignedTo == nil || *chore.AssignedTo != cover.CoverUserID {
		return nil // Reassigned since: it is the new person's own task now.
	}
	return &cover
}

func (s *situation) canDo(chore *chModel.Chore, choice awModel.Choice, due *time.Time) bool {
	return choice.Action == awModel.ActionCover && choice.CoverUserID != nil && s.available(chore, *choice.CoverUserID, due)
}

// available reports whether a person could do this occurrence: they are in the
// circle, a restricted project lets them in, and they are not away.
func (s *situation) available(chore *chModel.Chore, userID int, due *time.Time) bool {
	return s.eligible(chore, userID) && s.calendar.AwayFor(userID, chore.ID, due, s.now) == nil
}

func (s *situation) eligible(chore *chModel.Chore, userID int) bool {
	if s.member(userID) == nil || (chore.ProjectID != nil && chore.Project == nil) {
		return false
	}
	return chore.Project == nil || chore.Project.CanView(userID)
}

// candidates are the people who may cover without being picked by hand, starting
// after the away person: the task's own assignees, or everybody who can see a
// task that has none.
func (s *situation) candidates(chore *chModel.Chore, owner int) []int {
	order := chRepo.AssigneeOrder(s.original(chore))
	if len(order) == 0 {
		order = s.viewers(chore)
	}
	start := 0
	for i, userID := range order {
		if userID == owner {
			start = i + 1
		}
	}
	result := make([]int, 0, len(order))
	for i := range order {
		userID := order[(start+i)%len(order)]
		if userID != owner && s.eligible(chore, userID) {
			result = append(result, userID)
		}
	}
	return result
}

func (s *situation) viewers(chore *chModel.Chore) []int {
	if chore.ProjectID != nil && chore.Project == nil {
		return nil
	}
	original := s.original(chore)
	viewers := make([]int, 0, len(s.members))
	for _, member := range s.members {
		if original.CanView(member.UserID, s.members) {
			viewers = append(viewers, member.UserID)
		}
	}
	return viewers
}

// original is the task without the people who are only there to cover.
func (s *situation) original(chore *chModel.Chore) *chModel.Chore {
	temporary := s.grants[chore.ID]
	if len(temporary) == 0 {
		return chore
	}
	stripped := *chore
	stripped.Assignees = nil
	for _, assignee := range chore.Assignees {
		if !temporary[assignee.UserID] {
			stripped.Assignees = append(stripped.Assignees, assignee)
		}
	}
	return &stripped
}

func (s *situation) member(userID int) *cModel.UserCircleDetail {
	for _, member := range s.members {
		if member.UserID == userID {
			return member
		}
	}
	return nil
}

func earliest(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.Before(*a)) {
		return b
	}
	return a
}

func contains(ids []int, id int) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

// location loads the timezone of a period, which was checked when it was saved.
func location(period *awModel.Period) *time.Location {
	loc, err := time.LoadLocation(period.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

func returnDay(period *awModel.Period) time.Time {
	year, month, day := period.EndedAt.In(location(period)).Date()
	return startOfDay(year, month, day, location(period))
}

// startOfDay is the first moment of a civil day, also where the clocks skip
// midnight itself.
func startOfDay(year int, month time.Month, day int, loc *time.Location) time.Time {
	start := time.Date(year, month, day, 0, 0, 0, 0, loc)
	if want := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Day(); start.Day() != want {
		if _, end := start.ZoneBounds(); !end.IsZero() {
			return end
		}
	}
	return start
}
