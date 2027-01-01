package chore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"donetick.com/core/internal/database/sqlitedb"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database"
	dRepo "donetick.com/core/internal/device/repo"
	"donetick.com/core/internal/events"
	lModel "donetick.com/core/internal/label/model"
	lRepo "donetick.com/core/internal/label/repo"
	nRepo "donetick.com/core/internal/notifier/repo"
	nps "donetick.com/core/internal/notifier/service"
	pModel "donetick.com/core/internal/project/model"
	"donetick.com/core/internal/storage"
	storageRepo "donetick.com/core/internal/storage/repo"
	stRepo "donetick.com/core/internal/subtask/repo"
	tModel "donetick.com/core/internal/thing/model"
	tRepo "donetick.com/core/internal/thing/repo"
	uModel "donetick.com/core/internal/user/model"
	urRepo "donetick.com/core/internal/user/repo"
)

func TestDueDatesDiffer(t *testing.T) {
	dueDate := time.Date(2026, time.July, 28, 3, 59, 0, 0, time.UTC)
	sameInstantInAnotherLocation := dueDate.In(time.FixedZone("offset", -4*60*60))
	differentDueDate := dueDate.Add(time.Minute)

	tests := []struct {
		name       string
		oldDueDate *time.Time
		newDueDate *time.Time
		want       bool
	}{
		{name: "both nil", want: false},
		{name: "old nil", newDueDate: &dueDate, want: true},
		{name: "new nil", oldDueDate: &dueDate, want: true},
		{name: "same pointer", oldDueDate: &dueDate, newDueDate: &dueDate, want: false},
		{name: "equal values at different addresses", oldDueDate: &dueDate, newDueDate: &sameInstantInAnotherLocation, want: false},
		{name: "different values", oldDueDate: &dueDate, newDueDate: &differentDueDate, want: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := dueDatesDiffer(test.oldDueDate, test.newDueDate); got != test.want {
				t.Fatalf("dueDatesDiffer() = %v, want %v", got, test.want)
			}
		})
	}
}

func newCreateChoreTestRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := sqlitedb.Open(":memory:", &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	// One connection, so the notification planner goroutine sees the same in-memory database.
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.Migration(db))
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: 1, CircleID: 1, Role: cModel.UserRoleAdmin, IsActive: true}).Error)

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	circleRepository := cRepo.NewCircleRepository(db)
	eventProducer := events.NewEventsProducer(cfg)
	eventProducer.Start(context.Background())
	h := &Handler{
		choreRepo:     chRepo.NewChoreRepository(db, cfg),
		circleRepo:    circleRepository,
		tRepo:         tRepo.NewThingRepository(db, cfg),
		nPlanner:      nps.NewNotificationPlanner(nRepo.NewNotificationRepository(db), circleRepository, urRepo.NewUserRepository(db, cfg), dRepo.NewDeviceRepository(db, cfg)),
		eventProducer: eventProducer,
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("id", &uModel.UserDetails{User: uModel.User{ID: 1, CircleID: 1}})
		c.Next()
	})
	router.POST("/chores", h.CreateChore)
	router.POST("/chores/bulk", h.BulkCreateChores)
	router.GET("/chores/:id", h.GetChore)
	return router, db
}

