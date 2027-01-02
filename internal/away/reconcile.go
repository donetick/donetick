// Package away lets circle members say when they are away. A task that rotates
// goes to the next person who is there; every other task is put on hold until
// somebody is back.
package away

import (
	"context"
	"time"

	awModel "donetick.com/core/internal/away/model"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	nps "donetick.com/core/internal/notifier/service"
	"donetick.com/core/internal/realtime"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
	"gorm.io/gorm"
)

const (
	// reconcileInterval is how late a start, a return or a changed task can be
	// noticed at most.
	reconcileInterval = time.Minute
	// lookahead is how far ahead an open-ended period affects tasks. Nobody knows
	// yet whether the person is back for later ones.
	lookahead = 7 * 24 * time.Hour
)

// ReturnDateFunc finds the new due date of a task whose date passed while it was
// on hold.
type ReturnDateFunc func(ctx context.Context, chore *chModel.Chore, now time.Time) time.Time

type Service struct {
	db         *gorm.DB
	choreRepo  *chRepo.ChoreRepository
	circleRepo *cRepo.CircleRepository
	planner    *nps.NotificationPlanner
	rts        *realtime.RealTimeService
	returnDate ReturnDateFunc
	now        func() time.Time
}

func NewService(db *gorm.DB, choreRepo *chRepo.ChoreRepository, circleRepo *cRepo.CircleRepository, planner *nps.NotificationPlanner,
	rts *realtime.RealTimeService, returnDate ReturnDateFunc) *Service {
	return &Service{
		db: db, choreRepo: choreRepo, circleRepo: circleRepo, planner: planner, rts: rts, returnDate: returnDate,
		now: func() time.Time { return time.Now().UTC() },
	}
}

// Start keeps tasks in line with who is away as time passes.
func (s *Service) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(reconcileInterval)
		defer ticker.Stop()
		for {
			s.ReconcileAll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *Service) ReconcileAll(ctx context.Context) {
	log := logging.FromContext(ctx)
	if err := s.db.WithContext(ctx).Exec(`DELETE FROM away_periods WHERE NOT EXISTS (SELECT 1 FROM user_circles uc
		WHERE uc.circle_id = away_periods.circle_id AND uc.user_id = away_periods.user_id AND uc.is_active = ?)`, true).Error; err != nil {
		log.Errorw("Failed to remove time away of former members", "error", err)
	}
	var circleIDs []int
	if err := s.db.WithContext(ctx).Raw(`SELECT circle_id FROM away_periods WHERE status <> ?
		UNION SELECT circle_id FROM chores WHERE on_hold`, awModel.StatusEnded).Scan(&circleIDs).Error; err != nil {
		log.Errorw("Failed to find circles with people away", "error", err)
		return
	}
	for _, circleID := range circleIDs {
		s.reconcile(ctx, circleID)
	}
}

// reconcile starts and ends the periods of a circle that are due, brings its tasks
// in line and tells people. Running it again changes nothing, and the next run
// makes up for a failure.
func (s *Service) reconcile(ctx context.Context, circleID int) {
	log := logging.FromContext(ctx)
	moved, err := s.movePeriods(ctx, circleID)
	if err != nil {
		log.Errorw("Failed to start or end time away", "error", err, "circle_id", circleID)
		return
	}
	if moved {
		s.broadcastPeriods(circleID)
	}
	changes, err := s.apply(ctx, circleID, nil)
	if err != nil {
		log.Errorw("Failed to apply who is away", "error", err, "circle_id", circleID)
	}
	for _, change := range changes {
		chore, err := s.choreRepo.GetChoreForSystem(ctx, change.chore.ID)
		if err != nil {
			log.Errorw("Failed to load a task to announce", "error", err, "chore_id", change.chore.ID)
			continue
		}
		s.planner.GenerateChoreNotifications(ctx, chore, change.chore.AssignedTo, 0)
		if s.rts != nil {
			s.rts.GetEventBroadcaster().BroadcastChoreUpdated(chore, change.actor, map[string]interface{}{
				"assignedTo": chore.AssignedTo, "nextDueDate": chore.NextDueDate,
				"onHold": chore.OnHold, "onHoldUntil": chore.OnHoldUntil,
			}, nil)
		}
	}
}

