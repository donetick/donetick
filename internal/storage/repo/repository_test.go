package repo

import (
	"path/filepath"
	"testing"
	"time"

	"donetick.com/core/config"
	"donetick.com/core/internal/database/sqlitedb"
	errorx "donetick.com/core/internal/error"
	st "donetick.com/core/internal/storage/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAddMediaRecordCircleQuota(t *testing.T) {
	for _, tc := range []struct {
		name    string
		quota   int
		wantErr error
	}{
		{name: "unset quota"},
		{name: "at the circle limit", quota: 19},
		{name: "over the circle limit", quota: 18, wantErr: errorx.ErrNotEnoughSpace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "storage.db"), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&st.StorageUsage{}, &st.StorageFile{}))
			require.NoError(t, db.Create(&[]st.StorageUsage{
				{UserID: 1, CircleID: 1, UsedBytes: 2},
				{UserID: 2, CircleID: 1, UsedBytes: 7},
				{UserID: 3, CircleID: 2, UsedBytes: 100},
			}).Error)

			cfg := &config.Config{}
			cfg.Storage.MaxUserStorage = tc.quota
			repo := NewStorageRepository(db, cfg)
			expiry := time.Now().Add(time.Hour)
			user := &uModel.UserDetails{User: uModel.User{ID: 1, CircleID: 1, Expiration: &expiry}}
			media := &st.StorageFile{FilePath: "users/1/photo.png", SizeBytes: 10, UserID: 1}
			err = repo.AddMediaRecord(t.Context(), media, user)

			wantUsage, wantFiles := 19, int64(1)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				wantUsage, wantFiles = 9, 0
			} else {
				require.NoError(t, err)
			}
			used, total, err := repo.GetStorageStats(t.Context(), user)
			require.NoError(t, err)
			require.Equal(t, wantUsage, used)
			require.Equal(t, tc.quota, total)
			var files int64
			require.NoError(t, db.Model(&st.StorageFile{}).Count(&files).Error)
			require.Equal(t, wantFiles, files)
		})
	}
}

// Sub accounts are created without a storage_usages row. Their first upload must
// create it instead of being reported as out of space.
func TestAddMediaRecordCreatesMissingUsageRow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		quota     int
		wantFirst error
		wantLast  error
		wantUsage int
	}{
		{name: "no quota", wantUsage: 27},
		{name: "within the circle quota", quota: 27, wantUsage: 27},
		{name: "second upload over the circle quota", quota: 26, wantLast: errorx.ErrNotEnoughSpace, wantUsage: 17},
		{name: "first upload over the circle quota", quota: 16, wantFirst: errorx.ErrNotEnoughSpace, wantLast: errorx.ErrNotEnoughSpace, wantUsage: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "storage.db")), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&st.StorageUsage{}, &st.StorageFile{}))
			require.NoError(t, db.Create(&st.StorageUsage{UserID: 1, CircleID: 1, UsedBytes: 7}).Error)

			cfg := &config.Config{}
			cfg.Storage.MaxUserStorage = tc.quota
			repo := NewStorageRepository(db, cfg)
			expiry := time.Now().Add(time.Hour)
			user := &uModel.UserDetails{User: uModel.User{ID: 2, CircleID: 1, Expiration: &expiry}}

			first := &st.StorageFile{FilePath: "users/2/first.png", SizeBytes: 10, UserID: 2}
			require.ErrorIs(t, repo.AddMediaRecord(t.Context(), first, user), tc.wantFirst)
			last := &st.StorageFile{FilePath: "users/2/last.png", SizeBytes: 10, UserID: 2}
			require.ErrorIs(t, repo.AddMediaRecord(t.Context(), last, user), tc.wantLast)

			used, _, err := repo.GetStorageStats(t.Context(), user)
			require.NoError(t, err)
			require.Equal(t, tc.wantUsage, used)

			var other st.StorageUsage
			require.NoError(t, db.Where("user_id = ?", 1).First(&other).Error)
			require.Equal(t, 7, other.UsedBytes, "uploads must not count towards another member")

			if tc.wantFirst == nil {
				require.NoError(t, repo.RemoveFileRecords(t.Context(), []*st.StorageFile{first}, 2))
				used, _, err = repo.GetStorageStats(t.Context(), user)
				require.NoError(t, err)
				require.Equal(t, tc.wantUsage-10, used, "deleting the file frees its space")
			}
		})
	}
}
