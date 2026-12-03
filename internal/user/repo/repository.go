package user

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"donetick.com/core/config"
	nModel "donetick.com/core/internal/notifier/model"
	storageModel "donetick.com/core/internal/storage/model"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
	"gorm.io/gorm"
)

type IUserRepository interface {
	GetUserByUsername(username string) (*uModel.UserDetails, error)
	GetUser(id int) (*uModel.User, error)
	GetAllUsers() ([]*uModel.User, error)
	CreateUser(user *uModel.User) error
	UpdateUser(user *uModel.User) error
	UpdateUserCircle(userID, circleID int) error
	FindByEmail(email string) (*uModel.User, error)
	// MFA-related methods
	EnableMFA(c context.Context, userID int, secret string, backupCodes []string) error
	DisableMFA(c context.Context, userID int) error
	UpdateMFARecoveryCodes(c context.Context, userID int, usedCodes string) error
	// MFA Session methods
	CreateMFASession(c context.Context, session *uModel.MFASession) error
	GetMFASession(c context.Context, sessionToken string) (*uModel.MFASession, error)
	UpdateMFASession(c context.Context, session *uModel.MFASession) error
	DeleteMFASession(c context.Context, sessionToken string) error
	CleanupExpiredMFASessions(c context.Context) error
	// Device Token methods
	RegisterDeviceToken(c context.Context, deviceToken *uModel.UserDeviceToken) error
	UnregisterDeviceToken(c context.Context, userID int, deviceID string) error
	GetUserDeviceTokens(c context.Context, userID int) ([]*uModel.UserDeviceToken, error)
	GetActiveDeviceTokens(c context.Context, userID int) ([]*uModel.UserDeviceToken, error)
	UpdateDeviceTokenActivity(c context.Context, userID int, deviceID string) error
	// UserSession methods for refresh token management
	CreateUserSession(c context.Context, session *uModel.UserSession) error
	GetUserSessionByTokenHash(c context.Context, tokenHash string) (*uModel.UserSession, error)
	MarkSessionUsed(c context.Context, sessionID string) error
	RevokeSession(c context.Context, sessionID string) error
	RevokeSessionFamily(c context.Context, familyID string) error
	RevokeAllUserSessions(c context.Context, userID int) error
	CleanupExpiredSessions(c context.Context) error
}

type UserRepository struct {
	db               *gorm.DB
	isDonetickDotCom bool
}

func NewUserRepository(db *gorm.DB, cfg *config.Config) *UserRepository {
	return &UserRepository{db, cfg.IsDoneTickDotCom}
}

func (r *UserRepository) GetAllUsers(c context.Context, circleID int) ([]*uModel.User, error) {
	var users []*uModel.User
	if err := r.db.WithContext(c).Where("circle_id = ?", circleID).Find(&users).Error; err != nil {
		return nil, err
	}
	return users, nil
}

// GetAllUserDigestSettings returns the narrow user/preference projection used
// during digest generation. Users without a saved preference receive the same
// defaults as DefaultNotificationPreference.
//
// Both digest types are plus-only, so non-plus members are filtered out in the
// WHERE rather than returned for the caller to skip -- which also covers a
// subscription that lapsed after the profile was saved. Every row therefore
// belongs to a plus member, hence the plain NotificationProfileDefault below.
func (r *UserRepository) GetAllUserDigestSettings(c context.Context) ([]uModel.UserDigestSettings, error) {
	var users []uModel.UserDigestSettings
	plusExpr, plusArgs := r.plusMemberSQL("u")
	err := r.db.WithContext(c).
		Table("users AS u").
		Select(
			"u.id, u.timezone, "+
				"COALESCE(p.profile, ?) AS profile, "+
				"COALESCE(p.overrides, '{}') AS overrides, "+
				"COALESCE(p.digest_hour, ?) AS digest_hour",
			uModel.NotificationProfileDefault,
			uModel.DefaultDigestHour,
		).
		Joins("LEFT JOIN user_notification_preferences AS p ON p.user_id = u.id").
		Where(plusExpr, plusArgs...).
		Scan(&users).Error
	if err != nil {
		return nil, err
	}
	return users, nil
}