// Settle applies who is away to one task that just moved to its next occurrence,
// so nobody has to wait for the next run to see whose turn it is. It reports
// whether the task changed; the caller announces it.
func (s *Service) Settle(ctx context.Context, circleID, choreID int) bool {
	if s == nil {
		return false
	}
	changes, err := s.apply(ctx, circleID, &choreID)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to apply who is away to a task", "error", err, "chore_id", choreID)
	}
	return len(changes) > 0
}

func (s *Service) movePeriods(ctx context.Context, circleID int) (bool, error) {
	now := s.now()
	ended := s.db.WithContext(ctx).Model(&awModel.Period{}).
		Where("circle_id = ? AND status <> ? AND return_at <= ?", circleID, awModel.StatusEnded, now).
		Update("status", awModel.StatusEnded)
	if ended.Error != nil {
		return false, ended.Error
	}
	started := s.db.WithContext(ctx).Model(&awModel.Period{}).
		Where("circle_id = ? AND status = ? AND start_at <= ?", circleID, awModel.StatusScheduled, now).
		Update("status", awModel.StatusActive)
	return ended.RowsAffected+started.RowsAffected > 0, started.Error
}

func (s *Service) openPeriods(ctx context.Context, circleID int) ([]*awModel.Period, error) {
	periods := []*awModel.Period{}
	err := s.db.WithContext(ctx).Where("circle_id = ? AND status <> ?", circleID, awModel.StatusEnded).
		Order("start_at asc, id asc").Find(&periods).Error
	return periods, err
}

type change struct {
	chore *chModel.Chore // as it was
	actor *uModel.User   // whose time away caused it, for the realtime event
}

