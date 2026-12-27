package bridge

import (
	"bytes"
	"context"
	"log"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newTestRepo(t *testing.T) (*SettingsRepository, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.New(log.New(logs, "", 0), logger.Config{LogLevel: logger.Error}),
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get database handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	return NewSettingsRepository(db), logs
}

func TestNewService_BeforeMigrationUsesFallback(t *testing.T) {
	repo, logs := newTestRepo(t)

	s := NewService(CoreConfig{Enabled: true, BaseURL: "https://bridge.example.com", InstanceID: "inst-1", InstanceToken: "token"}, repo)

	if !s.Client().Enabled() {
		t.Error("expected the fallback config to be used")
	}
	if logs.Len() > 0 {
		t.Errorf("expected no database error, got %q", logs.String())
	}
}

func TestNewService_UsesSavedSettings(t *testing.T) {
	repo, _ := newTestRepo(t)
	if err := repo.db.AutoMigrate(&Settings{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	saved := &Settings{Enabled: true, BaseURL: "https://bridge.example.com", InstanceID: "inst-1", InstanceToken: "token"}
	if err := repo.Upsert(context.Background(), saved); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	if s := NewService(CoreConfig{}, repo); !s.Client().Enabled() {
		t.Error("expected the saved settings to be used")
	}
}
