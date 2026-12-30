package model

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	cModel "donetick.com/core/internal/circle/model"
	lModel "donetick.com/core/internal/label/model"
	pModel "donetick.com/core/internal/project/model"
	storageModel "donetick.com/core/internal/storage/model"
	stModel "donetick.com/core/internal/subtask/model"
	tModel "donetick.com/core/internal/thing/model"
)

const MAX_TEMPLATES = 5

type FrequencyType string

const (
	FrequencyTypeOnce          FrequencyType = "once"
	FrequencyTypeDaily         FrequencyType = "daily"
	FrequencyTypeWeekly        FrequencyType = "weekly"
	FrequencyTypeMonthly       FrequencyType = "monthly"
	FrequencyTypeYearly        FrequencyType = "yearly"
	FrequencyTypeAdaptive      FrequencyType = "adaptive"
	FrequencyTypeInterval      FrequencyType = "interval"
	FrequencyTypeDayOfTheWeek  FrequencyType = "days_of_the_week"
	FrequencyTypeDayOfTheMonth FrequencyType = "day_of_the_month"
	FrequencyTypeTrigger       FrequencyType = "trigger"
	FrequencyTypeNoRepeat      FrequencyType = "no_repeat"
	FrequencyTypeAlways        FrequencyType = "always"
)

// Priority levels for Chore.Priority (0-4, see handler.go PriorityReq binding).
// Matches the frontend's P1-P4 convention: lower numbers are MORE urgent
// (P1/PriorityUrgent is the most urgent, P4/PriorityLow is the least).
const (
	PriorityNone   = 0
	PriorityUrgent = 1
	PriorityHigh   = 2
	PriorityMedium = 3
	PriorityLow    = 4
)

type AssignmentStrategy string

type AssignmentRotationMode string

const (
	AssignmentRotationModeDefault              AssignmentRotationMode = "default"
	AssignmentRotationModeScheduledOccurrences AssignmentRotationMode = "scheduled_occurrences"
	AssignmentRotationModeCompletions          AssignmentRotationMode = "completions"
	AssignmentRotationModeWeek                 AssignmentRotationMode = "week"
	AssignmentRotationModeMonth                AssignmentRotationMode = "month"
)

type AssignmentRotation struct {
	Mode       AssignmentRotationMode `json:"mode"`
	Count      *int                   `json:"count,omitempty"`
	Weekday    *string                `json:"weekday,omitempty"`
	DayOfMonth *int                   `json:"dayOfMonth,omitempty"`
	Order      []int                  `json:"order,omitempty"`
}

// AssignmentRotationProgress is deliberately stored separately from the public
// policy. It must never be serialized as assignmentRotation.
type AssignmentRotationProgress struct {
	ChoreID      int       `json:"-" gorm:"primaryKey;column:chore_id"`
	Counter      int       `json:"-" gorm:"column:counter;not null;default:0"`
	LastBoundary string    `json:"-" gorm:"column:last_boundary"`
	UpdatedAt    time.Time `json:"-" gorm:"column:updated_at"`
}

const (
	AssignmentStrategyRandom                   AssignmentStrategy = "random"
	AssignmentStrategyLeastAssigned            AssignmentStrategy = "least_assigned"
	AssignmentStrategyLeastCompleted           AssignmentStrategy = "least_completed"
	AssignmentStrategyKeepLastAssigned         AssignmentStrategy = "keep_last_assigned"
	AssignmentStrategyRandomExceptLastAssigned AssignmentStrategy = "random_except_last_assigned"
	AssignmentStrategyRoundRobin               AssignmentStrategy = "round_robin"
	AssignmentStrategyNoAssignee               AssignmentStrategy = "no_assignee"
)

