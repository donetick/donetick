package user

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"donetick.com/core/config"
	"donetick.com/core/internal/database"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
)

func TestGetChildUsersReturnsEmptyArrayInsteadOfNull(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	h := &Handler{userRepo: uRepo.NewUserRepository(db, cfg)}

	require.NoError(t, db.Create(&uModel.User{ID: 1, Username: "parent", Email: "parent@example.com"}).Error)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/users/subaccounts", nil)
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: 1}})

	h.getChildUsers(c)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"res":[]}`, w.Body.String())
}
