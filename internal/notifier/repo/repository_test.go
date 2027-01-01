package user

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"donetick.com/core/internal/database/sqlitedb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	"donetick.com/core/internal/database"
	nModel "donetick.com/core/internal/notifier/model"
)

func newNotificationTestRepo(t *testing.T) (*NotificationRepository, *gorm.DB) {
	t.Helper()
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "notifications.db"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.Migration(db))
	return NewNotificationRepository(db), db
}

func TestReplaceChoreRemindersPreservesOnlyCurrentPendingAssignment(t *testing.T) {
	repo, db := newNotificationTestRepo(t)
	ctx := context.Background()
	userID := 2
	rows := []*nModel.Notification{
		{ChoreID: 1, UserID: userID, RawEvent: nModel.JSONB{"type": "on_assignment"}},
		{ChoreID: 1, UserID: 3, RawEvent: nModel.JSONB{"type": "on_assignment"}},
		{ChoreID: 1, UserID: userID, IsSent: true, RawEvent: nModel.JSONB{"type": "on_assignment"}},
		{ChoreID: 1, UserID: userID, RawEvent: nModel.JSONB{"type": "due"}},
		{ChoreID: 2, UserID: 3, RawEvent: nModel.JSONB{"type": "due"}},
	}
	require.NoError(t, repo.BatchInsertNotifications(rows))
	require.NoError(t, repo.ReplaceChoreReminders(ctx, 1, &userID, nil, nil))
	var remaining []nModel.Notification
	require.NoError(t, db.Order("id").Find(&remaining).Error)
	require.Len(t, remaining, 2)
	require.Equal(t, rows[0].ID, remaining[0].ID)
	require.Equal(t, rows[4].ID, remaining[1].ID)
	require.NoError(t, repo.ReplaceChoreReminders(ctx, 1, nil, nil, nil))
	remaining = nil
	require.NoError(t, db.Find(&remaining).Error)
	require.Len(t, remaining, 1)
	require.Equal(t, 2, remaining[0].ChoreID)
}

func TestReplaceChoreRemindersPreservesPendingApprovalUntilResolved(t *testing.T) {
	for _, pending := range []bool{true, false} {
		t.Run(map[bool]string{true: "pending", false: "resolved"}[pending], func(t *testing.T) {
			repo, db := newNotificationTestRepo(t)
			rows := []*nModel.Notification{
				{ChoreID: 1, UserID: 2, RawEvent: nModel.JSONB{"type": "on_pending_approval"}},
				{ChoreID: 1, UserID: 3, RawEvent: nModel.JSONB{"type": "on_pending_approval"}},
				{ChoreID: 1, UserID: 4, IsSent: true, RawEvent: nModel.JSONB{"type": "on_pending_approval"}},
				{ChoreID: 1, UserID: 2, RawEvent: nModel.JSONB{"type": "due"}},
				{ChoreID: 1, UserID: 5, RawEvent: nModel.JSONB{"type": "on_pending_approval"}}, // lost access
			}
			require.NoError(t, repo.BatchInsertNotifications(rows))
			var approvers []int
			if pending {
				approvers = []int{2, 3}
			}
			require.NoError(t, repo.ReplaceChoreReminders(context.Background(), 1, nil, approvers, nil))
			var remaining []nModel.Notification
			require.NoError(t, db.Order("id").Find(&remaining).Error)
			if pending {
				require.Len(t, remaining, 2)
				require.Equal(t, rows[0].ID, remaining[0].ID)
				require.Equal(t, rows[1].ID, remaining[1].ID)
			} else {
				require.Empty(t, remaining)
			}
		})
	}
}

// TestGetPendingNotificationSuppressesWebhookForDigests checks that a digest
// notification (negative, sentinel chore_id -- it isn't about one real chore)
// never gets a webhook_url, even when its circle has one configured, while an
// ordinary per-chore reminder in the same circle still does. Digests are a
// personal push summary, not a per-chore event a webhook consumer expects.
func TestGetPendingNotificationSuppressesWebhookForDigests(t *testing.T) {
	repo, db := newNotificationTestRepo(t)
	c := context.Background()

	webhookURL := "https://example.com/webhook"
	circle := &cModel.Circle{Name: "Test Circle", WebhookURL: &webhookURL}
	require.NoError(t, db.Create(circle).Error)

	userID := 1
	chore := &chModel.Chore{Name: "Real chore", CircleID: circle.ID, AssignedTo: &userID, IsActive: true}
	require.NoError(t, db.Create(chore).Error)

	now := time.Now().UTC()
	require.NoError(t, db.Create(&nModel.Notification{
		ChoreID: chore.ID, CircleID: circle.ID, UserID: userID,
		IsSent: false, ScheduledFor: now, CreatedAt: now, Text: "chore reminder",
	}).Error)
	require.NoError(t, db.Create(&nModel.Notification{
		ChoreID: -1, CircleID: circle.ID, UserID: userID,
		IsSent: false, ScheduledFor: now, CreatedAt: now, Text: "daily digest",
	}).Error)

	pending, err := repo.GetPendingNotification(c, time.Hour)
	require.NoError(t, err)

	byChoreID := map[int]*nModel.NotificationDetails{}
	for _, n := range pending {
		byChoreID[n.ChoreID] = n
	}

	choreReminder, ok := byChoreID[chore.ID]
	if !ok {
		t.Fatalf("expected the chore reminder to be in the pending set")
	}
	if choreReminder.WebhookURL == nil || *choreReminder.WebhookURL != webhookURL {
		t.Errorf("expected the chore reminder to carry the circle's webhook_url, got %v", choreReminder.WebhookURL)
	}

	digest, ok := byChoreID[-1]
	if !ok {
		t.Fatalf("expected the digest notification to be in the pending set")
	}
	if digest.WebhookURL != nil {
		t.Errorf("expected the digest notification's webhook_url to be suppressed, got %v", *digest.WebhookURL)
	}
}
