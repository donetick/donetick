// Package model describes when circle members are away and what happens to their
// tasks meanwhile. It imports no other internal package, so the chore model and
// repository can use it.
package model

import "time"

type Status string

const (
	StatusScheduled Status = "scheduled"
	StatusActive    Status = "active"
	// StatusEnded covers a finished period as well as a cancelled scheduled one.
	StatusEnded Status = "ended"
)

type Action string

const (
	ActionCover Action = "cover"
	ActionWait  Action = "wait"
	ActionKeep  Action = "keep"
)

// Period is one stretch of time a person is away from a circle. The civil dates
// are what the person entered; StartAt and ReturnAt are the instants they mean in
// Timezone. The partial unique index allows one open period per person and circle.
type Period struct {
	ID         int        `json:"id" gorm:"primaryKey"`
	CircleID   int        `json:"-" gorm:"column:circle_id;not null;index;uniqueIndex:idx_away_periods_open,where:status <> 'ended'"`
	UserID     int        `json:"userId" gorm:"column:user_id;not null;index;uniqueIndex:idx_away_periods_open,where:status <> 'ended'"`
	StartDate  string     `json:"startDate" gorm:"column:start_date;not null"`
	ReturnDate *string    `json:"returnDate" gorm:"column:return_date"` // first day back; nil is open-ended
	Timezone   string     `json:"timezone" gorm:"column:timezone;not null"`
	StartAt    time.Time  `json:"-" gorm:"column:start_at;not null"`
	ReturnAt   *time.Time `json:"-" gorm:"column:return_at"`
	Status     Status     `json:"status" gorm:"column:status;not null;index"`
	EndedAt    *time.Time `json:"-" gorm:"column:ended_at"`
	CreatedBy  int        `json:"createdBy" gorm:"column:created_by"`
	CreatedAt  time.Time  `json:"-" gorm:"column:created_at"`
	UpdatedAt  time.Time  `json:"-" gorm:"column:updated_at"`
	Choices    []Choice   `json:"choices" gorm:"-"`
}

func (Period) TableName() string { return "away_periods" }

// End is when the person is back: the actual end once there is one, otherwise the
// planned return. nil means nobody knows yet.
func (p *Period) End() *time.Time {
	if p.EndedAt != nil {
		return p.EndedAt
	}
	return p.ReturnAt
}

// Contains reports whether the person is away at t. The return moment itself is
// already back, and a period cancelled before its start contains nothing.
func (p *Period) Contains(t time.Time) bool {
	end := p.End()
	return !t.Before(p.StartAt) && (end == nil || t.Before(*end))
}

// Choice overrides the default handling of one task for a whole period.
type Choice struct {
	PeriodID    int    `json:"-" gorm:"column:period_id;primaryKey;autoIncrement:false"`
	ChoreID     int    `json:"choreId" gorm:"column:chore_id;primaryKey;autoIncrement:false;index"`
	UserID      int    `json:"userId" gorm:"column:user_id;not null"` // the away person
	Action      Action `json:"action" gorm:"column:action;not null"`
	CoverUserID *int   `json:"coverUserId,omitempty" gorm:"column:cover_user_id"`
}

func (Choice) TableName() string { return "away_choices" }

// Cover records that a task's current assignee only stands in for its owner. It
// lives until the covered occurrence is done or the task is back with the owner,
// which can be after the period has ended.
type Cover struct {
	ChoreID     int  `gorm:"column:chore_id;primaryKey;autoIncrement:false"`
	CircleID    int  `gorm:"column:circle_id;not null;index"`
	PeriodID    int  `gorm:"column:period_id;not null"`
	OwnerID     int  `gorm:"column:owner_id;not null"`
	CoverUserID int  `gorm:"column:cover_user_id;not null"`
	ByChoice    bool `gorm:"column:by_choice;not null;default:false"`
}

func (Cover) TableName() string { return "away_covers" }

// Grant marks a chore_assignees row that exists only so a cover who is not an
// assignee can see and complete the task. Such rows never take part in rotation.
type Grant struct {
	ChoreID  int `gorm:"column:chore_id;primaryKey;autoIncrement:false"`
	UserID   int `gorm:"column:user_id;primaryKey;autoIncrement:false"`
	CircleID int `gorm:"column:circle_id;not null;index"`
}

func (Grant) TableName() string { return "away_grants" }