// plusMemberSQL returns a SQL predicate (and bind args) matching rows of the
// users table aliased as alias whose owner holds an active plus subscription.
//
// Self-hosted is unconditionally plus: the subscription columns are never
// populated there, and GetUserByUsername synthesizes one in Go instead. Child
// accounts are false, matching uModel.User.IsPlusMember -- this gate must not
// be looser than the one the HTTP handlers apply.
func (r *UserRepository) plusMemberSQL(alias string) (string, []interface{}) {
	if !r.isDonetickDotCom {
		return "TRUE", nil
	}
	expr := fmt.Sprintf(
		"(%[1]s.expiration > ? AND (%[1]s.user_type <> ? OR %[1]s.parent_user_id IS NULL))",
		alias,
	)
	return expr, []interface{}{time.Now().UTC(), uModel.UserTypeChild}
}

// IsPlusMember reports whether userID holds an active plus subscription,
// resolved from the database so callers that only have an ID (notification
// planning, digests) can gate on it. A missing user is not plus.
func (r *UserRepository) IsPlusMember(c context.Context, userID int) (bool, error) {
	plus, err := r.PlusMembers(c, []int{userID})
	if err != nil {
		return false, err
	}
	return plus[userID], nil
}

// PlusMembers resolves plus status for several users at once, returning an
// entry for every requested ID.
func (r *UserRepository) PlusMembers(c context.Context, userIDs []int) (map[int]bool, error) {
	out := make(map[int]bool, len(userIDs))
	if len(userIDs) == 0 {
		return out, nil
	}
	// Self-hosted: everyone is plus, so skip the lookup entirely rather than
	// let a user row we can't see downgrade them.
	for _, id := range userIDs {
		out[id] = !r.isDonetickDotCom
	}
	if !r.isDonetickDotCom {
		return out, nil
	}

	plusExpr, plusArgs := r.plusMemberSQL("users")
	var plusIDs []int
	if err := r.db.WithContext(c).
		Table("users").
		Where("id IN ?", userIDs).
		Where(plusExpr, plusArgs...).
		Pluck("id", &plusIDs).Error; err != nil {
		return nil, err
	}
	for _, id := range plusIDs {
		out[id] = true
	}
	return out, nil
}

func (r *UserRepository) CreateUser(c context.Context, user *uModel.User) (*uModel.User, error) {
	if err := r.db.WithContext(c).Create(user).Error; err != nil {
		return nil, err
	}
	return user, nil
}
func (r *UserRepository) GetUserByUsername(c context.Context, username string) (*uModel.UserDetails, error) {
	var user *uModel.UserDetails
	// Usernames are stored canonicalised (see User.BeforeSave), so we normalise
	// the lookup input the same way and keep a plain equality match that uses the
	// unique index — this is what makes login case-insensitive.
	username = uModel.NormalizeUsername(username)
	if r.isDonetickDotCom {
		now := time.Now().UTC()
		if err := r.db.WithContext(c).Preload("UserNotificationTargets").Table("users u").Select("u.*, s.status as subscription, s.expires_at as expiration, c.webhook_url as webhook_url").Joins("left join subscriptions s on s.circle_id = u.circle_id AND s.status = 'active' AND (s.expires_at IS NULL OR s.expires_at > ?)", now).Joins("left join circles c on c.id = u.circle_id").Where("u.username = ?", username).First(&user).Error; err != nil {
			return nil, err
		}
	} else {
		// For self-hosted, first get the user without subscription/expiration fields.
		if err := r.db.WithContext(c).Preload("UserNotificationTargets").Table("users u").Select("u.*, c.webhook_url as webhook_url").Joins("left join circles c on c.id = u.circle_id").Where("u.username = ?", username).First(&user).Error; err != nil {
			return nil, err
		}
		// Then manually set the subscription status and expiration for self-hosted users
		subscription := "active"
		futureDate := time.Date(2999, 12, 31, 0, 0, 0, 0, time.UTC)
		user.Subscription = &subscription
		user.Expiration = &futureDate
	}

	return user, nil
}

