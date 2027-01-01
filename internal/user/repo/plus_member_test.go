package user

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"donetick.com/core/config"
	sModel "donetick.com/core/external/payment/model"
	cModel "donetick.com/core/internal/circle/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Every loader that fills in the subscription must agree on who is plus, and
// must agree with IsPlusMember on the repository, which gates by ID.
func TestLoadedUserPlusStatus(t *testing.T) {
	const (
		parentID = 1
		childID  = 2
	)
	for _, tc := range []struct {
		name       string
		hosted     bool
		subscribed bool
		wantParent bool
		wantChild  bool
	}{
		{name: "self-hosted", wantParent: true, wantChild: true},
		{name: "hosted without subscription", hosted: true},
		{name: "hosted with subscription", hosted: true, subscribed: true, wantParent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "plus.db")), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&uModel.User{}, &uModel.UserNotificationTarget{},
				&uModel.APIToken{}, &cModel.Circle{}, &sModel.Subscription{}))

			parent := parentID
			require.NoError(t, db.Create(&[]uModel.User{
				{ID: parentID, Username: "parent", Email: "parent@example.com", CircleID: 1},
				{ID: childID, Username: "parent_child", CircleID: 1, UserType: uModel.UserTypeChild, ParentUserID: &parent},
			}).Error)
			require.NoError(t, db.Create(&[]uModel.APIToken{
				{Name: "parent", UserID: parentID, Token: "parent-token"},
				{Name: "child", UserID: childID, Token: "child-token"},
			}).Error)
			if tc.subscribed {
				expiresAt := time.Now().UTC().Add(time.Hour)
				require.NoError(t, db.Create(&sModel.Subscription{
					ID: "sub", UserID: parentID, CircleID: 1, ExternalSubscriptionID: "sub",
					Status: "active", ExpiresAt: &expiresAt,
				}).Error)
			}

			cfg := &config.Config{IsDoneTickDotCom: tc.hosted}
			cfg.Database.Type = "sqlite"
			repo := NewUserRepository(db, cfg)
			c := context.Background()

			for _, u := range []struct {
				id       int
				username string
				token    string
				want     bool
			}{
				{parentID, "parent", "parent-token", tc.wantParent},
				{childID, "parent_child", "child-token", tc.wantChild},
			} {
				byID, err := repo.GetUserByID(c, u.id)
				require.NoError(t, err)
				require.Equal(t, u.want, byID.IsPlusMember(), "GetUserByID(%s)", u.username)

				byUsername, err := repo.GetUserByUsername(c, u.username)
				require.NoError(t, err)
				require.Equal(t, u.want, byUsername.IsPlusMember(), "GetUserByUsername(%s)", u.username)

				byToken, err := repo.GetUserByToken(c, u.token)
				require.NoError(t, err)
				require.Equal(t, u.want, byToken.IsPlusMember(), "GetUserByToken(%s)", u.username)

				plus, err := repo.IsPlusMember(c, u.id)
				require.NoError(t, err)
				require.Equal(t, u.want, plus, "IsPlusMember(%s)", u.username)
			}
		})
	}
}
