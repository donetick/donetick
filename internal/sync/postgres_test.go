package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	lModel "donetick.com/core/internal/label/model"
	lRepo "donetick.com/core/internal/label/repo"
	nModel "donetick.com/core/internal/notifier/model"
	pModel "donetick.com/core/internal/project/model"
	pRepo "donetick.com/core/internal/project/repo"
	storageModel "donetick.com/core/internal/storage/model"
	stModel "donetick.com/core/internal/subtask/model"
	stRepo "donetick.com/core/internal/subtask/repo"
	syncModel "donetick.com/core/internal/sync/model"
	"donetick.com/core/internal/sync/version"
	tModel "donetick.com/core/internal/thing/model"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// postgresDSNEnv points these tests at a PostgreSQL server. SQLite has a single
// writer, so it cannot show lock order or row lock races.
const postgresDSNEnv = "DONETICK_TEST_POSTGRES_DSN"

// newPostgres opens a schema of its own, dropped when the test ends.
func newPostgres(t *testing.T) (*gorm.DB, *config.Config) {
	t.Helper()
	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		t.Skip(postgresDSNEnv + " is not set")
	}
	open := func(dsn string) *gorm.DB {
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
			DisableForeignKeyConstraintWhenMigrating: true,
			Logger:                                   logger.Discard,
		})
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { _ = sqlDB.Close() })
		return db
	}
	schema := fmt.Sprintf("sync_test_%d", time.Now().UTC().UnixNano())
	admin := open(dsn)
	require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })

	switch {
	case !strings.Contains(dsn, "://"):
		dsn += " search_path=" + schema
	case strings.Contains(dsn, "?"):
		dsn += "&search_path=" + schema
	default:
		dsn += "?search_path=" + schema
	}
	db := open(dsn)
	require.NoError(t, db.AutoMigrate(
		&chModel.Chore{}, &chModel.ChoreAssignees{}, &chModel.ChoreHistory{}, &chModel.ChoreLabels{},
		&chModel.TimeSession{}, &chModel.AssignmentRotationProgress{}, &cModel.UserCircle{}, &lModel.Label{},
		&nModel.Notification{}, &stModel.SubTask{}, &storageModel.StorageFile{}, &syncModel.SyncCursor{},
		&syncModel.Tombstone{}, &pModel.Project{}, &pModel.ProjectMember{}, &pModel.ProjectSection{},
		&pModel.ProjectViewPreference{}, &tModel.Thing{}, &tModel.ThingChore{}, &tModel.ThingHistory{},
	))
	cfg := &config.Config{}
	cfg.Database.Type = "postgres"
	return db, cfg
}

