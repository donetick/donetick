package service

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	dRepo "donetick.com/core/internal/device/repo"
	nModel "donetick.com/core/internal/notifier/model"
	nRepo "donetick.com/core/internal/notifier/repo"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"donetick.com/core/logging"
)

type NotificationPlanner struct {
	nRepo      *nRepo.NotificationRepository
	cRepo      *cRepo.CircleRepository
	uRepo      *uRepo.UserRepository
	deviceRepo *dRepo.DeviceRepository
	// Bounded, per-task serialization for this planner (shared by all handlers).
	planningLocks [64]sync.Mutex
}

func NewNotificationPlanner(nr *nRepo.NotificationRepository, cr *cRepo.CircleRepository, ur *uRepo.UserRepository, dr *dRepo.DeviceRepository) *NotificationPlanner {
	return &NotificationPlanner{nRepo: nr,
		cRepo:      cr,
		uRepo:      ur,
		deviceRepo: dr,
	}
}

// GenerateChoreNotifications plans reminders and assignment events as one ordered
// operation. Never split these across jobs: an older job could otherwise delete
// the newer assignment or insert a notification for a superseded assignee.
// actorID is the user whose action triggered this planning; pass 0 when the
// change has no acting user (scheduled jobs, system changes).
func (n *NotificationPlanner) GenerateChoreNotifications(c context.Context, chore *chModel.Chore, previousAssignee *int, actorID int) bool {
	return n.planCurrentChore(c, chore, func() bool {
		// A reminder failure must not lose the assignment, so always attempt both.
		remindersOK := n.generateNotifications(c, chore)
		assignmentOK := n.generateAssignmentNotification(c, chore, previousAssignee, actorID)
		return remindersOK && assignmentOK
	})
}

func (n *NotificationPlanner) GenerateNotifications(c context.Context, chore *chModel.Chore) bool {
	return n.planCurrentChore(c, chore, func() bool { return n.generateNotifications(c, chore) })
}

func (n *NotificationPlanner) planCurrentChore(c context.Context, chore *chModel.Chore, plan func() bool) bool {
	lock := &n.planningLocks[uint(chore.ID)%uint(len(n.planningLocks))]
	lock.Lock()
	defer lock.Unlock()

	// Check after acquiring the lock, since another job may have planned a newer
	// revision while this one was waiting. If a mutation happens during planning,
	// its job must wait for this lock and will replace this plan afterwards.
	current, err := n.nRepo.IsCurrentChore(c, chore)
	if err != nil {
		logging.FromContext(c).Errorw("Failed to check chore notification revision", "error", err, "chore_id", chore.ID)
		return false
	}
	if !current {
		logging.FromContext(c).Debugw("Skipping stale chore notification plan", "chore_id", chore.ID)
		return true
	}
	return plan()
}

func (n *NotificationPlanner) generateNotifications(c context.Context, chore *chModel.Chore) bool {
	log := logging.FromContext(c)
	circleMembers, err := n.cRepo.GetCircleUsers(c, chore.CircleID)
	if err != nil {
		log.Error("Error getting circle members", err)
		return false
	}

	var assignedUser *cModel.UserCircleDetail
	for _, member := range circleMembers {
		if chore.AssignedTo != nil && *chore.AssignedTo == member.UserID {
			assignedUser = member
			break
		}
	}

	// Preserve a pending assignment across ordinary edits, but not after the task
	// is completed/deactivated or the recipient loses access or membership.
	var assignmentRecipient *int
	if chore.IsActive && assignedUser != nil && assignedUser.IsActive && CanReceiveChore(chore, assignedUser.UserID, circleMembers) {
		assignmentRecipient = chore.AssignedTo
	}
	var approvalRecipients []int
	if chore.Status == chModel.ChoreStatusPendingApproval {
		for _, member := range circleMembers {
			if member.IsActive && member.IsManagerOrAdmin() && CanReceiveChore(chore, member.UserID, circleMembers) {
				approvalRecipients = append(approvalRecipients, member.UserID)
			}
		}
	}
	notifications, err := n.buildReminders(c, chore, circleMembers, assignedUser)
	if err != nil {
		log.Errorw("Failed to resolve reminder devices", "error", err, "chore_id", chore.ID)
		return false
	}
	if err := n.nRepo.ReplaceChoreReminders(c, chore.ID, assignmentRecipient, approvalRecipients, notifications); err != nil {
		log.Errorw("Failed to replace chore reminders", "chore_id", chore.ID, "error", err)
		return false
	}
	return true
}

