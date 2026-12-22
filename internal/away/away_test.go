package away_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"donetick.com/core/config"
	"donetick.com/core/internal/auth"
	"donetick.com/core/internal/away"
	awModel "donetick.com/core/internal/away/model"
	"donetick.com/core/internal/chore"
	chModel "donetick.com/core/internal/chore/model"
	chRepo "donetick.com/core/internal/chore/repo"
	"donetick.com/core/internal/circle"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/database"
	dRepo "donetick.com/core/internal/device/repo"
	"donetick.com/core/internal/events"
	lRepo "donetick.com/core/internal/label/repo"
	"donetick.com/core/internal/notifier"
	"donetick.com/core/internal/notifier/dispatch"
	nModel "donetick.com/core/internal/notifier/model"
	"donetick.com/core/internal/notifier/push"
	nRepo "donetick.com/core/internal/notifier/repo"
	nps "donetick.com/core/internal/notifier/service"
	pRepo "donetick.com/core/internal/points/repo"
	pModel "donetick.com/core/internal/project/model"
	pjRepo "donetick.com/core/internal/project/repo"
	"donetick.com/core/internal/storage"
	storageRepo "donetick.com/core/internal/storage/repo"
	stRepo "donetick.com/core/internal/subtask/repo"
	tRepo "donetick.com/core/internal/thing/repo"
	"donetick.com/core/internal/user"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The circle every test plays in. Kid is Sara's sub-account.
const (
	sara = iota + 1
	ben
	cleo
	dan
	ada // admin
	kid
	outsider // in another circle
)

var names = map[int]string{sara: "Sara", ben: "Ben", cleo: "Cleo", dan: "Dan", ada: "Ada", kid: "Kid", outsider: "Olga"}

type env struct {
	*testing.T
	db      *gorm.DB
	service *away.Service
	chores  *chRepo.ChoreRepository
	engine  *gin.Engine
	clock   time.Time
}

// openDB is a file, not ":memory:": requests and background work need more than one
// connection.
var openDB = func(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "away.db")+"?_pragma=busy_timeout(5000)"), &gorm.Config{
		NowFunc: func() time.Time { return time.Now().UTC() }, // as in database.NewDatabase
	})
	require.NoError(t, err)
	return db
}

func newEnv(t *testing.T) *env {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := openDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	require.NoError(t, database.Migration(db))

	cfg := &config.Config{}
	cfg.Database.Type = db.Dialector.Name()
	cfg.WebhookConfig.QueueSize = 10
	cfg.Storage.BasePath = t.TempDir()
	users, circles, chores := uRepo.NewUserRepository(db, cfg), cRepo.NewCircleRepository(db), chRepo.NewChoreRepository(db, cfg)
	projects, devices, notifications := pjRepo.NewProjectRepository(db, cfg, chores), dRepo.NewDeviceRepository(db, cfg), nRepo.NewNotificationRepository(db)
	planner := nps.NewNotificationPlanner(notifications, circles, users, devices)
	producer := events.NewEventsProducer(cfg)
	producer.Start(context.Background())
	sender := push.NewSender(devices, notifier.NewNotifier(nil, nil, producer, nil, nil, nil))
	dispatcher := dispatch.NewDispatcher(notifications, users, devices, sender)
	service := away.NewService(db, chores, circles, planner, dispatcher, nil, chore.ReturnDueDate)

	e := &env{T: t, db: db, service: service, chores: chores, engine: gin.New(), clock: time.Now().UTC().Truncate(time.Second)}
	service.SetClock(func() time.Time { return e.clock })

	apiAuth := auth.NewMultiAuthMiddleware(nil, users)
	chore.Routes(e.engine, chore.NewHandler(chores, circles, nil, planner, notifications, tRepo.NewThingRepository(db, cfg),
		lRepo.NewLabelRepository(db, cfg), producer, stRepo.NewSubTasksRepository(db), storage.NewLocalStorage(cfg), users, devices, sender,
		storageRepo.NewStorageRepository(db, cfg), storage.NewURLSignerLocal(cfg), nil, dispatcher, projects, service), apiAuth)
	// API tokens are not let in here, so sign in directly.
	signIn := func(c *gin.Context) {
		if user, err := users.GetUserByToken(c, c.GetHeader("secretkey")); err == nil {
			c.Set("id", user)
		}
	}
	away.NewHandler(service).Register(e.engine.Group("/api/v1/away", signIn))
	circleHandler := circle.NewHandler(circles, users, chores, pRepo.NewPointsRepository(db), sender, storage.NewURLSignerLocal(cfg), cfg, projects, service)
	e.engine.DELETE("/circles/:id/members", signIn, circleHandler.DeleteCircleMember)

	require.NoError(t, db.Create(&cModel.Circle{Name: "home", CreatedBy: ada}).Error)
	require.NoError(t, db.Create(&cModel.Circle{Name: "other", CreatedBy: outsider}).Error)
	parent := sara
	for id := sara; id <= outsider; id++ {
		member := uModel.User{Username: names[id], DisplayName: names[id], CircleID: 1}
		role := cModel.UserRoleMember
		switch id {
		case ada:
			role = cModel.UserRoleAdmin
		case kid:
			member.ParentUserID, member.UserType = &parent, uModel.UserTypeChild
		case outsider:
			member.CircleID, role = 2, cModel.UserRoleAdmin
		}
		require.NoError(t, db.Create(&member).Error)
		require.Equal(t, id, member.ID)
		require.NoError(t, db.Create(&uModel.APIToken{UserID: id, Name: "t", Token: fmt.Sprint("token-", id), Scopes: auth.APITokenScopes()}).Error)
		require.NoError(t, db.Create(&cModel.UserCircle{UserID: id, CircleID: member.CircleID, Role: role, IsActive: true}).Error)
	}
	return e
}

