// Package version allocates the per-circle versions that order sync changes.
//
// Allocating a version locks the circle's cursor row until the transaction ends,
// so every transaction that needs one must take its row locks in this order, or
// two of them can deadlock on PostgreSQL:
//
//  1. projects or labels, by ascending ID
//  2. the sync cursor, by ascending circle ID
//  3. chores, then everything that belongs to them
package version

import (
	"context"
	"errors"

	syncModel "donetick.com/core/internal/sync/model"
	"gorm.io/gorm"
)

// Lock takes the circle's cursor lock without using up a version. Call it before
// locking chores when the versions themselves are only allocated later on.
func Lock(ctx context.Context, tx *gorm.DB, circleID int) error {
	return tx.WithContext(ctx).Exec(`
		INSERT INTO sync_cursors (circle_id, entity_type, max_version)
		VALUES (?, ?, 0)
		ON CONFLICT (circle_id, entity_type) DO UPDATE SET max_version = sync_cursors.max_version`,
		circleID, syncModel.EntityTypeChore,
	).Error
}

// Next locks the circle counter until the caller commits. Always pass the
// transaction that writes the corresponding change, never the root DB.
func Next(ctx context.Context, db *gorm.DB, circleID int) (int64, error) {
	return Reserve(ctx, db, circleID, 1)
}

// Reserve allocates count consecutive versions and returns the first one.
// The caller must write the changes in the same transaction.
func Reserve(ctx context.Context, tx *gorm.DB, circleID, count int) (int64, error) {
	if count <= 0 {
		return 0, errors.New("sync version count must be positive")
	}
	var endVersion int64
	err := tx.WithContext(ctx).Raw(`
		INSERT INTO sync_cursors (circle_id, entity_type, max_version)
		VALUES (?, ?, ?)
		ON CONFLICT (circle_id, entity_type) DO UPDATE SET max_version = sync_cursors.max_version + ?
		RETURNING max_version`,
		circleID, syncModel.EntityTypeChore, count, count,
	).Scan(&endVersion).Error
	return endVersion - int64(count) + 1, err
}
