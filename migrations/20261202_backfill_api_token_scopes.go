package migrations

import (
	"context"
	"encoding/json"

	"donetick.com/core/logging"
	"gorm.io/gorm"
)

type BackfillAPITokenScopes20261202 struct{}

func (m BackfillAPITokenScopes20261202) ID() string {
	return "20261202_backfill_api_token_scopes"
}

func (m BackfillAPITokenScopes20261202) Description() string {
	return `Restore API access for tokens created before scopes existed. Tokens predating the scopes column have an empty scopes value, and scope enforcement is fail-closed, so without this backfill every pre-existing token is rejected with 403 insufficient_scope on all gated routes.`
}

func (m BackfillAPITokenScopes20261202) Down(ctx context.Context, db *gorm.DB) error {
	// No-op: once backfilled, a token's scopes are indistinguishable from
	// scopes the user chose deliberately, so clearing them is not safe.
	return nil
}

func (m BackfillAPITokenScopes20261202) Up(ctx context.Context, db *gorm.DB) error {
	log := logging.FromContext(ctx)

	type APIToken struct {
		ID     int     `gorm:"column:id;primary_key"`
		Scopes *string `gorm:"column:scopes"`
	}

	if !db.Migrator().HasTable("api_tokens") {
		log.Info("Table api_tokens does not exist, skipping migration")
		return nil
	}
	if !db.Migrator().HasColumn(&APIToken{}, "scopes") {
		log.Info("Column scopes does not exist, skipping migration")
		return nil
	}

	var tokens []APIToken
	// Revoked tokens are left alone: they can no longer authenticate, and
	// UpdateAPIToken refuses to revive them.
	if err := db.WithContext(ctx).Table("api_tokens").Select("id, scopes").Where("revoked_at IS NULL").Find(&tokens).Error; err != nil {
		log.Errorf("Failed to fetch api_tokens: %v", err)
		return err
	}

	// Use the original scope catalog so upgrades from older versions preserve
	// access without granting scopes for features added after this migration.
	encoded, err := json.Marshal([]string{
		"chores:read", "chores:write", "chores:execute", "chores:delete", "chores:history:write", "chores:approve",
		"circle:read", "profile:read",
		"labels:read", "labels:write", "labels:delete",
		"filters:read", "filters:write", "filters:delete",
		"projects:read", "projects:write", "projects:delete",
		"things:read", "things:write",
		"rewards:read", "rewards:write", "rewards:delete", "rewards:redeem", "rewards:approve",
	})
	if err != nil {
		return err
	}

	updatedCount := 0
	for _, token := range tokens {
		if !needsBackfill(token.Scopes) {
			continue
		}
		if err := db.WithContext(ctx).Table("api_tokens").Where("id = ?", token.ID).Update("scopes", string(encoded)).Error; err != nil {
			log.Warnf("API token %d: failed to backfill scopes: %v", token.ID, err)
			continue
		}
		updatedCount++
	}

	log.Infof("Backfilled scopes for %d pre-existing API tokens (%d total non-revoked)", updatedCount, len(tokens))
	return nil
}

// needsBackfill reports whether a stored scopes value represents a token that
// predates scopes, rather than one a user deliberately scoped. Tokens written
// before the column existed read back as NULL; the JSON serializer can also
// produce "null" or "[]" for an empty slice. Anything that decodes to at least
// one scope is left untouched so a narrowly scoped token is never widened.
func needsBackfill(raw *string) bool {
	if raw == nil || *raw == "" {
		return true
	}
	var scopes []string
	if err := json.Unmarshal([]byte(*raw), &scopes); err != nil {
		// Unparseable values are left alone: they are not safely
		// distinguishable from deliberate state, and overwriting could
		// silently widen a token.
		return false
	}
	return len(scopes) == 0
}

func init() {
	Register(BackfillAPITokenScopes20261202{})
}