func ptr[T any](v T) *T { return &v }

// day is noon UTC n days from the clock's day.
func (e *env) day(n int) time.Time {
	now := e.clock
	return time.Date(now.Year(), now.Month(), now.Day()+n, 12, 0, 0, 0, time.UTC)
}

func (e *env) date(n int) string { return e.day(n).Format(time.DateOnly) }

type option func(*chModel.Chore)

func every(frequency chModel.FrequencyType) option {
	return func(c *chModel.Chore) { c.FrequencyType = frequency }
}
func strategy(s chModel.AssignmentStrategy) option {
	return func(c *chModel.Chore) { c.AssignStrategy = s }
}
func anyone(c *chModel.Chore)  { c.AssignedTo = nil }
func private(c *chModel.Chore) { c.IsPrivate = true }
func createdBy(id int) option  { return func(c *chModel.Chore) { c.CreatedBy = id } }
func remind(c *chModel.Chore) {
	c.Notification = true
	c.NotificationMetadataV2 = &chModel.NotificationMetadata{Templates: []*chModel.NotificationTemplate{{Value: 0, Unit: chModel.NotificationTemplateUnitHour}}}
}

// task creates a daily round robin task of the people named, assigned to the first.
func (e *env) task(name string, due time.Time, people []int, options ...option) int {
	e.Helper()
	c := &chModel.Chore{
		Name: name, CircleID: 1, CreatedBy: ada, IsActive: true, FrequencyType: chModel.FrequencyTypeDaily, Frequency: 1,
		AssignStrategy: chModel.AssignmentStrategyRoundRobin, NextDueDate: &due,
		FrequencyMetadataV2: &chModel.FrequencyMetadata{Timezone: "UTC", Time: due.Format(time.RFC3339)}, NotificationMetadataV2: &chModel.NotificationMetadata{},
	}
	if len(people) > 0 {
		c.AssignedTo = &people[0]
	}
	for _, option := range options {
		option(c)
	}
	require.NoError(e, e.db.Create(c).Error)
	for _, id := range people {
		require.NoError(e, e.db.Create(&chModel.ChoreAssignees{ChoreID: c.ID, UserID: id}).Error)
	}
	return c.ID
}

func (e *env) get(id int) *chModel.Chore {
	e.Helper()
	var c chModel.Chore
	require.NoError(e, e.db.Preload("Assignees").First(&c, id).Error)
	return &c
}

func (e *env) assignees(id int) []int {
	ids := []int{}
	for _, assignee := range e.get(id).Assignees {
		ids = append(ids, assignee.UserID)
	}
	return ids
}

func (e *env) expect(id, assigned int, onHold bool) *chModel.Chore {
	e.Helper()
	c := e.get(id)
	require.NotNil(e, c.AssignedTo, c.Name)
	require.Equal(e, names[assigned], names[*c.AssignedTo], c.Name)
	require.Equal(e, onHold, c.OnHold, "%s on hold", c.Name)
	if !onHold {
		require.Nil(e, c.OnHoldUntil)
	}
	return c
}

func (e *env) actor(id int) *uModel.UserDetails {
	circleID := 1
	if id == outsider {
		circleID = 2
	}
	return &uModel.UserDetails{User: uModel.User{ID: id, CircleID: circleID, DisplayName: names[id]}}
}

func (e *env) leave(from int, back *int, people []int, choices ...awModel.Choice) *awModel.Period {
	e.Helper()
	req := away.CreateReq{UserIDs: people, PeriodReq: away.PeriodReq{StartDate: e.date(from), Timezone: "UTC", Choices: &choices}}
	if back != nil {
		req.ReturnDate = ptr(e.date(*back))
	}
	periods, err := e.service.Create(context.Background(), e.actor(ada), req)
	require.NoError(e, err)
	return periods[0]
}

func (e *env) back(period *awModel.Period) {
	e.Helper()
	require.NoError(e, e.service.End(context.Background(), e.actor(ada), period.ID))
}

func (e *env) reconcile() { e.service.ReconcileAll(context.Background()) }

// travel moves the clock to just after midnight UTC, n days on, and lets the job run.
func (e *env) travel(n int) {
	e.clock = e.day(n).Add(-12*time.Hour + 30*time.Second)
	e.reconcile()
}

func (e *env) call(user int, method, path string, body any) (int, map[string]any) {
	e.Helper()
	raw, err := json.Marshal(body)
	require.NoError(e, err)
	request := httptest.NewRequest(method, path, bytes.NewReader(raw))
	request.Header.Set("secretkey", fmt.Sprint("token-", user))
	recorder := httptest.NewRecorder()
	e.engine.ServeHTTP(recorder, request)
	response := map[string]any{}
	require.NoError(e, json.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	return recorder.Code, response
}

func (e *env) act(user, id int, action string) {
	e.Helper()
	code, response := e.call(user, http.MethodPost, fmt.Sprintf("/api/v1/chores/%d/%s", id, action), map[string]any{})
	require.Equal(e, 200, code, response)
}

func TestSoloTaskWaitsAndComesBack(t *testing.T) {
	e := newEnv(t)
	id := e.task("plants", e.day(1), []int{sara})
	later := e.task("rent", e.day(9), []int{sara})
	before := e.get(id).SyncVersion
	e.leave(0, ptr(5), []int{sara})

	held := e.expect(id, sara, true)
	require.True(t, held.OnHoldUntil.Equal(e.day(5).Add(-12*time.Hour)))
	require.True(t, held.NextDueDate.Equal(e.day(1)), "due dates do not move while away")
	require.Greater(t, held.SyncVersion, before)
	e.expect(later, sara, false)

	due := e.day(5)
	e.travel(5)
	require.True(t, e.expect(id, sara, false).NextDueDate.Equal(due))
	var history int64
	require.NoError(t, e.db.Model(&chModel.ChoreHistory{}).Count(&history).Error)
	require.Zero(t, history)

	// Once is enough: the next run finds nothing to do.
	version := e.get(id).SyncVersion
	e.reconcile()
	require.Equal(t, version, e.get(id).SyncVersion)
}

func TestSharedTaskIsCoveredByTheNextAvailable(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(1), []int{ben, sara, cleo, dan}, func(c *chModel.Chore) { c.AssignedTo = ptr(sara) })
	keep := e.task("bins", e.day(1), []int{sara, ben}, strategy(chModel.AssignmentStrategyKeepLastAssigned))
	random := e.task("cat", e.day(1), []int{sara, ben, cleo}, strategy(chModel.AssignmentStrategyRandom))
	period := e.leave(0, ptr(5), []int{sara})
	e.expect(id, cleo, false)
	e.expect(keep, ben, false)
	e.expect(random, ben, false)

	// Finishing a covered turn leaves the owner's place alone.
	e.act(ben, keep, "do")
	e.expect(keep, ben, false)
	e.back(period)
	e.expect(keep, sara, false)
}