type Chore struct {
	CompletionActions      []CompletionAction         `json:"completionActions" gorm:"serializer:json;type:json"`
	ID                     int                        `json:"id" gorm:"primary_key"`
	Name                   string                     `json:"name" gorm:"column:name"`                                                                // Chore description
	FrequencyType          FrequencyType              `json:"frequencyType" gorm:"column:frequency_type"`                                             // "daily", "weekly", "monthly", "yearly", "adaptive",or "custom"
	Frequency              int                        `json:"frequency" gorm:"column:frequency"`                                                      // Number of days, weeks, months, or years between chores
	FrequencyMetadataV2    *FrequencyMetadata         `json:"frequencyMetadata" gorm:"column:frequency_meta_v2;type:json"`                            // Additional frequency information for v2 (if used)
	NextDueDate            *time.Time                 `json:"nextDueDate" gorm:"column:next_due_date;index"`                                          // When the chore is due
	PlannedFor             *time.Time                 `json:"plannedFor" gorm:"column:planned_for"`                                                   // Optional reminder time for this occurrence
	IsRolling              bool                       `json:"isRolling" gorm:"column:is_rolling"`                                                     // Whether the chore is rolling
	AssignedTo             *int                       `json:"assignedTo" gorm:"column:assigned_to"`                                                   // Who the chore is assigned to
	Assignees              []ChoreAssignees           `json:"assignees" gorm:"foreignkey:ChoreID;references:ID"`                                      // Assignees of the chore
	AssignStrategy         AssignmentStrategy         `json:"assignStrategy" gorm:"column:assign_strategy"`                                           // How the chore is assigned
	AssignmentRotation     *AssignmentRotation        `json:"assignmentRotation" gorm:"column:assignment_rotation;serializer:json;type:json"`         // Public handoff policy; runtime progress is stored separately
	IsActive               bool                       `json:"isActive" gorm:"column:is_active"`                                                       // Whether the chore is active
	Notification           bool                       `json:"notification" gorm:"column:notification"`                                                // Whether the chore has notification
	NotificationMetadataV2 *NotificationMetadata      `json:"notificationMetadata" gorm:"column:notification_meta_v2;type:json"`                      // Additional notification information
	LabelsV2               *[]lModel.Label            `json:"labelsV2" gorm:"many2many:chore_labels"`                                                 // Labels for the chore
	CircleID               int                        `json:"circleId" gorm:"column:circle_id;index;index:idx_chores_circle_sync_version,priority:1"` // The circle this chore is in
	CreatedAt              time.Time                  `json:"createdAt" gorm:"column:created_at"`                                                     // When the chore was created
	UpdatedAt              time.Time                  `json:"updatedAt" gorm:"column:updated_at"`                                                     // When the chore was last updated
	CreatedBy              int                        `json:"createdBy" gorm:"column:created_by"`                                                     // Who created the chore
	UpdatedBy              int                        `json:"updatedBy" gorm:"column:updated_by"`                                                     // Who last updated the chore
	ThingChore             *tModel.ThingChore         `json:"thingChore" gorm:"foreignkey:chore_id;references:id;<-:false"`                           // ThingChore relationship
	Status                 Status                     `json:"status" gorm:"column:status"`                                                            //
	Priority               int                        `json:"priority" gorm:"column:priority"`                                                        //
	CompletionWindow       *int                       `json:"completionWindow,omitempty" gorm:"column:completion_window"`                             // Number seconds before the chore is due that it can be completed
	Points                 *int                       `json:"points,omitempty" gorm:"column:points"`                                                  // Points for completing the chore
	Description            *string                    `json:"description,omitempty" gorm:"type:text;column:description"`                              // Description of the chore
	SubTasks               *[]stModel.SubTask         `json:"subTasks,omitempty" gorm:"foreignkey:ChoreID;references:ID"`                             // Subtasks for the chore
	RequireApproval        bool                       `json:"requireApproval" gorm:"column:require_approval"`                                         // Whether chore completion requires admin approval
	IsPrivate              bool                       `json:"isPrivate" gorm:"column:is_private;default:false"`                                       // Whether the chore is private
	ProjectID              *int                       `json:"projectId,omitempty" gorm:"column:project_id;index"`                                     // The project this chore belongs to
	Project                *pModel.Project            `json:"project,omitempty" gorm:"foreignkey:ProjectID;references:ID"`                            // Project relationship
	SectionID              *int                       `json:"sectionId,omitempty" gorm:"column:section_id;index"`                                     // The project section (board column) this chore is placed in; nil falls back to the project's first section
	BoardPosition          int                        `json:"boardPosition" gorm:"column:board_position;not null;default:0"`                          // Ordering of the chore within its section, shared by every viewer of the project
	SyncVersion            int64                      `json:"syncVersion" gorm:"column:sync_version;not null;default:0;index;index:idx_chores_circle_sync_version,priority:2"`
	Attachments            []storageModel.StorageFile `json:"attachments,omitempty" gorm:"-"`
	CompletedCount         *int                       `json:"completedCount,omitempty" gorm:"-"` // Lifetime completions; only set when a single chore is requested
	RotationAdvanceSlots   int                        `json:"-" gorm:"-"`                        // recurrence slots crossed while assigning the next occurrence
	KeepsOccurrence        bool                       `json:"-" gorm:"-"`                        // the completion being recorded leaves the current occurrence, with its plan, in place

	OnHold      bool       `json:"onHold" gorm:"column:on_hold;not null;default:false;index:idx_chores_on_hold,where:on_hold"` // Waiting because everybody who could do it is away
	OnHoldUntil *time.Time `json:"onHoldUntil" gorm:"column:on_hold_until"`                                                    // When the first of them is back; nil while on hold means open-ended
}

