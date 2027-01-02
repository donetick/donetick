package chore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	config "donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	lModel "donetick.com/core/internal/label/model"
	nModel "donetick.com/core/internal/notifier/model"
	"donetick.com/core/internal/project/access"
	pModel "donetick.com/core/internal/project/model"
	storageModel "donetick.com/core/internal/storage/model"
	stModel "donetick.com/core/internal/subtask/model"
	syncModel "donetick.com/core/internal/sync/model"
	"donetick.com/core/internal/sync/version"
	"donetick.com/core/logging"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ChoreRepository struct {
	db     *gorm.DB
	dbType string
}

// SyncOptions configures sync-aware queries for chores and histories.
// When SyncVersion is nil, the query is NOT filtered by sync version (normal operation).
// When SyncVersion is set, the query returns only records with sync_version > *SyncVersion, in ascending order.
type SyncOptions struct {
	SyncVersion *int64 // nil = no sync filtering; pointer = filter by version
	Limit       int    // Number of records to fetch (used with sync filtering)
}

func NewChoreRepository(db *gorm.DB, cfg *config.Config) *ChoreRepository {
	return &ChoreRepository{db: db, dbType: cfg.Database.Type}
}

func preloadAssignees(db *gorm.DB) *gorm.DB {
	return db.Order("chore_assignees.id ASC")
}

// privacyJoins adds the joins privacyPredicate depends on: the current user's row in
// chore_assignees, the project the chore belongs to (if any), and the current
// user's row in project_members for that project. Each join matches at most one
// row per chore, so it never multiplies results.
//
// Use as: privacyJoins(db, userID).Where(privacyPredicate(userID))
func privacyJoins(db *gorm.DB, userID int) *gorm.DB {
	return db.
		Joins("LEFT JOIN chore_assignees ON chores.id = chore_assignees.chore_id AND chore_assignees.user_id = ?", userID).
		Joins("LEFT JOIN projects ON projects.id = chores.project_id").
		Joins("LEFT JOIN project_members ON project_members.project_id = chores.project_id AND project_members.user_id = ?", userID)
}

// privacyPredicate returns a GORM clause expression that enforces chore visibility
// rules using bound parameters (no string interpolation). A chore in a restricted
// project is visible only to that project's audience: its owner, plus the listed
// members when the project is shared with selected members. The chore's own
// privacy flag and its assignees don't widen it, since a user who can't see the
// project can't see what's inside it either. Everywhere else the chore's own rule
// applies:
//   - It is not private, OR
//   - It is private AND (the user created it OR the user is assigned to it)
//
// Member rows only count while the project is marked shared_with_members, so a
// stale row can never open a project that was switched back to "only me".
//
// Requires the joins added by privacyJoins.
func privacyPredicate(userID int) clause.Expr {
	return clause.Expr{
		SQL: `(
			((projects.id IS NULL OR projects.is_private = false)
				AND ((chores.is_private = false) OR (chores.created_by = ? OR chore_assignees.user_id = ?)))
			OR (projects.is_private = true AND (projects.created_by = ?
				OR (projects.shared_with_members = true AND project_members.user_id IS NOT NULL)))
		)`,
		Vars: []interface{}{userID, userID, userID},
	}
}

// WithSyncSnapshot keeps all streams and association reads on the same
// snapshot. Otherwise a history committed between reads could advance the
// page cursor past a chore missing from the earlier query.
func (r *ChoreRepository) WithSyncSnapshot(ctx context.Context, read func(*ChoreRepository) error) error {
	// Read-only also keeps SQLite from taking its single write lock at BEGIN.
	opts := &sql.TxOptions{ReadOnly: true}
	if r.db.Dialector.Name() == "postgres" {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		snapshot := *r
		snapshot.db = tx
		return read(&snapshot)
	}, opts)
}

func (r *ChoreRepository) withVersion(ctx context.Context, circleID int, write func(*gorm.DB, int64) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		v, err := version.Next(ctx, tx, circleID)
		if err != nil {
			return err
		}
		return write(tx, v)
	})
}

func (r *ChoreRepository) insertTombstone(ctx context.Context, tx *gorm.DB, circleID int, entityID int) (int64, error) {
	// Use tx (not r.db) so the version increment and tombstone insert are atomic.
	v, err := version.Next(ctx, tx, circleID)
	if err != nil {
		return 0, err
	}
	if err := tx.WithContext(ctx).Create(&syncModel.Tombstone{
		CircleID:    circleID,
		EntityType:  syncModel.EntityTypeChore,
		EntityID:    entityID,
		SyncVersion: v,
	}).Error; err != nil {
		return 0, err
	}
	return v, nil
}

func (r *ChoreRepository) UpsertChore(c context.Context, chore *chModel.Chore) error {
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		chore.SyncVersion = nextVersion
		return tx.Model(&chore).Save(chore).Error
	})
}

func choreViewerSet(chore *chModel.Chore, assigneeIDs []int, circleUserIDs []int) map[int]struct{} {
	viewers := make(map[int]struct{})
	if !chore.IsPrivate {
		for _, userID := range circleUserIDs {
			viewers[userID] = struct{}{}
		}
		return viewers
	}

	viewers[chore.CreatedBy] = struct{}{}
	for _, userID := range assigneeIDs {
		viewers[userID] = struct{}{}
	}
	return viewers
}

func projectAwareChoreViewerSet(chore *chModel.Chore, project *pModel.Project, assigneeIDs []int, circleUserIDs []int) map[int]struct{} {
	if viewers, restricted := access.ViewerSet(project); restricted {
		return viewers
	}
	return choreViewerSet(chore, assigneeIDs, circleUserIDs)
}

// UpdateChoreVisibility atomically updates a chore and its complete assignee set,
// recording a user-scoped tombstone for each circle member who loses visibility.
func (r *ChoreRepository) UpdateChoreVisibility(ctx context.Context, chore *chModel.Chore, assigneeIDs []int) error {
	return r.updateChoreVisibility(ctx, chore, assigneeIDs, nil)
}

// UpdateChoreVisibilityForUser additionally verifies the destination project is
// visible to actingUserID. Project visibility is read under a lock so a concurrent
// project privacy change cannot leave the chore with stale visibility or assignees.
func (r *ChoreRepository) UpdateChoreVisibilityForUser(ctx context.Context, chore *chModel.Chore, assigneeIDs []int, actingUserID int) error {
	return r.updateChoreVisibility(ctx, chore, assigneeIDs, &actingUserID)
}

