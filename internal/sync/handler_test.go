package sync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	"donetick.com/core/internal/database/sqlitedb"
	lModel "donetick.com/core/internal/label/model"
	nModel "donetick.com/core/internal/notifier/model"
	pModel "donetick.com/core/internal/project/model"
	stModel "donetick.com/core/internal/subtask/model"
	stRepo "donetick.com/core/internal/subtask/repo"
	syncModel "donetick.com/core/internal/sync/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type syncResponse struct {
	Changes struct {
		Chores []chModel.Chore `json:"chores"`
	} `json:"changes"`
	Deletions struct {
		Chores    []int `json:"chores"`
		Histories []int `json:"choreHistories"`
	} `json:"deletions"`
	Cursor  int64 `json:"cursor"`
	HasMore bool  `json:"hasMore"`
}

func newSyncHandlerTest(t *testing.T) (*chRepo.ChoreRepository, *gorm.DB, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := sqlitedb.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&chModel.Chore{},
		&chModel.ChoreAssignees{},
		&chModel.ChoreHistory{},
		&chModel.ChoreLabels{},
		&chModel.TimeSession{},
		&stModel.SubTask{},
		&cModel.UserCircle{},
		&lModel.Label{},
		&nModel.Notification{},
		&stModel.SubTask{},
		&syncModel.SyncCursor{},
		&syncModel.Tombstone{},
		&pModel.Project{},
		&pModel.ProjectMember{},
	))

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	repository := chRepo.NewChoreRepository(db, cfg)
	handler := NewHandler(repository)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("id", &uModel.UserDetails{User: uModel.User{ID: 2, CircleID: 1}})
		c.Next()
	})
	router.GET("/sync/changes", handler.GetChanges)
	return repository, db, router
}

func getSyncChanges(t *testing.T, router *gin.Engine, since int64) syncResponse {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/sync/changes?since=%d", since), nil)
	router.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var response syncResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	return response
}

func TestGetChangesPaginatesScopedTombstonesWithoutSkippingBoundary(t *testing.T) {
	_, db, router := newSyncHandlerTest(t)
	tombstones := make([]syncModel.Tombstone, defaultSyncLimit+1)
	userID := 2
	for i := range tombstones {
		tombstones[i] = syncModel.Tombstone{
			CircleID:    1,
			EntityType:  syncModel.EntityTypeChore,
			EntityID:    i + 1,
			UserID:      &userID,
			SyncVersion: int64(i + 1),
		}
	}
	require.NoError(t, db.Create(&tombstones).Error)

	firstPage := getSyncChanges(t, router, 0)
	require.True(t, firstPage.HasMore)
	require.Equal(t, int64(defaultSyncLimit), firstPage.Cursor)
	require.Len(t, firstPage.Deletions.Chores, defaultSyncLimit)
	require.Equal(t, 1, firstPage.Deletions.Chores[0])
	require.Equal(t, defaultSyncLimit, firstPage.Deletions.Chores[defaultSyncLimit-1])

	secondPage := getSyncChanges(t, router, firstPage.Cursor)
	require.False(t, secondPage.HasMore)
	require.Equal(t, int64(defaultSyncLimit+1), secondPage.Cursor)
	require.Equal(t, []int{defaultSyncLimit + 1}, secondPage.Deletions.Chores)
}

// A revocation followed by a re-grant used to reach a client as both a deletion and
// a change in the same response. Clients apply deletions after upserts, so the chore
// vanished until its next edit. The re-grant now removes the user's stale tombstone,
// so a client that syncs both steps at once simply keeps the chore.
func TestGetChangesDropsRevocationSupersededByRegrant(t *testing.T) {
	repository, db, router := newSyncHandlerTest(t)
	for _, userID := range []int{1, 2} {
		require.NoError(t, db.Create(&cModel.UserCircle{UserID: userID, CircleID: 1, IsActive: true}).Error)
	}
	chore := &chModel.Chore{ID: 10, Name: "private chore", CircleID: 1, CreatedBy: 1, IsPrivate: true}
	require.NoError(t, db.Create(chore).Error)
	require.NoError(t, db.Create(&chModel.ChoreAssignees{ChoreID: chore.ID, UserID: 2}).Error)

	require.NoError(t, repository.UpdateChoreVisibility(t.Context(), chore, nil))
	var revocation syncModel.Tombstone
	require.NoError(t, db.Where("entity_id = ? AND user_id = ?", chore.ID, 2).First(&revocation).Error)

	require.NoError(t, repository.UpdateChoreVisibility(t.Context(), chore, []int{2}))
	require.Greater(t, chore.SyncVersion, revocation.SyncVersion)

	var remaining int64
	require.NoError(t, db.Model(&syncModel.Tombstone{}).Where("entity_id = ? AND user_id = ?", chore.ID, 2).Count(&remaining).Error)
	require.Zero(t, remaining, "re-grant should drop the user's stale tombstone")

	response := getSyncChanges(t, router, 0)
	require.Empty(t, response.Deletions.Chores)
	require.Len(t, response.Changes.Chores, 1)
	require.Equal(t, chore.ID, response.Changes.Chores[0].ID)
	require.Equal(t, chore.SyncVersion, response.Changes.Chores[0].SyncVersion)
}

