// Package away lets circle members say when they are away. Tasks are not switched
// off: they go to somebody who is there, or wait until the person is back.
package away

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	awModel "donetick.com/core/internal/away/model"
	awRepo "donetick.com/core/internal/away/repo"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/notifier/dispatch"
	nps "donetick.com/core/internal/notifier/service"
	"donetick.com/core/internal/realtime"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// reconcileInterval is how late a start or a return can be applied at most.
const reconcileInterval = time.Minute

type Service struct {
	db         *gorm.DB
	choreRepo  *chRepo.ChoreRepository
	circleRepo *cRepo.CircleRepository
	planner    *nps.NotificationPlanner
	dispatcher *dispatch.Dispatcher
	rts        *realtime.RealTimeService
	returnDate ReturnDateFunc
	now        func() time.Time
	background func(func()) // runs what a request does not have to wait for
}

func NewService(db *gorm.DB, choreRepo *chRepo.ChoreRepository, circleRepo *cRepo.CircleRepository, planner *nps.NotificationPlanner,
	dispatcher *dispatch.Dispatcher, rts *realtime.RealTimeService, returnDate ReturnDateFunc) *Service {
	return &Service{
		db: db, choreRepo: choreRepo, circleRepo: circleRepo, planner: planner,
		dispatcher: dispatcher, rts: rts, returnDate: returnDate,
		now:        func() time.Time { return time.Now().UTC() },
		background: func(work func()) { go work() },
	}
}

// Start applies starts, open-ended periods and returns as time passes.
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
	circleIDs, err := awRepo.CirclesToReconcile(ctx, s.db)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to find circles with people away", "error", err)
		return
	}
	for _, circleID := range circleIDs {
		s.Reconcile(ctx, circleID)
	}
}

// Reconcile brings every task of a circle in line with who is away right now and
// tells people about it. Running it again changes nothing. A failure is logged and
// made up for by the next run.
func (s *Service) Reconcile(ctx context.Context, circleID int) {
	if !s.concerns(ctx, circleID) {
		return
	}
	result, err := s.transition(ctx, circleID, nil, nil)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to apply who is away", "error", err, "circle_id", circleID)
		return
	}
	s.announce(ctx, circleID, result, nil)
}

// Settle does the same for one task that was just changed, and reports whether
// that altered it. The caller announces the task, as it does the change itself.
func (s *Service) Settle(ctx context.Context, circleID, choreID int) bool {
	if !s.concerns(ctx, circleID) {
		return false
	}
	result, err := s.transition(ctx, circleID, []int{choreID}, nil)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to apply who is away to a task", "error", err, "chore_id", choreID)
		return false
	}
	if result.periodsChanged {
		// A period happened to begin or end just now; its other tasks follow.
		s.broadcastPeriods(circleID)
	}
	s.broadcastRevoked(circleID, result, nil)
	return len(result.changes) > 0
}

// Announce plans the notifications of a task and sends its realtime update, for
// callers who can no longer see it themselves.
func (s *Service) Announce(ctx context.Context, choreID int, previousAssignee *int, user *uModel.User) {
	chore, err := s.choreRepo.GetChoreForBroadcast(ctx, choreID)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to load a task to announce", "error", err, "chore_id", choreID)
		return
	}
	s.planner.GenerateChoreNotifications(ctx, chore, previousAssignee, user.ID)
	s.broadcastChore(chore, user)
}

// Turn describes who can take the next occurrence of a task, due at nextDue. It is
// nil when nobody being away has anything to do with it.
func (s *Service) Turn(ctx context.Context, chore *chModel.Chore, nextDue *time.Time) *awModel.Turn {
	if !s.concerns(ctx, chore.CircleID) {
		return nil
	}
	turn, err := s.turn(ctx, chore, nextDue)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to load who is away", "error", err, "chore_id", chore.ID)
		return nil
	}
	return turn
}