func (r *ChoreRepository) updateChoreVisibility(ctx context.Context, chore *chModel.Chore, assigneeIDs []int, actingUserID *int) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		lockedQuery := func() *gorm.DB {
			q := tx.WithContext(ctx)
			if r.dbType == "postgres" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			return q
		}

		// Discover project IDs first, then lock all projects in a stable order
		// before the sync cursor and the chore (see the version package).
		var snapshot chModel.Chore
		if err := tx.WithContext(ctx).Select("id, project_id").Where("id = ? AND circle_id = ?", chore.ID, chore.CircleID).First(&snapshot).Error; err != nil {
			return err
		}
		projectIDSet := make(map[int]struct{}, 2)
		if snapshot.ProjectID != nil {
			projectIDSet[*snapshot.ProjectID] = struct{}{}
		}
		if chore.ProjectID != nil {
			projectIDSet[*chore.ProjectID] = struct{}{}
		}
		projectIDs := make([]int, 0, len(projectIDSet))
		for projectID := range projectIDSet {
			projectIDs = append(projectIDs, projectID)
		}
		sort.Ints(projectIDs)
		projectsByID := make(map[int]*pModel.Project, len(projectIDs))
		if len(projectIDs) > 0 {
			var projects []pModel.Project
			if err := lockedQuery().Where("id IN ? AND circle_id = ?", projectIDs, chore.CircleID).Order("id ASC").Find(&projects).Error; err != nil {
				return err
			}
			if len(projects) != len(projectIDs) {
				return errors.New("project not found")
			}
			for i := range projects {
				projectsByID[projects[i].ID] = &projects[i]
			}
			if err := access.LoadMembers(ctx, tx, projectPointers(projects)...); err != nil {
				return err
			}
		}

		if err := version.Lock(ctx, tx, chore.CircleID); err != nil {
			return err
		}
		var previousChore chModel.Chore
		if err := lockedQuery().Where("id = ? AND circle_id = ?", chore.ID, chore.CircleID).First(&previousChore).Error; err != nil {
			return err
		}
		// The project cannot change between the snapshot and this lock without
		// taking the chore lock; retry rather than reason from mismatched state.
		if (snapshot.ProjectID == nil) != (previousChore.ProjectID == nil) ||
			(snapshot.ProjectID != nil && *snapshot.ProjectID != *previousChore.ProjectID) {
			return errors.New("chore project changed concurrently; retry")
		}

		var previousProject *pModel.Project
		if previousChore.ProjectID != nil {
			previousProject = projectsByID[*previousChore.ProjectID]
		}

		var destinationProject *pModel.Project
		if chore.ProjectID != nil {
			destinationProject = projectsByID[*chore.ProjectID]
			if actingUserID != nil && !destinationProject.CanView(*actingUserID) {
				return errors.New("project not found")
			}

			chore.IsPrivate = destinationProject.IsPrivate
			chore.Project = destinationProject
			var err error
			assigneeIDs, err = constrainAssigneesToProject(chore, destinationProject, assigneeIDs)
			if err != nil {
				return err
			}
		}

		// A full edit cannot set a plan or carry it to a different occurrence.
		chore.PlannedFor = nil
		if chore.NextDueDate != nil && previousChore.NextDueDate != nil && chore.NextDueDate.Equal(*previousChore.NextDueDate) {
			chore.PlannedFor = previousChore.PlannedFor
		}

		// Only the away service decides about holds.
		chore.OnHold = previousChore.OnHold
		chore.OnHoldUntil = previousChore.OnHoldUntil

		// A board placement only means something inside the project it was made in;
		// carry it over when the project did not change, drop it (the chore lands
		// unplaced, in the destination's first section) when it did, same as
		// DetachProjectChores does when a project is deleted.
		samePlacementScope := (previousChore.ProjectID == nil && chore.ProjectID == nil) ||
			(previousChore.ProjectID != nil && chore.ProjectID != nil && *previousChore.ProjectID == *chore.ProjectID)
		if samePlacementScope {
			chore.SectionID = previousChore.SectionID
			chore.BoardPosition = previousChore.BoardPosition
		} else {
			chore.SectionID = nil
			chore.BoardPosition = 0
		}

		var previousAssignees []chModel.ChoreAssignees
		if err := lockedQuery().Where("chore_id = ?", chore.ID).Find(&previousAssignees).Error; err != nil {
			return err
		}
		previousAssigneeIDs := make([]int, 0, len(previousAssignees))
		for _, assignee := range previousAssignees {
			previousAssigneeIDs = append(previousAssigneeIDs, assignee.UserID)
		}

		var circleUserIDs []int
		if err := tx.WithContext(ctx).Table("user_circles").Where("circle_id = ? AND is_active = ?", chore.CircleID, true).Pluck("user_id", &circleUserIDs).Error; err != nil {
			return err
		}

		previousViewers := projectAwareChoreViewerSet(&previousChore, previousProject, previousAssigneeIDs, circleUserIDs)
		newViewers := projectAwareChoreViewerSet(chore, destinationProject, assigneeIDs, circleUserIDs)
		revokedUserIDs := make([]int, 0)
		for userID := range previousViewers {
			if _, stillVisible := newViewers[userID]; !stillVisible {
				revokedUserIDs = append(revokedUserIDs, userID)
			}
		}
		sort.Ints(revokedUserIDs)
		grantedUserIDs := make([]int, 0)
		for userID := range newViewers {
			if _, sawBefore := previousViewers[userID]; !sawBefore {
				grantedUserIDs = append(grantedUserIDs, userID)
			}
		}
		sort.Ints(grantedUserIDs)
		if len(revokedUserIDs) > 0 {
			// Pending rows contain rendered text and may target users who just lost
			// access. Remove them atomically; the handler regenerates authorized
			// notifications after this transaction commits.
			if err := tx.WithContext(ctx).Where("chore_id = ? AND is_sent = ?", chore.ID, false).
				Delete(&nModel.Notification{}).Error; err != nil {
				return err
			}
		}

		firstVersion, err := version.Next(ctx, tx, chore.CircleID)
		if err != nil {
			return err
		}
		chore.SyncVersion = firstVersion
		if err := tx.WithContext(ctx).Omit("Project").Save(chore).Error; err != nil {
			return err
		}

		if err := tx.WithContext(ctx).Where("chore_id = ?", chore.ID).Delete(&chModel.ChoreAssignees{}).Error; err != nil {
			return err
		}
		assignees := make([]chModel.ChoreAssignees, 0, len(assigneeIDs))
		seenAssignees := make(map[int]struct{}, len(assigneeIDs))
		for _, userID := range assigneeIDs {
			if _, exists := seenAssignees[userID]; exists {
				continue
			}
			seenAssignees[userID] = struct{}{}
			assignees = append(assignees, chModel.ChoreAssignees{ChoreID: chore.ID, UserID: userID})
		}
		if len(assignees) > 0 {
			if err := tx.WithContext(ctx).Create(&assignees).Error; err != nil {
				return err
			}
		}
		chore.Assignees = assignees
		if err := syncRotationProgress(tx.WithContext(ctx), &previousChore, chore); err != nil {
			return err
		}

		if len(revokedUserIDs) > 0 || len(grantedUserIDs) > 0 {
			if _, err := r.applyVisibilityDeltas(ctx, tx, chore.CircleID, []visibilityDelta{{
				choreID: chore.ID,
				revoked: revokedUserIDs,
				granted: grantedUserIDs,
			}}); err != nil {
				return err
			}
		}
		return nil
	})
}

func projectPointers(projects []pModel.Project) []*pModel.Project {
	out := make([]*pModel.Project, 0, len(projects))
	for i := range projects {
		out = append(out, &projects[i])
	}
	return out
}

// constrainAssigneesToProject applies the assignment rule of a restricted
// destination project to a chore that is created in or moved into it, and returns
// the assignee IDs to store. The chore's AssignedTo is adjusted in place.
//
// An owner-only project keeps the upstream behavior: the chore is pinned to the
// owner (or left unassigned for no_assignee). A members project rejects anybody
// who cannot see it instead of silently dropping them; an empty list ("Anyone")
// stays empty and rotates among the project's audience.
func constrainAssigneesToProject(chore *chModel.Chore, project *pModel.Project, assigneeIDs []int) ([]int, error) {
	if project == nil || !project.IsPrivate {
		return assigneeIDs, nil
	}
	if project.Visibility() == pModel.ProjectVisibilityPrivate {
		if chore.AssignStrategy == chModel.AssignmentStrategyNoAssignee {
			chore.AssignedTo = nil
			return nil, nil
		}
		ownerID := project.CreatedBy
		chore.AssignedTo = &ownerID
		return []int{ownerID}, nil
	}

	viewers, _ := access.ViewerSet(project)
	for _, id := range assigneeIDs {
		if _, ok := viewers[id]; !ok {
			return nil, ErrAssigneeOutsideProject
		}
	}
	if chore.AssignedTo != nil && *chore.AssignedTo != 0 {
		if _, ok := viewers[*chore.AssignedTo]; !ok {
			return nil, ErrAssigneeOutsideProject
		}
	}
	if chore.AssignStrategy == chModel.AssignmentStrategyNoAssignee {
		chore.AssignedTo = nil
		return nil, nil
	}
	return assigneeIDs, nil
}

func (r *ChoreRepository) UpdateChorePriority(c context.Context, userID int, choreID int, priority int, circleID int) error {
	return r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		result := tx.Model(&chModel.Chore{}).Where("id = ? AND circle_id = ?", choreID, circleID).Updates(map[string]interface{}{
			"priority":     priority,
			"sync_version": nextVersion,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errors.New("no rows affected")
		}
		return nil
	})
}

func (r *ChoreRepository) UpdatePlannedFor(ctx context.Context, chore *chModel.Chore, planned *time.Time, userID int) (*chModel.Chore, error) {
	return r.UpdateSchedule(ctx, chore, userID, map[string]interface{}{"planned_for": planned})
}

// UpdateSchedule applies only to the authorized revision. Reload before commit
// so a read failure leaves the original revision and its reminders retryable.
func (r *ChoreRepository) UpdateSchedule(ctx context.Context, chore *chModel.Chore, userID int, fields map[string]interface{}) (*chModel.Chore, error) {
	var updated *chModel.Chore
	err := r.withVersion(ctx, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		var current chModel.Chore
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
			Where("id = ? AND circle_id = ? AND sync_version = ?", chore.ID, chore.CircleID, chore.SyncVersion).
			First(&current).Error; err != nil {
			return err
		}
		fields["updated_by"] = userID
		fields["updated_at"] = time.Now().UTC()
		fields["sync_version"] = nextVersion
		if err := tx.Model(&current).Updates(fields).Error; err != nil {
			return err
		}
		repo := *r
		repo.db = tx
		var err error
		updated, err = repo.GetChore(ctx, chore.ID, userID, chore.CircleID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *ChoreRepository) UpdateChoreFields(ctx context.Context, choreID int, fields map[string]interface{}) error {
	var chore chModel.Chore
	if err := r.db.WithContext(ctx).Select("circle_id").First(&chore, choreID).Error; err != nil {
		return err
	}
	return r.withVersion(ctx, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		fields["sync_version"] = nextVersion
		return tx.Model(&chModel.Chore{}).Where("id = ?", choreID).Updates(fields).Error
	})
}

// SetProjectChoresPrivacy aligns every chore of a project with a flip between a
// circle-wide project and an owner-only one. It is kept for callers that only know
// the boolean flag; ApplyProjectAccessChange handles every visibility, including
// projects shared with selected members.
//
// Turning a project private narrows its chores down to the owner — the only user
// who can still see them: assignees other than the owner are dropped, chores
// assigned to "Anyone" are pinned to the owner, and an assigned_to pointing at
// somebody else is moved over. Users who lose visibility get user-scoped
// tombstones, and pending notifications of affected chores are removed.
func (r *ChoreRepository) SetProjectChoresPrivacy(ctx context.Context, tx *gorm.DB, circleID int, projectID int, ownerID int, isPrivate bool) error {
	before := ProjectAccess{Visibility: pModel.ProjectVisibilityPrivate}
	after := ProjectAccess{Visibility: pModel.ProjectVisibilityCircle}
	if isPrivate {
		before, after = after, before
	}
	_, err := r.ApplyProjectAccessChange(ctx, tx, circleID, projectID, ownerID, before, after)
	return err
}

func (r *ChoreRepository) UpdateChores(c context.Context, chores []*chModel.Chore) error {
	if len(chores) == 0 {
		return nil
	}
	return r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		circleIndexes := make(map[int][]int)
		for i, ch := range chores {
			circleIndexes[ch.CircleID] = append(circleIndexes[ch.CircleID], i)
		}

		// Take counter locks in a stable order across circles.
		ids := make([]int, 0, len(circleIndexes))
		for id := range circleIndexes {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		for _, circleID := range ids {
			indexes := circleIndexes[circleID]
			startVersion, err := version.Reserve(c, tx, circleID, len(indexes))
			if err != nil {
				return err
			}
			for offset, idx := range indexes {
				chores[idx].SyncVersion = startVersion + int64(offset)
			}
		}
		// Save only the chores and their assignees. GORM cannot write label join rows,
		// which also need a user, so including labels fails the whole batch; writing
		// the project would lock it after the sync cursor.
		return tx.Omit("LabelsV2", "Project").Save(&chores).Error
	})
}

