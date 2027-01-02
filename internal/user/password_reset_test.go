package user

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	uModel "donetick.com/core/internal/user/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createPasswordUser(t *testing.T, db *gorm.DB, id int, email string) {
	t.Helper()
	require.NoError(t, db.Create(&uModel.User{ID: id, Username: email, Email: email, Password: "old"}).Error)
}

func requestReset(h *Handler, email string) int {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"email":"`+email+`"}`))
	h.resetPassword(c)
	return w.Code
}

func completeReset(h *Handler, email, token string) int {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	code := base64.RawURLEncoding.EncodeToString([]byte(email + ":" + token))
	c.Request = httptest.NewRequest(http.MethodPost, "/?c="+code, strings.NewReader(`{"password":"new-password"}`))
	h.updateUserPassword(c)
	return w.Code
}

func storedPassword(t *testing.T, db *gorm.DB, id int) string {
	t.Helper()
	var u uModel.User
	require.NoError(t, db.First(&u, id).Error)
	return u.Password
}

func TestPasswordReset_IgnoresEmailCase(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	createPasswordUser(t, db, 1, "Jane@Example.com")

	require.Equal(t, http.StatusOK, requestReset(h, "jane@example.com"))
	require.Equal(t, 1, sender.sent)
	require.Equal(t, "Jane@Example.com", sender.to, "must go to the stored address")
	require.Equal(t, http.StatusOK, completeReset(h, sender.to, sender.token))
	require.NotEqual(t, "old", storedPassword(t, db, 1))
}

func TestPasswordReset_CaseVariantAccounts(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	createGoogleUser(t, db, 1, "jane@example.com")
	createPasswordUser(t, db, 2, "Jane@example.com")
	createPasswordUser(t, db, 3, "JANE@example.com")

	// An exact match wins among password accounts, and only it is changed.
	require.Equal(t, http.StatusOK, requestReset(h, "JANE@example.com"))
	require.Equal(t, "JANE@example.com", sender.to)
	require.Equal(t, http.StatusOK, completeReset(h, sender.to, sender.token))
	require.NotEqual(t, "old", storedPassword(t, db, 3))
	require.Equal(t, "old", storedPassword(t, db, 2))

	// The Google account has no password, so the password account is used.
	require.Equal(t, http.StatusOK, requestReset(h, "jane@example.com"))
	require.Equal(t, "Jane@example.com", sender.to)
}

func TestPasswordReset_NothingSent(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	createGoogleUser(t, db, 1, "google@example.com")

	require.Equal(t, http.StatusOK, requestReset(h, "nobody@example.com"))
	require.Equal(t, http.StatusForbidden, requestReset(h, "google@example.com"))
	require.Zero(t, sender.sent)
}

func TestPasswordReset_LookupFailureIsNotReportedAsSent(t *testing.T) {
	h, db, _ := newDeletionLinkHandler(t)
	require.NoError(t, db.Migrator().DropTable(&uModel.User{}))
	require.Equal(t, http.StatusInternalServerError, requestReset(h, "jane@example.com"))
}

func TestPasswordReset_Expires(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	createPasswordUser(t, db, 1, "a@example.com")
	require.Equal(t, http.StatusOK, requestReset(h, "a@example.com"))
	require.NoError(t, db.Model(&uModel.UserPasswordReset{}).Where("user_id = 1").
		Update("expiration_date", time.Now().UTC().Add(-time.Second)).Error)

	require.Equal(t, http.StatusBadRequest, completeReset(h, sender.to, sender.token))
	require.Equal(t, "old", storedPassword(t, db, 1))
}

func TestPasswordReset_SuccessInvalidatesAllLinks(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	createPasswordUser(t, db, 1, "a@example.com")
	require.Equal(t, http.StatusOK, requestReset(h, "a@example.com"))
	first := sender.token
	require.Equal(t, http.StatusOK, requestReset(h, "a@example.com"))

	// The earlier link still works until one is used, as emails can arrive late.
	require.Equal(t, http.StatusOK, completeReset(h, "a@example.com", first))
	require.Equal(t, http.StatusBadRequest, completeReset(h, "a@example.com", first))
	require.Equal(t, http.StatusBadRequest, completeReset(h, "a@example.com", sender.token))
}
