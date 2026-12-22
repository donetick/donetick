package chore

import (
	"context"
	"errors"
	"sort"
	"time"

	awModel "donetick.com/core/internal/away/model"
	chModel "donetick.com/core/internal/chore/model"
	nModel "donetick.com/core/internal/notifier/model"
	"donetick.com/core/internal/project/access"
	pModel "donetick.com/core/internal/project/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AssigneeOrder is the order a chore's assignees take turns in: the configured
// rotation order first, then everybody else as they were assigned. People who are
// only assigned to cover for somebody away are not part of it.
func AssigneeOrder(chore *chModel.Chore) []int { return configuredOrder(chore) }

// GetChoresForAway loads the chores of a circle that somebody being away can
// concern: active ones assigned to userIDs or to nobody, and any that still carry
// a hold, a cover or temporary access. With lock set, the chores and the projects
// deciding who may see them stay unchanged until tx ends.
func (r *ChoreRepository) GetChoresForAway(ctx context.Context, tx *gorm.DB, circleID int, userIDs, only []int, lock bool) ([]*chModel.Chore, error) {
	query := tx.WithContext(ctx)
	if lock && r.dbType == "postgres" {
		// Projects before chores, the same order project access changes use.
		var projectIDs []int
		if err := tx.WithContext(ctx).Model(&pModel.Project{}).Clauses(clause.Locking{Strength: "SHARE"}).
			Where("circle_id = ?", circleID).Order("id asc").Pluck("id", &projectIDs).Error; err != nil {
			return nil, err
		}
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if len(userIDs) == 0 {
		userIDs = []int{0} // An empty IN list is not portable.
	}
	query = query.Where("circle_id = ?", circleID).
		Where(`((is_active = ? AND (assigned_to IS NULL OR assigned_to = 0 OR assigned_to IN ?))
			OR on_hold
			OR id IN (SELECT chore_id FROM away_covers WHERE circle_id = ?)
			OR id IN (SELECT chore_id FROM away_grants WHERE circle_id = ?))`, true, userIDs, circleID, circleID)
	if only != nil {
		query = query.Where("id IN ?", only)
	}
	var chores []*chModel.Chore
	if err := query.Order("id asc").Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, loadAudience(ctx, tx, chores)
}

// GetCircleChoresByID loads chores of a circle with what decides who sees them.
func (r *ChoreRepository) GetCircleChoresByID(ctx context.Context, tx *gorm.DB, circleID int, ids []int) ([]*chModel.Chore, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var chores []*chModel.Chore
	if err := tx.WithContext(ctx).Where("circle_id = ? AND id IN ?", circleID, ids).Order("id asc").Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, loadAudience(ctx, tx, chores)
}

// loadAudience fills the assignees and the project with its members.
func loadAudience(ctx context.Context, tx *gorm.DB, chores []*chModel.Chore) error {
	if len(chores) == 0 {
		return nil
	}
	byID := make(map[int]*chModel.Chore, len(chores))
	ids := make([]int, 0, len(chores))
	projectIDs := make([]int, 0)
	for _, chore := range chores {
		byID[chore.ID] = chore
		ids = append(ids, chore.ID)
		if chore.ProjectID != nil {
			projectIDs = append(projectIDs, *chore.ProjectID)
		}
	}
	var assignees []chModel.ChoreAssignees
	if err := tx.WithContext(ctx).Where("chore_id IN ?", ids).Order("id asc").Find(&assignees).Error; err != nil {
		return err
	}
	for _, assignee := range assignees {
		chore := byID[assignee.ChoreID]
		chore.Assignees = append(chore.Assignees, assignee)
	}
	if len(projectIDs) == 0 {
		return nil
	}
	var projects []pModel.Project
	if err := tx.WithContext(ctx).Where("id IN ?", projectIDs).Find(&projects).Error; err != nil {
		return err
	}
	pointers := projectPointers(projects)
	if err := access.LoadMembers(ctx, tx, pointers...); err != nil {
		return err
	}
	projectByID := make(map[int]*pModel.Project, len(pointers))
	for _, project := range pointers {
		projectByID[project.ID] = project
	}
	for _, chore := range chores {
		if chore.ProjectID != nil {
			chore.Project = projectByID[*chore.ProjectID]
		}
	}
	return nil
}

// AwayChange is the new state of one chore after somebody left or came back.
type AwayChange struct {
	Chore       *chModel.Chore // as read, with its assignees and project
	AssignedTo  *int
	OnHold      bool
	OnHoldUntil *time.Time
	NextDueDate *time.Time
	Grant       []int // people who get temporary access
	Revoke      []int // people whose temporary access ends
}

// ApplyAwayChanges writes the changes inside tx, giving every chore a fresh sync
// version. It returns, per chore and user, the tombstone version of each person
// who can no longer see it.
func (r *ChoreRepository) ApplyAwayChanges(ctx context.Context, tx *gorm.DB, circleID int, changes []AwayChange) (map[int]map[int]int64, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	version, err := r.nextSyncVersionRangeWithDB(ctx, tx, circleID, len(changes))
	if err != nil {
		return nil, err
	}
	deltas := make([]visibilityDelta, 0)
	silenced := make([]int, 0)
	for _, change := range changes {
		chore := change.Chore
		if err := tx.WithContext(ctx).Model(&chModel.Chore{}).Where("id = ?", chore.ID).Updates(map[string]interface{}{
			"assigned_to":   change.AssignedTo,
			"on_hold":       change.OnHold,
			"on_hold_until": change.OnHoldUntil,
			"next_due_date": change.NextDueDate,
			"sync_version":  version,
		}).Error; err != nil {
			return nil, err
		}
		version++
		if err := moveRotationBoundary(tx.WithContext(ctx), chore, change.NextDueDate); err != nil {
			return nil, err
		}
		delta, err := changeTemporaryAssignees(ctx, tx, change)
		if err != nil {
			return nil, err
		}
		if len(delta.granted) > 0 || len(delta.revoked) > 0 {
			deltas = append(deltas, delta)
		}
		if change.OnHold || len(delta.revoked) > 0 {
			silenced = append(silenced, chore.ID)
		}
	}
	if len(silenced) > 0 {
		// Gone in the same transaction, so a reminder can neither fire for a task
		// on hold nor reach somebody who just lost sight of it.
		if err := tx.WithContext(ctx).Where("chore_id IN ? AND is_sent = ?", silenced, false).
			Delete(&nModel.Notification{}).Error; err != nil {
			return nil, err
		}
	}
	return r.applyVisibilityDeltas(ctx, tx, circleID, deltas)
}

func changeTemporaryAssignees(ctx context.Context, tx *gorm.DB, change AwayChange) (visibilityDelta, error) {
	chore := change.Chore
	delta := visibilityDelta{choreID: chore.ID}
	if len(change.Grant) == 0 && len(change.Revoke) == 0 {
		return delta, nil
	}
	assigned := make(map[int]bool, len(chore.Assignees))
	before := make([]int, 0, len(chore.Assignees))
	for _, assignee := range chore.Assignees {
		assigned[assignee.UserID] = true
		before = append(before, assignee.UserID)
	}
	if len(change.Revoke) > 0 {
		if err := tx.WithContext(ctx).Where("chore_id = ? AND user_id IN ?", chore.ID, change.Revoke).
			Delete(&chModel.ChoreAssignees{}).Error; err != nil {
			return delta, err
		}
		if err := tx.WithContext(ctx).Where("chore_id = ? AND user_id IN ?", chore.ID, change.Revoke).
			Delete(&awModel.Grant{}).Error; err != nil {
			return delta, err
		}
	}
	for _, userID := range change.Grant {
		if !assigned[userID] {
			if err := tx.WithContext(ctx).Create(&chModel.ChoreAssignees{ChoreID: chore.ID, UserID: userID}).Error; err != nil {
				return delta, err
			}
		}
		if err := tx.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&awModel.Grant{ChoreID: chore.ID, UserID: userID, CircleID: chore.CircleID}).Error; err != nil {
			return delta, err
		}
	}

	var circleUserIDs []int
	if err := tx.WithContext(ctx).Table("user_circles").Where("circle_id = ? AND is_active = ?", chore.CircleID, true).
		Pluck("user_id", &circleUserIDs).Error; err != nil {
		return delta, err
	}
	after := append([]int(nil), change.Grant...)
	for _, userID := range before {
		if !containsInt(change.Revoke, userID) {
			after = append(after, userID)
		}
	}
	viewersBefore := projectAwareChoreViewerSet(chore, chore.Project, before, circleUserIDs)
	viewersAfter := projectAwareChoreViewerSet(chore, chore.Project, after, circleUserIDs)
	for userID := range viewersBefore {
		if _, ok := viewersAfter[userID]; !ok {
			delta.revoked = append(delta.revoked, userID)
		}
	}
	for userID := range viewersAfter {
		if _, ok := viewersBefore[userID]; !ok {
			delta.granted = append(delta.granted, userID)
		}
	}
	sort.Ints(delta.revoked)
	sort.Ints(delta.granted)
	return delta, nil
}

// moveRotationBoundary keeps a weekly or monthly hand-off in step when a return
// moves the due date: the weeks spent on hold are nobody's turn, so the person
// coming back gets the rest of the week they come back in.
func moveRotationBoundary(tx *gorm.DB, chore *chModel.Chore, due *time.Time) error {
	if chore.AssignmentRotation == nil || due == nil || chore.NextDueDate == nil || due.Equal(*chore.NextDueDate) {
		return nil
	}
	boundary := rotationBoundary(chore, *due)
	if boundary == "" {
		return nil
	}
	return tx.Model(&chModel.AssignmentRotationProgress{}).Where("chore_id = ?", chore.ID).
		Update("last_boundary", boundary).Error
}

// VisibleChoreIDs returns which of the circle's chores userID can see. A nil ids
// asks about all of them.
func (r *ChoreRepository) VisibleChoreIDs(ctx context.Context, tx *gorm.DB, circleID, userID int, ids []int) (map[int]bool, error) {
	visible := map[int]bool{}
	if ids != nil && len(ids) == 0 {
		return visible, nil
	}
	query := privacyJoins(tx.WithContext(ctx).Model(&chModel.Chore{}), userID).
		Where("chores.circle_id = ?", circleID).Where(privacyPredicate(userID))
	if ids != nil {
		query = query.Where("chores.id IN ?", ids)
	}
	var found []int
	if err := query.Pluck("chores.id", &found).Error; err != nil {
		return nil, err
	}
	for _, id := range found {
		visible[id] = true
	}
	return visible, nil
}

// GetChoreForBroadcast loads a chore the way clients receive it, without applying
// a user's visibility: the broadcaster picks the recipients.
func (r *ChoreRepository) GetChoreForBroadcast(ctx context.Context, choreID int) (*chModel.Chore, error) {
	var chore chModel.Chore
	if err := r.db.WithContext(ctx).Preload("SubTasks").Preload("Assignees", preloadAssignees).
		Preload("Project").Preload("ThingChore").First(&chore, choreID).Error; err != nil {
		return nil, err
	}
	if err := access.LoadMembers(ctx, r.db, chore.Project); err != nil {
		return nil, err
	}
	return &chore, nil
}

// CirclesAwayFrom returns the circles userID is away from at t.
func (r *ChoreRepository) CirclesAwayFrom(ctx context.Context, userID int, t time.Time) (map[int]bool, error) {
	var periods []awModel.Period
	if err := r.db.WithContext(ctx).Where("user_id = ? AND status <> ?", userID, awModel.StatusEnded).Find(&periods).Error; err != nil {
		return nil, err
	}
	circles := map[int]bool{}
	for _, period := range periods {
		if period.Contains(t) {
			circles[period.CircleID] = true
		}
	}
	return circles, nil
}

// takeAwayCover ends the cover of the occurrence being finished and returns it, so
// the history entry can restore it on undo.
func takeAwayCover(tx *gorm.DB, chore *chModel.Chore) (*awModel.Cover, error) {
	if chore.Away == nil {
		return nil, nil
	}
	var cover awModel.Cover
	err := tx.Where("chore_id = ?", chore.ID).First(&cover).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Where("chore_id = ?", chore.ID).Delete(&awModel.Cover{}).Error; err != nil {
		return nil, err
	}
	if chore.AssignedTo == nil || *chore.AssignedTo != cover.CoverUserID {
		return nil, nil
	}
	return &cover, nil
}

// restoreAwayCover puts back the cover an undone completion or skip had ended. A
// cover made for the occurrence that is being taken back goes either way.
func restoreAwayCover(tx *gorm.DB, choreID int, cover *awModel.Cover) error {
	if err := tx.Where("chore_id = ?", choreID).Delete(&awModel.Cover{}).Error; err != nil {
		return err
	}
	if cover == nil {
		return nil
	}
	return tx.Create(cover).Error
}

func deleteAwayState(tx *gorm.DB, choreID int) error {
	for _, model := range []interface{}{&awModel.Cover{}, &awModel.Grant{}, &awModel.Choice{}} {
		if err := tx.Where("chore_id = ?", choreID).Delete(model).Error; err != nil {
			return err
		}
	}
	return nil
}
