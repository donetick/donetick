package database

import (
	"embed"
	"fmt"
	"os"

	migrate "github.com/rubenv/sql-migrate"
	"gorm.io/gorm"

	"donetick.com/core/config"
	sModel "donetick.com/core/external/payment/model"
	awModel "donetick.com/core/internal/away/model"
	bridgeModel "donetick.com/core/internal/bridge"
	calModel "donetick.com/core/internal/calendar/model"
	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	filterModel "donetick.com/core/internal/filter/model"
	lModel "donetick.com/core/internal/label/model"
	nModel "donetick.com/core/internal/notifier/model"
	pModel "donetick.com/core/internal/points"
	projModel "donetick.com/core/internal/project/model"
	rwModel "donetick.com/core/internal/reward/model"
	storageModel "donetick.com/core/internal/storage/model"
	stModel "donetick.com/core/internal/subtask/model"
	syncModel "donetick.com/core/internal/sync/model"
	tModel "donetick.com/core/internal/thing/model"
	uModel "donetick.com/core/internal/user/model" // Pure go SQLite driver, checkout https://github.com/glebarez/sqlite for details
	"donetick.com/core/migrations"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// migrateItemSharing preserves visibility once when introducing opt-in sharing.
// Old schemas without privacy shared every item; intermediate schemas used the
// inverse is_private flag. New tables use the model's false default.
func migrateItemSharing(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for _, model := range []interface{}{&lModel.Label{}, &filterModel.Filter{}} {
			if !tx.Migrator().HasTable(model) || tx.Migrator().HasColumn(model, "is_shared") {
				continue
			}
			hadPrivacy := tx.Migrator().HasColumn(model, "is_private")
			if err := tx.Migrator().AddColumn(model, "IsShared"); err != nil {
				return err
			}
			value := interface{}(true)
			if hadPrivacy {
				value = gorm.Expr("NOT COALESCE(is_private, false)")
			}
			if err := tx.Model(model).Where("1 = 1").UpdateColumn("is_shared", value).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func Migration(db *gorm.DB) error {
	if err := migrateItemSharing(db); err != nil {
		return err
	}
	if err := db.AutoMigrate(uModel.User{}, chModel.Chore{},
		chModel.AssignmentRotationProgress{},
		chModel.ChoreHistory{},
		cModel.Circle{},
		cModel.UserCircle{},
		chModel.ChoreAssignees{},
		nModel.Notification{},
		uModel.UserPasswordReset{},
		sModel.StripeCustomer{},
		sModel.StripeSubscription{},
		sModel.StripeSession{},
		sModel.StripeInvoice{},
		sModel.RevenueCatEvent{},
		sModel.RevenueCatSubscription{},
		sModel.Subscription{},
		uModel.MFASession{},
		uModel.UserSession{},
		tModel.Thing{},
		tModel.ThingChore{},
		tModel.ThingHistory{},
		uModel.APIToken{},
		uModel.UserNotificationTarget{},
		lModel.Label{},
		chModel.ChoreLabels{},
		projModel.Project{},
		projModel.ProjectMember{},
		projModel.ProjectSection{},
		projModel.ProjectViewPreference{},
		filterModel.Filter{},
		migrations.Migration{},
		pModel.PointsHistory{},
		stModel.SubTask{},
		storageModel.StorageFile{},
		storageModel.StorageUsage{},
		chModel.TimeSession{},
		uModel.UserDeviceToken{},
		syncModel.SyncCursor{},
		syncModel.Tombstone{},
		rwModel.Reward{},
		rwModel.RewardRedemption{},
		bridgeModel.Settings{},
		calModel.CalendarToken{},
		uModel.UserNotificationPreference{},
		awModel.Period{},
		awModel.Choice{},
		awModel.Cover{},
		awModel.Grant{},
	); err != nil {
		return err
	}

	return nil
}

func MigrationScripts(gormDB *gorm.DB, cfg *config.Config) error {
	migrations := &migrate.EmbedFileSystemMigrationSource{
		FileSystem: embeddedMigrations,
		Root:       "migrations",
	}

	var dialect string
	switch cfg.Database.Type {
	case "postgres":
		dialect = "postgres"
	case "sqlite":
		dialect = "sqlite3"
	default:
		return fmt.Errorf("unsupported database type: %s", cfg.Database.Type)
	}

	db, err := gormDB.DB()
	if err != nil {
		return err
	}
	var n int
	if cfg.Database.Type == "sqlite" {

		path := os.Getenv("DT_SQLITE_PATH")
		if path == "" {
			path = "donetick.db"
		}
		n, err = migrate.Exec(db, "sqlite3", migrations, migrate.Up)
	} else if cfg.Database.Type == "postgres" {
		n, err = migrate.Exec(db, "postgres", migrations, migrate.Up)
	}

	n, err = migrate.Exec(db, dialect, migrations, migrate.Up)
	if err != nil {
		return err
	}
	fmt.Printf("Applied %d migrations!\n", n)
	return nil
}