// validateChorePlacement rejects a board section the chore's project does not
// own, the same guard MoveChore applies. Without it any section id a client
// sends is persisted as-is and the chore lands on another project's board or on
// no board at all.
func validateChorePlacement(ctx context.Context, db *gorm.DB, chore *chModel.Chore) error {
	if chore.SectionID == nil {
		return nil
	}
	if chore.ProjectID == nil {
		return ErrSectionOutsideProject
	}
	var sectionCount int64
	if err := db.WithContext(ctx).Model(&pModel.ProjectSection{}).
		Where("id = ? AND project_id = ?", *chore.SectionID, *chore.ProjectID).
		Count(&sectionCount).Error; err != nil {
		return err
	}
	if sectionCount == 0 {
		return ErrSectionOutsideProject
	}
	return nil
}

// appendNewChore places newly created cards after every existing card. The
// project lock also serializes creates with board moves on PostgreSQL; SQLite
// serializes writes through the surrounding transaction.
func (r *ChoreRepository) appendNewChore(ctx context.Context, tx *gorm.DB, chore *chModel.Chore) error {
	if chore.ProjectID != nil && r.dbType == "postgres" {
		var project pModel.Project
		if err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id").Where("id = ? AND circle_id = ?", *chore.ProjectID, chore.CircleID).
			First(&project).Error; err != nil {
			return err
		}
	}
	if err := validateChorePlacement(ctx, tx, chore); err != nil {
		return err
	}
	chore.BoardPosition = 0 // Never trust a copied or client-supplied position.
	if chore.ProjectID == nil {
		return nil
	}
	var firstSection pModel.ProjectSection
	err := tx.WithContext(ctx).Where("project_id = ?", *chore.ProjectID).
		Order("position ASC, id ASC").First(&firstSection).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil // The board has not been initialized yet.
	}
	if err != nil {
		return err
	}
	if chore.SectionID == nil {
		chore.SectionID = &firstSection.ID
	}
	query := tx.WithContext(ctx).Model(&chModel.Chore{}).
		Where("project_id = ?", *chore.ProjectID)
	if *chore.SectionID == firstSection.ID {
		query = query.Where("(section_id = ? OR section_id IS NULL)", *chore.SectionID)
	} else {
		query = query.Where("section_id = ?", *chore.SectionID)
	}
	var lastPosition int
	if err := query.Select("COALESCE(MAX(board_position), 0)").Scan(&lastPosition).Error; err != nil {
		return err
	}
	chore.BoardPosition = max(0, lastPosition) + 1000
	return nil
}

func (r *ChoreRepository) CreateChore(c context.Context, chore *chModel.Chore) (int, error) {
	err := r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		if err := r.appendNewChore(c, tx, chore); err != nil {
			return err
		}
		nextVersion, err := version.Next(c, tx, chore.CircleID)
		if err != nil {
			return err
		}
		chore.SyncVersion = nextVersion
		return tx.WithContext(c).Create(chore).Error
	})
	if err != nil {
		return 0, err
	}
	return chore.ID, nil
}

// CreateChoreWithAssignees atomically creates a chore and its assignees while
// holding the destination project's lock. This prevents a concurrent project
// privacy change from missing the new chore or leaving stale foreign assignees.
func (r *ChoreRepository) CreateChoreWithAssignees(ctx context.Context, chore *chModel.Chore, assigneeIDs []int, actingUserID int) (int, error) {
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if chore.ProjectID != nil {
			query := tx.WithContext(ctx)
			if r.dbType == "postgres" {
				query = query.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			var project pModel.Project
			if err := query.Where("id = ? AND circle_id = ?", *chore.ProjectID, chore.CircleID).First(&project).Error; err != nil {
				return errors.New("project not found")
			}
			if err := access.LoadMembers(ctx, tx, &project); err != nil {
				return err
			}
			if !project.CanView(actingUserID) {
				return errors.New("project not found")
			}
			chore.IsPrivate = project.IsPrivate
			var err error
			assigneeIDs, err = constrainAssigneesToProject(chore, &project, assigneeIDs)
			if err != nil {
				return err
			}
		}
		// Checked under the project's lock so a section cannot be moved or deleted
		// between the check and the insert.
		if err := r.appendNewChore(ctx, tx, chore); err != nil {
			return err
		}

		nextVersion, err := version.Next(ctx, tx, chore.CircleID)
		if err != nil {
			return err
		}
		chore.SyncVersion = nextVersion
		if err := tx.WithContext(ctx).Omit("Project").Create(chore).Error; err != nil {
			return err
		}

		seen := make(map[int]struct{}, len(assigneeIDs))
		assignees := make([]chModel.ChoreAssignees, 0, len(assigneeIDs))
		for _, userID := range assigneeIDs {
			if _, duplicate := seen[userID]; duplicate {
				continue
			}
			seen[userID] = struct{}{}
			assignees = append(assignees, chModel.ChoreAssignees{ChoreID: chore.ID, UserID: userID})
		}
		if len(assignees) > 0 {
			if err := tx.WithContext(ctx).Create(&assignees).Error; err != nil {
				return err
			}
		}
		chore.Assignees = assignees
		return syncRotationProgress(tx.WithContext(ctx), nil, chore)
	})
	if err != nil {
		return 0, err
	}
	return chore.ID, nil
}

func (r *ChoreRepository) GetChore(c context.Context, choreID int, userID int, circleID int) (*chModel.Chore, error) {
	var chore chModel.Chore
	query := privacyJoins(r.db.WithContext(c).Model(&chModel.Chore{}), userID).
		Preload("SubTasks", "chore_id = ?", choreID).
		Preload("Assignees", preloadAssignees).
		Preload("Project").
		Preload("ThingChore").
		Preload("LabelsV2", "is_shared = ? OR created_by = ?", true, userID).
		Where("chores.id = ? AND chores.circle_id = ?", choreID, circleID).
		Where(privacyPredicate(userID))

	if err := query.First(&chore).Error; err != nil {
		return nil, err
	}
	if err := access.LoadMembers(c, r.db, chore.Project); err != nil {
		return nil, err
	}
	r.db.WithContext(c).Where("entity_type = ? AND entity_id = ?", storageModel.EntityTypeChoreAttachment, choreID).Find(&chore.Attachments)
	return &chore, nil
}

// GetChoreForSystem loads a chore with the relations the notification planner and
// realtime broadcaster need, without applying a user's visibility. Only for
// server-side work that decides recipients itself.
func (r *ChoreRepository) GetChoreForSystem(c context.Context, choreID int) (*chModel.Chore, error) {
	var chore chModel.Chore
	if err := r.db.WithContext(c).Preload("Assignees", preloadAssignees).Preload("Project").First(&chore, choreID).Error; err != nil {
		return nil, err
	}
	if err := access.LoadMembers(c, r.db, chore.Project); err != nil {
		return nil, err
	}
	return &chore, nil
}

// GetChoreLabelsForSystem is only for internal broadcasts, which redact labels
// separately for each recipient. Never return its result directly from an API.
func (r *ChoreRepository) GetChoreLabelsForSystem(ctx context.Context, choreID, circleID int) ([]lModel.Label, error) {
	var labels []lModel.Label
	err := r.db.WithContext(ctx).Model(&lModel.Label{}).
		Joins("JOIN chore_labels ON chore_labels.label_id = labels.id").
		Joins("JOIN chores ON chores.id = chore_labels.chore_id").
		Where("chores.id = ? AND chores.circle_id = ?", choreID, circleID).
		Distinct("labels.*").Find(&labels).Error
	return labels, err
}

// GetChores retrieves chores for a user in a circle, respecting privacy and optionally filtered by sync version.
// If syncOptions is nil or syncOptions.SyncVersion is nil, returns visible chores ordered by planned time or due date.
// If syncOptions.SyncVersion is set, returns only chores with sync_version > *SyncVersion, ordered by sync_version.
func (r *ChoreRepository) GetChores(c context.Context, circleID int, userID int, includeArchived bool, syncOptions *SyncOptions, includeSubtasks bool) ([]*chModel.Chore, error) {
	var chores []*chModel.Chore

	query := privacyJoins(r.db.WithContext(c).Model(&chModel.Chore{}), userID).
		Preload("Assignees", preloadAssignees).
		Preload("LabelsV2", "is_shared = ? OR created_by = ?", true, userID).
		Where("chores.circle_id = ?", circleID).
		Where(privacyPredicate(userID)).
		Group("chores.id")

	if includeSubtasks {
		query = query.Preload("SubTasks")
	}
	if !includeArchived {
		query = query.Where("chores.is_active = ?", true)
	}

	// Sync-specific filtering if provided.
	if syncOptions != nil && syncOptions.SyncVersion != nil {
		query = query.Where("chores.sync_version > ?", *syncOptions.SyncVersion).
			Order("chores.sync_version asc").
			Limit(syncOptions.Limit + 1)
	} else {
		// Normal ordering when not syncing.
		query = query.Order("COALESCE(chores.planned_for, chores.next_due_date) asc")
	}

	if err := query.Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, nil
}

// GetChoresForDigest returns userID's own active chores (assigned directly to
// them, not "Anyone" chores) across every circle in circleIDs that are either
// already overdue or due before upcomingBefore -- the candidate set for a
// daily/weekly digest. Visibility rules (private chores/projects) still apply
// via privacyJoins/privacyPredicate, same as GetChores.
func (r *ChoreRepository) GetChoresForDigest(c context.Context, userID int, circleIDs []int, upcomingBefore time.Time) ([]*chModel.Chore, error) {
	if len(circleIDs) == 0 {
		return nil, nil
	}
	var chores []*chModel.Chore
	query := privacyJoins(r.db.WithContext(c), userID).
		Preload("Project").
		Where("chores.circle_id IN ?", circleIDs).
		Where("chores.is_active = ?", true).
		Where("chores.assigned_to = ?", userID).
		Where("chores.next_due_date IS NOT NULL AND COALESCE(chores.planned_for, chores.next_due_date) < ?", upcomingBefore).
		Where("chores.on_hold = ?", false).
		Where(privacyPredicate(userID)).
		Group("chores.id").
		Order("COALESCE(chores.planned_for, chores.next_due_date) asc")

	if err := query.Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, nil
}

