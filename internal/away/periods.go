package away

import (
	"context"
	"errors"
	"sort"
	"time"

	awModel "donetick.com/core/internal/away/model"
	awRepo "donetick.com/core/internal/away/repo"
	chModel "donetick.com/core/internal/chore/model"
	cModel "donetick.com/core/internal/circle/model"
	uModel "donetick.com/core/internal/user/model"
	"gorm.io/gorm"
)

// previewLookahead is how much of an open-ended period a preview shows.
const previewLookahead = 30 * 24 * time.Hour

type PeriodReq struct {
	StartDate  string            `json:"startDate" binding:"required"`
	ReturnDate *string           `json:"returnDate"` // first day back; null is open-ended
	Timezone   string            `json:"timezone" binding:"required"`
	Choices    *[]awModel.Choice `json:"choices"` // omitted on update leaves them unchanged
}

type CreateReq struct {
	UserIDs []int `json:"userIds" binding:"required"`
	PeriodReq
}

type PreviewReq struct {
	CreateReq
	AwayID *int `json:"awayId"` // the period being edited
}

type PreviewTask struct {
	ChoreID            int            `json:"choreId"`
	UserID             int            `json:"userId"`
	Name               string         `json:"name"`
	NextDueDate        time.Time      `json:"nextDueDate"`
	Action             awModel.Action `json:"action"`
	CoverUserID        *int           `json:"coverUserId"`
	DefaultAction      awModel.Action `json:"defaultAction"`
	DefaultCoverUserID *int           `json:"defaultCoverUserId"`
	CoverOptions       []int          `json:"coverOptions"`
}

type Preview struct {
	Tasks       []PreviewTask `json:"tasks"`
	HiddenCount int           `json:"hiddenCount"` // affected tasks the caller cannot see
}

// setDates checks the dates and works out the moments they stand for.
func setDates(period *awModel.Period, startDate string, returnDate *string, timezone string, now time.Time) error {
	loc, err := time.LoadLocation(timezone)
	if err != nil || timezone == "" || timezone == "Local" {
		return fail(400, "Unknown timezone")
	}
	start, err := civilDate(startDate, loc)
	if err != nil {
		return fail(400, "startDate must be a date like 2026-01-31")
	}
	period.StartDate, period.StartAt, period.Timezone = startDate, start, timezone
	period.ReturnDate, period.ReturnAt = nil, nil
	if returnDate == nil {
		return nil
	}
	end, err := civilDate(*returnDate, loc)
	if err != nil {
		return fail(400, "returnDate must be a date like 2026-01-31")
	}
	if !end.After(start) {
		return fail(400, "returnDate must be after startDate")
	}
	if !end.After(now) {
		return fail(400, "returnDate is already past")
	}
	period.ReturnDate, period.ReturnAt = returnDate, &end
	return nil
}

func civilDate(date string, loc *time.Location) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return time.Time{}, err
	}
	return startOfDay(day.Year(), day.Month(), day.Day(), loc).UTC(), nil
}

// List returns the open periods of the actor's circle, with only the choices for
// tasks they can see.
func (s *Service) List(ctx context.Context, actor *uModel.UserDetails) ([]*awModel.Period, error) {
	periods, err := awRepo.OpenPeriods(ctx, s.db, actor.CircleID)
	if err != nil {
		return nil, err
	}
	return periods, s.hideChoices(ctx, actor, periods)
}

func (s *Service) hideChoices(ctx context.Context, actor *uModel.UserDetails, periods []*awModel.Period) error {
	ids := make([]int, 0)
	for _, period := range periods {
		for _, choice := range period.Choices {
			ids = append(ids, choice.ChoreID)
		}
	}
	visible, err := s.choreRepo.VisibleChoreIDs(ctx, s.db, actor.CircleID, actor.ID, ids)
	if err != nil {
		return err
	}
	for _, period := range periods {
		shown := make([]awModel.Choice, 0, len(period.Choices))
		for _, choice := range period.Choices {
			if visible[choice.ChoreID] {
				shown = append(shown, choice)
			}
		}
		period.Choices = shown
	}
	return nil
}