func (n *NotificationPlanner) buildReminders(c context.Context, chore *chModel.Chore, circleMembers []*cModel.UserCircleDetail, assignedUser *cModel.UserCircleDetail) ([]*nModel.Notification, error) {
	if !chore.IsActive || !chore.Notification || chore.FrequencyType == "trigger" || chore.NextDueDate == nil || chore.NotificationMetadataV2 == nil || len(chore.NotificationMetadataV2.Templates) == 0 {
		return nil, nil
	}

	var recipients []*cModel.UserCircleDetail
	if chore.AssignedTo == nil {
		recipients = anyoneChoreRecipients(chore, circleMembers)
	} else if assignedUser != nil && assignedUser.IsActive && CanReceiveChore(chore, assignedUser.UserID, circleMembers) {
		recipients = []*cModel.UserCircleDetail{assignedUser}
	}

	var directNotifications []*nModel.Notification
	for _, recipient := range recipients {
		rows := generateNotificationsFromTemplate(chore, recipient, assignedUser, nil)
		targets, err := n.reminderTargets(c, recipient, rows, chore)
		if err != nil {
			return nil, err
		}
		directNotifications = append(directNotifications, targets...)
	}
	// Gate individually-targeted reminders by each recipient's own notification
	// preference. The circle group chat message below is excluded from this: it's a
	// shared message other circle members in that chat may still want, so it
	// shouldn't be suppressed by the assigned user's personal profile.
	notifications := n.filterByPreference(c, chore, directNotifications)

	// A circle group chat reaches everybody in it, so chores of a restricted project
	// (only me / selected members) are never posted there.
	if chore.NotificationMetadataV2.CircleGroup && !inRestrictedProject(chore) && assignedUser != nil && CanReceiveChore(chore, assignedUser.UserID, circleMembers) {
		notifications = append(notifications, generateNotificationsFromTemplate(chore, assignedUser, assignedUser, chore.NotificationMetadataV2.CircleGroupID)...)
	}

	return notifications, nil
}

func hasLegacyTarget(member *cModel.UserCircleDetail) bool {
	return member.IsActive && member.NotificationType != nModel.NotificationPlatformNone && member.TargetID != ""
}

// Mobile registrations are independent of the legacy target. Only due and
// overdue rows fan out to devices. Advance reminders keep their original route.
func (n *NotificationPlanner) reminderTargets(c context.Context, recipient *cModel.UserCircleDetail, rows []*nModel.Notification, chore *chModel.Chore) ([]*nModel.Notification, error) {
	// Assigned chores have always queued a row even without a personal
	// channel (it can still deliver the circle webhook).
	hasOriginal := chore.AssignedTo != nil || hasLegacyTarget(recipient)
	thirdParty := hasLegacyTarget(recipient) && recipient.NotificationType != nModel.NotificationPlatformFCM
	var tokens []string
	var result []*nModel.Notification
	for _, row := range rows {
		due := row.RawEvent["type"] == EventTypeDue || row.RawEvent["type"] == EventTypeOverdue
		if due && tokens == nil {
			var err error
			tokens, err = n.reminderTokens(c, recipient.UserID)
			if err != nil {
				return nil, err
			}
		}
		if !due || len(tokens) == 0 {
			if hasOriginal {
				result = append(result, row)
			}
			continue
		}
		if thirdParty {
			result = append(result, row)
		}
		for i, token := range tokens {
			push := *row
			push.TypeID = nModel.NotificationPlatformFCM
			push.TargetID = token
			push.RawEvent = maps.Clone(row.RawEvent)
			// Keep the occurrence revision as text through JSONB, even above 2^53.
			push.RawEvent["sync_version"] = strconv.FormatInt(chore.SyncVersion, 10)
			push.RawEvent["registered_device"] = true
			// Additional devices must not multiply the circle webhook.
			push.RawEvent["push_only"] = !hasOriginal || thirdParty || i > 0
			result = append(result, &push)
		}
	}
	return result, nil
}

func (n *NotificationPlanner) reminderTokens(c context.Context, userID int) ([]string, error) {
	devices, err := n.deviceRepo.GetActiveDeviceTokens(c, userID)
	if err != nil {
		return nil, err
	}
	tokens := make([]string, 0, len(devices))
	seen := make(map[string]bool, len(devices))
	for _, device := range devices {
		if device.Token != "" && !seen[device.Token] {
			tokens = append(tokens, device.Token)
			seen[device.Token] = true
		}
	}
	return tokens, nil
}

