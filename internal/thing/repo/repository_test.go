package chore

import (
	"path/filepath"
	"testing"

	"donetick.com/core/config"
	"donetick.com/core/internal/database"
	"donetick.com/core/internal/database/sqlitedb"
	tModel "donetick.com/core/internal/thing/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDeleteThingRemovesItsHistory(t *testing.T) {
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "things.db"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))
	thing := &tModel.Thing{Name: "sensor", UserID: 1, Type: "boolean", State: "false"}
	require.NoError(t, db.Create(thing).Error)
	require.NoError(t, db.Create(&tModel.ThingHistory{ThingID: thing.ID, State: "true"}).Error)

	require.NoError(t, NewThingRepository(db, &config.Config{}).DeleteThing(t.Context(), thing.ID))

	for _, model := range []any{&tModel.Thing{}, &tModel.ThingHistory{}} {
		var count int64
		require.NoError(t, db.Model(model).Count(&count).Error)
		require.Zero(t, count)
	}
}
