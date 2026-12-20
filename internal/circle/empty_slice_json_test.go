package circle

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"donetick.com/core/config"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database"
	pjRepo "donetick.com/core/internal/project/repo"
	"donetick.com/core/internal/storage"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
)

func TestRemovedSubaccountCircleEndpointsReturnEmptyJSONArrays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	cfg.Jwt.Secret = "test-secret"

	choreRepository := chRepo.NewChoreRepository(db, cfg)
	circleRepository := cRepo.NewCircleRepository(db)
	userRepository := uRepo.NewUserRepository(db, cfg)
	projectRepository := pjRepo.NewProjectRepository(db, cfg, choreRepository)

	h := &Handler{
		circleRepo:  circleRepository,
		userRepo:    userRepository,
		choreRepo:   choreRepository,
		projectRepo: projectRepository,
		signer:      storage.NewURLSignerLocal(cfg),
	}

	const parentID, childID, circleID = 1, 2, 10
	parentIDPtr := parentID
	require.NoError(t, db.Create(&uModel.User{ID: parentID, Username: "parent", Email: "parent@example.com", CircleID: circleID, UserType: uModel.UserTypeParent}).Error)
	require.NoError(t, db.Create(&uModel.User{ID: childID, Username: "child", Email: "child@example.com", CircleID: circleID, UserType: uModel.UserTypeChild, ParentUserID: &parentIDPtr}).Error)
	require.NoError(t, db.Create(&cModel.Circle{ID: circleID, Name: "home", CreatedBy: parentID, InviteCode: "home10"}).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: parentID, CircleID: circleID, IsActive: true, Role: cModel.UserRoleAdmin}).Error)
	require.NoError(t, db.Create(&cModel.UserCircle{UserID: childID, CircleID: circleID, IsActive: true, Role: cModel.UserRoleMember}).Error)

	// Parent removes the subaccount from the circle (without deleting the subaccount).
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/circles/10/members/delete?member_id=2", nil)
	c.Params = gin.Params{{Key: "id", Value: "10"}}
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: parentID, CircleID: circleID}})
	h.DeleteCircleMember(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// Subaccount's active circle falls back to 0 and has 0 circle memberships.
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/circles/", nil)
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: childID, CircleID: 0}})
	h.GetUserCircles(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"res":[]}`, w.Body.String())

	// Members endpoint on empty / 0 circle serializes [] rather than null.
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/circles/members", nil)
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: childID, CircleID: 0}})
	h.GetCircleMembers(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"res":[]}`, w.Body.String())

	// Pending join requests endpoint for admin serializes [] rather than null.
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/circles/members/requests", nil)
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: parentID, CircleID: circleID}})
	h.GetPendingCircleMembers(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"res":[]}`, w.Body.String())

	admins, err := circleRepository.GetCircleAdmins(t.Context(), 9999)
	require.NoError(t, err)
	raw, err := json.Marshal(admins)
	require.NoError(t, err)
	require.Equal(t, "[]", string(raw))
}