type Status int8

const (
	ChoreStatusNoStatus        Status = 0
	ChoreStatusInProgress      Status = 1
	ChoreStatusPaused          Status = 2
	ChoreStatusPendingApproval Status = 3
)

type ChoreAssignees struct {
	ID      int `json:"-" gorm:"primary_key"`
	ChoreID int `json:"-" gorm:"column:chore_id;uniqueIndex:idx_chore_user"`     // The chore this assignee is for
	UserID  int `json:"userId" gorm:"column:user_id;uniqueIndex:idx_chore_user"` // The user this assignee is for
}
type ChoreHistory struct {
	ID               int                         `json:"id" gorm:"primary_key"`                                                              // Unique identifier
	ChoreID          int                         `json:"choreId" gorm:"column:chore_id;index:idx_chore_recent,priority:1"`                   // The chore this history is for
	PerformedAt      *time.Time                  `json:"performedAt" gorm:"column:performed_at;index:idx_chore_recent,priority:3,sort:desc"` // When the chore was performed (completed or skipped)
	CompletedBy      int                         `json:"completedBy" gorm:"column:completed_by"`                                             // Who completed the chore
	AssignedTo       *int                        `json:"assignedTo" gorm:"column:assigned_to"`                                               // Who the chore was assigned to
	Note             *string                     `json:"notes" gorm:"column:notes"`                                                          // Notes about the chore
	DueDate          *time.Time                  `json:"dueDate" gorm:"column:due_date"`                                                     // When the chore was due
	UpdatedAt        *time.Time                  `json:"updatedAt" gorm:"column:updated_at"`                                                 // When the record was last updated
	CreatedAt        time.Time                   `json:"createdAt" gorm:"column:created_at;autoCreateTime;<-:create"`                        // When the record was created (immutable after insert)
	Status           ChoreHistoryStatus          `json:"status" gorm:"column:status;index:idx_chore_recent,priority:2"`                      // Status of the chore (1=completed, 2=skipped)
	Points           *int                        `json:"points,omitempty" gorm:"column:points"`                                              // Points for completing the chore
	Duration         *int                        `json:"duration,omitempty" gorm:"<-:false;-:migration"`                                     // Duration in seconds calculated from query (read-only, no DB column)
	SyncVersion      int64                       `json:"syncVersion" gorm:"column:sync_version;not null;default:0;index:idx_chore_history_sync_version"`
	RotationProgress *AssignmentRotationProgress `json:"-" gorm:"column:rotation_progress;serializer:json;type:json"`
}

type ChoreHistoryStatus int8

const (
	ChoreHistoryStatusStarted         ChoreHistoryStatus = 0
	ChoreHistoryStatusCompleted       ChoreHistoryStatus = 1
	ChoreHistoryStatusSkipped         ChoreHistoryStatus = 2
	ChoreHistoryStatusPendingApproval ChoreHistoryStatus = 3
	ChoreHistoryStatusRejected        ChoreHistoryStatus = 4
	ChoreHistoryStatusMissed          ChoreHistoryStatus = 5
	ChoreHistoryStatusRescheduled     ChoreHistoryStatus = 6
)

