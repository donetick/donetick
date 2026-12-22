package model

import "time"

type choiceKey struct{ userID, choreID int }

// Calendar is the single source of truth for "is this person available for this
// task at this time". It holds the open periods of one circle.
type Calendar struct {
	periods map[int]*Period
	choices map[choiceKey]Choice
}

func NewCalendar(periods []*Period) *Calendar {
	c := &Calendar{periods: map[int]*Period{}, choices: map[choiceKey]Choice{}}
	for _, p := range periods {
		if p.Status == StatusEnded {
			continue
		}
		c.periods[p.UserID] = p
		for _, choice := range p.Choices {
			c.choices[choiceKey{p.UserID, choice.ChoreID}] = choice
		}
	}
	return c
}

// Moment is when availability for an occurrence is judged: its due date, or now
// when that has passed.
func Moment(due *time.Time, now time.Time) time.Time {
	if due == nil || due.Before(now) {
		return now
	}
	return *due
}

func (c *Calendar) Period(userID int) *Period { return c.periods[userID] }

func (c *Calendar) UserIDs() []int {
	ids := make([]int, 0, len(c.periods))
	for id := range c.periods {
		ids = append(ids, id)
	}
	return ids
}

func (c *Calendar) Choice(userID, choreID int) (Choice, bool) {
	choice, ok := c.choices[choiceKey{userID, choreID}]
	return choice, ok
}

// AwayFor returns the period that makes userID unavailable for an occurrence, or
// nil when they are available. Keeping a task counts as being available for it.
func (c *Calendar) AwayFor(userID, choreID int, due *time.Time, now time.Time) *Period {
	p := c.periods[userID]
	if p == nil || !p.Contains(Moment(due, now)) {
		return nil
	}
	if choice, ok := c.Choice(userID, choreID); ok && choice.Action == ActionKeep {
		return nil
	}
	return p
}

// Turn tells the assignment strategies about people being away while a task moves
// to its next occurrence. A nil Turn means nobody is, and changes nothing.
type Turn struct {
	// OwnerID is whose turn the current occurrence was when a cover holds it.
	OwnerID  *int
	ByChoice bool
	// Temporary holds the assignees that are only there to cover.
	Temporary map[int]bool
	// CanTake reports whether a person may be picked for the next occurrence.
	CanTake func(userID int) bool
}

// Owner is who the task belongs to: a cover never becomes permanent.
func (t *Turn) Owner(assigned *int) *int {
	if t == nil || t.OwnerID == nil {
		return assigned
	}
	return t.OwnerID
}

// Position is where a rotation continues from. An automatic cover took the next
// turn, so it goes on after them. A hand-picked cover did the owner's turn and
// leaves everybody else's place alone.
func (t *Turn) Position(assigned *int) *int {
	if t == nil || t.OwnerID == nil || !t.ByChoice {
		return assigned
	}
	return t.OwnerID
}

func (t *Turn) IsTemporary(userID int) bool { return t != nil && t.Temporary[userID] }

func (t *Turn) Allows(userID int) bool {
	return t == nil || t.CanTake == nil || t.CanTake(userID)
}
