package notifier

import (
	"context"
	"testing"

	nModel "donetick.com/core/internal/notifier/model"
	"donetick.com/core/logging"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSendNotificationWithoutPushProviderLogsAtDebug(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	ctx := logging.WithLogger(context.Background(), zap.New(core).Sugar())

	err := (&Notifier{}).SendNotification(ctx, &nModel.NotificationDetails{
		Notification: nModel.Notification{TypeID: nModel.NotificationPlatformFCM},
	})

	if err != nil {
		t.Fatalf("SendNotification() error = %v", err)
	}
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("got %d log entries, want 1", len(entries))
	}
	if entries[0].Level != zapcore.DebugLevel {
		t.Errorf("log level = %v, want %v", entries[0].Level, zapcore.DebugLevel)
	}
}