func (r *ChoreRepository) GetArchivedChores(c context.Context, circleID int, userID int) ([]*chModel.Chore, error) {
	var chores []*chModel.Chore
	if err := privacyJoins(r.db.WithContext(c).Model(&chModel.Chore{}), userID).
		Preload("Assignees", preloadAssignees).
		Preload("LabelsV2", "is_shared = ? OR created_by = ?", true, userID).
		Where("chores.circle_id = ?", circleID).
		Where(privacyPredicate(userID)).
		Where("is_active = ?", false).
		Group("chores.id").
		Order("next_due_date asc").
		Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, nil
}

func (r *ChoreRepository) DeleteChore(c context.Context, id int) (int64, error) {
	var tombstoneSyncVersion int64
	err := r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		var chore chModel.Chore
		if err := tx.Select("id, circle_id").First(&chore, id).Error; err != nil {
			return err
		}
		if err := version.Lock(c, tx, chore.CircleID); err != nil {
			return err
		}
		// Read it again under its lock: a concurrent delete may have won.
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id, circle_id").First(&chore, id).Error; err != nil {
			return err
		}

		if tx.Migrator().HasTable(&chModel.AssignmentRotationProgress{}) {
			if err := tx.Where("chore_id = ?", id).Delete(&chModel.AssignmentRotationProgress{}).Error; err != nil {
				return err
			}
		}
		// Delete all chore assignees
		if err := tx.Where("chore_id = ?", id).Delete(&chModel.ChoreAssignees{}).Error; err != nil {
			return err
		}
		// Delete all time sessions
		if err := tx.Where("chore_id = ?", id).Delete(&chModel.TimeSession{}).Error; err != nil {
			return err
		}
		// Delete all chore histories
		if err := tx.Where("chore_id = ?", id).Delete(&chModel.ChoreHistory{}).Error; err != nil {
			return err
		}
		// Delete all subtasks
		if err := tx.Where("chore_id = ?", id).Delete(&stModel.SubTask{}).Error; err != nil {
			return err
		}
		// Delete all chore labels
		if err := tx.Where("chore_id = ?", id).Delete(&chModel.ChoreLabels{}).Error; err != nil {
			return err
		}
		// Delete all storage files associated with the chore
		if err := tx.Where("entity_type = ? AND entity_id = ?", storageModel.EntityTypeChoreDescription, id).Delete(&storageModel.StorageFile{}).Error; err != nil {
			return err
		}
		if err := tx.Where("entity_type = ? AND entity_id = ?", storageModel.EntityTypeChoreAttachment, id).Delete(&storageModel.StorageFile{}).Error; err != nil {
			return err
		}
		// Delete the chore itself
		if err := tx.Delete(&chModel.Chore{}, id).Error; err != nil {
			return err
		}
		// Record tombstone so clients can remove it during sync
		tombstoneVersion, err := r.insertTombstone(c, tx, chore.CircleID, id)
		if err != nil {
			return err
		}
		tombstoneSyncVersion = tombstoneVersion
		return nil
	})
	if err != nil {
		return 0, err
	}
	return tombstoneSyncVersion, nil
}

func (r *ChoreRepository) SoftDelete(c context.Context, id int, userID int, circleID int) error {
	return r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		return tx.Model(&chModel.Chore{}).Where("id = ? AND created_by = ? AND circle_id = ?", id, userID, circleID).Updates(map[string]interface{}{
			"is_active":    false,
			"sync_version": nextVersion,
		}).Error
	})
}

// ErrAlreadyPendingApproval means the completion was already submitted and is
// waiting for an approver. A second submission would leave an extra pending
// history entry behind, because approving or rejecting settles only one.
var ErrAlreadyPendingApproval = errors.New("chore is already pending approval")

func (r *ChoreRepository) SetChorePendingApproval(c context.Context, chore *chModel.Chore, note *string, userID int, completedDate *time.Time) error {
	if chore.Status == chModel.ChoreStatusPendingApproval {
		return ErrAlreadyPendingApproval
	}
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		// Look for existing chore history with start or pause status. Find avoids
		// logging the expected no-row case as an error.
		var existingHistory chModel.ChoreHistory
		result := tx.Where("chore_id = ? AND status = ? ",
			chore.ID, chModel.ChoreHistoryStatusStarted).
			Order("id").
			Limit(1).
			Find(&existingHistory)
		if result.Error != nil {
			return result.Error
		}

		var ch *chModel.ChoreHistory
		switch {
		case result.RowsAffected > 0:
			// Update existing history record to mark as pending approval
			existingHistory.PerformedAt = completedDate
			existingHistory.CompletedBy = userID // not whoever started the timer
			existingHistory.Note = note
			existingHistory.Status = chModel.ChoreHistoryStatusPendingApproval
			ch = &existingHistory
		default:
			// Create a new chore history record
			ch = &chModel.ChoreHistory{
				ChoreID:     chore.ID,
				PerformedAt: completedDate,
				CompletedBy: userID,
				AssignedTo:  chore.AssignedTo,
				DueDate:     chore.NextDueDate,
				Note:        note,
				Status:      chModel.ChoreHistoryStatusPendingApproval,
			}
		}

		var rotationProgress chModel.AssignmentRotationProgress
		if err := tx.Where("chore_id = ?", chore.ID).First(&rotationProgress).Error; err == nil {
			ch.RotationProgress = copyRotationProgress(&rotationProgress)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		ch.SyncVersion = nextVersion
		if err := tx.Save(ch).Error; err != nil {
			return err
		}

		// Set chore status to pending approval
		if err := finishOccurrence(tx, chore, map[string]interface{}{
			"status":       chModel.ChoreStatusPendingApproval,
			"sync_version": nextVersion,
		}); err != nil {
			return err
		}

		// if there is any time session associated with the chore, mark them as finished:
		var timeSessions []*chModel.TimeSession
		tx.Model(&chModel.TimeSession{}).Where("chore_id = ? AND status < ?", chore.ID, chModel.TimeSessionStatusCompleted).Find(&timeSessions)
		if len(timeSessions) != 0 {
			for _, session := range timeSessions {
				session.Finish(userID)
			}
			if err := tx.Save(&timeSessions).Error; err != nil {
				return err
			}
		}

		return nil
	})
}

// setNextScheduleUpdates decides how a chore continues after it has been
// completed, approved or skipped: recurring chores move to the next assignee,
// trigger chores are archived, always chores stay active and one-time chores
// are archived.
func setNextScheduleUpdates(choreUpdates map[string]interface{}, chore *chModel.Chore, dueDate *time.Time, nextAssignedTo *int) {
	choreUpdates["planned_for"] = nil
	switch {
	case dueDate != nil:
		choreUpdates["assigned_to"] = nextAssignedTo
	case chore.FrequencyType == "trigger":
		// In case of trigger frequency type we need to still set the next assigned but need the task archived.
		choreUpdates["assigned_to"] = nextAssignedTo
		choreUpdates["is_active"] = false
	case chore.FrequencyType == "always":
		// Always chores have no due date but stay active and available immediately after completion.
		choreUpdates["assigned_to"] = nextAssignedTo
	default:
		// one time task
		choreUpdates["is_active"] = false
	}
}

// ErrChoreChanged means the chore was changed after the caller read it.
var ErrChoreChanged = errors.New("chore has changed")

// finishOccurrence updates the chore only if it is still the revision the caller
// read. Of two requests completing, approving or skipping the same occurrence, one
// wins and the other rolls back, so points and history are only written once.
func finishOccurrence(tx *gorm.DB, chore *chModel.Chore, updates map[string]interface{}) error {
	result := tx.Model(&chModel.Chore{}).Where("id = ? AND sync_version = ?", chore.ID, chore.SyncVersion).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrChoreChanged
	}
	return nil
}

// completionLimitReached reports whether a chore has met its lifetime
// completion limit. The count is derived from history and must be read inside
// the completing transaction, after the new history row is written: reading it
// earlier lets two concurrent completions both see one slot left and both
// schedule a next occurrence.
func completionLimitReached(tx *gorm.DB, chore *chModel.Chore) (bool, error) {
	limit := chore.FrequencyMetadataV2.CompletionLimit()
	if limit == nil {
		return false, nil
	}
	count, err := countCompletions(tx, chore.ID)
	if err != nil {
		return false, err
	}
	return count >= *limit, nil
}

// countCompletions is the number of times a chore was really completed: skips,
// misses, reschedules and unapproved completions do not count.
func countCompletions(db *gorm.DB, choreID int) (int, error) {
	var count int64
	err := db.Model(&chModel.ChoreHistory{}).
		Where("chore_id = ? AND status = ?", choreID, chModel.ChoreHistoryStatusCompleted).
		Count(&count).Error
	return int(count), err
}

func (r *ChoreRepository) CountCompletions(c context.Context, choreID int) (int, error) {
	return countCompletions(r.db.WithContext(c), choreID)
}

// finishCompletion runs inside the completion or approval transaction. Subtasks
// sync with their parent, so the chore's new version covers the reset too.
func (r *ChoreRepository) finishCompletion(ctx context.Context, tx *gorm.DB, chore *chModel.Chore) error {
	if chore.FrequencyType != chModel.FrequencyTypeOnce {
		// Unticking a subtask leaves the author recorded until the next occurrence.
		if err := tx.Model(&stModel.SubTask{}).
			Where("chore_id = ? AND (completed_at IS NOT NULL OR completed_by <> 0)", chore.ID).
			Updates(map[string]any{"completed_at": nil, "completed_by": nil}).Error; err != nil {
			return err
		}
	}
	return r.applyCompletionActions(ctx, tx, chore)
}