func (s *Service) turn(ctx context.Context, chore *chModel.Chore, nextDue *time.Time) (*awModel.Turn, error) {
	calendar, err := awRepo.LoadCalendar(ctx, s.db, chore.CircleID)
	if err != nil {
		return nil, err
	}
	turn := &awModel.Turn{Temporary: map[int]bool{}}
	var covers []awModel.Cover
	if err := s.db.WithContext(ctx).Where("chore_id = ?", chore.ID).Find(&covers).Error; err != nil {
		return nil, err
	}
	if len(covers) > 0 && chore.AssignedTo != nil && *chore.AssignedTo == covers[0].CoverUserID {
		turn.OwnerID = &covers[0].OwnerID
		turn.ByChoice = covers[0].ByChoice
	}
	var grants []awModel.Grant
	if err := s.db.WithContext(ctx).Where("chore_id = ?", chore.ID).Find(&grants).Error; err != nil {
		return nil, err
	}
	for _, grant := range grants {
		turn.Temporary[grant.UserID] = true
	}
	if len(covers) == 0 && len(grants) == 0 && len(calendar.UserIDs()) == 0 {
		return nil, nil
	}
	now := s.now()
	turn.CanTake = func(userID int) bool {
		if calendar.AwayFor(userID, chore.ID, nextDue, now) == nil {
			return true
		}
		// What somebody chose for a task applies to their turns; only without a
		// choice are they passed over.
		_, chosen := calendar.Choice(userID, chore.ID)
		return chosen
	}
	return turn, nil
}

func (s *Service) concerns(ctx context.Context, circleID int) bool {
	if s == nil {
		return false
	}
	found, err := awRepo.Concerns(ctx, s.db, circleID)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to check who is away", "error", err, "circle_id", circleID)
		return false
	}
	return found
}

type change struct {
	chore *chModel.Chore // as it was
	out   outcome
}

// handedOver reports whether somebody starts covering the task with this change.
func (c change) handedOver() bool {
	return c.out.cover != nil && !c.out.onHold && (c.chore.AssignedTo == nil || *c.chore.AssignedTo != c.out.cover.CoverUserID)
}

type result struct {
	periodsChanged bool
	changes        []change
	revoked        map[int]map[int]int64
	situation      *situation
	periods        map[int]*awModel.Period // by ID, those open during this run
}

