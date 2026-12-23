// Package model describes when circle members are away.
package model

import "time"

type Status string

const (
	StatusScheduled Status = "scheduled"
	StatusActive    Status = "active"
	// StatusEnded covers a finished period as well as a cancelled scheduled one.
	StatusEnded Status = "ended"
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
	CreatedBy  int        `json:"createdBy" gorm:"column:created_by"`
	CreatedAt  time.Time  `json:"-" gorm:"column:created_at"`
	UpdatedAt  time.Time  `json:"-" gorm:"column:updated_at"`
}

func (Period) TableName() string { return "away_periods" }

// Contains reports whether the person is away at t. The return moment itself is
// already back.
func (p *Period) Contains(t time.Time) bool {
	return !t.Before(p.StartAt) && (p.ReturnAt == nil || t.Before(*p.ReturnAt))
}