// Every writer must lock in the order the version package documents. Each pair of
// these running against each other on the same rows deadlocks if one does not.
func TestPostgresConcurrentWritersDoNotDeadlock(t *testing.T) {
	db, cfg := newPostgres(t)
	chores := chRepo.NewChoreRepository(db, cfg)
	projects := pRepo.NewProjectRepository(db, cfg, chores)
	labels := lRepo.NewLabelRepository(db, cfg)
	subtasks := stRepo.NewSubTasksRepository(db)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	const circleID, userID, projectID, choreID = 1, 2, 5, 1000
	now := time.Now().UTC()
	owner := userID
	project := projectID
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: userID, CircleID: circleID, IsActive: true}).Error)
	require.NoError(t, db.Create(&pModel.Project{ID: projectID, CircleID: circleID, CreatedBy: userID, Name: "home"}).Error)
	require.NoError(t, db.Create(&[]pModel.ProjectSection{
		{ID: 1, ProjectID: projectID, CircleID: circleID, Name: "a", Position: 1000},
		{ID: 2, ProjectID: projectID, CircleID: circleID, Name: "b", Position: 2000},
	}).Error)
	label := lModel.Label{Name: "l", CreatedBy: userID}
	require.NoError(t, db.Create(&label).Error)
	for id := choreID; id <= choreID+1; id++ {
		require.NoError(t, db.Create(&chModel.Chore{
			ID: id, CircleID: circleID, CreatedBy: userID, AssignedTo: &owner, Name: "task", ProjectID: &project,
			IsActive: true, NextDueDate: &now, FrequencyType: chModel.FrequencyTypeDaily,
		}).Error)
		require.NoError(t, db.Create(&stModel.SubTask{ChoreID: id, Name: "step", CompletedAt: &now}).Error)
		require.NoError(t, db.Create(&chModel.ChoreLabels{ChoreID: id, LabelID: label.ID, UserID: userID}).Error)
	}
	load := func() (*chModel.Chore, error) { return chores.GetChore(ctx, choreID, userID, circleID) }

	writers := map[string]func(i int) error{
		"SetDueDate":             func(int) error { return chores.SetDueDate(ctx, choreID, now) },
		"SetDueDateIfNotExisted": func(int) error { return chores.SetDueDateIfNotExisted(ctx, choreID, now) },
		"UpdateChorePriority":    func(i int) error { return chores.UpdateChorePriority(ctx, userID, choreID, i%4, circleID) },
		"UpdateSchedule": func(int) error {
			chore, err := load()
			if err != nil {
				return err
			}
			_, err = chores.UpdateSchedule(ctx, chore, userID, map[string]interface{}{"planned_for": now})
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil // Another writer changed the revision first.
			}
			return err
		},
		"ApplyAway": func(int) error {
			chore, err := load()
			if err != nil {
				return err
			}
			_, err = chores.ApplyAway(ctx, chore, chRepo.AwayState{AssignedTo: &owner, NextDueDate: &now})
			return err
		},
		"UpdateChoreVisibility": func(int) error {
			chore, err := load()
			if err != nil {
				return err
			}
			chore.LabelsV2 = nil // Edits build the chore from the request, without labels.
			return chores.UpdateChoreVisibility(ctx, chore, []int{userID})
		},
		"UpdateChores": func(int) error {
			chore, err := load()
			if err != nil {
				return err
			}
			chore.Assignees = nil // UpdateChoreVisibility replaces these rows meanwhile.
			return chores.UpdateChores(ctx, []*chModel.Chore{chore})
		},
		"CompleteChore": func(int) error {
			chore, err := load()
			if err != nil {
				return err
			}
			err = chores.CompleteChore(ctx, chore, nil, userID, &now, &now, &owner, false)
			if errors.Is(err, chRepo.ErrChoreChanged) {
				return nil // Another writer changed the revision first.
			}
			return err
		},
		"CreateAndDeleteChore": func(int) error {
			id, err := chores.CreateChore(ctx, &chModel.Chore{CircleID: circleID, CreatedBy: userID, ProjectID: &project, Name: "new"})
			if err != nil {
				return err
			}
			_, err = chores.DeleteChore(ctx, id)
			return err
		},
		"UpdateSubTaskStatus": func(int) error {
			_, err := subtasks.UpdateSubTaskStatus(ctx, userID, choreID, 1, &now)
			return err
		},
		"MoveChore": func(i int) error {
			return projects.MoveChore(ctx, projectID, choreID, 1+i%2, nil, circleID, userID)
		},
		"UpdateProject": func(i int) error {
			private := i%2 == 0
			return projects.UpdateProject(ctx, &pModel.Project{ID: projectID, Name: "home"}, &private, userID, circleID)
		},
		"UpdateLabel": func(int) error {
			return labels.UpdateLabel(ctx, userID, &lModel.Label{ID: label.ID, Name: "l"}, nil)
		},
	}

	var wg gosync.WaitGroup
	for name, write := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 40 {
				if err := write(i); err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Editing a label and deleting it both lock the label and the sync cursor.
func TestPostgresLabelEditAndDeleteDoNotDeadlock(t *testing.T) {
	db, cfg := newPostgres(t)
	labels := lRepo.NewLabelRepository(db, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const userID, choreID = 2, 1000
	require.NoError(t, db.Create(&chModel.Chore{ID: choreID, CircleID: 1, CreatedBy: userID}).Error)

	deletes := map[string]func(id int) error{
		"DeassignLabelFromAllChoreAndDelete": func(id int) error {
			return labels.DeassignLabelFromAllChoreAndDelete(ctx, userID, id)
		},
		"DeleteLabels": func(id int) error { return labels.DeleteLabels(ctx, userID, []int{id}) },
	}
	for name, remove := range deletes {
		for range 40 {
			label := lModel.Label{Name: "l", CreatedBy: userID}
			require.NoError(t, db.Create(&label).Error)
			require.NoError(t, db.Create(&chModel.ChoreLabels{ChoreID: choreID, LabelID: label.ID, UserID: userID}).Error)
			edited := make(chan error, 1)
			go func() {
				edited <- labels.UpdateLabel(ctx, userID, &lModel.Label{ID: label.ID, Name: "new"}, nil)
			}()
			require.NoError(t, remove(label.ID), name)
			if err := <-edited; !errors.Is(err, gorm.ErrRecordNotFound) { // Deleted first.
				require.NoError(t, err, name)
			}
		}
	}
}

// Completing a chore turns its started history entry into the completed one.
// Deleting the timer at the same moment must not take that entry with it.
func TestPostgresDeleteTimeSessionKeepsConcurrentCompletion(t *testing.T) {
	db, cfg := newPostgres(t)
	repo := chRepo.NewChoreRepository(db, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, db.Create(&chModel.Chore{ID: 10, CircleID: 1, CreatedBy: 2}).Error)
	history := chModel.ChoreHistory{ChoreID: 10, CompletedBy: 2, Status: chModel.ChoreHistoryStatusStarted}
	require.NoError(t, db.Create(&history).Error)
	session := chModel.TimeSession{ChoreID: 10, ChoreHistoryID: history.ID, Duration: 42}
	require.NoError(t, db.Create(&session).Error)
	_, err := version.Next(ctx, db, 1) // The cursor row exists, as in any used circle.
	require.NoError(t, err)

	completion := db.Begin()
	defer completion.Rollback()
	completedVersion, err := version.Next(ctx, completion, 1)
	require.NoError(t, err)
	require.NoError(t, completion.Model(&history).Updates(map[string]any{"status": chModel.ChoreHistoryStatusCompleted, "sync_version": completedVersion}).Error)

	deleted := make(chan error, 1)
	go func() {
		_, err := repo.DeleteTimeSession(ctx, session.ID, 10, 1)
		deleted <- err
	}()
	require.Eventually(t, func() bool {
		var waiting int64
		err := db.Raw("SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%sync_cursors%'").Scan(&waiting).Error
		return err == nil && waiting > 0
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, completion.Commit().Error)
	require.NoError(t, <-deleted)

	var kept chModel.ChoreHistory
	require.NoError(t, db.First(&kept, history.ID).Error)
	require.Equal(t, chModel.ChoreHistoryStatusCompleted, kept.Status)
	require.Greater(t, kept.SyncVersion, completedVersion)
}
