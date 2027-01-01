package chore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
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
	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	nps "donetick.com/core/internal/notifier/service"
	uModel "donetick.com/core/internal/user/model"
	urRepo "donetick.com/core/internal/user/repo"
)

func newNotificationRescheduleTestSetup(t *testing.T) (*gin.Engine, *gorm.DB, *nps.NotificationPlanner) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.Migration(db))

	require.NoError(t, db.Create(&cModel.Circle{
		ID:   1,
		Name: "Test Circle",
	}).Error)
	require.NoError(t, db.Create(&uModel.User{
		ID:       1,
		Username: "alice",
		CircleID: 1,
		Timezone: "UTC",
	}).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{
		UserID:   1,
		CircleID: 1,
		Role:     cModel.UserRoleAdmin,
		IsActive: true,
	}).Error)

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	circleRepository := cRepo.NewCircleRepository(db)
	notificationRepository := nRepo.NewNotificationRepository(db)
	deviceRepository := dRepo.NewDeviceRepository(db, cfg)
	require.NoError(t, deviceRepository.RegisterDeviceToken(context.Background(), &uModel.UserDeviceToken{
		UserID:   1,
		DeviceID: "alice-device",
		Token:    "alice-token",
		Platform: "ios",
	}))
	planner := nps.NewNotificationPlanner(
		notificationRepository,
		circleRepository,
		urRepo.NewUserRepository(db, cfg),
		deviceRepository,
	)
	eventProducer := events.NewEventsProducer(cfg)
	eventProducer.Start(context.Background())

	h := &Handler{
		choreRepo:     chRepo.NewChoreRepository(db, cfg),
		circleRepo:    circleRepository,
		nRepo:         notificationRepository,
		nPlanner:      planner,
		eventProducer: eventProducer,
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("id", &uModel.UserDetails{
			User: uModel.User{ID: 1, Username: "alice", CircleID: 1},
		})
		c.Next()
	})
	router.POST("/chores/:id/skip", h.SkipChore)
	router.PUT("/chores/:id/dueDate", h.UpdateDueDate)
	router.PUT("/chores/:id/archive", h.ArchiveChore)
	router.PUT("/chores/:id/unarchive", h.UnarchiveChore)

	return router, db, planner
}

func seedNotifiableChore(t *testing.T, db *gorm.DB, planner *nps.NotificationPlanner, dueDate time.Time) *chModel.Chore {
	t.Helper()
	assigneeID := 1
	chore := &chModel.Chore{
		Name:          "Take out trash",
		FrequencyType: chModel.FrequencyTypeDaily,
		Frequency:     1,
		NextDueDate:   &dueDate,
		AssignedTo:    &assigneeID,
		CreatedBy:     1,
		CircleID:      1,
		IsActive:      true,
		Notification:  true,
		NotificationMetadataV2: &chModel.NotificationMetadata{
			DueDate: true,
			Templates: []*chModel.NotificationTemplate{
				{Value: 0, Unit: chModel.NotificationTemplateUnitMinute},
			},
		},
	}
	require.NoError(t, db.Create(chore).Error)
	require.True(t, planner.GenerateNotifications(context.Background(), chore))
	return chore
}

func notificationsForChore(t *testing.T, db *gorm.DB, choreID int) []nModel.Notification {
	t.Helper()
	var notifs []nModel.Notification
	require.NoError(t, db.Where("chore_id = ?", choreID).Find(&notifs).Error)
	return notifs
}

func TestSkipChoreReschedulesNotifications(t *testing.T) {
	router, db, planner := newNotificationRescheduleTestSetup(t)
	initialDue := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	chore := seedNotifiableChore(t, db, planner, initialDue)

	before := notificationsForChore(t, db, chore.ID)
	require.Len(t, before, 1)
	require.True(t, before[0].ScheduledFor.Equal(initialDue))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/skip", chore.ID), bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp struct {
		Res chModel.Chore `json:"res"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Res.NextDueDate)
	require.False(t, resp.Res.NextDueDate.Equal(initialDue))

	after := notificationsForChore(t, db, chore.ID)
	require.Len(t, after, 1)
	require.True(t, after[0].ScheduledFor.Equal(*resp.Res.NextDueDate),
		"expected notification at %v, got %v", *resp.Res.NextDueDate, after[0].ScheduledFor)
}

func TestUpdateDueDateReschedulesNotifications(t *testing.T) {
	router, db, planner := newNotificationRescheduleTestSetup(t)
	initialDue := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	newDue := initialDue.Add(48 * time.Hour)
	chore := seedNotifiableChore(t, db, planner, initialDue)

	before := notificationsForChore(t, db, chore.ID)
	require.Len(t, before, 1)
	require.True(t, before[0].ScheduledFor.Equal(initialDue))

	payload := fmt.Sprintf(`{"dueDate":%q,"updatedAt":%q}`, newDue.Format(time.RFC3339), chore.UpdatedAt.Format(time.RFC3339Nano))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/chores/%d/dueDate", chore.ID), bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	after := notificationsForChore(t, db, chore.ID)
	require.Len(t, after, 1)
	require.True(t, after[0].ScheduledFor.Equal(newDue),
		"expected notification at %v, got %v", newDue, after[0].ScheduledFor)
}

func TestUnarchiveChoreReschedulesNotifications(t *testing.T) {
	router, db, planner := newNotificationRescheduleTestSetup(t)
	initialDue := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	chore := seedNotifiableChore(t, db, planner, initialDue)

	require.Len(t, notificationsForChore(t, db, chore.ID), 1)

	archiveRec := httptest.NewRecorder()
	router.ServeHTTP(archiveRec, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/chores/%d/archive", chore.ID), nil))
	require.Equal(t, http.StatusOK, archiveRec.Code, archiveRec.Body.String())
	require.Empty(t, notificationsForChore(t, db, chore.ID))

	unarchiveRec := httptest.NewRecorder()
	router.ServeHTTP(unarchiveRec, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/chores/%d/unarchive", chore.ID), nil))
	require.Equal(t, http.StatusOK, unarchiveRec.Code, unarchiveRec.Body.String())

	after := notificationsForChore(t, db, chore.ID)
	require.Len(t, after, 1)
	require.True(t, after[0].ScheduledFor.Equal(initialDue),
		"expected notification at %v, got %v", initialDue, after[0].ScheduledFor)
}