func (r *UserRepository) GetUserByID(c context.Context, userID int) (*uModel.User, error) {
	var user *uModel.User
	now := time.Now().UTC()
	if r.isDonetickDotCom {
		if err := r.db.WithContext(c).Preload("UserNotificationTargets").
			Table("users u").
			Select("u.*, s.status as subscription, s.expires_at as expiration, c.webhook_url as webhook_url").
			Joins("left join subscriptions s on s.circle_id = u.circle_id AND s.status = 'active' AND s.expires_at > ?", now).
			Joins("left join circles c on c.id = u.circle_id").
			Where("u.id = ?", userID).
			First(&user).Error; err != nil {
			return nil, err
		}
	} else {
		if err := r.db.WithContext(c).Preload("UserNotificationTargets").
			Table("users u").
			Select("u.*, c.webhook_url as webhook_url").
			Joins("left join circles c on c.id = u.circle_id").
			Where("u.id = ?", userID).
			First(&user).Error; err != nil {
			return nil, err
		}
		// Set default subscription/expiration for self-hosted
		subscription := "active"
		futureDate := time.Date(2999, 12, 31, 0, 0, 0, 0, time.UTC)

		user.Subscription = &subscription
		user.Expiration = &futureDate

	}
	return user, nil
}

func (r *UserRepository) GetChildUsersByParentID(c context.Context, parentID int) ([]*uModel.User, error) {
	var childUsers []*uModel.User
	if err := r.db.WithContext(c).Where("parent_user_id = ? AND user_type = ?", parentID, uModel.UserTypeChild).Find(&childUsers).Error; err != nil {
		return nil, err
	}
	return childUsers, nil
}