// Create makes one period per person, or none at all.
func (s *Service) Create(ctx context.Context, actor *uModel.UserDetails, req CreateReq) ([]*awModel.Period, error) {
	created := make([]int, 0, len(req.UserIDs))
	res, err := s.transition(ctx, actor.CircleID, nil, func(tx *gorm.DB) error {
		userIDs, err := s.checkPeople(ctx, tx, actor, req.UserIDs)
		if err != nil {
			return err
		}
		if open, err := s.anyOpen(ctx, tx, actor.CircleID, userIDs); err != nil {
			return err
		} else if open {
			return errAlreadyAway
		}
		now := s.now()
		periods := make([]*awModel.Period, 0, len(userIDs))
		for _, userID := range userIDs {
			period := &awModel.Period{CircleID: actor.CircleID, UserID: userID, Status: awModel.StatusScheduled, CreatedBy: actor.ID}
			if err := setDates(period, req.StartDate, req.ReturnDate, req.Timezone, now); err != nil {
				return err
			}
			periods = append(periods, period)
		}
		if err := tx.Create(&periods).Error; err != nil {
			return err
		}
		if req.Choices != nil {
			if err := s.replaceChoices(ctx, tx, actor, periods, *req.Choices, false); err != nil {
				return err
			}
		}
		for _, period := range periods {
			created = append(created, period.ID)
		}
		return nil
	})
	if err != nil {
		var known *Error
		if !errors.As(err, &known) {
			// Two requests at once: the unique index let only one of them through.
			if open, openErr := s.anyOpen(ctx, s.db, actor.CircleID, req.UserIDs); openErr == nil && open {
				return nil, errAlreadyAway
			}
		}
		return nil, err
	}
	s.announceLater(ctx, actor, res)
	return s.get(ctx, actor, created)
}

// announceLater tells people about a change without keeping the request waiting: a
// period can touch many tasks.
func (s *Service) announceLater(ctx context.Context, actor *uModel.UserDetails, res *result) {
	ctx = context.WithoutCancel(ctx)
	s.background(func() { s.announce(ctx, actor.CircleID, res, &actor.User) })
}

var errAlreadyAway = &Error{Status: 409, Message: "Somebody already has time away planned"}

func (s *Service) anyOpen(ctx context.Context, db *gorm.DB, circleID int, userIDs []int) (bool, error) {
	if len(userIDs) == 0 {
		return false, nil
	}
	var count int64
	err := db.WithContext(ctx).Model(&awModel.Period{}).
		Where("circle_id = ? AND user_id IN ? AND status <> ?", circleID, userIDs, awModel.StatusEnded).Count(&count).Error
	return count > 0, err
}

// Update changes the dates and choices of an open period. One that has begun keeps
// its start.
func (s *Service) Update(ctx context.Context, actor *uModel.UserDetails, id int, req PeriodReq) (*awModel.Period, error) {
	res, err := s.transition(ctx, actor.CircleID, nil, func(tx *gorm.DB) error {
		period, err := s.find(ctx, tx, actor, id)
		if err != nil {
			return err
		}
		if period.Status == awModel.StatusEnded {
			return errNotFound
		}
		now := s.now()
		if err := redate(period, req, now); err != nil {
			return err
		}
		if err := tx.Save(period).Error; err != nil {
			return err
		}
		if req.Choices == nil {
			return nil
		}
		return s.replaceChoices(ctx, tx, actor, []*awModel.Period{period}, *req.Choices, true)
	})
	if err != nil {
		return nil, err
	}
	s.announceLater(ctx, actor, res)
	periods, err := s.get(ctx, actor, []int{id})
	if err != nil {
		return nil, err
	}
	if len(periods) == 0 {
		return nil, errNotFound
	}
	return periods[0], nil
}

// redate gives a new or existing period other dates.
func redate(period *awModel.Period, req PeriodReq, now time.Time) error {
	startDate, startAt := period.StartDate, period.StartAt
	begun := startDate != "" && (period.Status == awModel.StatusActive || !startAt.After(now))
	if begun {
		req.StartDate = startDate
	}
	if err := setDates(period, req.StartDate, req.ReturnDate, req.Timezone, now); err != nil {
		return err
	}
	if begun {
		period.StartAt = startAt // Also when the timezone changed.
	}
	return nil
}

// End brings somebody back now, or cancels time away that has not begun. Ending a
// period twice is fine.
func (s *Service) End(ctx context.Context, actor *uModel.UserDetails, id int) error {
	res, err := s.transition(ctx, actor.CircleID, nil, func(tx *gorm.DB) error {
		period, err := s.find(ctx, tx, actor, id)
		if err != nil || period.Status == awModel.StatusEnded {
			return err
		}
		at := s.now()
		if period.ReturnAt != nil && period.ReturnAt.Before(at) {
			at = *period.ReturnAt
		}
		return awRepo.End(ctx, tx, period, at)
	})
	if err != nil {
		return err
	}
	s.announceLater(ctx, actor, res)
	return nil
}

