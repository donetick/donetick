package user

import (
	"context"
	"errors"
	"time"

	uModel "donetick.com/core/internal/user/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrInvalidAccountDeletionToken = errors.New("invalid or expired account deletion token")

// GetAccountDeletionToken returns the user's outstanding token, or nil if none.
func (r *UserRepository) GetAccountDeletionToken(c context.Context, userID int) (*uModel.AccountDeletionToken, error) {
	var token uModel.AccountDeletionToken
	err := r.db.WithContext(c).Where("user_id = ?", userID).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &token, nil
}

// SaveAccountDeletionToken stores the token, replacing any earlier one.
func (r *UserRepository) SaveAccountDeletionToken(c context.Context, token *uModel.AccountDeletionToken) error {
	return r.db.WithContext(c).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"token_hash", "created_at", "expires_at"}),
	}).Create(token).Error
}

func (r *UserRepository) DeleteAccountDeletionToken(c context.Context, tokenHash string) error {
	return r.db.WithContext(c).Where("token_hash = ?", tokenHash).Delete(&uModel.AccountDeletionToken{}).Error
}

// ConsumeAccountDeletionToken spends the token and returns the user it was
// issued to. The delete decides the winner, so concurrent calls cannot both
// succeed.
func (r *UserRepository) ConsumeAccountDeletionToken(c context.Context, tokenHash string) (int, error) {
	var token uModel.AccountDeletionToken
	err := r.db.WithContext(c).Where("token_hash = ?", tokenHash).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, ErrInvalidAccountDeletionToken
	}
	if err != nil {
		return 0, err
	}
	result := r.db.WithContext(c).Where("token_hash = ?", tokenHash).Delete(&uModel.AccountDeletionToken{})
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected != 1 || !time.Now().UTC().Before(token.ExpiresAt) {
		return 0, ErrInvalidAccountDeletionToken
	}
	return token.UserID, nil
}
