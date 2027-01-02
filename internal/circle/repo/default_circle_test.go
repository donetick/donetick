package repo

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	cModel "donetick.com/core/internal/circle/model"
)

// On SQLite, mixed UTC (+00:00) and negative-offset local (-08:00) timestamps
// do not sort chronologically as text. Resolving a user's default/original
// circle by user_circles.id (and excluding the circle being left) ensures an
// admin membership in a joined circle never shadows the user's home circle.
func TestDefaultAndOriginalCircleWithMixedTimestampOffsets(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "c.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&cModel.Circle{}, &cModel.UserCircle{}))
	r := &CircleRepository{db: db}

	require.NoError(t, db.Create(&cModel.Circle{ID: 1, Name: "shared", InviteCode: "s"}).Error)
	require.NoError(t, db.Create(&cModel.Circle{ID: 2, Name: "home", InviteCode: "h"}).Error)

	pst := time.FixedZone("PST", -8*3600)
	signupUTC := time.Date(2026, 12, 2, 1, 58, 51, 0, time.UTC)
	joinLocal := time.Date(2026, 12, 1, 18, 1, 29, 0, pst) // later instant, lexicographically earlier string

	require.NoError(t, db.Create(&cModel.UserCircle{
		UserID: 2, CircleID: 2, Role: cModel.UserRoleAdmin, IsActive: true, CreatedAt: signupUTC,
	}).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{
		UserID: 2, CircleID: 1, Role: cModel.UserRoleAdmin, IsActive: true, CreatedAt: joinLocal,
	}).Error)

	def, err := r.GetDefaultCircle(t.Context(), 2)
	require.NoError(t, err)
	require.Equal(t, 2, def.ID)

	orig, err := r.GetUserOriginalCircle(t.Context(), 2)
	require.NoError(t, err)
	require.Equal(t, 2, orig)

	exclShared, err := r.GetUserOriginalCircleExcluding(t.Context(), 2, 1)
	require.NoError(t, err)
	require.Equal(t, 2, exclShared)

	exclHome, err := r.GetUserOriginalCircleExcluding(t.Context(), 2, 2)
	require.NoError(t, err)
	require.Equal(t, 1, exclHome)
}