func TestRotationOrderPicksTheCover(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(1), []int{sara, ben, cleo}, func(c *chModel.Chore) {
		c.AssignmentRotation = &chModel.AssignmentRotation{Mode: chModel.AssignmentRotationModeDefault, Order: []int{sara, cleo, ben}}
	})
	e.leave(0, ptr(5), []int{sara})
	e.expect(id, cleo, false)
	e.act(cleo, id, "do")
	e.expect(id, ben, false)
	e.act(ben, id, "do") // Sara's turn again, still away.
	e.expect(id, cleo, false)
}

func TestRoundRobinWalksPastTwoAdjacentPeople(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(0), []int{ben, sara, cleo, dan})
	e.leave(0, ptr(6), []int{sara, cleo})
	e.act(ben, id, "do")
	e.expect(id, dan, false) // Not Ben, where filtering the pool would restart.
	e.act(dan, id, "do")
	e.expect(id, ben, false)
}

func TestNextTurnIsPassedOverOnlyWhenDueWhileAway(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(1), []int{ben, sara, cleo})
	e.leave(0, ptr(2), []int{sara})
	e.act(ben, id, "do") // Next is due on Sara's first day back.
	e.expect(id, sara, false)
}

func TestConfiguredHandOffsKeepTheirProgressAndSkipAwayPeople(t *testing.T) {
	e := newEnv(t)
	id := e.task("kitchen", e.day(1), []int{sara, ben, cleo}, func(c *chModel.Chore) {
		c.AssignmentRotation = &chModel.AssignmentRotation{Mode: chModel.AssignmentRotationModeCompletions, Count: ptr(3), Order: []int{sara, ben, cleo}}
	})
	require.NoError(t, e.db.Create(&chModel.AssignmentRotationProgress{ChoreID: id, Counter: 1}).Error)
	e.leave(0, ptr(10), []int{sara})
	e.expect(id, ben, false)
	e.act(ben, id, "do") // Sara's second of three.
	e.expect(id, ben, false)
	var progress chModel.AssignmentRotationProgress
	require.NoError(t, e.db.First(&progress, "chore_id = ?", id).Error)
	require.Equal(t, 2, progress.Counter)
	e.act(ben, id, "do") // The third hands over to the one after the cover.
	e.expect(id, cleo, false)

	week := e.task("bathroom", e.day(1), []int{ben, sara, cleo}, every(chModel.FrequencyTypeWeekly), func(c *chModel.Chore) {
		c.AssignmentRotation = &chModel.AssignmentRotation{Mode: chModel.AssignmentRotationModeWeek, Weekday: ptr("monday"), Order: []int{ben, sara, cleo}}
	})
	e.act(ben, week, "do")
	e.expect(week, cleo, false)
}

func TestEverybodyAwayPutsTheTaskOnHold(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(1), []int{ben, sara})
	first := e.leave(0, ptr(4), []int{ben})
	e.expect(id, sara, false)
	e.leave(0, ptr(8), []int{sara})
	held := e.expect(id, ben, true)
	require.True(t, held.OnHoldUntil.Equal(e.day(4).Add(-12*time.Hour)), "until the first of them is back")

	e.act(ada, id, "do") // Still completable; nobody can take the next one.
	require.True(t, e.get(id).OnHold)
	e.back(first)
	require.False(t, e.get(id).OnHold)
	require.Equal(t, ben, *e.get(id).AssignedTo)
}

func TestAnyoneTasks(t *testing.T) {
	e := newEnv(t)
	noAssignee := strategy(chModel.AssignmentStrategyNoAssignee)
	open := e.task("post", e.day(1), nil, anyone, noAssignee)
	secret := e.task("gift", e.day(1), nil, anyone, noAssignee, private, createdBy(sara))
	rotating := e.task("windows", e.day(1), nil, func(c *chModel.Chore) { c.AssignedTo = ptr(sara) })
	period := e.leave(0, ptr(5), []int{sara})
	require.False(t, e.get(open).OnHold)
	require.True(t, e.get(secret).OnHold)
	require.Nil(t, e.get(secret).AssignedTo)
	e.expect(rotating, ben, false)
	require.Empty(t, e.assignees(rotating))

	e.leave(0, ptr(9), []int{ben, cleo, dan, ada, kid})
	require.True(t, e.get(open).OnHold)
	e.back(period)
	require.False(t, e.get(open).OnHold)
	require.False(t, e.get(secret).OnHold)
}

