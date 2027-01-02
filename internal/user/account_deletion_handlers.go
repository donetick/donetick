package user

import (
	"errors"
	"net/http"
	"time"

	"donetick.com/core/internal/auth"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"donetick.com/core/logging"
	"github.com/gin-gonic/gin"
)

const (
	// Keep in sync with the expiry stated in the email body.
	accountDeletionTokenTTL       = 30 * time.Minute
	accountDeletionResendCooldown = time.Minute
)

// requestAccountDeletion emails the signed-in user a single-use link to delete
// their account. Inbox access stands in for the password, which Google, Apple
// and SSO accounts never have. The recipient always comes from the session.
func (h *Handler) requestAccountDeletion(c *gin.Context) {
	logger := logging.FromContext(c)
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	// Child accounts have no email; their parent deletes them.
	if currentUser.IsChild() || currentUser.Email == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This account has no email address to send a deletion link to"})
		return
	}

	// Accounts with their own password confirm with it via DELETE /users/delete.
	if currentUser.Provider == uModel.AuthProviderDonetick {
		c.JSON(http.StatusForbidden, gin.H{"error": "Please confirm account deletion with your password"})
		return
	}

	// Surface a blocking ownership transfer now, not after the user has gone
	// to their inbox and back.
	result, err := h.deletionService.CheckUserAccountDeletion(c.Request.Context(), currentUser.ID)
	if err != nil {
		logger.Errorw("account deletion request: check failed", "userID", currentUser.ID, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check account deletion"})
		return
	}
	if !result.Success {
		c.JSON(http.StatusConflict, result)
		return
	}

	now := time.Now().UTC()
	existing, err := h.userRepo.GetAccountDeletionToken(c.Request.Context(), currentUser.ID)
	if err != nil {
		logger.Errorw("account deletion request: token lookup failed", "userID", currentUser.ID, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to create deletion link"})
		return
	}
	if existing != nil && now.Sub(existing.CreatedAt) < accountDeletionResendCooldown {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "A deletion link was just sent. Please wait a minute before requesting another"})
		return
	}

	token, err := auth.GenerateEmailResetToken(c)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to create deletion link"})
		return
	}
	tokenHash := hashToken(token)
	if err := h.userRepo.SaveAccountDeletionToken(c.Request.Context(), &uModel.AccountDeletionToken{
		UserID:    currentUser.ID,
		TokenHash: tokenHash,
		CreatedAt: now,
		ExpiresAt: now.Add(accountDeletionTokenTTL),
	}); err != nil {
		logger.Errorw("account deletion request: saving token failed", "userID", currentUser.ID, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to create deletion link"})
		return
	}

	if err := h.email.SendAccountDeletionEmail(c, currentUser.Email, token); err != nil {
		logger.Errorw("account deletion request: sending email failed", "userID", currentUser.ID, "err", err)
		// Drop the undelivered token so the cooldown doesn't block a retry.
		if err := h.userRepo.DeleteAccountDeletionToken(c.Request.Context(), tokenHash); err != nil {
			logger.Errorw("account deletion request: removing unsent token failed", "userID", currentUser.ID, "err", err)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to send email"})
		return
	}

	logger.Infow("account deletion link sent", "userID", currentUser.ID)
	c.JSON(http.StatusOK, gin.H{})
}

// confirmAccountDeletion deletes the account an emailed token was issued to. It
// needs no session because the link may open in a different browser than the app
// it was requested from. There is deliberately no GET equivalent: mail scanners
// prefetch links, and opening one must never delete anything.
func (h *Handler) confirmAccountDeletion(c *gin.Context) {
	logger := logging.FromContext(c)
	var req struct {
		Token        string `json:"token" binding:"required"`
		Confirmation string `json:"confirmation" binding:"required"` // Must be "DELETE"
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	// Checked before the token is spent, so a typo doesn't burn the link.
	if req.Confirmation != "DELETE" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Confirmation text must be 'DELETE'"})
		return
	}

	userID, err := h.userRepo.ConsumeAccountDeletionToken(c.Request.Context(), hashToken(req.Token))
	if errors.Is(err, uRepo.ErrInvalidAccountDeletionToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This deletion link is invalid or has expired. Please request a new one"})
		return
	}
	if err != nil {
		logger.Errorw("account deletion confirm: token lookup failed", "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete account"})
		return
	}

	result, err := h.deletionService.DeleteUserAccount(c.Request.Context(), userID, nil)
	if err != nil {
		logger.Errorw("account deletion confirm: deletion failed", "userID", userID, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete account. Please request a new link and try again"})
		return
	}
	if !result.Success {
		c.JSON(http.StatusConflict, result)
		return
	}

	logger.Infow("account deleted via emailed link", "userID", userID)
	c.JSON(http.StatusOK, result)
}