func (r *ChoreRepository) ApproveChore(c context.Context, chore *chModel.Chore, adminUserID int, dueDate *time.Time, nextAssignedTo *int, applyPoints bool) error {
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		// Get the latest history entry that's pending approval and update it to completed
		var history chModel.ChoreHistory
		err := tx.Where("chore_id = ? AND status = ?", chore.ID, chModel.ChoreHistoryStatusPendingApproval).
			Order("performed_at desc").
			First(&history).Error
		if err != nil {
			return err
		}

		// Update status to completed
		history.Status = chModel.ChoreHistoryStatusCompleted
		history.SyncVersion = nextVersion

		// Update UserCircle Points if applicable
		if applyPoints && chore.Points != nil && *chore.Points > 0 {
			history.Points = chore.Points
			if err := tx.Model(&cModel.UserCircle{}).Where("user_id = ? AND circle_id = ?", history.CompletedBy, chore.CircleID).Update("points", gorm.Expr("points + ?", chore.Points)).Error; err != nil {
				return err
			}
		}

		// Save the updated history
		if err := tx.Save(&history).Error; err != nil {
			return err
		}

		// Decided here, not in the handler: the count has to include the
		// history row just marked completed.
		reached, err := completionLimitReached(tx, chore)
		if err != nil {
			return err
		}
		if reached {
			dueDate = nil
		}
		nextAssignedTo, beforeProgress, err := nextConfiguredAssignee(tx, chore, dueDate, nextAssignedTo, true)
		if err != nil {
			return err
		}
		if history.RotationProgress == nil {
			history.RotationProgress = beforeProgress
			if err := tx.Save(&history).Error; err != nil {
				return err
			}
		}

		choreUpdates := map[string]interface{}{}
		choreUpdates["next_due_date"] = dueDate
		choreUpdates["status"] = chModel.ChoreStatusNoStatus
		choreUpdates["sync_version"] = nextVersion

		setNextScheduleUpdates(choreUpdates, chore, dueDate, nextAssignedTo)

		// Perform the update operation once, using the prepared updates map.
		if err := finishOccurrence(tx, chore, choreUpdates); err != nil {
			return err
		}

		return r.finishCompletion(c, tx, chore)
	})
}

func (r *ChoreRepository) RejectChore(c context.Context, choreID int, circleID int, rejectionNote *string) error {
	return r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		// Reset chore status to normal
		if err := tx.Model(&chModel.Chore{}).Where("id = ? AND circle_id = ?", choreID, circleID).Updates(map[string]interface{}{
			"status":       chModel.ChoreStatusNoStatus,
			"sync_version": nextVersion,
		}).Error; err != nil {
			return err
		}

		// Get the latest pending approval history entry and mark it as rejected
		var history chModel.ChoreHistory
		err := tx.Where("chore_id = ? AND status = ?", choreID, chModel.ChoreHistoryStatusPendingApproval).
			Order("performed_at desc").
			First(&history).Error
		if err != nil {
			return err
		}

		// Update status to rejected
		history.Status = chModel.ChoreHistoryStatusRejected
		history.SyncVersion = nextVersion

		// Save the updated history
		if err := tx.Save(&history).Error; err != nil {
			return err
		}

		return nil
	})
}

func (r *ChoreRepository) CompleteChore(c context.Context, chore *chModel.Chore, note *string, userID int, dueDate *time.Time, completedDate *time.Time, nextAssignedTo *int, applyPoints bool) error {
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		// Look for existing chore history with start or pause status. Find avoids
		// logging the expected no-row case as an error.
		var existingHistory chModel.ChoreHistory
		result := tx.Where("chore_id = ? AND status = ? ",
			chore.ID, chModel.ChoreHistoryStatusStarted).
			Order("id").
			Limit(1).
			Find(&existingHistory)
		if result.Error != nil {
			return result.Error
		}

		var ch *chModel.ChoreHistory
		switch {
		case result.RowsAffected > 0:
			// Update existing history record
			existingHistory.PerformedAt = completedDate
			existingHistory.CompletedBy = userID // not whoever started the timer
			existingHistory.Note = note
			existingHistory.Status = chModel.ChoreHistoryStatusCompleted
			ch = &existingHistory
		default:
			// Create a new chore history record
			ch = &chModel.ChoreHistory{
				ChoreID:     chore.ID,
				PerformedAt: completedDate,
				CompletedBy: userID,
				AssignedTo:  chore.AssignedTo,
				DueDate:     chore.NextDueDate,
				Note:        note,
				Status:      chModel.ChoreHistoryStatusCompleted,
			}
		}

		// Update UserCirclee Points :
		if applyPoints && chore.Points != nil && *chore.Points > 0 {
			ch.Points = chore.Points
			if err := tx.Model(&cModel.UserCircle{}).Where("user_id = ? AND circle_id = ?", userID, chore.CircleID).Update("points", gorm.Expr("points + ?", chore.Points)).Error; err != nil {
				return err
			}
		}
		ch.SyncVersion = nextVersion
		if err := tx.Save(ch).Error; err != nil {
			return err
		}

		// Decided here, not in the handler: the count has to include the
		// history row written just above.
		reached, err := completionLimitReached(tx, chore)
		if err != nil {
			return err
		}
		if reached {
			dueDate = nil
		}
		nextAssignedTo, beforeProgress, err := nextConfiguredAssignee(tx, chore, dueDate, nextAssignedTo, true)
		if err != nil {
			return err
		}
		ch.RotationProgress = beforeProgress
		if err := tx.Save(ch).Error; err != nil {
			return err
		}

		choreUpdates := map[string]interface{}{}
		choreUpdates["next_due_date"] = dueDate
		choreUpdates["status"] = chModel.ChoreStatusNoStatus
		choreUpdates["sync_version"] = nextVersion

		setNextScheduleUpdates(choreUpdates, chore, dueDate, nextAssignedTo)

		// Perform the update operation once, using the prepared updates map.
		if err := finishOccurrence(tx, chore, choreUpdates); err != nil {
			return err
		}

		// if there is any time session associated with the chore, mark them as finished:
		var timeSessions []*chModel.TimeSession
		tx.Model(&chModel.TimeSession{}).Where("chore_id = ? AND status < ?", chore.ID, chModel.TimeSessionStatusCompleted).Find(&timeSessions)
		if len(timeSessions) != 0 {
			for _, session := range timeSessions {
				session.Finish(userID)
			}
			if err := tx.Save(&timeSessions).Error; err != nil {
				return err
			}
		}

		return r.finishCompletion(c, tx, chore)
	})
}

func (r *ChoreRepository) SkipChore(c context.Context, chore *chModel.Chore, userID int, dueDate *time.Time, nextAssignedTo *int, skippedAt *time.Time) error {
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		nextAssignedTo, beforeProgress, err := nextConfiguredAssignee(tx, chore, dueDate, nextAssignedTo, false)
		if err != nil {
			return err
		}
		choreUpdates := map[string]interface{}{}
		choreUpdates["next_due_date"] = dueDate
		choreUpdates["status"] = chModel.ChoreStatusNoStatus
		choreUpdates["sync_version"] = nextVersion

		setNextScheduleUpdates(choreUpdates, chore, dueDate, nextAssignedTo)

		// Look for existing chore history with start or pause status
		var existingHistory chModel.ChoreHistory
		err = tx.Where("chore_id = ? AND status = ? ",
			chore.ID, chModel.ChoreHistoryStatusStarted).
			First(&existingHistory).Error

		var ch *chModel.ChoreHistory
		effectiveSkippedAt := time.Now().UTC()
		if skippedAt != nil {
			effectiveSkippedAt = skippedAt.UTC()
		}

		switch {
		case err == nil && existingHistory.PerformedAt != nil:
			// Update existing history record
			existingHistory.PerformedAt = &effectiveSkippedAt
			existingHistory.Note = nil
			existingHistory.Status = chModel.ChoreHistoryStatusSkipped
			ch = &existingHistory
		case errors.Is(err, gorm.ErrRecordNotFound):
			// Create a new chore history record for the skipped chore
			ch = &chModel.ChoreHistory{
				ChoreID:     chore.ID,
				PerformedAt: &effectiveSkippedAt,
				CompletedBy: userID,
				AssignedTo:  chore.AssignedTo,
				DueDate:     chore.NextDueDate,
				Note:        nil,
				Status:      chModel.ChoreHistoryStatusSkipped,
			}
		default:
			return err
		}

		ch.SyncVersion = nextVersion
		ch.RotationProgress = beforeProgress
		// Perform the update operation once, using the prepared updates map.
		if err := finishOccurrence(tx, chore, choreUpdates); err != nil {
			return err
		}

		if err := tx.Save(ch).Error; err != nil {
			return err
		}

		// if there is any time session associated with the chore, mark them as finished:
		var timeSessions []*chModel.TimeSession
		tx.Model(&chModel.TimeSession{}).Where("chore_id = ? AND status < ?", chore.ID, chModel.TimeSessionStatusCompleted).Find(&timeSessions)
		if len(timeSessions) != 0 {
			for _, session := range timeSessions {
				session.Finish(userID)
			}
			if err := tx.Save(&timeSessions).Error; err != nil {
				return err
			}
		}

		return nil
	})
}

func (r *ChoreRepository) GetChoreHistory(c context.Context, choreID int) ([]*chModel.ChoreHistory, error) {
	var histories []*chModel.ChoreHistory
	if err := r.db.WithContext(c).
		Table("chore_histories").
		Select("chore_histories.*, time_sessions.duration").
		Joins("LEFT JOIN time_sessions ON chore_histories.id = time_sessions.chore_history_id").
		Where("chore_histories.chore_id = ?", choreID).
		Order("chore_histories.updated_at desc").
		Find(&histories).Error; err != nil {
		return nil, err
	}
	return histories, nil
}
func (r *ChoreRepository) GetChoreHistoryWithLimit(c context.Context, choreID int, limit int) ([]*chModel.ChoreHistory, error) {
	var histories []*chModel.ChoreHistory
	if err := r.db.WithContext(c).
		Table("chore_histories").
		Select("chore_histories.*, time_sessions.duration").
		Joins("LEFT JOIN time_sessions ON chore_histories.id = time_sessions.chore_history_id").
		Where("chore_histories.chore_id = ?", choreID).
		Order("chore_histories.performed_at desc").
		Limit(limit).
		Find(&histories).Error; err != nil {
		return nil, err
	}
	return histories, nil
}