type FrequencyMetadata struct {
	Days        []*string    `json:"days,omitempty"`
	Months      []*string    `json:"months,omitempty"`
	Unit        *string      `json:"unit" binding:"omitempty,oneof=hours days weeks months years"`
	Time        string       `json:"time" binding:"omitempty,datetime=2006-01-02T15:04:05Z07:00"`
	Timezone    string       `json:"timezone" binding:"omitempty,timezone"`
	WeekPattern *Weekpattern `json:"weekPattern" binding:"omitempty,oneof=every_week week_of_month week_of_quarter"`
	WeekNumbers []int        `json:"weekNumbers,omitempty"` // DEPRECATED: use Occurrences instead
	Occurrences []*int       `json:"occurrences,omitempty"` // e.g. ["1","3","last"] for 1st, 3rd, and last occurrence of the day
	// ScheduleBounds optionally narrows when the recurrence is live and when it
	// stops. See bounds.go.
	ScheduleBounds *ScheduleBounds `json:"scheduleBounds,omitempty"`
}

type Weekpattern string

const (
	WeekpatternEveryWeek     Weekpattern = "every_week"
	WeekPatternWeekOfMonth   Weekpattern = "week_of_month"   // e.g. ["1","3","last"] for 1st, 3rd, and last occurrence of the day in the month
	WeekPatternWeekOfQuarter Weekpattern = "week_of_quarter" // e.g. ["1","2","3"] for 1st, 2nd, and 3rd occurrence of the day in the quarter
)

type NotificationMetadata struct {
	AdaptiveReminder bool                    `json:"adaptiveReminder,omitempty"` // Opt in to one learned pre-due reminder
	DueDate          bool                    `json:"dueDate,omitempty"`
	Completion       bool                    `json:"completion,omitempty"`
	Nagging          bool                    `json:"nagging,omitempty"`
	PreDue           bool                    `json:"predue,omitempty"`
	CircleGroup      bool                    `json:"circleGroup,omitempty"`
	CircleGroupID    *int64                  `json:"circleGroupID" binding:"required_with=CircleGroup,omitempty,gt=0"`
	Templates        []*NotificationTemplate `json:"templates,omitempty" validate:"max=5"` // Template for notification
}

type NotificationTemplate struct {
	Value int                      `json:"value"`
	Unit  NotificationTemplateUnit `json:"unit"`
}

type NotificationTemplateUnit string

const (
	NotificationTemplateUnitMinute NotificationTemplateUnit = "m"
	NotificationTemplateUnitHour   NotificationTemplateUnit = "h"
	NotificationTemplateUnitDay    NotificationTemplateUnit = "d"
)

type Tag struct {
	ID   int    `json:"-" gorm:"primary_key"`
	Name string `json:"name" gorm:"column:name;unique"`
}

