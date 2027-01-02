package user

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"donetick.com/core/config"
	cModel "donetick.com/core/internal/circle/model"
	"donetick.com/core/internal/database"
	"donetick.com/core/internal/database/sqlitedb"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type fakeSender struct {
	to, token string
	sent      int
	err       error
}

func (f *fakeSender) SendResetPasswordEmail(_ context.Context, to, token string) error {
	return f.record(to, token)
}
func (f *fakeSender) SendVerificationEmail(string, string) error { return nil }
func (f *fakeSender) SendAccountDeletionEmail(_ context.Context, to, token string) error {
	return f.record(to, token)
}

func (f *fakeSender) record(to, token string) error {
	if f.err != nil {
		return f.err
	}
	f.to, f.token = to, token
	f.sent++
	return nil
}

func newDeletionLinkHandler(t *testing.T) (*Handler, *gorm.DB, *fakeSender) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "deletion.db"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))

	cfg := &config.Config{}
	cfg.Database.Type = "sqlite"
	sender := &fakeSender{}
	return &Handler{
		userRepo:        uRepo.NewUserRepository(db, cfg),
		deletionService: NewMockDeletionService(db, nil),
		email:           sender,
	}, db, sender
}

func createGoogleUser(t *testing.T, db *gorm.DB, id int, email string) *uModel.User {
	t.Helper()
	u := &uModel.User{ID: id, Username: email, Email: email, Provider: uModel.AuthProviderGoogle}
	require.NoError(t, db.Create(u).Error)
	return u
}

func requestDeletion(h *Handler, u *uModel.User) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Set("id", &uModel.UserDetails{User: *u})
	h.requestAccountDeletion(c)
	return w
}

func confirmDeletion(h *Handler, token, confirmation string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"token":"`+token+`","confirmation":"`+confirmation+`"}`))
	h.confirmAccountDeletion(c)
	return w
}

func userExists(t *testing.T, db *gorm.DB, id int) bool {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&uModel.User{}).Where("id = ?", id).Count(&n).Error)
	return n == 1
}

func TestAccountDeletionLink_DeletesOnlyItsOwnerOnce(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	user := createGoogleUser(t, db, 1, "a@example.com")
	createGoogleUser(t, db, 2, "b@example.com")

	require.Equal(t, http.StatusOK, requestDeletion(h, user).Code)
	require.Equal(t, "a@example.com", sender.to)
	require.True(t, userExists(t, db, 1), "requesting a link must not delete anything")

	var stored uModel.AccountDeletionToken
	require.NoError(t, db.First(&stored).Error)
	require.NotEqual(t, sender.token, stored.TokenHash, "token must not be stored in plain text")

	require.Equal(t, http.StatusBadRequest, confirmDeletion(h, "guess", "DELETE").Code)
	require.Equal(t, http.StatusBadRequest, confirmDeletion(h, stored.TokenHash, "DELETE").Code)
	require.Equal(t, http.StatusBadRequest, confirmDeletion(h, sender.token, "nope").Code)
	require.True(t, userExists(t, db, 1))

	// A mistyped confirmation must not have spent the link.
	require.Equal(t, http.StatusOK, confirmDeletion(h, sender.token, "DELETE").Code)
	require.False(t, userExists(t, db, 1))
	require.True(t, userExists(t, db, 2))

	require.Equal(t, http.StatusBadRequest, confirmDeletion(h, sender.token, "DELETE").Code)
}

func TestAccountDeletionLink_Expires(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	user := createGoogleUser(t, db, 1, "a@example.com")
	require.Equal(t, http.StatusOK, requestDeletion(h, user).Code)
	require.NoError(t, db.Model(&uModel.AccountDeletionToken{}).Where("user_id = 1").
		Update("expires_at", time.Now().UTC().Add(-time.Second)).Error)

	require.Equal(t, http.StatusBadRequest, confirmDeletion(h, sender.token, "DELETE").Code)
	require.True(t, userExists(t, db, 1))
}

func TestAccountDeletionLink_ResendCooldownAndReplacement(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	user := createGoogleUser(t, db, 1, "a@example.com")
	require.Equal(t, http.StatusOK, requestDeletion(h, user).Code)
	first := sender.token

	require.Equal(t, http.StatusTooManyRequests, requestDeletion(h, user).Code)
	require.Equal(t, 1, sender.sent)

	require.NoError(t, db.Model(&uModel.AccountDeletionToken{}).Where("user_id = 1").
		Update("created_at", time.Now().UTC().Add(-2*accountDeletionResendCooldown)).Error)
	require.Equal(t, http.StatusOK, requestDeletion(h, user).Code)

	require.Equal(t, http.StatusBadRequest, confirmDeletion(h, first, "DELETE").Code, "older link must stop working")
	require.Equal(t, http.StatusOK, confirmDeletion(h, sender.token, "DELETE").Code)
}

func TestAccountDeletionLink_SendFailureAllowsRetry(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	user := createGoogleUser(t, db, 1, "a@example.com")
	sender.err = errors.New("smtp down")
	require.Equal(t, http.StatusInternalServerError, requestDeletion(h, user).Code)
	sender.err = nil
	require.Equal(t, http.StatusOK, requestDeletion(h, user).Code)
}

func TestAccountDeletionLink_RefusedBeforeEmailing(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)

	child := &uModel.User{ID: 1, Username: "kid", UserType: uModel.UserTypeChild}
	require.NoError(t, db.Create(child).Error)
	require.Equal(t, http.StatusBadRequest, requestDeletion(h, child).Code)

	local := &uModel.User{ID: 3, Username: "local", Email: "local@example.com", Provider: uModel.AuthProviderDonetick}
	require.NoError(t, db.Create(local).Error)
	require.Equal(t, http.StatusForbidden, requestDeletion(h, local).Code)

	owner := createGoogleUser(t, db, 2, "owner@example.com")
	require.NoError(t, db.Create(&cModel.Circle{Name: "home", CreatedBy: 2, InviteCode: "x"}).Error)
	require.Equal(t, http.StatusConflict, requestDeletion(h, owner).Code)

	require.Zero(t, sender.sent)
}

func TestAccountDeletionLink_ParentWithChildren(t *testing.T) {
	h, db, sender := newDeletionLinkHandler(t)
	parent := createGoogleUser(t, db, 1, "a@example.com")
	parentID := 1
	require.NoError(t, db.Create(&uModel.User{ID: 2, Username: "kid", UserType: uModel.UserTypeChild, ParentUserID: &parentID}).Error)
	require.Equal(t, http.StatusOK, requestDeletion(h, parent).Code)
	w := confirmDeletion(h, sender.token, "DELETE")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.False(t, userExists(t, db, 1))
	require.False(t, userExists(t, db, 2))
}
