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
		Chores    []chModel.Chore        `json:"chores"`
		Histories []chModel.ChoreHistory `json:"choreHistories"`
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
		&chModel.AssignmentRotationProgress{},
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
	missing, err := sub.UpdateSubTaskStatus(ctx, 2, 10, item.ID+1, &now)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.Zero(t, missing)
	require.Empty(t, getSyncChanges(t, router, added.Cursor).Changes.Chores)
	toggled, err := sub.UpdateSubTaskStatus(ctx, 2, 10, item.ID, &now)
	require.NoError(t, err)
	require.Equal(t, added.Cursor+1, toggled)
	done := getSyncChanges(t, router, added.Cursor)
	require.Equal(t, done.Cursor, toggled, "clients need the new version for their next action")
	require.Len(t, done.Changes.Chores, 1)
	require.NotNil(t, (*done.Changes.Chores[0].SubTasks)[0].CompletedAt)
}

func TestCompletionSyncsSubtasksInOneVersion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		frequency chModel.FrequencyType
		approve   bool
	}{
		{"recurring", chModel.FrequencyTypeDaily, false},
		{"approval", chModel.FrequencyTypeDaily, true},
		{"once", chModel.FrequencyTypeOnce, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, db, router := newSyncHandlerTest(t)
			ctx := t.Context()
			now := time.Now()
			chore := &chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, FrequencyType: tc.frequency}
			require.NoError(t, repo.UpsertChore(ctx, chore))
			require.NoError(t, db.Create(&[]stModel.SubTask{
				{ChoreID: 10, CompletedAt: &now, CompletedBy: 2},
				{ChoreID: 10, CompletedBy: 2}, // Unticked, but still has an author.
			}).Error)
			if tc.approve {
				require.NoError(t, repo.SetChorePendingApproval(ctx, chore, nil, 2, &now))
				require.NoError(t, db.First(chore, chore.ID).Error) // Approve the submitted revision.
			}
			before := getSyncChanges(t, router, 0)
			if tc.approve {
				require.NoError(t, repo.ApproveChore(ctx, chore, 2, &now, nil, false))
			} else {
				require.NoError(t, repo.CompleteChore(ctx, chore, nil, 2, &now, &now, nil, false))
			}
			page := getSyncChanges(t, router, before.Cursor)
			require.Equal(t, before.Cursor+1, page.Cursor)
			require.Len(t, page.Changes.Chores, 1)
			require.Len(t, page.Changes.Histories, 1)
			require.Equal(t, page.Cursor, page.Changes.Histories[0].SyncVersion)
			require.Equal(t, page.Cursor, page.Changes.Chores[0].SyncVersion)
			tasks := *page.Changes.Chores[0].SubTasks
			require.Len(t, tasks, 2)
			if tc.frequency == chModel.FrequencyTypeOnce {
				require.ElementsMatch(t, *before.Changes.Chores[0].SubTasks, tasks)
			} else {
				for _, task := range tasks {
					require.Nil(t, task.CompletedAt)
					require.Zero(t, task.CompletedBy)
				}
			}
		})
	}
}

func TestFailedSubtaskResetRollsBackCompletion(t *testing.T) {
	repo, db, router := newSyncHandlerTest(t)
	ctx := t.Context()
	now := time.Now()
	chore := &chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, FrequencyType: chModel.FrequencyTypeDaily}
	require.NoError(t, repo.UpsertChore(ctx, chore))
	require.NoError(t, db.Create(&stModel.SubTask{ChoreID: 10, CompletedAt: &now}).Error)
	require.NoError(t, db.Exec("CREATE TRIGGER fail_reset BEFORE UPDATE ON sub_tasks BEGIN SELECT RAISE(ABORT, 'reset failed'); END").Error)
	require.ErrorContains(t, repo.CompleteChore(ctx, chore, nil, 2, &now, &now, nil, false), "reset failed")
	page := getSyncChanges(t, router, chore.SyncVersion)
	require.Empty(t, page.Changes.Chores)
	require.Empty(t, page.Changes.Histories)
}