var errNotFound = &Error{Status: 404, Message: "Time away not found"}

func (s *Service) find(ctx context.Context, tx *gorm.DB, actor *uModel.UserDetails, id int) (*awModel.Period, error) {
	var period awModel.Period
	err := tx.WithContext(ctx).Where("id = ? AND circle_id = ?", id, actor.CircleID).First(&period).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.checkPeople(ctx, tx, actor, []int{period.UserID}); err != nil {
		return nil, err
	}
	return &period, awRepo.LoadChoices(ctx, tx, &period)
}

func (s *Service) get(ctx context.Context, actor *uModel.UserDetails, ids []int) ([]*awModel.Period, error) {
	var periods []*awModel.Period
	if err := s.db.WithContext(ctx).Where("id IN ?", ids).Order("id asc").Find(&periods).Error; err != nil {
		return nil, err
	}
	if err := awRepo.LoadChoices(ctx, s.db, periods...); err != nil {
		return nil, err
	}
	return periods, s.hideChoices(ctx, actor, periods)
}

// checkPeople returns the distinct people when the actor may set time away for
// every one of them: themselves, their sub-accounts, or anybody for an admin or
// manager.
func (s *Service) checkPeople(ctx context.Context, db *gorm.DB, actor *uModel.UserDetails, userIDs []int) ([]int, error) {
	distinct := make([]int, 0, len(userIDs))
	for _, userID := range userIDs {
		if !contains(distinct, userID) {
			distinct = append(distinct, userID)
		}
	}
	if len(distinct) == 0 {
		return nil, fail(400, "userIds must name at least one person")
	}
	members, err := awRepo.Members(ctx, db, actor.CircleID)
	if err != nil {
		return nil, err
	}
	active := make(map[int]*cModel.UserCircleDetail, len(members))
	for _, member := range members {
		active[member.UserID] = member
	}
	if active[actor.ID] == nil {
		return nil, fail(403, "You are not a member of this circle")
	}
	var children []int
	if err := db.WithContext(ctx).Model(&uModel.User{}).
		Where("parent_user_id = ? AND user_type = ?", actor.ID, uModel.UserTypeChild).Pluck("id", &children).Error; err != nil {
		return nil, err
	}
	for _, userID := range distinct {
		if active[userID] != nil && (userID == actor.ID || active[actor.ID].IsManagerOrAdmin() || contains(children, userID)) {
			continue
		}
		if active[actor.ID].IsManagerOrAdmin() {
			return nil, fail(400, "userIds must be members of your circle")
		}
		return nil, fail(403, "You can only set time away for yourself and your sub-accounts")
	}
	return distinct, nil
}

// replaceChoices stores the actor's choices for these periods. Choices on tasks
// they cannot see are not theirs to change, so those stay.
func (s *Service) replaceChoices(ctx context.Context, tx *gorm.DB, actor *uModel.UserDetails, periods []*awModel.Period, choices []awModel.Choice, editing bool) error {
	if err := s.mergeChoices(ctx, tx, actor, periods, choices, editing); err != nil {
		return err
	}
	ids := make([]int, 0, len(periods))
	rows := make([]awModel.Choice, 0, len(choices))
	for _, period := range periods {
		ids = append(ids, period.ID)
		rows = append(rows, period.Choices...)
	}
	if err := tx.WithContext(ctx).Where("period_id IN ?", ids).Delete(&awModel.Choice{}).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.WithContext(ctx).Create(&rows).Error
}