type ChoreDetail struct {
	FrequencyMetadataV2 *FrequencyMetadata         `json:"-" gorm:"column:frequency_meta_v2;type:json"`
	UpdatedAt           time.Time                  `json:"updatedAt" gorm:"column:updated_at"`
	ID                  int                        `json:"id" gorm:"column:id"`
	Name                string                     `json:"name" gorm:"column:name"`
	Description         *string                    `json:"description" gorm:"column:description"`
	FrequencyType       string                     `json:"frequencyType" gorm:"column:frequency_type"`
	NextDueDate         *time.Time                 `json:"nextDueDate" gorm:"column:next_due_date"`
	PlannedFor          *time.Time                 `json:"plannedFor" gorm:"column:planned_for"`
	AssignedTo          *int                       `json:"assignedTo" gorm:"column:assigned_to"`
	LastCompletedDate   *time.Time                 `json:"lastCompletedDate" gorm:"column:last_completed_date"`
	LastCompletedBy     *int                       `json:"lastCompletedBy" gorm:"column:last_completed_by"`
	TotalCompletedCount int                        `json:"totalCompletedCount" gorm:"column:total_completed"` // Counts every history row; use CompletedCount for real completions
	CompletedCount      int                        `json:"completedCount" gorm:"-"`                           // Lifetime completions, as counted toward a completion limit
	Priority            int                        `json:"priority" gorm:"column:priority"`
	Notes               *string                    `json:"notes" gorm:"column:notes"`
	CreatedBy           int                        `json:"createdBy" gorm:"column:created_by"`
	CompletionWindow    *int                       `json:"completionWindow,omitempty" gorm:"column:completion_window"`
	Subtasks            *[]stModel.SubTask         `json:"subTasks,omitempty" gorm:"foreignkey:ChoreID;references:ID"`
	Assignees           []ChoreAssignees           `json:"assignees" gorm:"foreignkey:ChoreID;references:ID"`
	Status              Status                     `json:"status" gorm:"column:status"`
	Duration            int                        `json:"duration" gorm:"column:duration"` // Total duration in seconds for the chore
	StartTime           *time.Time                 `json:"startTime" gorm:"column:start_time"`
	TimerUpdatedAt      *time.Time                 `json:"timerUpdatedAt" gorm:"column:timer_updated_at"` // When the chore was last started
	ProjectID           *int                       `json:"projectId,omitempty" gorm:"column:project_id"`
	CircleID            int                        `json:"circleId" gorm:"column:circle_id"`             // Needed client-side to resolve the viewer's circle role (approve/edit permissions)
	IsPrivate           bool                       `json:"isPrivate" gorm:"column:is_private"`           //
	AssignStrategy      AssignmentStrategy         `json:"assignStrategy" gorm:"column:assign_strategy"` //
	IsActive            bool                       `json:"isActive" gorm:"column:is_active"`
	SyncVersion         int64                      `json:"syncVersion" gorm:"column:sync_version"`
	OnHold              bool                       `json:"onHold" gorm:"column:on_hold"`
	OnHoldUntil         *time.Time                 `json:"onHoldUntil" gorm:"column:on_hold_until"`
	Attachments         []storageModel.StorageFile `json:"attachments,omitempty" gorm:"-"`
	AdaptivePattern     *AdaptivePattern           `json:"adaptivePattern,omitempty" gorm:"-"` // What an adaptive chore's schedule is based on
}

type AdaptivePatternType string

const (
	AdaptivePatternLearning   AdaptivePatternType = "learning"     // Not enough completions yet
	AdaptivePatternInterval   AdaptivePatternType = "interval"     // A regular gap, on no particular day
	AdaptivePatternWeekdays   AdaptivePatternType = "weekdays"     // A regular gap, landing on Days
	AdaptivePatternDayOfMonth AdaptivePatternType = "day_of_month" // A regular gap, landing around DayOfMonth
	AdaptivePatternCycle      AdaptivePatternType = "cycle"        // A repeating sequence of gaps, CycleDays
)

// AdaptivePattern describes what adaptive scheduling learned about a chore. It
// is structured rather than a sentence so clients can translate it.
type AdaptivePattern struct {
	Confidence          string     `json:"confidence"` // learning, low, medium or high
	Backtests           int        `json:"backtests"`  // Number of recent predictions checked
	TypicalMinDays      float64    `json:"typicalMinDays,omitempty"`
	TypicalMaxDays      float64    `json:"typicalMaxDays,omitempty"`
	SuggestedReminderAt *time.Time `json:"suggestedReminderAt,omitempty"`
	Weekly              bool       `json:"weekly,omitempty"` // Every listed day, as opposed to a preferred weekday

	Type         AdaptivePatternType `json:"type"`
	IntervalDays float64             `json:"intervalDays"`         // Typical days between completions
	Days         []string            `json:"days,omitempty"`       // Lowercase weekday names, for "weekdays"
	DayOfMonth   *int                `json:"dayOfMonth,omitempty"` // 1-31, for "day_of_month"
	CycleDays    []float64           `json:"cycleDays,omitempty"`  // Upcoming gaps in order, for "cycle"
	Completions  int                 `json:"completions"`          // Number of completions this is based on
}