func TestGetChoreVisibility(t *testing.T) {
	router, db := newCreateChoreTestRouter(t)
	// The router authenticates user 1. Both users are ordinary circle members.
	require.NoError(t, db.Model(&cModel.UserCircle{}).Where("circle_id = ? AND user_id = ?", 1, 1).Update("role", cModel.UserRoleMember).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: 2, CircleID: 1, Role: cModel.UserRoleMember, IsActive: true}).Error)

	restricted := pModel.Project{Name: "private", CircleID: 1, CreatedBy: 2, IsPrivate: true}
	shared := pModel.Project{Name: "members", CircleID: 1, CreatedBy: 2, IsPrivate: true, SharedWithMembers: true}
	require.NoError(t, db.Create(&restricted).Error)
	require.NoError(t, db.Create(&shared).Error)
	require.NoError(t, db.Create(&pModel.ProjectMember{ProjectID: shared.ID, CircleID: 1, UserID: 1, AddedBy: 2}).Error)

	require.NoError(t, db.Create(&[]chModel.Chore{
		{ID: 1, Name: "private", CircleID: 1, CreatedBy: 2, IsActive: true, IsPrivate: true},
		{ID: 2, Name: "public", CircleID: 1, CreatedBy: 2, IsActive: true},
		{ID: 3, Name: "restricted", CircleID: 1, CreatedBy: 2, IsActive: true, IsPrivate: true, ProjectID: &restricted.ID},
		{ID: 4, Name: "members", CircleID: 1, CreatedBy: 2, IsActive: true, IsPrivate: true, ProjectID: &shared.ID},
	}).Error)
	require.NoError(t, db.Create(&[]chModel.ChoreAssignees{
		{ChoreID: 1, UserID: 2},
		{ChoreID: 3, UserID: 1}, // A stale assignment cannot grant access to a private project.
	}).Error)

	for _, tc := range []struct {
		name string
		id   int
		want int
	}{
		{"missing", 99, http.StatusNotFound},
		{"another member's private chore", 1, http.StatusNotFound},
		{"public chore", 2, http.StatusOK},
		{"assignee outside private project", 3, http.StatusNotFound},
		{"project member without assignment", 4, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/chores/%d", tc.id), nil))
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			if tc.want == http.StatusNotFound {
				require.JSONEq(t, `{"error":"Chore not found"}`, rec.Body.String())
				return
			}
			var body struct {
				Res struct{ ID int } `json:"res"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, tc.id, body.Res.ID)
		})
	}
}

func TestGetChoreDatabaseError(t *testing.T) {
	router, db := newCreateChoreTestRouter(t)
	require.NoError(t, db.Migrator().DropTable(&chModel.Chore{}))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chores/1", nil))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.JSONEq(t, `{"error":"Failed to retrieve chore"}`, rec.Body.String())
}

func TestAssignmentRotationCreateAndGetRoundTrip(t *testing.T) {
	router, db := newCreateChoreTestRouter(t)
	require.NoError(t, db.Create(&[]cModel.UserCircle{
		{UserID: 2, CircleID: 1, Role: cModel.UserRoleMember, IsActive: true},
		{UserID: 3, CircleID: 1, Role: cModel.UserRoleMember, IsActive: true},
	}).Error)

	body := `{"name":"rotation","frequencyType":"daily","frequency":1,"nextDueDate":"2026-01-01T09:00:00Z","assignStrategy":"round_robin","assignedTo":1,"assignees":[{"userId":1},{"userId":2},{"userId":3}],"assignmentRotation":{"mode":"completions","count":3,"order":[1,3,2]}}`
	created := httptest.NewRecorder()
	router.ServeHTTP(created, httptest.NewRequest(http.MethodPost, "/chores", bytes.NewBufferString(body)))
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	var createResponse struct {
		Res int `json:"res"`
	}
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &createResponse))

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/chores/%d", createResponse.Res), nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var payload map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
	res := payload["res"].(map[string]any)
	require.Equal(t, map[string]any{"mode": "completions", "count": float64(3), "order": []any{float64(1), float64(3), float64(2)}}, res["assignmentRotation"])
	require.NotContains(t, response.Body.String(), "counter")

	var progress chModel.AssignmentRotationProgress
	require.NoError(t, db.First(&progress, "chore_id = ?", createResponse.Res).Error)
	require.Zero(t, progress.Counter)
}

func TestAssignmentRotationCalendarFieldRoundTripAndClear(t *testing.T) {
	tests := []struct {
		name     string
		rotation map[string]any
	}{
		{name: "weekday", rotation: map[string]any{"mode": "week", "weekday": "thursday", "order": []int{1, 2}}},
		{name: "day of month", rotation: map[string]any{"mode": "month", "dayOfMonth": 31, "order": []int{1, 2}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, db := newEditChoreTestRouter(t)
			require.NoError(t, db.Create(&cModel.UserCircle{UserID: 2, CircleID: 1, Role: cModel.UserRoleMember, IsActive: true}).Error)
			due := time.Date(2026, time.January, 1, 9, 0, 0, 0, time.UTC)
			assigned := 1
			chore := chModel.Chore{
				Name: "rotation", FrequencyType: chModel.FrequencyTypeDaily, Frequency: 1, NextDueDate: &due,
				AssignedTo: &assigned, AssignStrategy: chModel.AssignmentStrategyRoundRobin,
				CircleID: 1, CreatedBy: 1, IsActive: true,
			}
			require.NoError(t, db.Create(&chore).Error)
			require.NoError(t, db.Create(&[]chModel.ChoreAssignees{{ChoreID: chore.ID, UserID: 1}, {ChoreID: chore.ID, UserID: 2}}).Error)

			put := func(rotation any) *httptest.ResponseRecorder {
				t.Helper()
				body := map[string]any{
					"id": chore.ID, "name": chore.Name, "frequencyType": "daily", "frequency": 1,
					"nextDueDate": due, "assignStrategy": "round_robin", "assignedTo": 1,
					"assignees": []map[string]int{{"userId": 1}, {"userId": 2}}, "assignmentRotation": rotation,
				}
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/chores", bytes.NewReader(raw)))
				return recorder
			}
			getRotation := func() any {
				t.Helper()
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/chores/%d", chore.ID), nil))
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var payload map[string]any
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
				return payload["res"].(map[string]any)["assignmentRotation"]
			}

			recorder := put(test.rotation)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			got := getRotation().(map[string]any)
			require.Equal(t, test.rotation["mode"], got["mode"])
			if weekday, ok := test.rotation["weekday"]; ok {
				require.Equal(t, weekday, got["weekday"])
				require.NotContains(t, got, "dayOfMonth")
			}
			if day, ok := test.rotation["dayOfMonth"]; ok {
				require.EqualValues(t, day, got["dayOfMonth"])
				require.NotContains(t, got, "weekday")
			}
			require.NotContains(t, got, "count")

			recorder = put(nil)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Nil(t, getRotation())
		})
	}
}

func TestCreateChoreFirstDueDate(t *testing.T) {
	tests := []struct {
		name          string
		frequencyType chModel.FrequencyType
		metadata      *chModel.FrequencyMetadata
		nextDueDate   time.Time
		want          time.Time
	}{
		{
			name:          "friday start date moves to saturday",
			frequencyType: chModel.FrequencyTypeDayOfTheWeek,
			metadata:      &chModel.FrequencyMetadata{Days: []*string{jsonPtr("wednesday"), jsonPtr("saturday")}},
			nextDueDate:   time.Date(2026, 9, 18, 9, 0, 0, 0, time.UTC),
			want:          time.Date(2026, 9, 19, 9, 0, 0, 0, time.UTC),
		},
		{
			name:          "start date on a selected day is kept",
			frequencyType: chModel.FrequencyTypeDayOfTheWeek,
			metadata:      &chModel.FrequencyMetadata{Days: []*string{jsonPtr("wednesday"), jsonPtr("saturday")}},
			nextDueDate:   time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC),
			want:          time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC),
		},
		{
			name:          "sunday start date wraps to wednesday",
			frequencyType: chModel.FrequencyTypeDayOfTheWeek,
			metadata:      &chModel.FrequencyMetadata{Days: []*string{jsonPtr("wednesday")}},
			nextDueDate:   time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC),
			want:          time.Date(2026, 9, 23, 9, 0, 0, 0, time.UTC),
		},
		{
			name:          "weekday is checked in the chore timezone",
			frequencyType: chModel.FrequencyTypeDayOfTheWeek,
			metadata:      &chModel.FrequencyMetadata{Days: []*string{jsonPtr("saturday")}, Timezone: "Asia/Tokyo"},
			nextDueDate:   time.Date(2026, 9, 17, 15, 0, 0, 0, time.UTC), // Fri 00:00 in Tokyo
			want:          time.Date(2026, 9, 18, 15, 0, 0, 0, time.UTC), // Sat 00:00 in Tokyo
		},
		{
			name:          "weekly chore keeps its start date",
			frequencyType: chModel.FrequencyTypeWeekly,
			nextDueDate:   time.Date(2026, 9, 18, 9, 0, 0, 0, time.UTC),
			want:          time.Date(2026, 9, 18, 9, 0, 0, 0, time.UTC),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, db := newCreateChoreTestRouter(t)
			body, err := json.Marshal(map[string]any{
				"name":              test.name,
				"frequencyType":     test.frequencyType,
				"frequencyMetadata": test.metadata,
				"nextDueDate":       test.nextDueDate,
				"assignStrategy":    chModel.AssignmentStrategyRandom,
			})
			require.NoError(t, err)

			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/chores", bytes.NewReader(body)))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

			var response struct {
				Res int `json:"res"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			var chore chModel.Chore
			require.NoError(t, db.First(&chore, response.Res).Error)
			require.NotNil(t, chore.NextDueDate)
			require.True(t, chore.NextDueDate.Equal(test.want), "first due date = %v, want %v", chore.NextDueDate.UTC(), test.want)
		})
	}
}

func newEditChoreTestRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	// A file rather than ":memory:": editing opens a transaction while other
	// queries run, so it needs more than one connection to the same database.
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "edit.db"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: 1, CircleID: 1, Role: cModel.UserRoleAdmin, IsActive: true}).Error)

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	cfg.Storage.BasePath = t.TempDir()
	circleRepository := cRepo.NewCircleRepository(db)
	eventProducer := events.NewEventsProducer(cfg)
	eventProducer.Start(context.Background())
	h := &Handler{
		choreRepo:     chRepo.NewChoreRepository(db, cfg),
		circleRepo:    circleRepository,
		lRepo:         lRepo.NewLabelRepository(db, cfg),
		stRepo:        stRepo.NewSubTasksRepository(db),
		tRepo:         tRepo.NewThingRepository(db, cfg),
		storage:       storage.NewLocalStorage(cfg),
		storageRepo:   storageRepo.NewStorageRepository(db, cfg),
		nRepo:         nRepo.NewNotificationRepository(db),
		nPlanner:      nps.NewNotificationPlanner(nRepo.NewNotificationRepository(db), circleRepository, urRepo.NewUserRepository(db, cfg), dRepo.NewDeviceRepository(db, cfg)),
		eventProducer: eventProducer,
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("id", &uModel.UserDetails{User: uModel.User{ID: 1, CircleID: 1}})
		c.Next()
	})
	router.PUT("/chores", h.EditChore)
	router.GET("/chores", h.GetChores)
	router.PUT("/chores/:id/plannedFor", h.UpdatePlannedFor)
	router.POST("/chores/:id/undo", h.UndoChore)
	router.PUT("/chores/:id/dueDate", h.UpdateDueDate)
	router.GET("/chores/:id", h.GetChore)
	router.GET("/chores/:id/details", h.GetChoreDetail)
	router.PUT("/chores/:id/archive", h.ArchiveChore)
	router.PUT("/chores/:id/unarchive", h.UnarchiveChore)
	return router, db
}