// mergeChoices checks the choices and puts them on the periods, next to the ones
// already there for tasks the actor cannot see. Any task they can see may have a
// choice, also one that is not due while the person is away.
func (s *Service) mergeChoices(ctx context.Context, db *gorm.DB, actor *uModel.UserDetails, periods []*awModel.Period, choices []awModel.Choice, editing bool) error {
	byUser := make(map[int]*awModel.Period, len(periods))
	ids := make([]int, 0, len(choices))
	previous := map[int][]awModel.Choice{}
	for _, period := range periods {
		byUser[period.UserID] = period
		previous[period.UserID] = period.Choices
		for _, choice := range period.Choices {
			ids = append(ids, choice.ChoreID)
		}
	}
	for _, choice := range choices {
		ids = append(ids, choice.ChoreID)
	}
	visible, err := s.choreRepo.VisibleChoreIDs(ctx, db, actor.CircleID, actor.ID, ids)
	if err != nil {
		return err
	}
	for _, period := range periods {
		kept := make([]awModel.Choice, 0, len(period.Choices)+len(choices))
		for _, choice := range period.Choices {
			if !visible[choice.ChoreID] {
				kept = append(kept, choice)
			}
		}
		period.Choices = kept
	}

	chores, err := s.choreRepo.GetCircleChoresByID(ctx, db, actor.CircleID, ids)
	if err != nil {
		return err
	}
	byID := make(map[int]*chModel.Chore, len(chores))
	for _, chore := range chores {
		byID[chore.ID] = chore
	}
	sit, err := s.hypothetical(ctx, db, actor.CircleID, periods)
	if err != nil {
		return err
	}
	seen := map[[2]int]bool{}
	for _, choice := range choices {
		period, chore := byUser[choice.UserID], byID[choice.ChoreID]
		key := [2]int{choice.UserID, choice.ChoreID}
		if period == nil || seen[key] {
			return fail(400, "Invalid choice")
		}
		if chore == nil || !visible[choice.ChoreID] || !chore.IsActive {
			if editing {
				// Clients send saved choices back, also for a task that is gone by now.
				continue
			}
			return fail(400, "Invalid choice: task not found")
		}
		seen[key] = true
		choice.PeriodID = period.ID
		switch choice.Action {
		case awModel.ActionWait, awModel.ActionKeep:
			choice.CoverUserID = nil
		case awModel.ActionCover:
			if choice.CoverUserID == nil || *choice.CoverUserID == choice.UserID {
				return fail(400, "Invalid choice: coverUserId must be somebody else")
			}
			if !isStored(previous[choice.UserID], choice) && !s.mayCover(sit, chore, *choice.CoverUserID) {
				return fail(400, "Invalid choice: that person cannot cover this task")
			}
		default:
			return fail(400, "Invalid choice: action must be cover, wait or keep")
		}
		period.Choices = append(period.Choices, choice)
	}
	return nil
}

// isStored reports whether a choice was already made. Sending it back is fine even
// when that person could not be picked today.
func isStored(stored []awModel.Choice, choice awModel.Choice) bool {
	for _, previous := range stored {
		if previous.ChoreID == choice.ChoreID && previous.Action == choice.Action && sameID(previous.CoverUserID, choice.CoverUserID) {
			return true
		}
	}
	return false
}

func (s *Service) mayCover(sit *situation, chore *chModel.Chore, userID int) bool {
	if chore.AssignedTo == nil || *chore.AssignedTo == 0 {
		return false
	}
	if chore.NextDueDate == nil {
		return sit.eligible(chore, userID)
	}
	return sit.available(chore, userID, chore.NextDueDate)
}