// generateAssignmentNotification queues an event independently of due-date reminders.
// Production callers use GenerateChoreNotifications to serialize it with reminder cleanup.
// Only the current assignee is notified, and ordinary edits / unchanged rotations
// do not produce another event. A nil previous assignee represents task creation.
// Self-assignment is never announced: the actor already knows they took the task,
// whether on creation or on an edit, so actorID == assignee is skipped too.
func (n *NotificationPlanner) generateAssignmentNotification(c context.Context, chore *chModel.Chore, previousAssignee *int, actorID int) bool {
	log := logging.FromContext(c)
	if chore.AssignedTo == nil || *chore.AssignedTo <= 0 || !chore.IsActive ||
		(previousAssignee != nil && *previousAssignee == *chore.AssignedTo) {
		log.Debugw("Skipping assignment notification: no new active assignment", "chore_id", chore.ID)
		return true
	}
	if actorID > 0 && actorID == *chore.AssignedTo {
		log.Debugw("Skipping assignment notification: self-assignment", "chore_id", chore.ID, "user_id", actorID)
		return true
	}
	members, err := n.cRepo.GetCircleUsers(c, chore.CircleID)
	if err != nil {
		logging.FromContext(c).Error("Error loading assignment recipient", "error", err)
		return false
	}
	for _, recipient := range members {
		if recipient.UserID != *chore.AssignedTo || !recipient.IsActive || !CanReceiveChore(chore, recipient.UserID, members) {
			continue
		}
		pref, err := n.uRepo.GetNotificationPreference(c, recipient.UserID)
		if err != nil {
			log.Errorw("Error loading assignment preference", "error", err, "user_id", recipient.UserID)
			return false
		}
		if !pref.Enabled(uModel.NotificationEventOnAssignment) {
			log.Debugw("Skipping assignment notification: muted by preference", "chore_id", chore.ID, "user_id", recipient.UserID)
			return true
		}
		tokens, err := n.deviceRepo.GetActiveDeviceTokens(c, recipient.UserID)
		if err != nil {
			log.Errorw("Error loading assignment push devices", "error", err, "user_id", recipient.UserID)
			return false
		}
		now := time.Now().UTC()
		text := fmt.Sprintf("📋 Assigned to you: %s", chore.Name)
		base := nModel.Notification{
			ChoreID: chore.ID, CircleID: chore.CircleID, UserID: recipient.UserID,
			TypeID: recipient.NotificationType, TargetID: recipient.TargetID,
			ScheduledFor: now, CreatedAt: now, Text: text,
			RawEvent: map[string]interface{}{
				"id": chore.ID, "type": EventTypeOnAssignment, "name": chore.Name,
				"due_date": chore.NextDueDate, "assignee": recipient.DisplayName,
				"assignee_username": recipient.Username,
				"payload": map[string]interface{}{
					"title": "Task assigned to you", "body": chore.Name,
					"data": map[string]string{"choreId": fmt.Sprint(chore.ID), "type": string(EventTypeOnAssignment)},
				},
			},
		}
		// Mobile registrations are independent of the legacy notification target.
		// Queue one row per active device, as digests do, for FCM/Bridge delivery.
		notifications := make([]*nModel.Notification, 0, len(tokens)+1)
		seen := make(map[string]bool, len(tokens))
		for _, token := range tokens {
			if token.Token == "" || seen[token.Token] {
				continue
			}
			seen[token.Token] = true
			push := base
			push.TypeID = nModel.NotificationPlatformFCM
			push.TargetID = token.Token
			notifications = append(notifications, &push)
		}
		// Preserve third-party channels. A legacy FCM target is only a fallback
		// when there are no registered devices, never a second push to an old token.
		if recipient.NotificationType != nModel.NotificationPlatformNone && recipient.TargetID != "" &&
			(recipient.NotificationType != nModel.NotificationPlatformFCM || len(notifications) == 0) {
			legacy := base
			notifications = append(notifications, &legacy)
		}
		if len(notifications) == 0 {
			log.Infow("Skipping assignment notification: no delivery target or active push devices", "chore_id", chore.ID, "user_id", recipient.UserID)
			return true
		}
		if err := n.nRepo.BatchInsertNotifications(notifications); err != nil {
			logging.FromContext(c).Error("Error queuing assignment notification", "error", err)
			return false
		}
		log.Infow("Queued assignment notifications", "chore_id", chore.ID, "user_id", recipient.UserID, "count", len(notifications))
		return true
	}
	log.Debugw("Skipping assignment notification: assignee is not an active member or cannot view task", "chore_id", chore.ID, "user_id", *chore.AssignedTo)
	return true
}

