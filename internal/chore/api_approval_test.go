package chore

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"donetick.com/core/config"
	"donetick.com/core/internal/auth"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database"
	dRepo "donetick.com/core/internal/device/repo"
	"donetick.com/core/internal/events"
	"donetick.com/core/internal/notifier/dispatch"
	nModel "donetick.com/core/internal/notifier/model"
	"donetick.com/core/internal/notifier/push"
	nRepo "donetick.com/core/internal/notifier/repo"
	nps "donetick.com/core/internal/notifier/service"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
)

// A chore that requires approval must not be completed outright by the external
// API. User 1 is the admin, user 2 the member it is assigned to.
func TestExternalAPICompleteRequiresApproval(t *testing.T) {
	for _, test := range []struct {
		name, token, query string
		stale              bool
	}{
		{"assignee token", "token-2", "", false},
		{"chore changed", "token-2", "", true},
		// The admin's token credits the member, so the admin still has to be told.
		{"admin token with completedBy", "token-1", "?completedBy=2", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			require.NoError(t, database.Migration(db))
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })

			cfg := &config.Config{}
			cfg.Database.Type = "sqlite"
			users := uRepo.NewUserRepository(db, cfg)
			devices := dRepo.NewDeviceRepository(db, cfg)
			notifications := nRepo.NewNotificationRepository(db)
			circles := cRepo.NewCircleRepository(db)
			sender := push.NewSender(devices, nil)
			api := &API{choreRepo: chRepo.NewChoreRepository(db, cfg), userRepo: users, circleRepo: circles,
				nRepo: notifications, dispatcher: dispatch.NewDispatcher(notifications, users, devices, sender),
				nPlanner: nps.NewNotificationPlanner(notifications, circles, users, devices), eventProducer: events.NewEventsProducer(cfg)}
			api.eventProducer.Start(context.Background())
			router := gin.New()
			router.POST("/eapi/v1/chore/:id/complete", auth.APITokenMiddleware(users), api.CompleteChore)

			require.NoError(t, db.Create(&cModel.Circle{ID: 1, Name: "Home"}).Error)
			for id, role := range map[int]cModel.UserRole{1: cModel.UserRoleAdmin, 2: cModel.UserRoleMember} {
				name := map[int]string{1: "alex", 2: "sam"}[id]
				require.NoError(t, db.Create(&uModel.User{ID: id, Username: name, DisplayName: name, Email: name + "@example.com", CircleID: 1}).Error)
				require.NoError(t, db.Create(&uModel.APIToken{UserID: id, Name: name, Scopes: []string{"chores:execute"}, Token: "token-" + string(rune('0'+id))}).Error)
				require.NoError(t, db.Create(&cModel.UserCircle{UserID: id, CircleID: 1, Role: role, IsActive: true}).Error)
			}
			require.NoError(t, db.Create(&uModel.UserNotificationTarget{UserID: 1, Type: nModel.NotificationPlatformTelegram, TargetID: "chat-1"}).Error)
			require.NoError(t, db.Create(&chModel.Chore{ID: 1, Name: "Take out trash", CircleID: 1, CreatedBy: 1,
				AssignedTo: intPtr(2), Assignees: []chModel.ChoreAssignees{{UserID: 2}},
				FrequencyType: chModel.FrequencyTypeOnce, RequireApproval: true, IsActive: true, AssignStrategy: chModel.AssignmentStrategyKeepLastAssigned}).Error)

			if test.stale {
				// Simulate a version mismatch: the conditional update affects no rows.
				require.NoError(t, db.Exec(`CREATE TRIGGER stale_chore BEFORE UPDATE OF status ON chores
					BEGIN SELECT RAISE(IGNORE); END`).Error)
			}
			response := permissionRequest(router, http.MethodPost, "/eapi/v1/chore/1/complete"+test.query, test.token, "")
			if test.stale {
				require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
				require.JSONEq(t, `{"error":"Chore has changed"}`, response.Body.String())
				return
			}
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			// A retried request must not record or announce the submission again.
			retry := permissionRequest(router, http.MethodPost, "/eapi/v1/chore/1/complete"+test.query, test.token, "")
			require.Equal(t, http.StatusConflict, retry.Code, retry.Body.String())
			require.JSONEq(t, `{"error":"Chore is already pending approval"}`, retry.Body.String())

			var stored chModel.Chore
			require.NoError(t, db.First(&stored, 1).Error)
			require.Equal(t, chModel.ChoreStatusPendingApproval, stored.Status)
			require.True(t, stored.IsActive)
			var history []chModel.ChoreHistory
			require.NoError(t, db.Find(&history).Error)
			require.Len(t, history, 1)
			require.Equal(t, chModel.ChoreHistoryStatusPendingApproval, history[0].Status)
			require.Equal(t, 2, history[0].CompletedBy)

			var queued []nModel.Notification
			require.NoError(t, db.Find(&queued).Error)
			require.Len(t, queued, 1)
			require.Equal(t, 1, queued[0].UserID)
			require.Equal(t, "sam marked \"Take out trash\" done — needs your approval", queued[0].Text)
		})
	}
}
