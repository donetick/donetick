package bridge

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSettingsRepositoryFirstBoot(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	repo := NewSettingsRepository(db)
	ctx := t.Context()

	// No migration yet, then the new table with no saved settings.
	settings, err := repo.Get(ctx)
	require.NoError(t, err)
	require.Nil(t, settings)
	require.NoError(t, db.AutoMigrate(&Settings{}))
	settings, err = repo.Get(ctx)
	require.NoError(t, err)
	require.Nil(t, settings)

	require.NoError(t, repo.Upsert(ctx, &Settings{Enabled: true, InstanceID: "test"}))
	settings, err = repo.Get(ctx)
	require.NoError(t, err)
	require.NotNil(t, settings)
	require.Equal(t, "test", settings.InstanceID)
}
