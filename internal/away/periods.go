package away

import (
	"context"
	"errors"
	"slices"
	"time"

	awModel "donetick.com/core/internal/away/model"
	cModel "donetick.com/core/internal/circle/model"
	uModel "donetick.com/core/internal/user/model"
	"gorm.io/gorm"
)

type PeriodReq struct {
	StartDate  string  `json:"startDate" binding:"required"`
	ReturnDate *string `json:"returnDate"` // first day back; null is open-ended
	Timezone   string  `json:"timezone" binding:"required"`
}

type CreateReq struct {
	UserIDs []int `json:"userIds" binding:"required"`
	PeriodReq
}

// Error is a problem the caller can do something about.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func fail(status int, message string) error { return &Error{Status: status, Message: message} }

// List returns the open periods of the actor's circle.
func (s *Service) List(ctx context.Context, actor *uModel.UserDetails) ([]*awModel.Period, error) {
	return s.openPeriods(ctx, actor.CircleID)
}

// Create makes one period per person, or none at all.
func (s *Service) Create(ctx context.Context, actor *uModel.UserDetails, req CreateReq) ([]*awModel.Period, error) {
	userIDs := slices.Compact(slices.Sorted(slices.Values(req.UserIDs)))
	if len(userIDs) == 0 {
		return nil, fail(400, "userIds must name at least one person")
	}
	if err := s.checkPeople(ctx, actor, userIDs); err != nil {
		return nil, err
	}
	periods := make([]*awModel.Period, 0, len(userIDs))
	for _, userID := range userIDs {
		period := &awModel.Period{CircleID: actor.CircleID, UserID: userID, CreatedBy: actor.ID}
		if err := setDates(period, req.PeriodReq, s.now()); err != nil {
			return nil, err
		}
		periods = append(periods, period)
	}
	var open int64
	if err := s.db.WithContext(ctx).Model(&awModel.Period{}).
		Where("circle_id = ? AND user_id IN ? AND status <> ? AND (return_at IS NULL OR return_at > ?)",
			actor.CircleID, userIDs, awModel.StatusEnded, s.now()).Count(&open).Error; err != nil {
		return nil, err
	}
	if open > 0 {
		return nil, fail(409, "Somebody already has time away planned")
	}
	// A period that is over but not marked so yet would trip the unique index.
	if _, err := s.movePeriods(ctx, actor.CircleID); err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Create(&periods).Error; err != nil {
		return nil, err
	}
	s.changed(ctx, actor.CircleID)
	return periods, nil
}

// Update changes the dates of an open period. One that has begun keeps its start.
func (s *Service) Update(ctx context.Context, actor *uModel.UserDetails, id int, req PeriodReq) (*awModel.Period, error) {
	period, err := s.find(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	now := s.now()
	if period.Status == awModel.StatusEnded || (period.ReturnAt != nil && !period.ReturnAt.After(now)) {
		return nil, errNotFound
	}
	startAt, begun := period.StartAt, !period.StartAt.After(now)
	if begun {
		req.StartDate = period.StartDate
	}
	if err := setDates(period, req, now); err != nil {
		return nil, err
	}
	if begun { // Also when the timezone changed.
		period.StartAt, period.Status = startAt, awModel.StatusActive
	}
	// Somebody may have ended it since it was read; that must not be undone.
	saved := s.db.WithContext(ctx).Model(period).Where("status <> ?", awModel.StatusEnded).Select("*").Updates(period)
	if saved.Error != nil {
		return nil, saved.Error
	}
	if saved.RowsAffected == 0 {
		return nil, errNotFound
	}
	s.changed(ctx, actor.CircleID)
	return period, nil
}

// End brings somebody back now, or cancels time away that has not begun. Ending a
// period twice is fine.
func (s *Service) End(ctx context.Context, actor *uModel.UserDetails, id int) error {
	period, err := s.find(ctx, actor, id)
	if err != nil || period.Status == awModel.StatusEnded {
		return err
	}
	if err := s.db.WithContext(ctx).Model(period).Update("status", awModel.StatusEnded).Error; err != nil {
		return err
	}
	s.changed(ctx, actor.CircleID)
	return nil
}

// changed tells the circle and applies the new dates to its tasks, also when the
// client does not wait for it.
func (s *Service) changed(ctx context.Context, circleID int) {
	s.broadcastPeriods(circleID)
	s.reconcile(context.WithoutCancel(ctx), circleID)
}

var errNotFound = fail(404, "Time away not found")

func (s *Service) find(ctx context.Context, actor *uModel.UserDetails, id int) (*awModel.Period, error) {
	var period awModel.Period
	err := s.db.WithContext(ctx).Where("id = ? AND circle_id = ?", id, actor.CircleID).First(&period).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	return &period, s.checkPeople(ctx, actor, []int{period.UserID})
}

// checkPeople reports whether the actor may set time away for all of userIDs:
// themselves, their sub-accounts, or anybody for an admin or manager.
func (s *Service) checkPeople(ctx context.Context, actor *uModel.UserDetails, userIDs []int) error {
	members, err := s.members(ctx, actor.CircleID)
	if err != nil {
		return err
	}
	active := make(map[int]*cModel.UserCircleDetail, len(members))
	for _, member := range members {
		active[member.UserID] = member
	}
	if active[actor.ID] == nil {
		return fail(403, "You are not a member of this circle")
	}
	manager := active[actor.ID].IsManagerOrAdmin()
	var children []int
	if err := s.db.WithContext(ctx).Model(&uModel.User{}).
		Where("parent_user_id = ? AND user_type = ?", actor.ID, uModel.UserTypeChild).Pluck("id", &children).Error; err != nil {
		return err
	}
	for _, userID := range userIDs {
		if !manager && userID != actor.ID && !slices.Contains(children, userID) {
			return fail(403, "You can only set time away for yourself and your sub-accounts")
		}
		if active[userID] == nil {
			return fail(400, "userIds must be members of your circle")
		}
	}
	return nil
}

// setDates checks the dates and works out the moments they stand for.
func setDates(period *awModel.Period, req PeriodReq, now time.Time) error {
	loc, err := time.LoadLocation(req.Timezone)
	if err != nil || req.Timezone == "" || req.Timezone == "Local" {
		return fail(400, "Unknown timezone")
	}
	start, err := civilDate(req.StartDate, loc)
	if err != nil {
		return fail(400, "startDate must be a date like 2026-01-31")
	}
	period.StartDate, period.StartAt, period.Timezone = req.StartDate, start, req.Timezone
	period.Status = awModel.StatusScheduled
	if !start.After(now) {
		period.Status = awModel.StatusActive
	}
	period.ReturnDate, period.ReturnAt = nil, nil
	if req.ReturnDate == nil {
		return nil
	}
	end, err := civilDate(*req.ReturnDate, loc)
	if err != nil {
		return fail(400, "returnDate must be a date like 2026-01-31")
	}
	if !end.After(start) {
		return fail(400, "returnDate must be after startDate")
	}
	if !end.After(now) {
		return fail(400, "returnDate is already past")
	}
	period.ReturnDate, period.ReturnAt = req.ReturnDate, &end
	return nil
}

// civilDate is the first moment of a day, also where the clocks skip midnight.
func civilDate(date string, loc *time.Location) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return time.Time{}, err
	}
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	if start.Day() != day.Day() {
		if _, end := start.ZoneBounds(); !end.IsZero() {
			start = end
		}
	}
	return start.UTC(), nil
}
