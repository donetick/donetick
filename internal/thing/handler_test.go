package thing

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
	"donetick.com/core/internal/database"
	tRepo "donetick.com/core/internal/thing/repo"
	uModel "donetick.com/core/internal/user/model"
)

func TestGetAllThingsAndEmptyThingQueriesReturnEmptyArrays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	repo := tRepo.NewThingRepository(db, cfg)
	h := &Handler{tRepo: repo}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/things", nil)
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: 99}})

	h.GetAllThings(c)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"res":[]}`, w.Body.String())

	history, err := repo.GetThingHistoryWithOffset(t.Context(), 999, 0)
	require.NoError(t, err)
	raw, err := json.Marshal(history)
	require.NoError(t, err)
	require.Equal(t, `[]`, string(raw))

	chores, err := repo.GetThingChoresByThingId(t.Context(), 999)
	require.NoError(t, err)
	raw, err = json.Marshal(chores)
	require.NoError(t, err)
	require.Equal(t, `[]`, string(raw))

	byUser, err := repo.GetThingsByUserID(t.Context(), 99)
	require.NoError(t, err)
	raw, err = json.Marshal(byUser)
	require.NoError(t, err)
	require.Equal(t, `[]`, string(raw))
}