// apply brings the tasks of a circle, or just one of them, in line.
func (s *Service) apply(ctx context.Context, circleID int, only *int) ([]change, error) {
	periods, err := s.openPeriods(ctx, circleID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	sit := situation{now: now, away: map[int]*awModel.Period{}}
	userIDs := make([]int, 0, len(periods))
	for _, period := range periods {
		if period.Contains(now) {
			sit.away[period.UserID] = period
			userIDs = append(userIDs, period.UserID)
		}
	}
	chores, err := s.choreRepo.GetChoresForAway(ctx, circleID, userIDs, only)
	if err != nil || len(chores) == 0 {
		return nil, err
	}
	if sit.members, err = s.members(ctx, circleID); err != nil {
		return nil, err
	}

	changes := make([]change, 0)
	for _, chore := range chores {
		next := sit.decide(chore)
		next.NextDueDate = chore.NextDueDate
		if chore.OnHold && !next.OnHold && chore.IsActive && chore.NextDueDate != nil && chore.NextDueDate.Before(now) {
			due := s.returnDate(ctx, chore, now)
			next.NextDueDate = &due
		}
		if sameID(chore.AssignedTo, next.AssignedTo) && chore.OnHold == next.OnHold &&
			sameTime(chore.OnHoldUntil, next.OnHoldUntil) && sameTime(chore.NextDueDate, next.NextDueDate) {
			continue
		}
		saved, err := s.choreRepo.ApplyAway(ctx, chore, next)
		if err != nil {
			return changes, err
		}
		if saved {
			changes = append(changes, change{chore: chore, actor: sit.actor(chore)})
		}
	}
	return changes, nil
}

// members returns the active members of a circle, each once.
func (s *Service) members(ctx context.Context, circleID int) ([]*cModel.UserCircleDetail, error) {
	rows, err := s.circleRepo.GetCircleUsers(ctx, circleID)
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{}
	members := make([]*cModel.UserCircleDetail, 0, len(rows))
	for _, row := range rows { // One row per notification target.
		if row.IsActive && !seen[row.UserID] {
			seen[row.UserID] = true
			members = append(members, row)
		}
	}
	return members, nil
}

func (s *Service) broadcastPeriods(circleID int) {
	if s.rts != nil {
		s.rts.GetEventBroadcaster().BroadcastAwayUpdated(circleID)
	}
}

// situation is who is there and who is away right now.
type situation struct {
	now     time.Time
	away    map[int]*awModel.Period // by user
	members []*cModel.UserCircleDetail
}

// decide works out who should have a task and whether it has to wait.
func (s situation) decide(chore *chModel.Chore) chRepo.AwayState {
	state := chRepo.AwayState{AssignedTo: chore.AssignedTo}
	if !chore.IsActive || chore.NextDueDate == nil {
		return state
	}
	due := *chore.NextDueDate
	if due.Before(s.now) {
		due = s.now
	}

	var people []int // who could do it, in turn
	assigned := chore.AssignedTo != nil && *chore.AssignedTo != 0
	switch {
	case !assigned:
		people = s.audience(chore)
	case rotates(chore):
		people = append([]int{*chore.AssignedTo}, s.after(chore, *chore.AssignedTo)...)
	default:
		people = []int{*chore.AssignedTo}
	}
	if len(people) == 0 {
		return state
	}
	var until *time.Time
	for _, userID := range people {
		period := s.away[userID]
		if period == nil || !period.Contains(due) || (period.ReturnAt == nil && due.After(s.now.Add(lookahead))) {
			if assigned {
				state.AssignedTo = &userID
			}
			return state
		}
		if period.ReturnAt != nil && (until == nil || period.ReturnAt.Before(*until)) {
			until = period.ReturnAt
		}
	}
	state.OnHold, state.OnHoldUntil = true, until
	return state
}

// rotates reports whether a task moves between people anyway, so that passing a
// turn on does not take it away from anybody.
func rotates(chore *chModel.Chore) bool {
	return chore.AssignStrategy != chModel.AssignmentStrategyKeepLastAssigned &&
		chore.AssignStrategy != chModel.AssignmentStrategyNoAssignee
}

// after lists who else can take a turn, starting with the one after userID. A task
// without assignees goes round everybody who can see it.
func (s situation) after(chore *chModel.Chore, userID int) []int {
	audience := s.audience(chore)
	order := audience
	if len(chore.Assignees) > 0 {
		canView := make(map[int]bool, len(audience))
		for _, id := range audience {
			canView[id] = true
		}
		order = make([]int, 0, len(chore.Assignees))
		for _, id := range chRepo.AssigneeOrder(chore) {
			if canView[id] || id == userID {
				order = append(order, id)
			}
		}
	}
	for i, id := range order {
		if id == userID {
			return append(append([]int{}, order[i+1:]...), order[:i]...)
		}
	}
	return order
}

func (s situation) audience(chore *chModel.Chore) []int {
	if chore.ProjectID != nil && chore.Project == nil {
		return nil
	}
	// Not everybody who sees a task without an assignee may do it.
	can := chore.CanView
	if chore.AssignStrategy == chModel.AssignmentStrategyNoAssignee {
		can = chore.CanComplete
	}
	audience := make([]int, 0, len(s.members))
	for _, member := range s.members {
		if can(member.UserID, s.members) {
			audience = append(audience, member.UserID)
		}
	}
	return audience
}

func (s situation) actor(chore *chModel.Chore) *uModel.User {
	id := chore.CreatedBy
	if chore.AssignedTo != nil && *chore.AssignedTo != 0 {
		id = *chore.AssignedTo
	}
	for _, member := range s.members {
		if member.UserID == id {
			return &uModel.User{ID: id, Username: member.Username, DisplayName: member.DisplayName}
		}
	}
	return &uModel.User{ID: id}
}

func sameID(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}
