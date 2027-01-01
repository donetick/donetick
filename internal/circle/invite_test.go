package circle

import (
	"net/http/httptest"
	"testing"

	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database/sqlitedb"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPreviewInvite(t *testing.T) {
	db, err := sqlitedb.Open(":memory:", &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&cModel.Circle{}, &cModel.UserCircle{}))
	require.NoError(t, db.Create(&cModel.Circle{Name: "House", CreatedBy: 12, InviteCode: "test"}).Error)
	h := &Handler{circleRepo: cRepo.NewCircleRepository(db)}
	for _, code := range []string{"", "invalid", "test"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/invite?invite_code="+code, nil)
		h.PreviewInvite(c)
		if code == "test" {
			require.Equal(t, 200, w.Code)
			require.JSONEq(t, `{"name":"House"}`, w.Body.String())
		} else {
			require.Equal(t, 400, w.Code)
		}
	}
	var count int64
	require.NoError(t, db.Model(&cModel.UserCircle{}).Count(&count).Error)
	require.Zero(t, count)
}