// transition applies mutate, starts and ends periods that are due, and then brings
// the tasks in line, all in one transaction. only limits it to some tasks.
func (s *Service) transition(ctx context.Context, circleID int, only []int, mutate func(tx *gorm.DB) error) (*result, error) {
	res := &result{periodsChanged: mutate != nil}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := awRepo.Lock(ctx, tx, circleID); err != nil {
			return err
		}
		if mutate != nil {
			if err := mutate(tx); err != nil {
				return err
			}
		}
		removed, err := awRepo.CleanUp(ctx, tx, circleID)
		if err != nil {
			return err
		}
		now := s.now()
		moved, err := s.movePeriods(ctx, tx, circleID, now)
		if err != nil {
			return err
		}
		res.periodsChanged = res.periodsChanged || removed || moved

		periods, err := awRepo.OpenPeriods(ctx, tx, circleID)
		if err != nil {
			return err
		}
		res.periods = make(map[int]*awModel.Period, len(periods))
		for _, period := range periods {
			res.periods[period.ID] = period
		}
		calendar := awModel.NewCalendar(periods)
		chores, err := s.choreRepo.GetChoresForAway(ctx, tx, circleID, calendar.UserIDs(), only, true)
		if err != nil {
			return err
		}
		// Read after the tasks are locked, as these belong to them.
		if res.situation, err = s.load(ctx, tx, circleID, calendar, now); err != nil {
			return err
		}

		updates := make([]chRepo.AwayChange, 0)
		for _, chore := range chores {
			if chore.Status == chModel.ChoreStatusPendingApproval {
				continue
			}
			out := res.situation.resolve(ctx, chore)
			if err := saveCover(ctx, tx, res.situation, chore, out.cover); err != nil {
				return err
			}
			update := chRepo.AwayChange{
				Chore: chore, AssignedTo: out.assignedTo, OnHold: out.onHold, OnHoldUntil: out.until, NextDueDate: out.due,
			}
			for userID := range res.situation.grants[chore.ID] {
				if out.grant == nil || *out.grant != userID {
					update.Revoke = append(update.Revoke, userID)
				}
			}
			if out.grant != nil && !res.situation.grants[chore.ID][*out.grant] {
				update.Grant = []int{*out.grant}
			}
			if len(update.Grant) == 0 && len(update.Revoke) == 0 && sameID(chore.AssignedTo, out.assignedTo) &&
				chore.OnHold == out.onHold && sameTime(chore.OnHoldUntil, out.until) && sameTime(chore.NextDueDate, out.due) {
				continue
			}
			updates = append(updates, update)
			res.changes = append(res.changes, change{chore: chore, out: out})
		}
		res.revoked, err = s.choreRepo.ApplyAwayChanges(ctx, tx, circleID, updates)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// movePeriods starts and ends the periods whose time has come.
func (s *Service) movePeriods(ctx context.Context, tx *gorm.DB, circleID int, now time.Time) (bool, error) {
	periods, err := awRepo.OpenPeriods(ctx, tx, circleID)
	if err != nil {
		return false, err
	}
	moved := false
	for _, period := range periods {
		switch {
		case period.ReturnAt != nil && !period.ReturnAt.After(now):
			err = awRepo.End(ctx, tx, period, *period.ReturnAt)
		case period.Status == awModel.StatusScheduled && !period.StartAt.After(now):
			err = tx.WithContext(ctx).Model(&awModel.Period{}).Where("id = ?", period.ID).Update("status", awModel.StatusActive).Error
		default:
			continue
		}
		if err != nil {
			return false, err
		}
		moved = true
	}
	return moved, nil
}

func (s *Service) load(ctx context.Context, db *gorm.DB, circleID int, calendar *awModel.Calendar, now time.Time) (*situation, error) {
	sit := &situation{
		now: now, lookahead: lookahead, calendar: calendar, returnDate: s.returnDate,
		covers: map[int]awModel.Cover{}, grants: map[int]map[int]bool{},
	}
	var err error
	if sit.members, err = awRepo.Members(ctx, db, circleID); err != nil {
		return nil, err
	}
	if sit.returns, err = awRepo.LastReturns(ctx, db, circleID); err != nil {
		return nil, err
	}
	var covers []awModel.Cover
	if err := db.WithContext(ctx).Where("circle_id = ?", circleID).Find(&covers).Error; err != nil {
		return nil, err
	}
	for _, cover := range covers {
		sit.covers[cover.ChoreID] = cover
	}
	var grants []awModel.Grant
	if err := db.WithContext(ctx).Where("circle_id = ?", circleID).Find(&grants).Error; err != nil {
		return nil, err
	}
	for _, grant := range grants {
		if sit.grants[grant.ChoreID] == nil {
			sit.grants[grant.ChoreID] = map[int]bool{}
		}
		sit.grants[grant.ChoreID][grant.UserID] = true
	}
	return sit, nil
}

func saveCover(ctx context.Context, tx *gorm.DB, sit *situation, chore *chModel.Chore, cover *awModel.Cover) error {
	existing, had := sit.covers[chore.ID]
	if cover == nil {
		if !had {
			return nil
		}
		return tx.WithContext(ctx).Where("chore_id = ?", chore.ID).Delete(&awModel.Cover{}).Error
	}
	if had && existing == *cover {
		return nil
	}
	return tx.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(cover).Error
}

func (s *Service) announce(ctx context.Context, circleID int, res *result, actor *uModel.User) {
	if res.periodsChanged {
		s.broadcastPeriods(circleID)
	}
	s.broadcastRevoked(circleID, res, actor)
	for _, change := range res.changes {
		chore, err := s.choreRepo.GetChoreForBroadcast(ctx, change.chore.ID)
		if err != nil {
			logging.FromContext(ctx).Errorw("Failed to load a task to announce", "error", err, "chore_id", change.chore.ID)
			continue
		}
		s.planner.GenerateNotifications(ctx, chore)
		s.broadcastChore(chore, res.actorFor(change, actor))
	}
	s.sendCoverSummaries(ctx, circleID, res)
}

// actorFor names somebody for the realtime event: whoever made the change, or the
// person whose time away caused it.
func (r *result) actorFor(change change, actor *uModel.User) *uModel.User {
	if actor != nil {
		return actor
	}
	id := change.out.assignedTo
	if change.out.cover != nil {
		id = &change.out.cover.OwnerID
	}
	if id != nil {
		if member := r.situation.member(*id); member != nil {
			return &uModel.User{ID: member.UserID, Username: member.Username, DisplayName: member.DisplayName}
		}
	}
	return &uModel.User{ID: change.chore.CreatedBy}
}

func (s *Service) broadcastPeriods(circleID int) {
	if s.rts != nil {
		s.rts.GetEventBroadcaster().BroadcastAwayUpdated(circleID)
	}
}

func (s *Service) broadcastChore(chore *chModel.Chore, user *uModel.User) {
	if s.rts == nil {
		return
	}
	s.rts.GetEventBroadcaster().BroadcastChoreUpdated(chore, user, map[string]interface{}{
		"assignedTo": chore.AssignedTo, "nextDueDate": chore.NextDueDate,
		"onHold": chore.OnHold, "onHoldUntil": chore.OnHoldUntil,
	}, nil)
}

func (s *Service) broadcastRevoked(circleID int, res *result, actor *uModel.User) {
	if s.rts == nil || len(res.revoked) == 0 {
		return
	}
	for _, change := range res.changes {
		if versions := res.revoked[change.chore.ID]; len(versions) > 0 {
			s.rts.GetEventBroadcaster().BroadcastChoreAccessRevoked(circleID, change.chore.ID, change.chore.Name, res.actorFor(change, actor), versions)
		}
	}
}

// sendCoverSummaries tells each person covering once, however many tasks they got.
func (s *Service) sendCoverSummaries(ctx context.Context, circleID int, res *result) {
	counts := map[int]int{}
	periods := map[int]map[int]*awModel.Period{}
	for _, change := range res.changes {
		if !change.handedOver() {
			continue
		}
		period := res.periods[change.out.cover.PeriodID]
		if period == nil {
			continue
		}
		to := change.out.cover.CoverUserID
		counts[to]++
		if periods[to] == nil {
			periods[to] = map[int]*awModel.Period{}
		}
		periods[to][period.UserID] = period
	}
	if len(counts) == 0 || s.dispatcher == nil {
		return
	}
	members, err := s.circleRepo.GetCircleUsers(ctx, circleID)
	if err != nil {
		logging.FromContext(ctx).Errorw("Failed to load members to tell them they are covering", "error", err, "circle_id", circleID)
		return
	}
	told := map[int]bool{}
	for _, member := range members {
		if counts[member.UserID] == 0 || told[member.UserID] || !member.IsActive {
			continue
		}
		told[member.UserID] = true
		title, body := coverSummary(res.situation, periods[member.UserID], counts[member.UserID])
		s.dispatcher.NotifyUsers(ctx, dispatch.Request{
			EventType:        nps.EventTypeOnAssignment,
			CircleID:         circleID,
			PushTitle:        title,
			PushBody:         body,
			PushData:         map[string]string{"type": string(nps.EventTypeOnAssignment)},
			Text:             body,
			Subject:          title,
			IdempotencyScope: "away_cover",
		}, []*cModel.UserCircleDetail{member})
	}
}

func coverSummary(sit *situation, periods map[int]*awModel.Period, count int) (title, body string) {
	names := make([]string, 0, len(periods))
	returns := map[string]bool{}
	for userID, period := range periods {
		name := "Somebody"
		if member := sit.member(userID); member != nil {
			name = member.DisplayName
		}
		names = append(names, name)
		until := ""
		if period.ReturnDate != nil {
			until = *period.ReturnDate
		}
		returns[until] = true
	}
	sort.Strings(names)
	who, verb := names[0], "is"
	if len(names) > 1 {
		who, verb = strings.Join(names[:len(names)-1], ", ")+" and "+names[len(names)-1], "are"
	}
	until := ""
	if len(returns) == 1 { // Different return dates would need a list, so leave them out.
		for date := range returns {
			if day, err := time.Parse(time.DateOnly, date); err == nil {
				until = " until " + day.Format("Jan 2")
			}
		}
	}
	tasks := "tasks"
	if count == 1 {
		tasks = "task"
	}
	return "Covering for " + who, fmt.Sprintf("%s %s away%s. You're covering %d %s.", who, verb, until, count, tasks)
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

// Error is a problem the caller can do something about.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func fail(status int, message string) error { return &Error{Status: status, Message: message} }

func statusOf(err error) (int, string) {
	var known *Error
	if errors.As(err, &known) {
		return known.Status, known.Message
	}
	return 500, "Something went wrong"
}
