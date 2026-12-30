package chore

import (
	"context"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	pModel "donetick.com/core/internal/project/model"

	"donetick.com/core/internal/project/access"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AssigneeOrder is the order a chore's assignees take turns in: the configured
// rotation order first, then everybody else as they were assigned.
func AssigneeOrder(chore *chModel.Chore) []int { return configuredOrder(chore) }

// GetChoresForAway loads the chores, or just one, that somebody being away can
// concern: those on hold, and with userIDs away also those with a due date that
// are assigned to one of them or to nobody. A chore waiting for approval is done
// as far as its assignee is concerned.
func (r *ChoreRepository) GetChoresForAway(ctx context.Context, circleID int, userIDs []int, only *int) ([]*chModel.Chore, error) {
	concerned := r.db.Where("on_hold = ?", true)
	if len(userIDs) > 0 {
		concerned = concerned.Or("is_active = ? AND next_due_date IS NOT NULL AND (assigned_to IS NULL OR assigned_to = 0 OR assigned_to IN ?)", true, userIDs)
	}
	query := r.db.WithContext(ctx).Preload("Assignees", preloadAssignees).Preload("Project").
		Where("circle_id = ? AND status <> ?", circleID, chModel.ChoreStatusPendingApproval).Where(concerned)
	if only != nil {
		query = query.Where("id = ?", *only)
	}
	var chores []*chModel.Chore
	if err := query.Order("id asc").Find(&chores).Error; err != nil {
		return nil, err
	}
	projects := make([]*pModel.Project, 0)
	for _, chore := range chores {
		if chore.Project != nil {
			projects = append(projects, chore.Project)
		}
	}
	return chores, access.LoadMembers(ctx, r.db, projects...)
}

// AwayState is the part of a chore that depends on who is away.
type AwayState struct {
	AssignedTo  *int
	OnHold      bool
	OnHoldUntil *time.Time
	NextDueDate *time.Time
}

// ApplyAway saves state unless the chore changed since it was read, and reports
// whether it did.
func (r *ChoreRepository) ApplyAway(ctx context.Context, chore *chModel.Chore, state AwayState) (bool, error) {
	saved := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if r.dbType == "postgres" {
			// Lock the chore before the sync cursor, as edits do, so the two cannot deadlock.
			var locked []int
			if err := tx.Model(&chModel.Chore{}).Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id = ? AND sync_version = ?", chore.ID, chore.SyncVersion).Pluck("id", &locked).Error; err != nil {
				return err
			}
			if len(locked) == 0 {
				return nil
			}
		}
		version, err := r.nextSyncVersionWithDB(ctx, tx, chore.CircleID)
		if err != nil {
			return err
		}
		planned := chore.PlannedFor
		if state.NextDueDate == nil || chore.NextDueDate == nil || !state.NextDueDate.Equal(*chore.NextDueDate) {
			planned = nil
		}
		result := tx.Model(&chModel.Chore{}).Where("id = ? AND sync_version = ?", chore.ID, chore.SyncVersion).
			Updates(map[string]interface{}{
				"assigned_to":   state.AssignedTo,
				"on_hold":       state.OnHold,
				"on_hold_until": state.OnHoldUntil,
				"next_due_date": state.NextDueDate,
				"planned_for":   planned,
				"sync_version":  version,
			})
		saved = result.RowsAffected > 0
		return result.Error
	})
	return saved && err == nil, err
}