// hypothetical is the situation once the given periods have begun, in place of the
// ones those people have now.
func (s *Service) hypothetical(ctx context.Context, db *gorm.DB, circleID int, periods []*awModel.Period) (*situation, error) {
	open, err := awRepo.OpenPeriods(ctx, db, circleID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	replaced := map[int]bool{}
	for _, period := range periods {
		replaced[period.UserID] = true
		if period.StartAt.After(now) {
			now = period.StartAt
		}
	}
	all := append([]*awModel.Period(nil), periods...)
	for _, period := range open {
		if !replaced[period.UserID] {
			all = append(all, period)
		}
	}
	return s.load(ctx, db, circleID, awModel.NewCalendar(all), now)
}

// Preview shows what a period would do to the tasks, without changing anything.
func (s *Service) Preview(ctx context.Context, actor *uModel.UserDetails, req PreviewReq) (*Preview, error) {
	userIDs, err := s.checkPeople(ctx, s.db, actor, req.UserIDs)
	if err != nil {
		return nil, err
	}
	periods := make([]*awModel.Period, 0, len(userIDs))
	for _, userID := range userIDs {
		period := &awModel.Period{CircleID: actor.CircleID, UserID: userID, Status: awModel.StatusScheduled}
		if req.AwayID != nil {
			existing, err := s.find(ctx, s.db, actor, *req.AwayID)
			if err != nil {
				return nil, err
			}
			if existing.Status == awModel.StatusEnded {
				return nil, errNotFound
			}
			if existing.UserID != userID {
				return nil, fail(400, "awayId belongs to somebody else")
			}
			period = existing
		}
		if err := redate(period, req.PeriodReq, s.now()); err != nil {
			return nil, err
		}
		periods = append(periods, period)
	}
	if req.Choices != nil {
		if err := s.mergeChoices(ctx, s.db, actor, periods, *req.Choices, req.AwayID != nil); err != nil {
			return nil, err
		}
	}

	chosen, err := s.hypothetical(ctx, s.db, actor.CircleID, periods)
	if err != nil {
		return nil, err
	}
	chosen.lookahead = previewLookahead
	plain := make([]*awModel.Period, 0, len(periods))
	for _, period := range periods {
		without := *period
		without.Choices = nil
		plain = append(plain, &without)
	}
	usual, err := s.hypothetical(ctx, s.db, actor.CircleID, plain)
	if err != nil {
		return nil, err
	}
	usual.lookahead = previewLookahead

	chores, err := s.choreRepo.GetChoresForAway(ctx, s.db, actor.CircleID, usual.calendar.UserIDs(), nil, false)
	if err != nil {
		return nil, err
	}
	visible, err := s.choreRepo.VisibleChoreIDs(ctx, s.db, actor.CircleID, actor.ID, nil)
	if err != nil {
		return nil, err
	}
	preview := &Preview{Tasks: []PreviewTask{}}
	for _, chore := range chores {
		if !chore.IsActive || chore.NextDueDate == nil || chore.Status == chModel.ChoreStatusPendingApproval {
			continue
		}
		userID, affected := usual.affects(chore, userIDs)
		if !affected {
			continue
		}
		if !visible[chore.ID] {
			preview.HiddenCount++
			continue
		}
		preview.Tasks = append(preview.Tasks, previewTask(chosen, usual, chore, userID))
	}
	sort.SliceStable(preview.Tasks, func(i, j int) bool {
		return preview.Tasks[i].NextDueDate.Before(preview.Tasks[j].NextDueDate)
	})
	return preview, nil
}

// affects returns whose time away, among userIDs, does something to a task.
func (s *situation) affects(chore *chModel.Chore, userIDs []int) (int, bool) {
	due := chore.NextDueDate
	if chore.AssignedTo == nil || *chore.AssignedTo == 0 {
		if !s.decide(chore, due).onHold {
			return 0, false
		}
		viewers := s.viewers(chore)
		for _, userID := range userIDs {
			if contains(viewers, userID) {
				return userID, true
			}
		}
		return 0, false
	}
	people := []int{*chore.AssignedTo}
	if cover := s.coverOf(chore); cover != nil {
		people = []int{cover.OwnerID, cover.CoverUserID}
	}
	for _, userID := range people {
		if !contains(userIDs, userID) {
			continue
		}
		if period := s.calendar.AwayFor(userID, chore.ID, due, s.now); period != nil && s.engaged(period, due) {
			return userID, true
		}
	}
	return 0, false
}

func previewTask(chosen, usual *situation, chore *chModel.Chore, userID int) PreviewTask {
	task := PreviewTask{ChoreID: chore.ID, UserID: userID, Name: chore.Name, NextDueDate: chore.NextDueDate.UTC(), CoverOptions: []int{}}
	task.DefaultAction, task.DefaultCoverUserID = actionOf(usual.decide(chore, chore.NextDueDate))
	if choice, ok := chosen.calendar.Choice(userID, chore.ID); ok && choice.Action == awModel.ActionKeep {
		task.Action = awModel.ActionKeep
	} else {
		task.Action, task.CoverUserID = actionOf(chosen.decide(chore, chore.NextDueDate))
	}
	if chore.AssignedTo == nil || *chore.AssignedTo == 0 {
		return task
	}
	for _, member := range usual.members {
		if member.UserID != userID && usual.available(chore, member.UserID, chore.NextDueDate) {
			task.CoverOptions = append(task.CoverOptions, member.UserID)
		}
	}
	return task
}

func actionOf(out outcome) (awModel.Action, *int) {
	if out.onHold || out.cover == nil {
		return awModel.ActionWait, nil
	}
	id := out.cover.CoverUserID
	return awModel.ActionCover, &id
}