func (r *ChoreRepository) GetChoreHistoryByID(c context.Context, choreID int, historyID int) (*chModel.ChoreHistory, error) {
	var history chModel.ChoreHistory
	if err := r.db.WithContext(c).Where("id = ? and chore_id = ? ", historyID, choreID).First(&history).Error; err != nil {
		return nil, err
	}
	return &history, nil
}

func (r *ChoreRepository) CreateChoreHistory(c context.Context, history *chModel.ChoreHistory) error {
	// Get the circle_id from the associated chore
	var chore chModel.Chore
	if err := r.db.WithContext(c).Select("circle_id").First(&chore, history.ChoreID).Error; err != nil {
		return fmt.Errorf("failed to get chore for history creation: %w", err)
	}

	// Allocate sync version for this history
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		history.SyncVersion = nextVersion
		return tx.Create(history).Error
	})
}

func (r *ChoreRepository) UpdateChoreHistory(c context.Context, history *chModel.ChoreHistory) error {
	// Get the circle_id from the associated chore
	var chore chModel.Chore
	if err := r.db.WithContext(c).Select("circle_id").First(&chore, history.ChoreID).Error; err != nil {
		return fmt.Errorf("failed to get chore for history update: %w", err)
	}

	// Every history update must get a fresh sync version so it is visible to sync clients.
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		history.SyncVersion = nextVersion

		return tx.Save(history).Error
	})
}

func (r *ChoreRepository) UpdateLatestChoreHistory(c context.Context, choreID int, updates map[string]interface{}) error {
	var chore chModel.Chore
	if err := r.db.WithContext(c).Select("circle_id").First(&chore, choreID).Error; err != nil {
		return fmt.Errorf("failed to get chore for latest history update: %w", err)
	}
	return r.withVersion(c, chore.CircleID, func(tx *gorm.DB, nextVersion int64) error {
		updates["sync_version"] = nextVersion

		// get the latest chore history for the given chore ID
		var latestHistory chModel.ChoreHistory
		if err := tx.Where("chore_id = ?", choreID).Order("created_at desc").First(&latestHistory).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("no history found for chore ID %d", choreID)
			}
			return err
		}
		// Update the latest history with the provided updates
		if err := tx.Model(&latestHistory).Updates(updates).Error; err != nil {
			return fmt.Errorf("failed to update latest chore history: %w", err)
		}
		return nil
	})
}

func (r *ChoreRepository) DeleteChoreHistory(c context.Context, historyID int, circleID int) error {
	// create transaction and delete all the chore timer associated with the chore history then delete the chore history
	return r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		// Allocate next sync version within the transaction for atomicity
		nextVersion, err := version.Next(c, tx, circleID)
		if err != nil {
			return err
		}

		if err := tx.WithContext(c).Where("chore_history_id = ?", historyID).Delete(&chModel.TimeSession{}).Error; err != nil {
			return fmt.Errorf("failed to delete chore time sessions: %w", err)
		}
		// Now delete the chore history
		if err := tx.WithContext(c).Delete(&chModel.ChoreHistory{}, historyID).Error; err != nil {
			return fmt.Errorf("failed to delete chore history: %w", err)
		}
		// Record tombstone so clients can remove it during sync
		return tx.WithContext(c).Create(&syncModel.Tombstone{
			CircleID:    circleID,
			EntityType:  syncModel.EntityTypeChoreHistory,
			EntityID:    historyID,
			SyncVersion: nextVersion,
		}).Error
	})
}

func (r *ChoreRepository) UpdateChoreAssignees(c context.Context, assignees []*chModel.ChoreAssignees) error {
	return r.db.WithContext(c).Save(&assignees).Error
}

func (r *ChoreRepository) DeleteChoreAssignees(c context.Context, choreAssignees []*chModel.ChoreAssignees) error {
	return r.db.WithContext(c).Delete(&choreAssignees).Error
}

func (r *ChoreRepository) GetChoreAssignees(c context.Context, choreID int) ([]*chModel.ChoreAssignees, error) {
	var assignees []*chModel.ChoreAssignees
	if err := r.db.WithContext(c).Find(&assignees, "chore_id = ?", choreID).Error; err != nil {
		return nil, err
	}
	return assignees, nil
}

func (r *ChoreRepository) RemoveChoreAssigneeByCircleID(c context.Context, userID int, circleID int) error {
	return r.db.WithContext(c).Where("user_id = ? AND chore_id IN (SELECT id FROM chores WHERE circle_id = ? and created_by != ?)", userID, circleID, userID).Delete(&chModel.ChoreAssignees{}).Error
}

// func (r *ChoreReposity) GetOverdueChoresForNotification(c context.Context, overdueDuration time.Duration, everyDuration time.Duration, untilDuration time.Duration) ([]*chModel.Chore, error) {
// 	var chores []*chModel.Chore
// 	query := r.db.Debug().WithContext(c).Table("chores").Select("chores.*, MAX(n.created_at) as max_notification_created_at").Joins("left join notifications n on n.chore_id = chores.id and n.scheduled_for = chores.next_due_date and n.type = 2")
// 	if err := query.Where("chores.is_active = ? and chores.notification = ? and chores.next_due_date < ? and chores.next_due_date > ?", true, true, time.Now().UTC().Add(overdueDuration).UTC(), time.Now().Add(untilDuration).UTC()).Where(readJSONBooleanField(r.dbType, "chores.notification_meta", "nagging")).Having("MAX(n.created_at) is null or MAX(n.created_at) < ?", time.Now().Add(everyDuration).UTC()).Group("chores.id").Find(&chores).Error; err != nil {
// 		return nil, err
// 	}
// 	return chores, nil
// }

func (r *ChoreRepository) GetOverdueChoresForNotification(c context.Context, overdueFor time.Duration, everyDuration time.Duration, untilDuration time.Duration) ([]*chModel.Chore, error) {
	var chores []*chModel.Chore
	now := time.Now().UTC()
	overdueTime := now.Add(-overdueFor)
	everyTime := now.Add(-everyDuration)
	untilTime := now.Add(-untilDuration)

	query := r.db.Debug().WithContext(c).
		Table("chores").
		Preload("Project").
		Select("chores.*, MAX(n.created_at) as max_notification_created_at").
		Joins("left join notifications n on n.chore_id = chores.id and n.type = 2").
		Where("chores.is_active = ? AND chores.notification = ? AND COALESCE(chores.planned_for, chores.next_due_date) < ? AND COALESCE(chores.planned_for, chores.next_due_date) > ?", true, true, overdueTime, untilTime).
		Where(readJSONBooleanField(r.dbType, "chores.notification_meta", "nagging")).
		Group("chores.id").
		Having("MAX(n.created_at) IS NULL OR MAX(n.created_at) < ?", everyTime)

	if err := query.Find(&chores).Error; err != nil {
		return nil, err
	}

	return chores, nil
}

// a predue notfication is a notification send before the due date in 6 hours, 3 hours :
func (r *ChoreRepository) GetPreDueChoresForNotification(c context.Context, preDueDuration time.Duration, everyDuration time.Duration) ([]*chModel.Chore, error) {
	var chores []*chModel.Chore
	query := r.db.WithContext(c).Table("chores").Preload("Project").Select("chores.*, MAX(n.created_at) as max_notification_created_at").Joins("left join notifications n on n.chore_id = chores.id and n.scheduled_for = COALESCE(chores.planned_for, chores.next_due_date) and n.type = 3")
	if err := query.Where("chores.is_active = ? and chores.notification = ? and COALESCE(chores.planned_for, chores.next_due_date) > ? and COALESCE(chores.planned_for, chores.next_due_date) < ?", true, true, time.Now().UTC(), time.Now().UTC().Add(everyDuration*2)).Where(readJSONBooleanField(r.dbType, "chores.notification_meta", "predue")).Having("MAX(n.created_at) is null or MAX(n.created_at) < ?", time.Now().UTC().Add(everyDuration)).Group("chores.id").Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, nil
}

func readJSONBooleanField(dbType string, columnName string, fieldName string) clause.Expr {
	if dbType == "postgres" {
		return gorm.Expr("("+columnName+"::json->>?)::boolean", fieldName)
	}
	return gorm.Expr("JSON_EXTRACT("+columnName+", ?)", "$."+fieldName)
}

func (r *ChoreRepository) SetDueDate(c context.Context, choreID int, dueDate time.Time) error {
	return r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		var chore chModel.Chore
		if err := tx.Select("circle_id").First(&chore, choreID).Error; err != nil {
			return err
		}
		nextVersion, err := version.Next(c, tx, chore.CircleID)
		if err != nil {
			return err
		}
		return tx.Model(&chModel.Chore{}).Where("id = ?", choreID).Updates(map[string]interface{}{
			"next_due_date": dueDate,
			"planned_for":   nil,
			"is_active":     true,
			"sync_version":  nextVersion,
		}).Error
	})
}

func (r *ChoreRepository) SetDueDateIfNotExisted(c context.Context, choreID int, dueDate time.Time) error {
	return r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		var chore chModel.Chore
		if err := tx.Select("circle_id").First(&chore, choreID).Error; err != nil {
			return err
		}
		nextVersion, err := version.Next(c, tx, chore.CircleID)
		if err != nil {
			return err
		}
		return tx.Model(&chModel.Chore{}).Where("id = ? and (next_due_date is null or is_active = ?)", choreID, false).Updates(map[string]interface{}{
			"next_due_date": dueDate,
			"planned_for":   nil,
			"is_active":     true,
			"sync_version":  nextVersion,
		}).Error
	})
}