// Clients that don't send labelsV2 (for example older apps or API scripts) must
// be able to update a chore without touching its labels.
func TestEditChoreWithoutLabelsV2KeepsLabels(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	circleID := 1
	label := lModel.Label{Name: "garden", Color: "#4caf50", CircleID: &circleID, CreatedBy: 1}
	require.NoError(t, db.Create(&label).Error)
	chore := chModel.Chore{Name: "water plants", FrequencyType: chModel.FrequencyTypeOnce,
		AssignStrategy: chModel.AssignmentStrategyRandom, CircleID: 1, CreatedBy: 1, IsActive: true}
	require.NoError(t, db.Create(&chore).Error)
	require.NoError(t, db.Create(&chModel.ChoreLabels{ChoreID: chore.ID, LabelID: label.ID, UserID: 1}).Error)

	edit := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/chores", bytes.NewReader(raw)))
		return recorder
	}
	labelCount := func() int64 {
		t.Helper()
		var count int64
		require.NoError(t, db.Model(&chModel.ChoreLabels{}).Where("chore_id = ?", chore.ID).Count(&count).Error)
		return count
	}
	body := map[string]any{
		"id":             chore.ID,
		"name":           "water the plants",
		"frequencyType":  chModel.FrequencyTypeOnce,
		"assignStrategy": chModel.AssignmentStrategyRandom,
	}

	recorder := edit(body)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.EqualValues(t, 1, labelCount(), "an update without labelsV2 keeps the labels")
	var updated chModel.Chore
	require.NoError(t, db.First(&updated, chore.ID).Error)
	require.Equal(t, "water the plants", updated.Name)

	body["labelsV2"] = []map[string]int{}
	recorder = edit(body)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Zero(t, labelCount(), "an empty labelsV2 still removes the labels")
}

