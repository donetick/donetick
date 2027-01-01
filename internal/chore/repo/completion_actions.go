package chore

import (
	"context"
	"errors"
	"fmt"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"donetick.com/core/internal/sync/version"
	tModel "donetick.com/core/internal/thing/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Completion and its Thing changes share a transaction. Skipping never calls this.
func (r *ChoreRepository) applyCompletionActions(ctx context.Context, tx *gorm.DB, chore *chModel.Chore) error {
	changed := make(map[int]string)
	for _, action := range chore.CompletionActions {
		var thing tModel.Thing
		query := tx
		if r.dbType == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := query.Where("id = ? AND user_id = ?", action.ThingID, chore.CreatedBy).First(&thing).Error; err != nil {
			return fmt.Errorf("Completion action Thing is unavailable: %w", err)
		}
		state, err := action.NextState(&thing)
		if err != nil {
			return err
		}
		changed[thing.ID] = state
		now := time.Now().UTC()
		if err := tx.Model(&thing).Updates(map[string]interface{}{"state": state, "updated_at": now}).Error; err != nil {
			return err
		}
		if err := tx.Create(&tModel.ThingHistory{ThingID: thing.ID, State: state, CreatedAt: &now, UpdatedAt: &now}).Error; err != nil {
			return err
		}
	}
	// Evaluate the final value once after all actions, without recursively completing tasks.
	for thingID, state := range changed {
		var links []tModel.ThingChore
		if err := tx.Where("thing_id = ?", thingID).Find(&links).Error; err != nil {
			return err
		}
		for _, link := range links {
			if !link.Matches(state) {
				continue
			}
			// The Thing belongs to the completed chore's owner. Like a direct Thing
			// update, it only activates chores that owner can still see, so a task
			// in a project hidden from them is left alone.
			var target chModel.Chore
			err := privacyJoins(tx.Model(&chModel.Chore{}), chore.CreatedBy).
				Where("chores.id = ? AND chores.circle_id = ?", link.ChoreID, chore.CircleID).
				Where(privacyPredicate(chore.CreatedBy)).
				First(&target).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if target.IsActive && target.NextDueDate != nil {
				continue
			}
			v, err := version.Next(ctx, tx, target.CircleID)
			if err != nil {
				return err
			}
			if err := tx.Model(&target).Updates(map[string]interface{}{"next_due_date": time.Now().UTC(), "planned_for": nil, "is_active": true, "sync_version": v}).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