// CanReceiveChore reports whether userID may be told about chore -- the single
// visibility rule for anything that puts a chore's name in front of somebody.
// Stricter than Chore.CanView: a chore whose project was not loaded fails
// closed, since project privacy cannot be evaluated without it.
func CanReceiveChore(chore *chModel.Chore, userID int, circleMembers []*cModel.UserCircleDetail) bool {
	if chore.ProjectID != nil && chore.Project == nil {
		return false
	}
	if chore.Project != nil && chore.Project.IsPrivate {
		// Owner, plus members of a shared project once its members are loaded.
		return chore.Project.CanView(userID)
	}
	return chore.CanView(userID, circleMembers)
}

// inRestrictedProject reports whether the chore lives in a project hidden from the
// circle. An unloaded project counts as restricted, failing closed.
func inRestrictedProject(chore *chModel.Chore) bool {
	if chore.ProjectID != nil && chore.Project == nil {
		return true
	}
	return chore.Project != nil && chore.Project.IsPrivate
}

// anyoneChoreRecipients returns the circle members to remind about a chore assigned to
// "Anyone": those that can actually receive a notification and are allowed to see the
// chore. Without the visibility check a private chore with no assignee would leak its
// name to the whole circle, which project-level privacy makes easy to hit (every chore
// in a private project is private).
func anyoneChoreRecipients(chore *chModel.Chore, circleMembers []*cModel.UserCircleDetail) []*cModel.UserCircleDetail {
	recipients := make([]*cModel.UserCircleDetail, 0, len(circleMembers))
	for _, member := range circleMembers {
		if !member.IsActive || !CanReceiveChore(chore, member.UserID, circleMembers) {
			continue
		}
		recipients = append(recipients, member)
	}
	return recipients
}

func getEventTypeFromTemplate(template *chModel.NotificationTemplate) EventType {
	switch {
	case template == nil:
		return EventTypeUnknown
	case template.Value < 0:
		return EventTypePreDue
	case template.Value == 0:
		return EventTypeDue
	default:
		return EventTypeOverdue
	}
}

// calculateDuration calculates duration based on unit and value
func calculateDuration(value int, unit chModel.NotificationTemplateUnit) (time.Duration, error) {
	switch unit {
	case chModel.NotificationTemplateUnitMinute:
		return time.Duration(value) * time.Minute, nil
	case chModel.NotificationTemplateUnitHour:
		return time.Duration(value) * time.Hour, nil
	case chModel.NotificationTemplateUnitDay:
		return time.Duration(value) * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported time unit: %s", unit)
	}
}

// calculateScheduledTime calculates the scheduled time based on template configuration
func calculateScheduledTime(baseTime time.Time, template *chModel.NotificationTemplate) (time.Time, error) {
	if template == nil {
		return baseTime, fmt.Errorf("template is nil")
	}

	duration, err := calculateDuration(template.Value, template.Unit)
	if err != nil {
		return baseTime, err
	}

	return baseTime.Add(duration), nil
}