// The edit form sends "nextDueDate": null when the due date is removed, while
// older apps and API scripts may leave the field out altogether.
func TestEditChoreNextDueDateNullClearsAbsentKeeps(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	due := time.Date(2026, time.November, 2, 9, 0, 0, 0, time.UTC)
	newChore := func(isRolling bool) chModel.Chore {
		t.Helper()
		chore := chModel.Chore{Name: "file taxes", FrequencyType: chModel.FrequencyTypeOnce, NextDueDate: &due,
			IsRolling: isRolling, AssignStrategy: chModel.AssignmentStrategyRandom, CircleID: 1, CreatedBy: 1, IsActive: true}
		if isRolling {
			chore.FrequencyType = chModel.FrequencyTypeDaily
			chore.Frequency = 1
		}
		require.NoError(t, db.Create(&chore).Error)
		return chore
	}
	edit := func(chore chModel.Chore, extra map[string]any) *chModel.Chore {
		t.Helper()
		body := map[string]any{
			"id":             chore.ID,
			"name":           chore.Name,
			"frequencyType":  chore.FrequencyType,
			"isRolling":      chore.IsRolling,
			"assignStrategy": chModel.AssignmentStrategyRandom,
		}
		for key, value := range extra {
			body[key] = value
		}
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/chores", bytes.NewReader(raw)))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var updated chModel.Chore
		require.NoError(t, db.First(&updated, chore.ID).Error)
		return &updated
	}

	chore := newChore(false)
	updated := edit(chore, nil)
	require.NotNil(t, updated.NextDueDate, "an edit without nextDueDate keeps the due date")
	require.True(t, due.Equal(*updated.NextDueDate))

	updated = edit(chore, map[string]any{"nextDueDate": nil})
	require.Nil(t, updated.NextDueDate, "an explicit null removes the due date")

	rolling := newChore(true)
	updated = edit(rolling, map[string]any{"nextDueDate": nil})
	require.NotNil(t, updated.NextDueDate, "a rolling chore keeps its due date")
	require.True(t, due.Equal(*updated.NextDueDate))
}