func TestChoices(t *testing.T) {
	e := newEnv(t)
	wait := e.task("wait", e.day(1), []int{sara, ben})
	keep := e.task("keep", e.day(1), []int{sara, ben})
	cover := e.task("cover", e.day(1), []int{sara, ben})
	secret := e.task("secret", e.day(1), []int{sara}, private, createdBy(ada), strategy(chModel.AssignmentStrategyKeepLastAssigned))
	other := e.task("secret two", e.day(1), []int{sara}, private, createdBy(ada))
	period := e.leave(0, ptr(5), []int{sara},
		awModel.Choice{ChoreID: wait, UserID: sara, Action: awModel.ActionWait},
		awModel.Choice{ChoreID: keep, UserID: sara, Action: awModel.ActionKeep},
		awModel.Choice{ChoreID: cover, UserID: sara, Action: awModel.ActionCover, CoverUserID: ptr(dan)},
		awModel.Choice{ChoreID: secret, UserID: sara, Action: awModel.ActionCover, CoverUserID: ptr(dan)},
		awModel.Choice{ChoreID: other, UserID: sara, Action: awModel.ActionCover, CoverUserID: ptr(dan)},
	)
	e.expect(wait, sara, true)
	e.expect(keep, sara, false)
	e.expect(cover, dan, false)
	e.expect(secret, dan, false)

	// Dan sees and can finish the private task, again and again while Sara is away.
	_, err := e.chores.GetChore(context.Background(), secret, dan, 1)
	require.NoError(t, err)
	e.act(dan, secret, "do")
	e.expect(secret, dan, false)
	require.ElementsMatch(t, []int{sara, dan}, e.assignees(secret))

	// The rotation goes on from Sara's place: Ben is next, then her turn comes up and
	// her choice applies to it.
	e.act(dan, cover, "do")
	e.expect(cover, ben, false)
	require.ElementsMatch(t, []int{sara, ben}, e.assignees(cover))
	e.act(ben, cover, "do")
	e.expect(cover, dan, false)
	e.act(ben, wait, "do")
	e.expect(wait, ben, false)
	e.act(ben, wait, "do")
	e.expect(wait, sara, true)

	e.back(period)
	e.expect(cover, sara, false)
	e.expect(secret, sara, false)
	e.expect(other, sara, false)
	require.Equal(t, []int{sara}, e.assignees(secret))
	_, err = e.chores.GetChore(context.Background(), secret, dan, 1)
	require.Error(t, err)
	var tombstones int64
	require.NoError(t, e.db.Table("tombstones").Where("user_id = ? AND entity_id IN ?", dan, []int{secret, other}).Count(&tombstones).Error)
	require.EqualValues(t, 2, tombstones)
}

func TestTemporaryCoverFinishesWhatWasDueBeforeTheReturn(t *testing.T) {
	for _, action := range []string{"do", "skip"} {
		e := newEnv(t)
		secret := e.task("secret", e.day(1), []int{sara, ben}, private)
		e.leave(0, ptr(3), []int{sara}, awModel.Choice{ChoreID: secret, UserID: sara, Action: awModel.ActionCover, CoverUserID: ptr(dan)})
		e.travel(3)
		e.expect(secret, dan, false)
		require.Contains(t, e.assignees(secret), dan)

		e.act(dan, secret, action)
		next := ben // round robin goes on from Sara
		if action == "skip" {
			next = sara
		}
		e.expect(secret, next, false)
		require.ElementsMatch(t, []int{sara, ben}, e.assignees(secret))
	}
}

func TestUndoRestoresTheCover(t *testing.T) {
	e := newEnv(t)
	id := e.task("bins", e.day(1), []int{sara, ben})
	period := e.leave(0, ptr(5), []int{sara}, awModel.Choice{ChoreID: id, UserID: sara, Action: awModel.ActionCover, CoverUserID: ptr(dan)})
	e.act(dan, id, "do")
	e.expect(id, ben, false)
	e.act(dan, id, "undo")
	e.expect(id, dan, false)
	e.back(period)
	e.expect(id, sara, false)
	require.ElementsMatch(t, []int{sara, ben}, e.assignees(id))
}

func TestCoverGoesAwayToo(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(1), []int{sara, ben, cleo}, strategy(chModel.AssignmentStrategyKeepLastAssigned))
	first := e.leave(0, ptr(9), []int{sara})
	e.expect(id, ben, false)
	second := e.leave(0, ptr(5), []int{ben})
	e.expect(id, cleo, false)
	e.back(second)
	e.expect(id, cleo, false)
	e.back(first)
	e.expect(id, sara, false)
}

func TestReassigningEndsTheCover(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(1), []int{sara, ben, cleo}, strategy(chModel.AssignmentStrategyKeepLastAssigned))
	period := e.leave(0, ptr(5), []int{sara})
	e.expect(id, ben, false)
	code, response := e.call(ada, http.MethodPut, fmt.Sprintf("/api/v1/chores/%d/assignee", id), map[string]any{"assignee": cleo, "updatedAt": time.Now().UTC().Add(time.Second)})
	require.Equal(t, 200, code, response)
	e.expect(id, cleo, false)
	e.back(period)
	e.expect(id, cleo, false)
}

