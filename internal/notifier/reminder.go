package notifier

import (
	"regexp"
	"strconv"
	"time"

	nModel "donetick.com/core/internal/notifier/model"
	nps "donetick.com/core/internal/notifier/service"

	"golang.org/x/mod/semver"
)

// getAppVersion returns "version (build)" for native installs. A bare version
// may be the web bundle fallback, which says nothing about the native service.
var nativeVersion = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+) \(([1-9][0-9]*)\)$`)

func supportsReminderActions(platform, version string) bool {
	if platform != "android" && platform != "ios" {
		return false
	}
	parts := nativeVersion.FindStringSubmatch(version)
	if parts == nil {
		return false
	}
	build, err := strconv.ParseInt(parts[2], 10, 32)
	// Provisional first native release. See docs/notification-actions.md.
	return err == nil && build >= 111 && semver.Compare("v"+parts[1], "v1.2.90") >= 0
}

// prepareReminder returns false for a queued device that is no longer
// registered to this user. Unregistered legacy targets keep their old path.
func prepareReminder(row *nModel.NotificationDetails) bool {
	if row.TypeID != nModel.NotificationPlatformFCM || row.RawEvent["registered_device"] != true {
		return true
	}
	if row.DeviceRegistrationID == nil {
		return false
	}
	row.Reminder = reminderPush(row)
	if row.RawEvent["push_only"] == true {
		row.WebhookURL = nil
	}
	// Keep internal delivery metadata out of the circle webhook.
	delete(row.RawEvent, "registered_device")
	delete(row.RawEvent, "push_only")
	delete(row.RawEvent, "sync_version")
	return true
}

// Use the queued occurrence, never a newer revision of a recurring chore.
func reminderPush(row *nModel.NotificationDetails) *nModel.ReminderPush {
	if !supportsReminderActions(row.DevicePlatform, row.DeviceAppVersion) || row.ChoreID <= 0 || row.UserID <= 0 {
		return nil
	}
	var kind, body string
	switch row.RawEvent["type"] {
	case string(nps.EventTypeDue):
		kind, body = "chore_due", "Due now"
	case string(nps.EventTypeOverdue):
		kind, body = "overdue_followup", "Overdue"
	default:
		return nil
	}
	title, _ := row.RawEvent["name"].(string)
	due, _ := row.RawEvent["due_date"].(string)
	revision, _ := row.RawEvent["sync_version"].(string)
	version, err := strconv.ParseInt(revision, 10, 64)
	if title == "" || err != nil || version <= 0 {
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, due); err != nil {
		return nil
	}
	return &nModel.ReminderPush{Platform: row.DevicePlatform, Data: map[string]string{
		"type": kind, "choreId": strconv.Itoa(row.ChoreID), "userId": strconv.Itoa(row.UserID),
		"nextDueDate": due, "syncVersion": revision, "title": title, "body": body,
	}}
}