func TestDeleteOldTimerSyncsDurationAndKeepsActiveTimer(t *testing.T) {
	repo, db, router := newSyncHandlerTest(t)
	ctx := t.Context()
	chore := &chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, Status: chModel.ChoreStatusInProgress}
	require.NoError(t, repo.UpsertChore(ctx, chore))
	h := &chModel.ChoreHistory{ChoreID: 10, CompletedBy: 2, Status: chModel.ChoreHistoryStatusCompleted}
	require.NoError(t, repo.CreateChoreHistory(ctx, h))
	old := chModel.TimeSession{ChoreID: 10, ChoreHistoryID: h.ID, Duration: 42, Status: chModel.TimeSessionStatusCompleted}
	require.NoError(t, db.Create(&old).Error)
	active, err := repo.CreateTimeSession(ctx, chore, 2)
	require.NoError(t, err)
	before := getSyncChanges(t, router, 0)
	require.Len(t, before.Changes.Histories, 2)
	require.Equal(t, 42, *before.Changes.Histories[0].Duration)
	v, err := repo.DeleteTimeSession(ctx, old.ID, 10, 1)
	require.NoError(t, err)
	require.Zero(t, v)
	page := getSyncChanges(t, router, before.Cursor)
	require.Empty(t, page.Changes.Chores)
	require.Empty(t, page.Deletions.Histories)
	require.Len(t, page.Changes.Histories, 1)
	require.Equal(t, h.ID, page.Changes.Histories[0].ID)
	require.Nil(t, page.Changes.Histories[0].Duration)

	v, err = repo.DeleteTimeSession(ctx, active.ID, 10, 1)
	require.NoError(t, err)
	reset := getSyncChanges(t, router, page.Cursor)
	require.Equal(t, v, reset.Cursor)
	require.Equal(t, []int{active.ChoreHistoryID}, reset.Deletions.Histories)
	require.Len(t, reset.Changes.Chores, 1)
	require.Equal(t, chModel.ChoreStatusNoStatus, reset.Changes.Chores[0].Status)
}

// Two starts at once can leave a chore with two unfinished timers. Deleting one
// must leave the chore's status matching the other.
func TestDeleteTimerFollowsRemainingTimer(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		chore, want             chModel.Status
		firstTimer, secondTimer chModel.TimeSessionStatus
	}{
		{"both running", chModel.ChoreStatusInProgress, chModel.ChoreStatusInProgress, chModel.TimeSessionStatusActive, chModel.TimeSessionStatusActive},
		{"running one remains", chModel.ChoreStatusPaused, chModel.ChoreStatusInProgress, chModel.TimeSessionStatusPaused, chModel.TimeSessionStatusActive},
		{"paused one remains", chModel.ChoreStatusInProgress, chModel.ChoreStatusPaused, chModel.TimeSessionStatusActive, chModel.TimeSessionStatusPaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, db, router := newSyncHandlerTest(t)
			ctx := t.Context()
			chore := &chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2, Status: tc.chore}
			require.NoError(t, repo.UpsertChore(ctx, chore))
			first, err := repo.CreateTimeSession(ctx, chore, 2)
			require.NoError(t, err)
			second, err := repo.CreateTimeSession(ctx, chore, 2)
			require.NoError(t, err)
			require.NoError(t, db.Model(first).Update("status", tc.firstTimer).Error)
			require.NoError(t, db.Model(second).Update("status", tc.secondTimer).Error)
			before := getSyncChanges(t, router, 0)

			v, err := repo.DeleteTimeSession(ctx, first.ID, 10, 1)
			require.NoError(t, err)
			page := getSyncChanges(t, router, before.Cursor)
			if tc.want == tc.chore {
				require.Zero(t, v)
				require.Empty(t, page.Changes.Chores)
			} else {
				require.Equal(t, page.Cursor, v)
				require.Len(t, page.Changes.Chores, 1)
			}
			var stored chModel.Chore
			require.NoError(t, db.First(&stored, 10).Error)
			require.Equal(t, tc.want, stored.Status)

			v, err = repo.DeleteTimeSession(ctx, second.ID, 10, 1)
			require.NoError(t, err)
			require.NotZero(t, v)
			require.NoError(t, db.First(&stored, 10).Error)
			require.Equal(t, chModel.ChoreStatusNoStatus, stored.Status)
		})
	}
}

func TestSyncHistoryRemoval(t *testing.T) {
	repo, db, router := newSyncHandlerTest(t)
	ctx := t.Context()
	require.NoError(t, db.Create(&chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2}).Error)
	h := &chModel.ChoreHistory{ChoreID: 10, CompletedBy: 2, Status: chModel.ChoreHistoryStatusCompleted}
	require.NoError(t, repo.CreateChoreHistory(ctx, h))
	require.NoError(t, repo.UndoChoreAction(ctx, 10, h.ID, 1, nil, nil))
	require.Equal(t, []int{h.ID}, getSyncChanges(t, router, h.SyncVersion).Deletions.Histories)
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