func TestReschedulingAndCreatingApplyAtOnce(t *testing.T) {
	e := newEnv(t)
	id := e.task("report", e.day(20), []int{sara})
	e.leave(0, ptr(5), []int{sara})
	e.expect(id, sara, false)
	move := func(day int) {
		code, response := e.call(ada, http.MethodPut, fmt.Sprintf("/api/v1/chores/%d/dueDate", id), map[string]any{"dueDate": e.day(day), "updatedAt": time.Now().UTC().Add(time.Second)})
		require.Equal(t, 200, code, response)
	}
	move(2)
	e.expect(id, sara, true)
	move(8)
	require.True(t, e.expect(id, sara, false).NextDueDate.Equal(e.day(8)))

	code, response := e.call(ada, http.MethodPost, "/api/v1/chores/", map[string]any{
		"name": "new", "frequencyType": "daily", "frequency": 1, "nextDueDate": e.day(1), "assignStrategy": "round_robin",
		"assignedTo": sara, "assignees": []map[string]int{{"userId": sara}, {"userId": ben}},
	})
	require.Equal(t, 200, code, response)
	e.expect(int(response["res"].(float64)), ben, false)
}

func TestOverdueAndOutOfScopeTasks(t *testing.T) {
	e := newEnv(t)
	overdue := e.task("overdue", e.day(-3), []int{sara, ben})
	archived := e.task("archived", e.day(1), []int{sara, ben}, func(c *chModel.Chore) { c.IsActive = false })
	require.NoError(t, e.db.Model(&chModel.Chore{}).Where("id = ?", archived).Update("is_active", false).Error)
	pending := e.task("pending", e.day(1), []int{sara, ben}, func(c *chModel.Chore) { c.Status = chModel.ChoreStatusPendingApproval })
	undated := e.task("someday", e.day(1), []int{sara, ben}, func(c *chModel.Chore) { c.NextDueDate = nil })
	e.leave(0, ptr(5), []int{sara})
	e.expect(overdue, ben, false)
	for _, id := range []int{archived, pending, undated} {
		e.expect(id, sara, false)
	}
}

func TestOpenEndedPeriodLooksAWeekAhead(t *testing.T) {
	e := newEnv(t)
	soon := e.task("soon", e.day(3), []int{sara})
	later := e.task("later", e.day(12), []int{sara, ben})
	period := e.leave(0, nil, []int{sara})
	require.Nil(t, e.expect(soon, sara, true).OnHoldUntil)
	e.expect(later, sara, false)
	e.travel(6)
	e.expect(later, ben, false)
	e.back(period)
	e.expect(later, sara, false)
	e.expect(soon, sara, false)
}

func TestScheduledPeriodStartsLaterAndCanBeCancelled(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(4), []int{sara, ben})
	period := e.leave(3, ptr(8), []int{sara})
	require.Equal(t, awModel.StatusScheduled, period.Status)
	e.expect(id, sara, false)
	version := e.get(id).SyncVersion
	e.back(period)
	require.Equal(t, version, e.get(id).SyncVersion)

	e.leave(3, ptr(8), []int{sara})
	e.travel(3)
	e.expect(id, ben, false)
}

func TestEarlyReturn(t *testing.T) {
	e := newEnv(t)
	past := e.task("past", e.day(-2), []int{sara})
	future := e.task("future", e.day(2), []int{sara})
	period := e.leave(-3, ptr(9), []int{sara})
	e.expect(past, sara, true)
	e.back(period)
	due := e.expect(past, sara, false).NextDueDate
	require.False(t, due.Before(e.clock))
	require.True(t, due.Before(e.clock.Add(24*time.Hour)))
	require.True(t, e.expect(future, sara, false).NextDueDate.Equal(e.day(2)))

	// Ending it again is fine and changes nothing.
	version := e.get(past).SyncVersion
	e.back(period)
	require.Equal(t, version, e.get(past).SyncVersion)
}

func TestReconcileConcurrently(t *testing.T) {
	e := newEnv(t)
	secret := e.task("secret", e.day(3), []int{sara}, private)
	e.leave(2, ptr(6), []int{sara}, awModel.Choice{ChoreID: secret, UserID: sara, Action: awModel.ActionCover, CoverUserID: ptr(dan)})
	e.clock = e.day(2)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() { defer wg.Done(); e.reconcile() }()
	}
	wg.Wait()
	version := e.expect(secret, dan, false).SyncVersion
	require.ElementsMatch(t, []int{sara, dan}, e.assignees(secret))
	e.reconcile()
	require.Equal(t, version, e.get(secret).SyncVersion)
}

func TestCircleWithoutPeriodsIsLeftAlone(t *testing.T) {
	e := newEnv(t)
	id := e.task("dishes", e.day(0), []int{sara, ben, cleo})
	require.Nil(t, e.service.Turn(context.Background(), e.get(id), nil))
	require.False(t, e.service.Settle(context.Background(), 1, id))
	e.act(sara, id, "do")
	e.expect(id, ben, false)
}

func TestMemberLeavesTheCircle(t *testing.T) {
	e := newEnv(t)
	owned := e.task("owned", e.day(1), []int{sara, ben}, strategy(chModel.AssignmentStrategyKeepLastAssigned))
	secret := e.task("secret", e.day(1), []int{cleo}, private)
	e.leave(0, ptr(9), []int{sara, cleo}, awModel.Choice{ChoreID: secret, UserID: cleo, Action: awModel.ActionCover, CoverUserID: ptr(dan)})
	e.expect(owned, ben, false)
	e.expect(secret, dan, false)

	remove := func(id int) {
		code, response := e.call(ada, http.MethodDelete, fmt.Sprintf("/circles/1/members?member_id=%d", id), nil)
		require.Equal(t, 200, code, response)
	}
	remove(dan) // The chosen cover goes: back to Cleo, who is away.
	e.expect(secret, cleo, true)
	require.Equal(t, []int{cleo}, e.assignees(secret))

	remove(sara)
	e.expect(owned, ben, false)
	var periods, covers, grants int64
	require.NoError(t, e.db.Model(&awModel.Period{}).Where("user_id = ?", sara).Count(&periods).Error)
	require.NoError(t, e.db.Model(&awModel.Cover{}).Count(&covers).Error)
	require.NoError(t, e.db.Model(&awModel.Grant{}).Count(&grants).Error)
	require.Zero(t, periods+covers+grants)
}