type ChoreLabels struct {
	ChoreID int `json:"choreId" gorm:"primaryKey;autoIncrement:false;not null"`
	LabelID int `json:"labelId" gorm:"primaryKey;autoIncrement:false;not null"`
	UserID  int `json:"userId" gorm:"primaryKey;autoIncrement:false;not null"`
	Label   lModel.Label
}
type ChoreLiteReq struct { // TODO: Remove this when api is removed.
	Name           string  `json:"name" binding:"omitempty"`
	Description    *string `json:"description,omitempty"`
	ID             int     `json:"id"`
	DueDate        string  `json:"dueDate"`
	ForceUnarchive bool    `json:"forceUnarchive,omitempty"`
	CreatedBy      *int    `json:"createdBy,omitempty"`
	ProjectID      *int    `json:"projectId,omitempty"` // The project this chore belongs to
}

func (c *Chore) CanDeleteHistory(
	userID int,
	circleUsers []*cModel.UserCircleDetail,
	history *ChoreHistory,
) bool {
	if userID == c.CreatedBy {
		return true
	}
	if userID == history.CompletedBy {
		return true
	}
	if history.AssignedTo == nil {
		return true
	}
	if userID == *history.AssignedTo {
		return true
	}
	for _, cu := range circleUsers {
		if cu.UserID == userID && cu.Role == "admin" {
			return true
		}
	}
	return false
}

// AttentionTime is for reminders and digests only. Recurrence and history
// always use the occurrence's original NextDueDate.
func (c *Chore) AttentionTime() *time.Time {
	if c.PlannedFor != nil && c.NextDueDate != nil {
		return c.PlannedFor
	}
	return c.NextDueDate
}

func (c *Chore) CanEdit(userID int, circleUsers []*cModel.UserCircleDetail, updatedAt *time.Time) error {
	userHasPermission := false
	choreCanModified := true
	if c.CreatedBy == userID {
		userHasPermission = true
	}
	for _, cu := range circleUsers {
		if cu.UserID == userID && cu.Role == "admin" {
			userHasPermission = true
			break
		}
	}

	// TODO: Remove this, moved to validator
	cooldown := time.Second * 30
	if updatedAt != nil {
		// if the chore was updated after the user fetched it for editing, then do not allow editing
		if c.UpdatedAt.After(*updatedAt) {
			// this means the chore was modified by someone
			choreCanModified = false
		} else if updatedAt.After(time.Now().UTC().Add(cooldown)) {
			// if the updatedAt is in the future, then do not allow editing
			choreCanModified = false
			return errors.New("updatedAt is in the future and cannot be used to edit the chore")
		}
	}
	if !userHasPermission {
		return errors.New("user does not have permission to edit this chore")
	}
	if !choreCanModified {
		return errors.New("chore has been modified by another user, please refresh and try again")
	}
	return nil

}

// CanDelegate reports whether userID may hand the chore to another assignee.
// Unlike CanEdit, any active circle member may delegate, not only the creator
// or an admin; the stale updatedAt check is the same.
func (c *Chore) CanDelegate(userID int, circleUsers []*cModel.UserCircleDetail, updatedAt *time.Time) error {
	isMember := false
	for _, cu := range circleUsers {
		if cu.UserID == userID && cu.IsActive {
			isMember = true
			break
		}
	}
	if !isMember {
		return errors.New("user is not a member of this circle")
	}
	if updatedAt != nil {
		if c.UpdatedAt.After(*updatedAt) {
			return errors.New("chore has been modified by another user, please refresh and try again")
		}
		if updatedAt.After(time.Now().UTC().Add(30 * time.Second)) {
			return errors.New("updatedAt is in the future and cannot be used to edit the chore")
		}
	}
	return nil
}

// restrictingProject returns the chore's project when that project limits who can
// see its chores (private or shared with selected members) and is loaded.
func (c *Chore) restrictingProject() *pModel.Project {
	if c.Project != nil && c.Project.IsPrivate && (c.ProjectID == nil || *c.ProjectID == c.Project.ID) {
		return c.Project
	}
	return nil
}