// generateNotificationsFromTemplate builds the scheduled notifications for one recipient.
// assignedUser is who the chore is assigned to and is only used for the message wording; it
// is nil for a chore assigned to "Anyone", where recipient is each circle member in turn.
func generateNotificationsFromTemplate(chore *chModel.Chore, recipient *cModel.UserCircleDetail, assignedUser *cModel.UserCircleDetail, overrideTarget *int64) []*nModel.Notification {
	if len(chore.NotificationMetadataV2.Templates) == 0 {
		return nil // No templates to process
	}
	targetID := recipient.TargetID
	if overrideTarget != nil {
		targetID = fmt.Sprint(*overrideTarget)
	}

	timing := "due today"
	if chore.PlannedFor != nil {
		timing = "planned"
	}
	text := fmt.Sprintf("📅 Reminder: *%s* is %s and can be completed by anyone.", chore.Name, timing)
	var assigneeName, assigneeUsername string
	if assignedUser != nil {
		assigneeName = assignedUser.DisplayName
		assigneeUsername = assignedUser.Username
		text = fmt.Sprintf("📅 Reminder: *%s* is %s and assigned to %s.", chore.Name, timing, assigneeName)
	}

	notifications := make([]*nModel.Notification, 0)

	base := *chore.AttentionTime()
	for _, template := range chore.NotificationMetadataV2.Templates {
		scheduledTime, err := calculateScheduledTime(base, template)
		if err != nil {
			scheduledTime = base
		}
		// don't schedule if the time already pass :
		if scheduledTime.Before(time.Now().UTC()) {
			logging.FromContext(context.Background()).Debug("Skipping notification for template, scheduled time has passed", "scheduled_time", scheduledTime)
			continue
		}
		eventType := getEventTypeFromTemplate(template)
		notifications = append(notifications, &nModel.Notification{
			ChoreID:      chore.ID,
			IsSent:       false,
			ScheduledFor: scheduledTime,
			CreatedAt:    time.Now().UTC(),
			TypeID:       recipient.NotificationType,
			UserID:       recipient.UserID,
			CircleID:     recipient.CircleID,
			TargetID:     targetID,
			Text:         text,
			RawEvent: map[string]interface{}{
				"id":                chore.ID,
				"type":              eventType,
				"name":              chore.Name,
				"due_date":          chore.NextDueDate,
				"planned_for":       chore.PlannedFor,
				"assignee":          assigneeName,
				"assignee_username": assigneeUsername,
			},
		})

	}

	return notifications
}

// filterByPreference drops notifications the recipient's notification profile has
// turned off. Fails open (returns notifications unfiltered) if preferences can't be
// loaded, since silently dropping reminders is worse than a profile being briefly
// ignored.
func (n *NotificationPlanner) filterByPreference(c context.Context, chore *chModel.Chore, notifications []*nModel.Notification) []*nModel.Notification {
	if len(notifications) == 0 {
		return notifications
	}

	seen := make(map[int]bool, len(notifications))
	userIDs := make([]int, 0, len(notifications))
	for _, notif := range notifications {
		if !seen[notif.UserID] {
			seen[notif.UserID] = true
			userIDs = append(userIDs, notif.UserID)
		}
	}

	prefs, err := n.uRepo.GetNotificationPreferences(c, userIDs)
	if err != nil {
		logging.FromContext(c).Error("Error loading notification preferences, skipping preference gating", "err", err)
		return notifications
	}

	filtered := make([]*nModel.Notification, 0, len(notifications))
	for _, notif := range notifications {
		eventType, _ := notif.RawEvent["type"].(EventType)
		if AllowedByPreference(prefs[notif.UserID], string(eventType)) {
			filtered = append(filtered, notif)
		}
	}
	return filtered
}

// AllowedByPreference resolves whether a single notification should survive the
// recipient's notification profile.
//
// eventType is the raw string from Notification.RawEvent["type"] rather than a
// typed value: the scheduler re-checks this at send time, where the event has
// been through a JSON round-trip and typed constants no longer survive. An
// unrecognized type is allowed through, so a notification kind that predates
// preferences is never silently dropped.
func AllowedByPreference(pref *uModel.UserNotificationPreference, eventType string) bool {
	switch eventType {
	case string(EventTypeOnAssignment):
		return pref.Enabled(uModel.NotificationEventOnAssignment)
	case string(EventTypeOnPendingApproval):
		return pref.Enabled(uModel.NotificationEventOnPendingApproval)
	case string(EventTypeOnRedemptionRequest):
		return pref.Enabled(uModel.NotificationEventOnRedemptionRequest)
	case string(EventTypePreDue):
		return pref.Enabled(uModel.NotificationEventPreDue)
	case string(EventTypeDue):
		return pref.Enabled(uModel.NotificationEventDue)
	case string(EventTypeOverdue):
		return pref.Enabled(uModel.NotificationEventOverdueFollowup)
	case string(uModel.NotificationEventDailyDigest):
		return pref.Enabled(uModel.NotificationEventDailyDigest)
	case string(uModel.NotificationEventWeeklyDigest):
		return pref.Enabled(uModel.NotificationEventWeeklyDigest)
	default:
		return true
	}
}

type EventType string

const (
	EventTypeOnAssignment        EventType = "on_assignment"
	EventTypeOnPendingApproval   EventType = "on_pending_approval"
	EventTypeOnRedemptionRequest EventType = "on_redemption_request"
	EventTypeUnknown             EventType = "unknown"
	EventTypeDue                 EventType = "due"
	EventTypePreDue              EventType = "pre_due"
	EventTypeOverdue             EventType = "overdue"
)