func TestAccountIsDeleted(t *testing.T) {
	e := newEnv(t)
	owned := e.task("owned", e.day(1), []int{sara, ben})
	secret := e.task("secret", e.day(1), []int{cleo}, private)
	e.leave(0, ptr(9), []int{sara, cleo}, awModel.Choice{ChoreID: secret, UserID: cleo, Action: awModel.ActionCover, CoverUserID: ptr(dan)})
	e.expect(secret, dan, false)

	deletion := user.NewDeletionService(e.db, storage.NewLocalStorage(&config.Config{}))
	for _, id := range []int{dan, kid, sara} {
		result, err := deletion.DeleteUserAccount(context.Background(), id, nil)
		require.NoError(t, err)
		require.True(t, result.Success, result.Message)
	}
	e.reconcile()
	e.expect(secret, cleo, true)
	require.Equal(t, []int{cleo}, e.assignees(secret))
	e.expect(owned, ben, false)
	var left []awModel.Period
	require.NoError(t, e.db.Find(&left).Error)
	require.Len(t, left, 1)
	require.Equal(t, cleo, left[0].UserID)
}

func TestRemindersFollowWhoIsThere(t *testing.T) {
	e := newEnv(t)
	for id := sara; id <= kid; id++ {
		require.NoError(t, e.db.Create(&uModel.UserNotificationTarget{UserID: id, Type: nModel.NotificationPlatformTelegram, TargetID: fmt.Sprint(id)}).Error)
		require.NoError(t, e.db.Create(&uModel.UserNotificationPreference{UserID: id, Profile: uModel.NotificationProfileCustom,
			Overrides: uModel.NotificationOverrides{uModel.NotificationEventOnAssignment: id != cleo, uModel.NotificationEventDue: true}}).Error)
	}
	solo := e.task("solo", e.day(1), []int{sara}, remind)
	keep := e.task("keep", e.day(1), []int{sara}, remind)
	open := e.task("open", e.day(1), nil, anyone, strategy(chModel.AssignmentStrategyNoAssignee), remind)
	shared := []int{}
	for i := range 5 {
		shared = append(shared, e.task(fmt.Sprint("shared ", i), e.day(1), []int{sara, ben}, remind))
	}
	muted := e.task("muted", e.day(1), []int{sara, cleo}, remind)
	require.NoError(t, e.db.Create(&nModel.Notification{ChoreID: solo, CircleID: 1, UserID: sara, ScheduledFor: e.day(1), TypeID: 1, TargetID: "1"}).Error)

	period := e.leave(0, ptr(4), []int{sara}, awModel.Choice{ChoreID: keep, UserID: sara, Action: awModel.ActionKeep})
	require.NoError(t, e.db.Model(&chModel.Chore{}).Where("id IN ?", []int{keep, open}).Update("updated_at", gorm.Expr("updated_at")).Error)
	reminded := func(id int) []int {
		users := []int{}
		require.NoError(t, e.db.Model(&nModel.Notification{}).Where("chore_id = ?", id).Order("user_id").Pluck("user_id", &users).Error)
		return users
	}
	plan := func(id int) {
		e.service.Announce(context.Background(), id, ptr(sara), &uModel.User{ID: ada})
	}
	plan(keep)
	plan(open)
	require.Empty(t, reminded(solo))
	require.Equal(t, []int{sara}, reminded(keep))
	require.NotContains(t, reminded(open), sara)
	require.Contains(t, reminded(open), ben)
	for _, id := range shared {
		require.Equal(t, []int{ben}, reminded(id))
	}
	require.Equal(t, []int{cleo}, reminded(muted))

	// One summary for Ben, none for Cleo who muted assignments, none per task.
	var summaries []nModel.Notification
	require.NoError(t, e.db.Where("chore_id = 0").Find(&summaries).Error)
	require.Len(t, summaries, 1)
	require.Equal(t, ben, summaries[0].UserID)
	require.Equal(t, fmt.Sprintf("Sara is away until %s. You're covering 5 tasks.", e.day(4).Format("Jan 2")), summaries[0].Text)

	e.back(period)
	require.Equal(t, []int{sara}, reminded(solo))
	require.Equal(t, []int{sara}, reminded(shared[0]))
	require.NoError(t, e.db.Where("chore_id = 0").Find(&summaries).Error)
	require.Len(t, summaries, 1)
}