func TestSyncSubtasksAndRollback(t *testing.T) {
	repo, db, router := newSyncHandlerTest(t)
	ctx := t.Context()
	chore := &chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, Name: "task"}
	require.NoError(t, repo.UpsertChore(ctx, chore))
	before := getSyncChanges(t, router, 0)
	require.Error(t, repo.ArchiveChore(ctx, 10, 99, 1))
	sub := stRepo.NewSubTasksRepository(db)
	require.NoError(t, sub.UpdateSubtask(ctx, 10, nil, []stModel.SubTask{{Name: "step"}}))
	added := getSyncChanges(t, router, before.Cursor)
	require.Equal(t, before.Cursor+1, added.Cursor, "failed write should roll back its version")
	require.Len(t, added.Changes.Chores, 1)
	item := (*added.Changes.Chores[0].SubTasks)[0]
	now := time.Now()
	toggled, err := sub.UpdateSubTaskStatus(ctx, 2, 10, item.ID, &now)
	require.NoError(t, err)
	done := getSyncChanges(t, router, added.Cursor)
	require.Equal(t, done.Cursor, toggled, "clients need the new version for their next action")
	require.Len(t, done.Changes.Chores, 1)
	require.NotNil(t, (*done.Changes.Chores[0].SubTasks)[0].CompletedAt)
	require.NoError(t, sub.ResetSubtasksCompletion(ctx, 10))
	reset := getSyncChanges(t, router, done.Cursor)
	require.Len(t, reset.Changes.Chores, 1)
	require.Nil(t, (*reset.Changes.Chores[0].SubTasks)[0].CompletedAt)
	require.NoError(t, sub.ResetSubtasksCompletion(ctx, 10))
	require.Equal(t, reset.Cursor, getSyncChanges(t, router, 0).Cursor, "nothing to reset, nothing to sync")

	// Unticking keeps an author, which must not reach the next occurrence.
	_, err = sub.UpdateSubTaskStatus(ctx, 2, 10, item.ID, nil)
	require.NoError(t, err)
	require.NoError(t, sub.ResetSubtasksCompletion(ctx, 10))
	var authored int64
	require.NoError(t, db.Model(&stModel.SubTask{}).Where("chore_id = ? AND completed_by <> 0", 10).Count(&authored).Error)
	require.Zero(t, authored)
}

func TestSyncHistoryRemoval(t *testing.T) {
	repo, db, router := newSyncHandlerTest(t)
	ctx := t.Context()
	require.NoError(t, db.Create(&chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2}).Error)
	for _, status := range []chModel.ChoreHistoryStatus{chModel.ChoreHistoryStatusStarted, chModel.ChoreHistoryStatusCompleted} {
		h := &chModel.ChoreHistory{ChoreID: 10, CompletedBy: 2, Status: status}
		require.NoError(t, repo.CreateChoreHistory(ctx, h))
		if h.Status == chModel.ChoreHistoryStatusStarted {
			require.NoError(t, repo.DeleteTimeSession(ctx, 1, 10))
		} else {
			require.NoError(t, repo.UndoChoreAction(ctx, 10, h.ID, 1, nil, nil))
		}
		require.Equal(t, []int{h.ID}, getSyncChanges(t, router, h.SyncVersion).Deletions.Histories)
	}
}

// A sync read must not take SQLite's only write lock, or every client syncing
// after a change would block writers and each other.
func TestSyncSnapshotDoesNotBlockSQLiteWriters(t *testing.T) {
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "sync.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(50)", &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&chModel.Chore{}, &syncModel.SyncCursor{}))
	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	repo := chRepo.NewChoreRepository(db, cfg)
	require.NoError(t, repo.WithSyncSnapshot(t.Context(), func(*chRepo.ChoreRepository) error {
		return repo.UpsertChore(t.Context(), &chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, Name: "task"})
	}))
}

// Leaving a circle saves chores as loaded, labels included.
func TestUpdateChoresKeepsLabels(t *testing.T) {
	repo, db, _ := newSyncHandlerTest(t)
	label := lModel.Label{Name: "label", CreatedBy: 2}
	require.NoError(t, db.Create(&label).Error)
	require.NoError(t, db.Create(&chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, Name: "task"}).Error)
	require.NoError(t, db.Create(&chModel.ChoreLabels{ChoreID: 10, LabelID: label.ID, UserID: 2}).Error)
	chores, err := repo.GetChores(t.Context(), 1, 2, true, nil, false)
	require.NoError(t, err)
	require.Len(t, chores, 1)
	chores[0].CircleID = 9
	require.NoError(t, repo.UpdateChores(t.Context(), chores))
	moved, err := repo.GetChores(t.Context(), 9, 2, true, nil, false)
	require.NoError(t, err)
	require.Len(t, moved, 1)
	require.Len(t, *moved[0].LabelsV2, 1)
}