func (r *UserRepository) GetChildUserCount(c context.Context, parentID int) (int64, error) {
	var count int64
	if err := r.db.WithContext(c).Model(&uModel.User{}).Where("parent_user_id = ? AND user_type = ?", parentID, uModel.UserTypeChild).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (r *UserRepository) UpdateUser(c context.Context, user *uModel.User) error {
	return r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(user).Error; err != nil {
			return err
		}
		if user.CircleID != 0 {
			if err := tx.Model(&storageModel.StorageUsage{}).
				Where("user_id = ? AND circle_id = 0", user.ID).
				Update("circle_id", user.CircleID).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *UserRepository) UpdateUserCircle(c context.Context, userID, circleID int) error {
	return r.db.WithContext(c).Model(&uModel.User{}).Where("id = ?", userID).Update("circle_id", circleID).Error
}

func (r *UserRepository) FindByEmail(c context.Context, email string) (*uModel.UserDetails, error) {
	var user *uModel.UserDetails
	// Emails are stored canonicalised (see User.BeforeSave), so an IdP returning
	// a different-cased address still resolves to the existing account instead of
	// provisioning a duplicate. Normalise the input and match by equality.
	email = uModel.NormalizeEmail(email)
	if err := r.db.WithContext(c).Table("users u").Select("u.*, c.webhook_url as webhook_url").Joins("left join circles c on c.id = u.circle_id").Where("u.email = ?", email).First(&user).Error; err != nil {
		return nil, err
	}
	return user, nil
}

func (r *UserRepository) SetPasswordResetToken(c context.Context, email, token string) error {
	// Store the canonical email so the token matches the (canonical) user row
	// when it is later redeemed, regardless of the case used at either step.
	email = uModel.NormalizeEmail(email)
	// confirm user exists with email:
	user, err := r.FindByEmail(c, email)
	if err != nil {
		return err
	}
	// save new token:
	if err := r.db.WithContext(c).Model(&uModel.UserPasswordReset{}).Save(&uModel.UserPasswordReset{
		UserID:         user.ID,
		Token:          token,
		Email:          email,
		ExpirationDate: time.Now().UTC().Add(time.Hour * 24),
	}).Error; err != nil {
		return err
	}
	return nil
}

func (r *UserRepository) UpdatePasswordByToken(ctx context.Context, email string, token string, password string) error {
	logger := logging.FromContext(ctx)

	// Match against the canonical email that was stored when the token was issued.
	email = uModel.NormalizeEmail(email)
	logger.Debugw("account.db.UpdatePasswordByToken", "email", email)
	upr := &uModel.UserPasswordReset{
		Email: email,
		Token: token,
	}
	result := r.db.WithContext(ctx).Where("email = ?", email).Where("token = ?", token).Delete(upr)
	if result.RowsAffected <= 0 {
		return fmt.Errorf("invalid token")
	}
	// find account by email and update password:
	chain := r.db.WithContext(ctx).Model(&uModel.User{}).Where("email = ?", email).UpdateColumns(map[string]interface{}{"password": password})
	if chain.Error != nil {
		return chain.Error
	}
	if chain.RowsAffected == 0 {
		return fmt.Errorf("account not found")
	}

	return nil
}

func (r *UserRepository) StoreAPIToken(c context.Context, userID int, name string, tokenBody string, tokenPrefix string, options ...APITokenOptions) (*uModel.APIToken, error) {
	fullToken := uModel.BuildFullToken(tokenPrefix, tokenBody)

	hashHex := hashAPIToken(fullToken)

	if len(tokenBody) < 4 {
		return nil, errors.New("token body too short to derive a suffix")
	}
	suffix := tokenBody[len(tokenBody)-4:]

	apiToken := &uModel.APIToken{
		UserID:    userID,
		Name:      name,
		Token:     hashHex,
		Prefix:    &tokenPrefix,
		Suffix:    &suffix,
		CreatedAt: time.Now().UTC(),
	}
	if len(options) > 0 {
		apiToken.Scopes = options[0].Scopes
		apiToken.ExpiresAt = options[0].ExpiresAt
		apiToken.CircleID = options[0].CircleID
	}
	if err := r.db.WithContext(c).Model(&uModel.APIToken{}).Save(
		apiToken).Error; err != nil {
		return nil, err

	}
	return apiToken, nil
}

func (r *UserRepository) GetUserByToken(c context.Context, token string) (*uModel.UserDetails, error) {
	if _, err := r.GetAPIToken(c, token); err != nil {
		return nil, err
	}
	var user *uModel.UserDetails
	now := time.Now().UTC()

	if strings.HasPrefix(token, uModel.APITokenPrefix) {
		token = hashAPIToken(token)
	}

	if r.isDonetickDotCom {
		if err := r.db.WithContext(c).Table("users u").Select("u.*, s.status as subscription, s.expires_at as expiration, c.webhook_url as webhook_url").Joins("left join api_tokens at on at.user_id = u.id").Joins("left join subscriptions s on s.circle_id = u.circle_id AND s.status = 'active' AND (s.expires_at IS NULL OR s.expires_at > ?)", now).Joins("left join circles c on c.id = u.circle_id").Where("at.token = ?", token).First(&user).Error; err != nil {
			return nil, err
		}
	} else {
		if err := r.db.WithContext(c).Table("users u").Select("u.*, c.webhook_url as webhook_url").Joins("left join api_tokens at on at.user_id = u.id").Joins("left join circles c on c.id = u.circle_id").Where("at.token = ?", token).First(&user).Error; err != nil {
			return nil, err
		}
		// Set default subscription/expiration for self-hosted
		subscription := "active"
		futureDate := time.Date(2999, 12, 31, 0, 0, 0, 0, time.UTC)
		user.Subscription = &subscription
		user.Expiration = &futureDate
	}

	return user, nil
}

// Hashes a full raw token for storage (on creation) and lookup comparison (on verification)
func hashAPIToken(rawToken string) string {
	hashBytes := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(hashBytes[:])
}

func (r *UserRepository) GetAllUserTokens(c context.Context, userID int) ([]*uModel.APIToken, error) {
	var tokens []*uModel.APIToken
	if err := r.db.WithContext(c).Where("user_id = ?", userID).Find(&tokens).Error; err != nil {
		return nil, err
	}
	return tokens, nil
}

func (r *UserRepository) DeleteAPIToken(c context.Context, userID int, tokenID string) error {
	return r.db.WithContext(c).Model(&uModel.APIToken{}).Where("id = ? AND user_id = ?", tokenID, userID).Update("revoked_at", time.Now().UTC()).Error
}

func (r *UserRepository) UpdateNotificationTarget(c context.Context, userID int, targetID string, targetType nModel.NotificationPlatform) error {
	return r.db.WithContext(c).Save(&uModel.UserNotificationTarget{
		UserID:    userID,
		TargetID:  targetID,
		Type:      targetType,
		CreatedAt: time.Now().UTC(),
	}).Error
}

func (r *UserRepository) DeleteNotificationTarget(c context.Context, userID int) error {
	return r.db.WithContext(c).Where("user_id = ?", userID).Delete(&uModel.UserNotificationTarget{}).Error
}

func (r *UserRepository) UpdateNotificationTargetForAllNotifications(c context.Context, userID int, targetID string, targetType nModel.NotificationPlatform) error {
	return r.db.WithContext(c).Model(&nModel.Notification{}).Where("user_id = ?", userID).Update("target_id", targetID).Update("type", targetType).Error
}

// GetNotificationPreference returns userID's saved preference, or the
// tier-appropriate default (not persisted) when the user never configured one.
// IsPlus is always populated, since it gates the plus-only event types.
func (r *UserRepository) GetNotificationPreference(c context.Context, userID int) (*uModel.UserNotificationPreference, error) {
	isPlus, err := r.IsPlusMember(c, userID)
	if err != nil {
		return nil, err
	}

	var pref uModel.UserNotificationPreference
	err = r.db.WithContext(c).Where("user_id = ?", userID).First(&pref).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return uModel.DefaultNotificationPreference(userID, isPlus), nil
	}
	if err != nil {
		return nil, err
	}
	pref.IsPlus = isPlus
	return &pref, nil
}

// GetNotificationPreferences batch-loads preferences for userIDs, filling in
// the tier-appropriate default for any user with no saved row so callers
// always get one entry per requested ID.
func (r *UserRepository) GetNotificationPreferences(c context.Context, userIDs []int) (map[int]*uModel.UserNotificationPreference, error) {
	out := make(map[int]*uModel.UserNotificationPreference, len(userIDs))
	if len(userIDs) == 0 {
		return out, nil
	}
	plus, err := r.PlusMembers(c, userIDs)
	if err != nil {
		return nil, err
	}
	var prefs []*uModel.UserNotificationPreference
	if err := r.db.WithContext(c).Where("user_id IN ?", userIDs).Find(&prefs).Error; err != nil {
		return nil, err
	}
	for _, p := range prefs {
		p.IsPlus = plus[p.UserID]
		out[p.UserID] = p
	}
	for _, id := range userIDs {
		if _, ok := out[id]; !ok {
			out[id] = uModel.DefaultNotificationPreference(id, plus[id])
		}
	}
	return out, nil
}

// UpsertNotificationPreference saves userID's profile + overrides, replacing
// any previous preference row. Callers must set Profile and DigestHour
// explicitly; neither falls back to a column default (see
// UserNotificationPreference).
func (r *UserRepository) UpsertNotificationPreference(c context.Context, pref *uModel.UserNotificationPreference) error {
	pref.UpdatedAt = time.Now().UTC()
	if pref.Profile == "" {
		pref.Profile = uModel.DefaultProfileFor(pref.IsPlus)
	}
	return r.db.WithContext(c).Save(pref).Error
}

func (r *UserRepository) UpdatePasswordByUserId(c context.Context, userID int, password string) error {
	return r.db.WithContext(c).Model(&uModel.User{}).Where("id = ?", userID).Update("password", password).Error
}
func (r *UserRepository) UpdateUserImage(c context.Context, userID int, image string) error {
	return r.db.WithContext(c).Model(&uModel.User{}).Where("id = ?", userID).Update("image", image).Error
}

// MFA-related methods

// EnableMFA enables MFA for a user with the provided secret and backup codes
func (r *UserRepository) EnableMFA(c context.Context, userID int, secret string, backupCodes []string) error {
	backupCodesJSON, err := json.Marshal(backupCodes)
	if err != nil {
		return err
	}

	return r.db.WithContext(c).Model(&uModel.User{}).Where("id = ?", userID).Updates(map[string]interface{}{
		"mfa_enabled":             true,
		"mfa_secret":              secret,
		"mfa_backup_codes":        string(backupCodesJSON),
		"mfa_recovery_codes_used": "[]",
	}).Error
}

// DisableMFA disables MFA for a user
func (r *UserRepository) DisableMFA(c context.Context, userID int) error {
	return r.db.WithContext(c).Model(&uModel.User{}).Where("id = ?", userID).Updates(map[string]interface{}{
		"mfa_enabled":             false,
		"mfa_secret":              "",
		"mfa_backup_codes":        "",
		"mfa_recovery_codes_used": "",
	}).Error
}

// UpdateMFARecoveryCodes updates the used recovery codes for a user
func (r *UserRepository) UpdateMFARecoveryCodes(c context.Context, userID int, usedCodes string) error {
	return r.db.WithContext(c).Model(&uModel.User{}).Where("id = ?", userID).Update("mfa_recovery_codes_used", usedCodes).Error
}

// MFA Session methods

// CreateMFASession creates a new MFA session
func (r *UserRepository) CreateMFASession(c context.Context, session *uModel.MFASession) error {
	return r.db.WithContext(c).Create(session).Error
}

// GetMFASession retrieves an MFA session by token
func (r *UserRepository) GetMFASession(c context.Context, sessionToken string) (*uModel.MFASession, error) {
	var session uModel.MFASession
	if err := r.db.WithContext(c).Where("session_token = ? AND expires_at > ?", sessionToken, time.Now().UTC()).First(&session).Error; err != nil {
		return nil, err
	}
	return &session, nil
}

// UpdateMFASession updates an MFA session
func (r *UserRepository) UpdateMFASession(c context.Context, session *uModel.MFASession) error {
	return r.db.WithContext(c).Save(session).Error
}

// DeleteMFASession deletes an MFA session
func (r *UserRepository) DeleteMFASession(c context.Context, sessionToken string) error {
	return r.db.WithContext(c).Where("session_token = ?", sessionToken).Delete(&uModel.MFASession{}).Error
}

// CleanupExpiredMFASessions removes expired MFA sessions
func (r *UserRepository) CleanupExpiredMFASessions(c context.Context) error {
	return r.db.WithContext(c).Where("expires_at < ?", time.Now().UTC()).Delete(&uModel.MFASession{}).Error
}

// UserSession methods for refresh token management

// CreateUserSession creates a new user session (refresh token)
func (r *UserRepository) CreateUserSession(c context.Context, session *uModel.UserSession) error {
	return r.db.WithContext(c).Create(session).Error
}

// GetUserSessionByTokenHash retrieves a user session by token hash
func (r *UserRepository) GetUserSessionByTokenHash(c context.Context, tokenHash string) (*uModel.UserSession, error) {
	var session uModel.UserSession
	if err := r.db.WithContext(c).Where("token_hash = ? AND expires_at > ? AND revoked_at IS NULL", tokenHash, time.Now().UTC()).First(&session).Error; err != nil {
		return nil, err
	}
	return &session, nil
}

// MarkSessionUsed marks a session as used (for token rotation detection)
func (r *UserRepository) MarkSessionUsed(c context.Context, sessionID string) error {
	now := time.Now().UTC()
	return r.db.WithContext(c).Model(&uModel.UserSession{}).Where("id = ?", sessionID).Update("used_at", now).Error
}

// RevokeSession revokes a specific session
func (r *UserRepository) RevokeSession(c context.Context, sessionID string) error {
	now := time.Now().UTC()
	return r.db.WithContext(c).Model(&uModel.UserSession{}).Where("id = ?", sessionID).Update("revoked_at", now).Error
}

// RevokeSessionFamily revokes all sessions in a token family (security measure)
func (r *UserRepository) RevokeSessionFamily(c context.Context, familyID string) error {
	now := time.Now().UTC()
	return r.db.WithContext(c).Model(&uModel.UserSession{}).Where("family_id = ? AND revoked_at IS NULL", familyID).Update("revoked_at", now).Error
}

// RevokeAllUserSessions revokes all sessions for a user (logout from all devices)
func (r *UserRepository) RevokeAllUserSessions(c context.Context, userID int) error {
	now := time.Now().UTC()
	return r.db.WithContext(c).Model(&uModel.UserSession{}).Where("user_id = ? AND revoked_at IS NULL", userID).Update("revoked_at", now).Error
}

// CleanupExpiredSessions removes expired and revoked sessions
func (r *UserRepository) CleanupExpiredSessions(c context.Context) error {
	now := time.Now().UTC()
	return r.db.WithContext(c).Where("expires_at < ? OR revoked_at IS NOT NULL", now).Delete(&uModel.UserSession{}).Error
}