func TestPreviewMatchesWhatHappens(t *testing.T) {
	e := newEnv(t)
	shared := e.task("shared", e.day(1), []int{sara, ben})
	solo := e.task("solo", e.day(2), []int{sara})
	both := e.task("both", e.day(3), []int{sara, cleo})
	e.task("later", e.day(9), []int{sara})
	mine := e.task("mine", e.day(1), nil, anyone, private, createdBy(sara), strategy(chModel.AssignmentStrategyNoAssignee))
	project := pModel.Project{Name: "club", CircleID: 1, CreatedBy: ada, IsPrivate: true}
	require.NoError(t, e.db.Create(&project).Error)
	require.NoError(t, e.db.Create(&pModel.ProjectMember{ProjectID: project.ID, UserID: sara}).Error)
	club := e.task("club", e.day(1), []int{sara}, func(c *chModel.Chore) { c.ProjectID = &project.ID; c.IsPrivate = true })

	body := map[string]any{"userIds": []int{sara, cleo}, "startDate": e.date(0), "returnDate": e.date(5), "timezone": "UTC",
		"choices": []map[string]any{{"choreId": solo, "userId": sara, "action": "cover", "coverUserId": dan}}}
	code, response := e.call(ada, http.MethodPost, "/api/v1/away/preview", body)
	require.Equal(t, 200, code, response)
	res := response["res"].(map[string]any)
	require.EqualValues(t, 1, res["hiddenCount"], "Sara's private task")
	require.NotContains(t, fmt.Sprint(response), "mine")
	tasks := map[int]map[string]any{}
	for _, item := range res["tasks"].([]any) {
		task := item.(map[string]any)
		tasks[int(task["choreId"].(float64))] = task
	}
	require.Len(t, tasks, 4)
	require.Equal(t, "cover", tasks[shared]["action"])
	require.EqualValues(t, ben, tasks[shared]["coverUserId"])
	require.Equal(t, []any{2., 4., 5., 6.}, tasks[shared]["coverOptions"])
	require.Equal(t, "cover", tasks[solo]["action"])
	require.EqualValues(t, dan, tasks[solo]["coverUserId"])
	require.Equal(t, "wait", tasks[solo]["defaultAction"])
	require.Nil(t, tasks[solo]["defaultCoverUserId"])
	require.Equal(t, "wait", tasks[both]["action"])
	require.Equal(t, []any{5.}, tasks[club]["coverOptions"], "only the project's audience")
	e.expect(shared, sara, false) // Nothing changed.

	code, response = e.call(sara, http.MethodPost, "/api/v1/away/preview", map[string]any{"userIds": []int{sara}, "startDate": e.date(0), "returnDate": e.date(5), "timezone": "UTC"})
	require.Equal(t, 200, code, response)
	require.Contains(t, fmt.Sprint(response), "mine")
	for _, item := range response["res"].(map[string]any)["tasks"].([]any) {
		if task := item.(map[string]any); int(task["choreId"].(float64)) == mine {
			require.Equal(t, "wait", task["action"])
			require.Empty(t, task["coverOptions"])
		}
	}

	code, response = e.call(ada, http.MethodPost, "/api/v1/away", body)
	require.Equal(t, 201, code, response)
	require.Len(t, response["res"], 2)
	e.expect(shared, ben, false)
	e.expect(solo, dan, false)
	e.expect(both, sara, true)
	e.expect(club, sara, true)
}

func TestPreviewOfOpenEndedPeriodShowsThirtyDays(t *testing.T) {
	e := newEnv(t)
	e.task("in", e.day(20), []int{sara, ben})
	e.task("out", e.day(40), []int{sara, ben})
	_, response := e.call(sara, http.MethodPost, "/api/v1/away/preview", map[string]any{"userIds": []int{sara}, "startDate": e.date(0), "timezone": "UTC"})
	tasks := response["res"].(map[string]any)["tasks"].([]any)
	require.Len(t, tasks, 1)
	require.Equal(t, "cover", tasks[0].(map[string]any)["action"])
}

func TestPermissionsAndErrors(t *testing.T) {
	e := newEnv(t)
	body := func(changes map[string]any, people ...int) map[string]any {
		request := map[string]any{"userIds": people, "startDate": e.date(1), "returnDate": e.date(5), "timezone": "Europe/Berlin"}
		for key, value := range changes {
			request[key] = value
		}
		return request
	}
	secret := e.task("secret", e.day(1), []int{ben}, private)
	foreign := e.task("shared", e.day(1), []int{sara, ben})
	for _, test := range []struct {
		name   string
		user   int
		body   map[string]any
		status int
	}{
		{"other member", ben, body(nil, sara), 403},
		{"one of two not allowed", sara, body(nil, sara, ben), 403},
		{"child for parent", kid, body(nil, sara), 403},
		{"admin for another circle", ada, body(nil, outsider), 400},
		{"nobody", ada, body(nil), 400},
		{"bad date", sara, body(map[string]any{"startDate": "soon"}, sara), 400},
		{"back before leaving", sara, body(map[string]any{"returnDate": e.date(1)}, sara), 400},
		{"already over", sara, body(map[string]any{"startDate": e.date(-9), "returnDate": e.date(-2)}, sara), 400},
		{"unknown timezone", sara, body(map[string]any{"timezone": "Mars/Base"}, sara), 400},
		{"choice on hidden task", sara, body(map[string]any{"choices": []any{map[string]any{"choreId": secret, "userId": sara, "action": "wait"}}}, sara), 400},
		{"unknown action", sara, body(map[string]any{"choices": []any{map[string]any{"choreId": foreign, "userId": sara, "action": "x"}}}, sara), 400},
		{"cover from outside", sara, body(map[string]any{"choices": []any{map[string]any{"choreId": foreign, "userId": sara, "action": "cover", "coverUserId": outsider}}}, sara), 400},
		{"self", sara, body(nil, sara), 201},
		{"again", sara, body(nil, sara), 409},
		{"both or none", sara, body(nil, kid, sara), 409},
		{"parent for child", sara, body(nil, kid), 201},
		{"admin for member", ada, body(nil, ben), 201},
	} {
		code, response := e.call(test.user, http.MethodPost, "/api/v1/away", test.body)
		require.Equal(t, test.status, code, "%s: %v", test.name, response)
		if test.status >= 400 {
			require.IsType(t, "", response["error"], test.name)
		}
	}
	_, response := e.call(cleo, http.MethodGet, "/api/v1/away", nil)
	require.Len(t, response["res"], 3)
	_, response = e.call(outsider, http.MethodGet, "/api/v1/away", nil)
	require.Empty(t, response["res"])

	var own awModel.Period
	require.NoError(t, e.db.First(&own, "user_id = ?", sara).Error)
	path := fmt.Sprintf("/api/v1/away/%d", own.ID)
	code, _ := e.call(ben, http.MethodPut, path, body(nil))
	require.Equal(t, 403, code)
	code, _ = e.call(ben, http.MethodPost, path+"/end", nil)
	require.Equal(t, 403, code)
	code, _ = e.call(outsider, http.MethodPost, path+"/end", nil)
	require.Equal(t, 404, code)
	code, _ = e.call(kid, http.MethodPost, "/api/v1/away/999/end", nil)
	require.Equal(t, 404, code)
	code, response = e.call(sara, http.MethodPost, path+"/end", nil)
	require.Equal(t, 200, code)
	require.Equal(t, map[string]any{"id": float64(own.ID), "status": "ended"}, response["res"])
	code, _ = e.call(sara, http.MethodPut, path, body(nil))
	require.Equal(t, 404, code)
}

