package realtime

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"donetick.com/core/config"
	sModel "donetick.com/core/external/payment/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Sub accounts of a self-hosted instance get real-time updates like everyone
// else there. On donetick.com they stay excluded, even in a subscribed circle.
func TestSubAccountRealtimeAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name   string
		hosted bool
		want   int
	}{
		{name: "self-hosted", want: http.StatusOK},
		{name: "hosted", hosted: true, want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "realtime.db")), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, database.Migration(db))

			parentID, expiresAt := 1, time.Now().UTC().Add(time.Hour)
			require.NoError(t, db.Create(&[]uModel.User{
				{ID: parentID, Username: "parent", Email: "parent@example.com", CircleID: 1},
				{ID: 2, Username: "parent_child", CircleID: 1, UserType: uModel.UserTypeChild, ParentUserID: &parentID},
			}).Error)
			require.NoError(t, db.Create(&sModel.Subscription{
				ID: "sub", UserID: parentID, CircleID: 1, ExternalSubscriptionID: "sub",
				Status: "active", ExpiresAt: &expiresAt,
			}).Error)

			cfg := &config.Config{IsDoneTickDotCom: tc.hosted}
			cfg.Database.Type = "sqlite"
			tickets := NewTicketStore(cfg)
			t.Cleanup(tickets.Stop)
			am := NewAuthMiddleware(uRepo.NewUserRepository(db, cfg), cRepo.NewCircleRepository(db), nil, cfg, tickets)

			router := gin.New()
			router.GET("/sse", am.WebSocketAuthHandler(), func(c *gin.Context) { c.Status(http.StatusOK) })

			ticket, err := tickets.Issue(2)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sse?ticket="+ticket, nil))
			require.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
}
