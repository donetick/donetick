package repo

import (
	"context"
	"time"

	awModel "donetick.com/core/internal/away/model"
	cModel "donetick.com/core/internal/circle/model"
	"gorm.io/gorm"
)

// LoadCalendar reads the open periods of a circle with their choices.
func LoadCalendar(ctx context.Context, db *gorm.DB, circleID int) (*awModel.Calendar, error) {
	periods, err := OpenPeriods(ctx, db, circleID)
	if err != nil {
		return nil, err
	}
	return awModel.NewCalendar(periods), nil
}

// OpenPeriods returns the scheduled and active periods of a circle.
func OpenPeriods(ctx context.Context, db *gorm.DB, circleID int) ([]*awModel.Period, error) {
	var periods []*awModel.Period
	if err := db.WithContext(ctx).Where("circle_id = ? AND status <> ?", circleID, awModel.StatusEnded).
		Order("start_at asc, id asc").Find(&periods).Error; err != nil {
		return nil, err
	}
	return periods, LoadChoices(ctx, db, periods...)
}

func LoadChoices(ctx context.Context, db *gorm.DB, periods ...*awModel.Period) error {
	if len(periods) == 0 {
		return nil
	}
	byID := make(map[int]*awModel.Period, len(periods))
	ids := make([]int, 0, len(periods))
	for _, period := range periods {
		period.Choices = []awModel.Choice{}
		byID[period.ID] = period
		ids = append(ids, period.ID)
	}
	var choices []awModel.Choice
	if err := db.WithContext(ctx).Where("period_id IN ?", ids).Order("chore_id asc").Find(&choices).Error; err != nil {
		return err
	}
	for _, choice := range choices {
		period := byID[choice.PeriodID]
		period.Choices = append(period.Choices, choice)
	}
	return nil
}

// LastReturns gives, per person, the period they most recently came back from.
// Periods cancelled before they began never took anybody away.
func LastReturns(ctx context.Context, db *gorm.DB, circleID int) (map[int]*awModel.Period, error) {
	var periods []*awModel.Period
	if err := db.WithContext(ctx).Where("circle_id = ? AND status = ? AND ended_at > start_at", circleID, awModel.StatusEnded).
		Order("ended_at asc, id asc").Find(&periods).Error; err != nil {
		return nil, err
	}
	last := make(map[int]*awModel.Period, len(periods))
	for _, period := range periods {
		last[period.UserID] = period
	}
	return last, nil
}

// Members returns the active members of a circle in the order they joined.
func Members(ctx context.Context, db *gorm.DB, circleID int) ([]*cModel.UserCircleDetail, error) {
	var members []*cModel.UserCircleDetail
	err := db.WithContext(ctx).Table("user_circles uc").
		Select("uc.*, u.username, u.display_name, u.image").
		Joins("JOIN users u ON u.id = uc.user_id").
		Where("uc.circle_id = ? AND uc.is_active = ?", circleID, true).
		Order("uc.id asc").Scan(&members).Error
	return members, err
}

// CirclesToReconcile returns the circles where time passing can change a task.
func CirclesToReconcile(ctx context.Context, db *gorm.DB) ([]int, error) {
	var ids []int
	err := db.WithContext(ctx).Raw(`
		SELECT circle_id FROM away_periods WHERE status <> ?
		UNION SELECT circle_id FROM away_covers
		UNION SELECT circle_id FROM away_grants
		UNION SELECT circle_id FROM chores WHERE on_hold`, awModel.StatusEnded).Scan(&ids).Error
	return ids, err
}

// Concerns reports whether anything in a circle has to do with somebody being
// away. Circles that never use it stop here.
func Concerns(ctx context.Context, db *gorm.DB, circleID int) (bool, error) {
	var found []int
	err := db.WithContext(ctx).Raw(`
		SELECT 1 FROM away_periods WHERE circle_id = ? AND status <> ?
		UNION SELECT 1 FROM away_covers WHERE circle_id = ?
		UNION SELECT 1 FROM away_grants WHERE circle_id = ?
		UNION SELECT 1 FROM chores WHERE circle_id = ? AND on_hold`,
		circleID, awModel.StatusEnded, circleID, circleID, circleID).Scan(&found).Error
	return len(found) > 0, err
}

// Lock makes concurrent runs for one circle take turns. It is a write, so SQLite
// takes its write lock before anything is read.
func Lock(ctx context.Context, tx *gorm.DB, circleID int) error {
	return tx.WithContext(ctx).Exec("UPDATE away_periods SET status = status WHERE circle_id = ? AND status <> ?",
		circleID, awModel.StatusEnded).Error
}

// End closes a period at the given moment.
func End(ctx context.Context, tx *gorm.DB, period *awModel.Period, at time.Time) error {
	at = at.UTC()
	period.Status = awModel.StatusEnded
	period.EndedAt = &at
	return tx.WithContext(ctx).Model(&awModel.Period{}).Where("id = ?", period.ID).
		Updates(map[string]interface{}{"status": awModel.StatusEnded, "ended_at": at}).Error
}

// CleanUp drops what refers to people or tasks that have left the circle, and
// reports whether a period went with them.
func CleanUp(ctx context.Context, tx *gorm.DB, circleID int) (bool, error) {
	db := tx.WithContext(ctx)
	const members = "SELECT user_id FROM user_circles WHERE circle_id = ? AND is_active = ?"
	const tasks = "SELECT id FROM chores WHERE circle_id = ?"
	const gone = "SELECT id FROM away_periods WHERE circle_id = ? AND user_id NOT IN (" + members + ")"
	const periods = 1 // its place in steps
	steps := []struct {
		query string
		args  []interface{}
	}{
		{"DELETE FROM away_choices WHERE period_id IN (" + gone + ")", []interface{}{circleID, circleID, true}},
		{"DELETE FROM away_periods WHERE circle_id = ? AND user_id NOT IN (" + members + ")", []interface{}{circleID, circleID, true}},
		{"DELETE FROM away_covers WHERE circle_id = ? AND chore_id NOT IN (" + tasks + ")", []interface{}{circleID, circleID}},
		{`DELETE FROM chore_assignees WHERE EXISTS (SELECT 1 FROM away_grants g WHERE g.circle_id = ?
			AND g.chore_id = chore_assignees.chore_id AND g.user_id = chore_assignees.user_id
			AND g.chore_id NOT IN (` + tasks + "))", []interface{}{circleID, circleID}},
		{"DELETE FROM away_grants WHERE circle_id = ? AND chore_id NOT IN (" + tasks + ")", []interface{}{circleID, circleID}},
	}
	removed := false
	for i, step := range steps {
		result := db.Exec(step.query, step.args...)
		if result.Error != nil {
			return false, result.Error
		}
		removed = removed || (i == periods && result.RowsAffected > 0)
	}
	return removed, nil
}