func (c *Chore) CanView(userID int, circleUsers []*cModel.UserCircleDetail) bool {
	// A restricted project is the outer boundary: its audience sees every chore in
	// it and nobody else does, whatever the chore's own flag or assignees say.
	// This matches privacyPredicate in the repository.
	if project := c.restrictingProject(); project != nil {
		return project.CanView(userID)
	}
	// if private then only creator and assignees can view:
	if c.IsPrivate {
		if c.CreatedBy == userID {
			return true
		}

		for _, a := range c.Assignees {
			if a.UserID == userID {
				return true
			}
		}
		return false
	}
	// if public then anyone in the circle can view:
	for _, cu := range circleUsers {
		if cu.UserID == userID {
			return true
		}
	}
	return false
}
func (c *Chore) CanComplete(userID int, circleUsers []*cModel.UserCircleDetail) bool {
	if project := c.restrictingProject(); project != nil {
		if !project.CanView(userID) {
			return false
		}
		// Unassigned chores in a shared project can be picked up by anyone who
		// can see the project, like unassigned public chores within the circle.
		if c.AssignStrategy == AssignmentStrategyNoAssignee && (c.AssignedTo == nil || *c.AssignedTo == 0) {
			return true
		}
	}
	// If using no assignee strategy, allow any circle member to complete
	if c.AssignStrategy == AssignmentStrategyNoAssignee && (c.AssignedTo == nil || *c.AssignedTo == 0) {
		if !c.IsPrivate {
			// For public chores with no assignee, any circle member can complete
			for _, cu := range circleUsers {
				if cu.UserID == userID {
					return true
				}
			}
		} else if c.CreatedBy == userID {
			// For private chores with no assignee, only creator can complete
			return true
		}
		return false
	}

	if !c.IsPrivate {
		if c.AssignedTo != nil && *c.AssignedTo == userID {
			return true
		}
		for _, a := range c.Assignees {
			if a.UserID == userID {
				return true
			}
		}
		// manager and admin can complete any chore in the circle:
		for _, cu := range circleUsers {
			if cu.UserID == userID && cu.IsManagerOrAdmin() {
				return true
			}
		}
	} else {
		// if private then only creator, assigned to and assignees can complete:
		if c.CreatedBy == userID {
			return true
		}
		if c.AssignedTo != nil && *c.AssignedTo == userID {
			return true
		}
		for _, a := range c.Assignees {
			if a.UserID == userID {
				return true
			}
		}
	}
	return false
}

// #region driver related code
// Implement driver.Valuer to convert the struct to JSON when saving to the database otherwise will
// get `error converting argument $12 type: unsupported type model.NotificationMetadata,  a struct` need
// the `Value()` and `Scan()` methods to store and retrieve the `NotificationMetadata` struct in the database as JSON.
func (n NotificationMetadata) Value() (driver.Value, error) {
	return json.Marshal(n)
}

func (n *NotificationMetadata) Scan(value interface{}) error {
	if value == nil {
		return nil
	}

	var err error
	switch v := value.(type) {
	case []byte:
		err = json.Unmarshal(v, n)
	case string:
		err = json.Unmarshal([]byte(v), n)
	default:
		return errors.New("type assertion to []byte or string failed")
	}

	if err != nil {
		return err
	}

	// Validate after unmarshaling from database
	return n.Validate()
}

func (n *NotificationMetadata) Validate() error {
	if n == nil {
		return nil
	}

	if len(n.Templates) > MAX_TEMPLATES {
		return fmt.Errorf("templates cannot exceed %d items (got %d)",
			MAX_TEMPLATES, len(n.Templates))
	}

	return nil
}

func (f FrequencyMetadata) Value() (driver.Value, error) {
	return json.Marshal(f)
}

func (f *FrequencyMetadata) Scan(value interface{}) error {
	if value == nil {
		return nil
	}

	switch v := value.(type) {
	case []byte:
		return json.Unmarshal(v, f)
	case string:
		return json.Unmarshal([]byte(v), f)
	default:
		return errors.New("type assertion to []byte or string failed")
	}
}