func (r *ChoreRepository) GetChoreDetailByID(c context.Context, choreID int, circleID int, userID int) (*chModel.ChoreDetail, error) {
	var choreDetail chModel.ChoreDetail
	if err := privacyJoins(r.db.WithContext(c).Table("chores"), userID).
		Preload("Subtasks").
		Preload("Assignees", preloadAssignees).
		Select(`
        chores.id, 
        chores.name,
		chores.description, 
        chores.frequency_type, 
        chores.next_due_date,
        chores.planned_for,
        chores.updated_at,
        chores.assigned_to,
        chores.created_by,
		chores.priority,
		chores.completion_window,
		chores.status,
		chores.is_active,
		chores.circle_id,
		chores.is_private,
		chores.assign_strategy,
		chores.project_id,
		chores.sync_version,
		chores.on_hold,
		chores.on_hold_until,
		CAST(MAX(time_sessions.duration) AS INTEGER) as duration,
		time_sessions.start_time as start_time,
		time_sessions.updated_at as timer_updated_at,
        recent_history.last_completed_date,
		recent_history.last_assigned_to,
		recent_history.notes,
        recent_history.last_completed_by as last_completed_by,
        COUNT(chore_histories.id) as total_completed`).
		Joins("LEFT JOIN chore_histories ON chores.id = chore_histories.chore_id").
		Joins(`LEFT JOIN (
        SELECT
            chore_id,
            assigned_to AS last_assigned_to,
            performed_at AS last_completed_date,
			completed_by AS last_completed_by,
			notes

        FROM chore_histories
        WHERE (chore_id, performed_at) IN (
            SELECT chore_id, MAX(performed_at)
            FROM chore_histories
            WHERE status IN (1, 2, 3, 4)
            GROUP BY chore_id
        )
        AND status IN (1, 2, 3, 4)
    ) AS recent_history ON chores.id = recent_history.chore_id`).
		Joins("LEFT JOIN time_sessions ON chores.id = time_sessions.chore_id AND time_sessions.status < ?", chModel.TimeSessionStatusCompleted).
		Where("chores.id = ? AND chores.circle_id = ?", choreID, circleID).
		Where(privacyPredicate(userID)).
		Group("chores.id, recent_history.last_completed_date, recent_history.last_assigned_to, recent_history.last_completed_by, recent_history.notes, time_sessions.start_time, time_sessions.updated_at").
		First(&choreDetail).Error; err != nil {
		return nil, err
	}
	completed, err := r.CountCompletions(c, choreID)
	if err != nil {
		return nil, err
	}
	choreDetail.CompletedCount = completed
	r.db.WithContext(c).Where("entity_type = ? AND entity_id = ?", storageModel.EntityTypeChoreAttachment, choreID).Find(&choreDetail.Attachments)
	return &choreDetail, nil
}

func (r *ChoreRepository) ArchiveChore(c context.Context, choreID int, userID int, circleID int) error {
	return r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		result := tx.Model(&chModel.Chore{}).Where("id = ? AND created_by = ? AND circle_id = ?", choreID, userID, circleID).Updates(map[string]interface{}{
			"is_active":    false,
			"sync_version": nextVersion,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errors.New("chore not found or not authorized")
		}
		return nil
	})
}

func (r *ChoreRepository) UnarchiveChore(c context.Context, choreID int, userID int, circleID int) error {
	return r.unarchiveChore(c, choreID, userID, circleID, map[string]interface{}{})
}

// UnarchiveAndRestartChore unarchives a finished chore together with the
// schedule it continues on.
func (r *ChoreRepository) UnarchiveAndRestartChore(c context.Context, choreID int, userID int, circleID int, metadata *chModel.FrequencyMetadata, dueDate *time.Time) error {
	return r.unarchiveChore(c, choreID, userID, circleID, map[string]interface{}{
		"frequency_meta_v2": metadata,
		"next_due_date":     dueDate,
		"planned_for":       nil,
	})
}

func (r *ChoreRepository) unarchiveChore(c context.Context, choreID int, userID int, circleID int, updates map[string]interface{}) error {
	return r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		updates["is_active"] = true
		updates["sync_version"] = nextVersion
		result := tx.Model(&chModel.Chore{}).Where("id = ? AND created_by = ? AND circle_id = ?", choreID, userID, circleID).Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errors.New("chore not found or not authorized")
		}
		return nil
	})
}

func (r *ChoreRepository) GetChoresHistoryByUserID(c context.Context, userID int, circleID int, days int, includeCircle bool) ([]*chModel.ChoreHistory, error) {

	var chores []*chModel.ChoreHistory
	since := time.Now().UTC().AddDate(0, 0, days*-1)
	query := r.db.WithContext(c).
		Table("chore_histories").
		Select("chore_histories.*, circles.id as circle_id, time_sessions.duration, time_sessions.start_time, time_sessions.updated_at as timer_updated_at").
		Joins("LEFT JOIN chores ON chore_histories.chore_id = chores.id").
		Joins("LEFT JOIN circles ON chores.circle_id = circles.id").
		Joins("LEFT JOIN time_sessions ON chore_histories.id = time_sessions.chore_history_id")
	query = privacyJoins(query, userID).
		Where("circles.id = ? AND chore_histories.updated_at > ?", circleID, since).
		Where(privacyPredicate(userID)).
		Order("chore_histories.performed_at desc, chore_histories.updated_at desc")

	if !includeCircle {
		query = query.Where("chore_histories.completed_by = ?", userID)
	}

	if err := query.Find(&chores).Error; err != nil {
		return nil, err
	}
	return chores, nil
}

func (r *ChoreRepository) UpdateChoreStatus(c context.Context, choreID int, status chModel.Status, circleID int) (int64, error) {
	var v int64
	err := r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		v = nextVersion
		result := tx.Model(&chModel.Chore{}).Where("id = ? AND circle_id = ?", choreID, circleID).Updates(map[string]interface{}{
			"status":       status,
			"sync_version": nextVersion,
		})
		return result.Error
	})
	return v, err
}

func (r *ChoreRepository) GetActiveTimeSession(c context.Context, choreID int) (*chModel.TimeSession, error) {
	var session chModel.TimeSession
	if err := r.db.WithContext(c).Where("chore_id = ? AND status < 2", choreID).First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil // No active session found
		}
		return nil, err
	}
	return &session, nil
}

func (r *ChoreRepository) CreateTimeSession(c context.Context, chore *chModel.Chore, userID int) (*chModel.TimeSession, error) {
	log := logging.FromContext(c)
	var timeSession *chModel.TimeSession
	err := r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		syncVersion, err := version.Next(c, tx, chore.CircleID)
		if err != nil {
			return fmt.Errorf("failed to allocate sync version: %w", err)
		}
		ch := &chModel.ChoreHistory{
			ChoreID:     chore.ID,
			CompletedBy: userID,
			AssignedTo:  chore.AssignedTo,
			DueDate:     chore.NextDueDate,
			Status:      chModel.ChoreHistoryStatusStarted,
			SyncVersion: syncVersion,
		}

		if err := tx.Create(ch).Error; err != nil {
			log.Errorf("Failed to create chore history: %v", err)
			return err
		}

		ts := &chModel.TimeSession{
			ChoreID:        chore.ID,
			ChoreHistoryID: ch.ID,
		}
		ts.Start(userID)
		if err := tx.Create(ts).Error; err != nil {
			log.Errorf("Failed to create time session: %v", err)
			return err
		}
		timeSession = ts
		return nil
	})
	return timeSession, err
}

func (r *ChoreRepository) UpdateTimeSession(c context.Context, session *chModel.TimeSession) error {
	return r.db.WithContext(c).Save(session).Error
}

func (r *ChoreRepository) CompleteTimeSession(c context.Context, session *chModel.TimeSession, chore *chModel.Chore, userID int) error {
	log := logging.FromContext(c)
	return r.db.WithContext(c).Transaction(func(tx *gorm.DB) error {
		session.Finish(userID)
		if err := tx.Save(session).Error; err != nil {
			log.Errorf("Failed to complete time session: %v", err)
			return err
		}
		return nil
	})

}

func (r *ChoreRepository) GetTimeSessionsByChoreID(c context.Context, choreID int, choreHistoryId *int) (*chModel.TimeSession, error) {
	var session *chModel.TimeSession

	if choreHistoryId != nil {
		// Get sessions for specific chore history ID
		if err := r.db.WithContext(c).Where("chore_id = ? AND chore_history_id = ?", choreID, *choreHistoryId).Find(&session).Error; err != nil {
			return nil, err
		}
	} else {
		// Get sessions for the most recent chore history (based on due_date)
		query := r.db.WithContext(c).
			Table("time_sessions").
			Select("time_sessions.*").
			Joins("LEFT JOIN chore_histories ON time_sessions.chore_history_id = chore_histories.id").
			Where("time_sessions.chore_id = ?", choreID).
			Order("chore_histories.due_date DESC")

		if err := query.Find(&session).Error; err != nil {
			return nil, err
		}
	}

	return session, nil
}

func (r *ChoreRepository) GetTimeSessionByID(c context.Context, sessionID int) (*chModel.TimeSession, error) {
	var session chModel.TimeSession
	if err := r.db.WithContext(c).First(&session, sessionID).Error; err != nil {
		return nil, err
	}
	return &session, nil
}

func (r *ChoreRepository) UpdateTimeSessionData(c context.Context, session *chModel.TimeSession) error {
	// Recalculate duration based on pause log
	session.Duration = 0
	for _, entry := range session.PauseLog {
		if entry.Duration > 0 {
			session.Duration += entry.Duration
		}
	}

	session.UpdateAt = time.Now().UTC()
	return r.db.WithContext(c).Save(session).Error
}