func TestEditingAPeriod(t *testing.T) {
	e := newEnv(t)
	shared := e.task("shared", e.day(1), []int{sara, ben})
	later := e.task("later", e.day(20), []int{sara, ben})
	gone := e.task("gone", e.day(1), []int{sara, ben})
	old := e.task("old", e.day(1), []int{sara, ben})
	secret := e.task("secret", e.day(1), []int{sara}, private, createdBy(sara))
	choice := func(id int, action string) map[string]any {
		return map[string]any{"choreId": id, "userId": sara, "action": action}
	}
	request := map[string]any{"userIds": []int{sara}, "startDate": e.date(0), "returnDate": e.date(5), "timezone": "UTC",
		"choices": []any{choice(shared, "wait"), choice(gone, "wait"), choice(old, "wait"), choice(secret, "keep")}}
	code, response := e.call(sara, http.MethodPost, "/api/v1/away", request)
	require.Equal(t, 201, code, response)
	path := fmt.Sprintf("/api/v1/away/%v", response["res"].([]any)[0].(map[string]any)["id"])
	e.expect(shared, sara, true)

	// Without choices they stay; the start of a period that has begun is fixed.
	code, response = e.call(ada, http.MethodPut, path, map[string]any{"startDate": e.date(2), "returnDate": e.date(7), "timezone": "UTC"})
	require.Equal(t, 200, code, response)
	res := response["res"].(map[string]any)
	require.Equal(t, e.date(0), res["startDate"])
	require.Equal(t, e.date(7), res["returnDate"])
	require.Len(t, res["choices"], 3, "not the one on Sara's private task")
	require.True(t, e.expect(shared, sara, true).OnHoldUntil.Equal(e.day(7).Add(-12*time.Hour)))

	// Saved choices come back even when their task is gone, archived or due later.
	_, err := e.chores.DeleteChore(context.Background(), gone)
	require.NoError(t, err)
	require.NoError(t, e.db.Model(&chModel.Chore{}).Where("id = ?", old).Update("is_active", false).Error)
	edit := map[string]any{"startDate": e.date(0), "returnDate": e.date(7), "timezone": "UTC",
		"choices": []any{choice(shared, "keep"), choice(gone, "wait"), choice(old, "wait"), choice(later, "wait")}}
	code, response = e.call(ada, http.MethodPut, path, edit)
	require.Equal(t, 200, code, response)
	require.Len(t, response["res"].(map[string]any)["choices"], 2)
	e.expect(shared, sara, false)
	code, _ = e.call(ada, http.MethodPut, path, map[string]any{"startDate": e.date(0), "returnDate": e.date(7), "timezone": "UTC", "choices": []any{choice(shared, "x")}})
	require.Equal(t, 400, code)

	// Clearing them leaves alone what Ada cannot see.
	code, response = e.call(ada, http.MethodPut, path, map[string]any{"startDate": e.date(0), "returnDate": e.date(7), "timezone": "UTC", "choices": []any{}})
	require.Equal(t, 200, code, response)
	require.Empty(t, response["res"].(map[string]any)["choices"])
	e.expect(shared, ben, false)
	_, response = e.call(sara, http.MethodGet, "/api/v1/away", nil)
	require.Len(t, response["res"].([]any)[0].(map[string]any)["choices"], 1)

	// A shorter period gives back what is due after it.
	move := e.task("mid", e.day(4), []int{sara, ben})
	e.reconcile()
	e.expect(move, ben, false)
	code, _ = e.call(sara, http.MethodPut, path, map[string]any{"startDate": e.date(0), "returnDate": e.date(3), "timezone": "UTC"})
	require.Equal(t, 200, code)
	e.expect(move, sara, false)
}

func TestTaskPayloadsCarryTheHold(t *testing.T) {
	e := newEnv(t)
	id := e.task("solo", e.day(1), []int{sara})
	e.leave(0, ptr(5), []int{sara})
	for _, path := range []string{fmt.Sprintf("/api/v1/chores/%d", id), fmt.Sprintf("/api/v1/chores/%d/details", id)} {
		code, response := e.call(ada, http.MethodGet, path, nil)
		require.Equal(t, 200, code, response)
		res := response["res"].(map[string]any)
		require.Equal(t, true, res["onHold"], path)
		until, err := time.Parse(time.RFC3339, res["onHoldUntil"].(string))
		require.NoError(t, err, path)
		require.True(t, until.Equal(e.day(5).Add(-12*time.Hour)), path)
	}
	// Editing the task does not lose the hold.
	code, response := e.call(ada, http.MethodPut, "/api/v1/chores/", map[string]any{"id": id, "name": "renamed", "frequencyType": "daily", "frequency": 1,
		"nextDueDate": e.day(1), "assignStrategy": "round_robin", "assignedTo": sara, "assignees": []map[string]int{{"userId": sara}}})
	require.Equal(t, 200, code, response)
	e.expect(id, sara, true)
}