type TimeSession struct {
	ID             int               `json:"id" gorm:"primary_key"`
	ChoreID        int               `json:"choreId" gorm:"column:chore_id;index"`
	ChoreHistoryID int               `json:"choreHistoryId" gorm:"column:chore_history_id;index"` // The chore history this session is for
	StartTime      time.Time         `json:"startTime" gorm:"column:start_time"`
	EndTime        *time.Time        `json:"endTime" gorm:"column:end_time"`
	Duration       int               `json:"duration" gorm:"column:duration"`
	Status         TimeSessionStatus `json:"status" gorm:"column:status"`
	PauseLog       PauseLogEntries   `json:"pauseLog" gorm:"column:pause_log;type:json"` // Track pause/resume times
	UpdateBy       int               `json:"updatedBy" gorm:"column:updated_by"`         // Who last updated the session
	UpdateAt       time.Time         `json:"updatedAt" gorm:"column:updated_at"`         // When the session was last updated
}

type TimeSessionStatus int8

const (
	TimeSessionStatusActive    TimeSessionStatus = 0
	TimeSessionStatusPaused    TimeSessionStatus = 1
	TimeSessionStatusCompleted TimeSessionStatus = 2
)

type PauseLogEntry struct {
	StartTime time.Time  `json:"start"`
	EndTime   *time.Time `json:"end"`
	Duration  int        `json:"duration"`
	UpdateBy  int        `json:"updatedBy"`
}

// PauseLogEntries is a custom type for handling JSON serialization/deserialization
type PauseLogEntries []*PauseLogEntry

// Implement driver.Valuer to convert the slice to JSON when saving to the database
func (p PauseLogEntries) Value() (driver.Value, error) {
	if p == nil {
		return nil, nil
	}
	return json.Marshal(p)
}

// Implement sql.Scanner to convert JSON from database back to slice
func (p *PauseLogEntries) Scan(value interface{}) error {
	if value == nil {
		return nil
	}

	switch v := value.(type) {
	case []byte:
		return json.Unmarshal(v, p)
	case string:
		return json.Unmarshal([]byte(v), p)
	default:
		return errors.New("type assertion to []byte or string failed")
	}
}

func (t *TimeSession) Start(userID int) {
	timeNow := time.Now().UTC()
	t.Status = TimeSessionStatusActive
	if t.StartTime.IsZero() {
		t.StartTime = timeNow
	}

	t.PauseLog = append(t.PauseLog, &PauseLogEntry{
		StartTime: timeNow,
		UpdateBy:  userID,
	})
	t.UpdateBy = userID
	t.UpdateAt = timeNow
}

func (t *TimeSession) Pause(userID int) {
	timeNow := time.Now().UTC()
	duration := 0
	if t.Status == TimeSessionStatusActive {
		t.Status = TimeSessionStatusPaused
	}
	if len(t.PauseLog) > 0 && t.PauseLog[len(t.PauseLog)-1].EndTime == nil {
		// If the last pause entry doesn't have an end time, update it
		t.PauseLog[len(t.PauseLog)-1].EndTime = &timeNow
		duration = int(timeNow.Sub(t.PauseLog[len(t.PauseLog)-1].StartTime).Seconds())
		t.PauseLog[len(t.PauseLog)-1].Duration = duration
		t.Duration += duration
	}
	t.UpdateBy = userID
	t.UpdateAt = timeNow
}

func (t *TimeSession) Finish(userID int) {
	timeNow := time.Now().UTC()
	t.Status = TimeSessionStatusCompleted
	if len(t.PauseLog) > 0 && t.PauseLog[len(t.PauseLog)-1].EndTime == nil {
		// If the last pause entry doesn't have an end time, update it
		t.PauseLog[len(t.PauseLog)-1].EndTime = &timeNow
		duration := int(timeNow.Sub(t.PauseLog[len(t.PauseLog)-1].StartTime).Seconds())
		t.PauseLog[len(t.PauseLog)-1].Duration = duration
		t.Duration += duration
	}
	t.EndTime = &timeNow
	t.UpdateBy = userID
	t.UpdateAt = timeNow
}

//#endregion