// DeleteTimeSession returns a new chore version only when removing the
// timer also changed the chore's status.
func (r *ChoreRepository) DeleteTimeSession(ctx context.Context, sessionID, choreID, circleID int) (int64, error) {
	var choreVersion int64
	err := r.withVersion(ctx, circleID, func(tx *gorm.DB, v int64) error {
		// Completion takes the same cursor lock before converting a started history.
		var session chModel.TimeSession
		if err := tx.Select("time_sessions.id", "time_sessions.chore_history_id").
			Joins("JOIN chores ON chores.id = time_sessions.chore_id").
			Where("time_sessions.chore_id = ? AND chores.circle_id = ?", choreID, circleID).
			First(&session, sessionID).Error; err != nil {
			return err
		}
		if err := tx.Delete(&session).Error; err != nil {
			return err
		}
		deleted := tx.Where("id = ? AND chore_id = ? AND status = ?", session.ChoreHistoryID, choreID, chModel.ChoreHistoryStatusStarted).
			Delete(&chModel.ChoreHistory{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected == 0 {
			// The history survives, but its joined duration changed.
			return tx.Model(&chModel.ChoreHistory{}).
				Where("id = ? AND chore_id = ?", session.ChoreHistoryID, choreID).
				UpdateColumn("sync_version", v).Error
		}
		if err := tx.Create(&syncModel.Tombstone{
			CircleID: circleID, EntityType: syncModel.EntityTypeChoreHistory, EntityID: session.ChoreHistoryID, SyncVersion: v,
		}).Error; err != nil {
			return err
		}
		// Concurrent starts can leave another unfinished timer. Follow the one that
		// GetActiveTimeSession returns, since pause and resume act on it.
		var remaining []chModel.TimeSession
		if err := tx.Select("id", "status").
			Where("chore_id = ? AND status < ?", choreID, chModel.TimeSessionStatusCompleted).
			Order("id").Limit(1).Find(&remaining).Error; err != nil {
			return err
		}
		status := chModel.ChoreStatusNoStatus
		if len(remaining) > 0 {
			status = chModel.ChoreStatusInProgress
			if remaining[0].Status == chModel.TimeSessionStatusPaused {
				status = chModel.ChoreStatusPaused
			}
		}
		updated := tx.Model(&chModel.Chore{}).
			Where("id = ? AND circle_id = ? AND status IN ? AND status <> ?", choreID, circleID,
				[]chModel.Status{chModel.ChoreStatusInProgress, chModel.ChoreStatusPaused}, status).
			Updates(map[string]any{"status": status, "sync_version": v})
		if updated.RowsAffected > 0 {
			choreVersion = v
		}
		return updated.Error
	})
	if err != nil {
		return 0, err
	}
	return choreVersion, nil
}

// GetTombstonesSince returns global tombstones and tombstones scoped to userID.
func (r *ChoreRepository) GetTombstonesSince(c context.Context, circleID int, entityType syncModel.EntityType, userID int, since int64, limit int) ([]*syncModel.Tombstone, error) {
	var tombstones []*syncModel.Tombstone
	query := r.db.WithContext(c).
		Where("circle_id = ? AND entity_type = ? AND sync_version > ? AND (user_id IS NULL OR user_id = ?)", circleID, entityType, since, userID).
		Order("sync_version asc")
	if limit > 0 {
		query = query.Limit(limit)
	}
	if err := query.Find(&tombstones).Error; err != nil {
		return nil, err
	}
	return tombstones, nil
}

// GetChoresHistoryByCircle retrieves chore histories for a circle, respecting privacy and optionally filtered by sync version.
// A history is visible if the user can see the associated chore (privacy rules apply).
// If syncOptions is nil or syncOptions.SyncVersion is nil, returns all visible histories ordered by performed_at DESC.
// If syncOptions.SyncVersion is set, returns only histories with sync_version > *SyncVersion, ordered by sync_version ASC.
func (r *ChoreRepository) GetChoresHistoryByCircle(c context.Context, circleID int, userID int, syncOptions *SyncOptions) ([]*chModel.ChoreHistory, error) {
	var histories []*chModel.ChoreHistory

	query := r.db.WithContext(c).
		Table("chore_histories").
		Select("chore_histories.*, time_sessions.duration").
		Joins("JOIN chores ON chores.id = chore_histories.chore_id").
		Joins("LEFT JOIN time_sessions ON time_sessions.chore_history_id = chore_histories.id")
	query = privacyJoins(query, userID).
		Where("chores.circle_id = ?", circleID).
		Where(privacyPredicate(userID))

	// Sync-specific filtering if provided.
	if syncOptions != nil && syncOptions.SyncVersion != nil {
		query = query.Where("chore_histories.sync_version > ?", *syncOptions.SyncVersion).
			Order("chore_histories.sync_version asc").
			Limit(syncOptions.Limit + 1)
	} else {
		// Normal ordering when not syncing.
		query = query.Order("chore_histories.performed_at desc, chore_histories.updated_at desc")
	}

	if err := query.Find(&histories).Error; err != nil {
		return nil, err
	}
	return histories, nil
}

// GetUserLastChoreAction gets the user's most recent action on a chore (within time limit)
func (r *ChoreRepository) GetUserLastChoreAction(c context.Context, choreID int, userID int, timeLimit time.Duration) (*chModel.ChoreHistory, error) {
	var history chModel.ChoreHistory
	cutoffTime := time.Now().UTC().Add(-timeLimit)

	// A started timer row may have been created long before it is completed.
	// Use its latest write time so the completed action is still undoable for
	// the configured window, while falling back to creation time for old rows.
	err := r.db.WithContext(c).
		Where("chore_id = ? AND completed_by = ? AND COALESCE(updated_at, created_at) > ?", choreID, userID, cutoffTime).
		Where("status IN (?)", []chModel.ChoreHistoryStatus{
			chModel.ChoreHistoryStatusCompleted,
			chModel.ChoreHistoryStatusSkipped,
			chModel.ChoreHistoryStatusPendingApproval,
			chModel.ChoreHistoryStatusRejected,
		}).
		Order("COALESCE(updated_at, created_at) desc, id desc").
		First(&history).Error

	if err != nil {
		return nil, err
	}
	return &history, nil
}

// UndoChoreAction undoes a chore action by restoring previous state and removing the history entry
func (r *ChoreRepository) UndoChoreAction(c context.Context, choreID int, historyID int, circleID int, previousAssignedTo *int, previousDueDate *time.Time) error {
	return r.withVersion(c, circleID, func(tx *gorm.DB, nextVersion int64) error {
		// Get the history entry to undo
		var historyToUndo chModel.ChoreHistory
		if err := tx.First(&historyToUndo, historyID).Error; err != nil {
			return err
		}

		// Prepare chore updates
		choreUpdates := map[string]interface{}{
			"status":       chModel.ChoreStatusNoStatus,
			"sync_version": nextVersion,
		}

		// Build list of fields to explicitly update (including nullable fields)
		selectFields := []string{"status", "sync_version"}

		// Restore previous assignee
		if previousAssignedTo != nil {
			choreUpdates["assigned_to"] = *previousAssignedTo
		} else {
			choreUpdates["assigned_to"] = nil
		}
		selectFields = append(selectFields, "assigned_to")

		// Restore previous due date; always reactivate since the chore was
		// active before completion (e.g. "once" chores have no due date but
		// must be unarchived on undo).
		if previousDueDate != nil {
			choreUpdates["next_due_date"] = *previousDueDate
		} else {
			choreUpdates["next_due_date"] = nil
		}
		choreUpdates["is_active"] = true
		selectFields = append(selectFields, "next_due_date", "is_active")

		// Approval and rejection do not advance the occurrence. Keep its plan
		// unless the due date changed between submission and undo.
		preservePlan := false
		if historyToUndo.Status == chModel.ChoreHistoryStatusPendingApproval || historyToUndo.Status == chModel.ChoreHistoryStatusRejected {
			var current chModel.Chore
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("next_due_date").First(&current, choreID).Error; err != nil {
				return err
			}
			preservePlan = previousDueDate != nil && current.NextDueDate != nil && previousDueDate.Equal(*current.NextDueDate)
		}
		if !preservePlan {
			choreUpdates["planned_for"] = nil
			selectFields = append(selectFields, "planned_for")
		}

		// Update the chore with explicit field selection to handle nil values
		if err := tx.Model(&chModel.Chore{}).Where("id = ?", choreID).Select(selectFields).Updates(choreUpdates).Error; err != nil {
			return err
		}

		// Remove points if they were added during completion/approval
		if historyToUndo.Points != nil && *historyToUndo.Points > 0 &&
			(historyToUndo.Status == chModel.ChoreHistoryStatusCompleted) {
			// Get the chore to find circle ID
			var chore chModel.Chore
			if err := tx.Select("circle_id").First(&chore, choreID).Error; err != nil {
				return err
			}
			// Subtract points from user
			if err := tx.Model(&cModel.UserCircle{}).
				Where("user_id = ? AND circle_id = ?", historyToUndo.CompletedBy, chore.CircleID).
				Update("points", gorm.Expr("points - ?", *historyToUndo.Points)).Error; err != nil {
				return err
			}
		}

		if historyToUndo.RotationProgress != nil {
			restored := copyRotationProgress(historyToUndo.RotationProgress)
			restored.ChoreID = choreID
			if err := tx.Save(restored).Error; err != nil {
				return err
			}
		}

		// Delete the history entry being undone
		deleted := tx.Delete(&chModel.ChoreHistory{}, historyID)
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected == 0 {
			return ErrChoreChanged // A concurrent undo already took the points back.
		}

		// Delete associated time sessions for this history entry
		if err := tx.Where("chore_history_id = ?", historyID).Delete(&chModel.TimeSession{}).Error; err != nil {
			return err
		}

		return tx.Create(&syncModel.Tombstone{
			CircleID: circleID, EntityType: syncModel.EntityTypeChoreHistory, EntityID: historyID, SyncVersion: nextVersion,
		}).Error
	})
}
