package version

import (
	"context"

	syncModel "donetick.com/core/internal/sync/model"
	"gorm.io/gorm"
)

// Next locks the circle counter until the caller commits. Always pass the
// transaction that writes the corresponding change, never the root DB.
func Next(ctx context.Context, db *gorm.DB, circleID int) (int64, error) {
	var version int64
	err := db.WithContext(ctx).Raw(`
		INSERT INTO sync_cursors (circle_id, entity_type, max_version)
		VALUES (?, ?, 1)
		ON CONFLICT (circle_id, entity_type) DO UPDATE SET max_version = sync_cursors.max_version + 1
		RETURNING max_version`,
		circleID, syncModel.EntityTypeChore,
	).Scan(&version).Error
	return version, err
}