// Clients send Number Thing thresholds as JSON numbers, including 0.
func TestCreateChoreAcceptsThingTriggerState(t *testing.T) {
	tests := []struct {
		name         string
		triggerState string
		condition    string
		wantState    string
	}{
		{name: "numeric zero", triggerState: "0", condition: "eq", wantState: "0"},
		{name: "nonzero threshold", triggerState: "12", condition: "gt", wantState: "12"},
		{name: "legacy string threshold", triggerState: `"5"`, condition: "lte", wantState: "5"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, db := newCreateChoreTestRouter(t)
			thing := &tModel.Thing{Name: "counter", UserID: 1, Type: string(tModel.ThingTypeNumber), State: "0"}
			require.NoError(t, db.Create(thing).Error)
			body := fmt.Sprintf(
				`{"name":%q,"frequencyType":%q,"assignStrategy":%q,"thingTrigger":{"thingID":%d,"triggerState":%s,"condition":%q}}`,
				test.name, chModel.FrequencyTypeTrigger, chModel.AssignmentStrategyRandom, thing.ID, test.triggerState, test.condition,
			)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/chores", bytes.NewReader([]byte(body))))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

			var response struct {
				Res int `json:"res"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			var got tModel.ThingChore
			require.NoError(t, db.Where("chore_id = ?", response.Res).First(&got).Error)
			require.Equal(t, thing.ID, got.ThingID)
			require.Equal(t, test.wantState, got.TriggerState)
			require.Equal(t, test.condition, got.Condition)
		})
	}
}

// A non-scalar triggerState is a bad request and must not create an association.
func TestCreateChoreRejectsInvalidThingTrigger(t *testing.T) {
	tests := []struct {
		name         string
		triggerState string
	}{
		{name: "boolean true", triggerState: "true"},
		{name: "boolean false", triggerState: "false"},
		{name: "object", triggerState: `{"value":1}`},
		{name: "array", triggerState: "[1]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, db := newCreateChoreTestRouter(t)
			thing := &tModel.Thing{Name: "counter", UserID: 1, Type: string(tModel.ThingTypeNumber), State: "0"}
			require.NoError(t, db.Create(thing).Error)
			body := fmt.Sprintf(
				`{"name":%q,"frequencyType":%q,"assignStrategy":%q,"thingTrigger":{"thingID":%d,"triggerState":%s,"condition":"eq"}}`,
				test.name, chModel.FrequencyTypeTrigger, chModel.AssignmentStrategyRandom, thing.ID, test.triggerState,
			)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/chores", bytes.NewReader([]byte(body))))
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), "triggerState must be a string or number")
			var count int64
			require.NoError(t, db.Model(&tModel.ThingChore{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

// Editing a chore accepts a numeric triggerState and replaces the stored association.
func TestEditChoreUpdatesNumericThingTrigger(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	thing := &tModel.Thing{Name: "counter", UserID: 1, Type: string(tModel.ThingTypeNumber), State: "0"}
	require.NoError(t, db.Create(thing).Error)
	chore := chModel.Chore{Name: "water plants", FrequencyType: chModel.FrequencyTypeTrigger,
		AssignStrategy: chModel.AssignmentStrategyRandom, CircleID: 1, CreatedBy: 1, IsActive: true}
	require.NoError(t, db.Create(&chore).Error)
	require.NoError(t, db.Create(&tModel.ThingChore{ThingID: thing.ID, ChoreID: chore.ID, TriggerState: "1", Condition: "eq"}).Error)

	body, err := json.Marshal(map[string]any{
		"id":             chore.ID,
		"name":           "water plants",
		"frequencyType":  chModel.FrequencyTypeTrigger,
		"assignStrategy": chModel.AssignmentStrategyRandom,
		"thingTrigger": map[string]any{
			"thingID":      thing.ID,
			"triggerState": 0,
			"condition":    "gt",
		},
	})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/chores", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var got tModel.ThingChore
	require.NoError(t, db.Where("chore_id = ?", chore.ID).First(&got).Error)
	require.Equal(t, thing.ID, got.ThingID)
	require.Equal(t, "0", got.TriggerState)
	require.Equal(t, "gt", got.Condition)
}

// Invalid trigger types fail before the saved association is changed.
func TestEditChoreRejectsInvalidThingTrigger(t *testing.T) {
	tests := []struct {
		name         string
		triggerState string
	}{
		{name: "boolean", triggerState: "true"},
		{name: "object", triggerState: `{"value":1}`},
		{name: "array", triggerState: "[0]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, db := newEditChoreTestRouter(t)
			thing := &tModel.Thing{Name: "counter", UserID: 1, Type: string(tModel.ThingTypeNumber), State: "0"}
			require.NoError(t, db.Create(thing).Error)
			chore := chModel.Chore{Name: "water plants", FrequencyType: chModel.FrequencyTypeTrigger,
				AssignStrategy: chModel.AssignmentStrategyRandom, CircleID: 1, CreatedBy: 1, IsActive: true}
			require.NoError(t, db.Create(&chore).Error)
			require.NoError(t, db.Create(&tModel.ThingChore{ThingID: thing.ID, ChoreID: chore.ID, TriggerState: "1", Condition: "eq"}).Error)

			body := fmt.Sprintf(
				`{"id":%d,"name":"renamed","frequencyType":%q,"assignStrategy":%q,"thingTrigger":{"thingID":%d,"triggerState":%s,"condition":"lt"}}`,
				chore.ID, chModel.FrequencyTypeTrigger, chModel.AssignmentStrategyRandom, thing.ID, test.triggerState,
			)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/chores", bytes.NewReader([]byte(body))))
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), "triggerState must be a string or number")

			var got tModel.ThingChore
			require.NoError(t, db.Where("chore_id = ?", chore.ID).First(&got).Error)
			require.Equal(t, thing.ID, got.ThingID)
			require.Equal(t, "1", got.TriggerState)
			require.Equal(t, "eq", got.Condition)
			var count int64
			require.NoError(t, db.Model(&tModel.ThingChore{}).Count(&count).Error)
			require.EqualValues(t, 1, count)
			var updated chModel.Chore
			require.NoError(t, db.First(&updated, chore.ID).Error)
			require.Equal(t, "water plants", updated.Name)
		})
	}
}

func TestIsBeforeCompletionWindow(t *testing.T) {
	dueDate := time.Date(2026, time.July, 28, 12, 0, 0, 0, time.UTC)
	window := 2

	tests := []struct {
		name          string
		chore         chModel.Chore
		completedDate time.Time
		want          bool
	}{
		{"no completion window", chModel.Chore{NextDueDate: &dueDate}, dueDate.Add(-48 * time.Hour), false},
		{"window but no due date", chModel.Chore{CompletionWindow: &window}, dueDate, false},
		{"completed before the window opens", chModel.Chore{CompletionWindow: &window, NextDueDate: &dueDate}, dueDate.Add(-3 * time.Hour), true},
		{"completed inside the window", chModel.Chore{CompletionWindow: &window, NextDueDate: &dueDate}, dueDate.Add(-time.Hour), false},
		{"completed after the due date", chModel.Chore{CompletionWindow: &window, NextDueDate: &dueDate}, dueDate.Add(time.Hour), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBeforeCompletionWindow(&tt.chore, tt.completedDate); got != tt.want {
				t.Errorf("isBeforeCompletionWindow() = %v, want %v", got, tt.want)
			}
		})
	}
}
