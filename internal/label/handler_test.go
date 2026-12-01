package label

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
	lRepo "donetick.com/core/internal/label/repo"
	uModel "donetick.com/core/internal/user/model"
)

func TestGetLabelsReturnsEmptyJSONArrayInsteadOfNull(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	repo := lRepo.NewLabelRepository(db, cfg)
	h := NewHandler(repo)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/labels", nil)
	c.Set("id", &uModel.UserDetails{User: uModel.User{ID: 99, CircleID: 0}})

	h.getLabels(c)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `[]`, w.Body.String())

	byIDs, err := repo.GetLabelsByIDs(t.Context(), []int{999})
	require.NoError(t, err)
	raw, err := json.Marshal(byIDs)
	require.NoError(t, err)
	require.Equal(t, `[]`, string(raw))
}
