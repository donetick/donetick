package chore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const farStopDate = "2090-12-31"

// noonIn returns noon UTC the given number of days from today.
func noonIn(days int) time.Time {
	now := time.Now().UTC()
	return time.Date(now.Year(), now.Month(), now.Day()+days, 12, 0, 0, 0, time.UTC)
}

func civil(t time.Time) string { return t.Format("2006-01-02") }

func stopAfter(limit int) *chModel.StopRepeating {
	return &chModel.StopRepeating{Type: chModel.StopCompletions, CompletionLimit: &limit}
}

func bounded(period *chModel.ActivePeriod, stop *chModel.StopRepeating) *chModel.FrequencyMetadata {
	return &chModel.FrequencyMetadata{Timezone: "UTC", ScheduleBounds: &chModel.ScheduleBounds{ActivePeriod: period, StopRepeating: stop}}
}

func storeChore(t *testing.T, db *gorm.DB, chore chModel.Chore) chModel.Chore {
	t.Helper()
	chore.Name = "water plants"
	chore.Frequency = 1
	chore.AssignStrategy = chModel.AssignmentStrategyRandom
	chore.CircleID = 1
	chore.CreatedBy = 1
	require.NoError(t, db.Create(&chore).Error)
	return chore
}

func storeHistory(t *testing.T, db *gorm.DB, choreID int, status chModel.ChoreHistoryStatus, due *time.Time, performed time.Time) {
	t.Helper()
	require.NoError(t, db.Create(&chModel.ChoreHistory{ChoreID: choreID, Status: status, DueDate: due, PerformedAt: &performed, CompletedBy: 1}).Error)
}

func loadChore(t *testing.T, db *gorm.DB, id int) chModel.Chore {
	t.Helper()
	var chore chModel.Chore
	require.NoError(t, db.First(&chore, id).Error)
	return chore
}

func requireDue(t *testing.T, want time.Time, chore chModel.Chore) {
	t.Helper()
	require.NotNil(t, chore.NextDueDate)
	require.True(t, want.Equal(*chore.NextDueDate), "due date = %v, want %v", chore.NextDueDate.UTC(), want)
}

func sendJSON(t *testing.T, router *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(method, path, bytes.NewReader(raw)))
	return recorder
}

// editChore sends a chore back as stored, the way the edit form does, with some
// fields changed. A nil change leaves the field out of the request.
func editChore(t *testing.T, router *gin.Engine, db *gorm.DB, id int, changes map[string]any) chModel.Chore {
	t.Helper()
	stored := loadChore(t, db, id)
	body := map[string]any{
		"id": id, "name": stored.Name, "frequencyType": stored.FrequencyType, "frequency": stored.Frequency,
		"frequencyMetadata": stored.FrequencyMetadataV2, "nextDueDate": stored.NextDueDate,
		"isActive": stored.IsActive, "isRolling": stored.IsRolling, "assignStrategy": stored.AssignStrategy,
	}
	for key, value := range changes {
		if value == nil {
			delete(body, key)
			continue
		}
		body[key] = value
	}
	recorder := sendJSON(t, router, http.MethodPut, "/chores", body)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	return loadChore(t, db, id)
}

func TestEditChoreEndsWhenNoOccurrenceIsLeft(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	due := noonIn(10)

	chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &due, IsActive: true})
	updated := editChore(t, router, db, chore.ID, map[string]any{"frequencyMetadata": bounded(nil, stopOn(civil(noonIn(5))))})
	require.Nil(t, updated.NextDueDate)
	require.False(t, updated.IsActive, "an edit that leaves no occurrence ends the chore")

	undated := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, IsActive: true})
	updated = editChore(t, router, db, undated.ID, map[string]any{"frequencyMetadata": bounded(nil, stopOn(civil(noonIn(5))))})
	require.Nil(t, updated.NextDueDate)
	require.True(t, updated.IsActive, "a chore that simply has no due date stays active")

	cleared := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &due, IsActive: true,
		FrequencyMetadataV2: bounded(nil, stopOn(farStopDate))})
	updated = editChore(t, router, db, cleared.ID, map[string]any{"nextDueDate": json.RawMessage("null")})
	require.Nil(t, updated.NextDueDate)
	require.True(t, updated.IsActive, "removing the due date does not end the chore")
}

// Moving one date only moves that occurrence, so bounds touch the due date of an
// edit only when they or the recurrence changed.
func TestEditChoreAppliesBoundsOnlyWhenScheduleChanged(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	inSeason := utcDate(2035, time.August, 30, 12, 0)
	outOfSeason := utcDate(2035, time.September, 3, 12, 0)
	nextSeason := utcDate(2036, time.June, 1, 12, 0)
	summer := func() *chModel.FrequencyMetadata { return bounded(seasonal("06-01", "08-31"), stopOn("2036-12-31")) }
	store := func(due time.Time) int {
		return storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &due,
			IsActive: true, FrequencyMetadataV2: summer()}).ID
	}

	t.Run("rename only", func(t *testing.T) {
		requireDue(t, outOfSeason, editChore(t, router, db, store(outOfSeason), map[string]any{"name": "renamed"}))
	})
	t.Run("rename without sending the date", func(t *testing.T) {
		requireDue(t, outOfSeason, editChore(t, router, db, store(outOfSeason), map[string]any{"name": "renamed", "nextDueDate": nil}))
	})
	t.Run("postpone only", func(t *testing.T) {
		requireDue(t, outOfSeason, editChore(t, router, db, store(inSeason), map[string]any{"nextDueDate": outOfSeason}))
	})
	t.Run("postpone past the stop date", func(t *testing.T) {
		late := utcDate(2037, time.January, 5, 12, 0)
		updated := editChore(t, router, db, store(inSeason), map[string]any{"nextDueDate": late})
		requireDue(t, late, updated)
		require.True(t, updated.IsActive)
	})
	t.Run("time and timezone follow the date", func(t *testing.T) {
		metadata := summer()
		metadata.Time = "2035-09-03T12:00:00Z"
		metadata.Timezone = "Europe/Berlin"
		requireDue(t, outOfSeason, editChore(t, router, db, store(inSeason), map[string]any{
			"nextDueDate": outOfSeason, "frequencyMetadata": metadata}))
	})
	t.Run("spelling out the defaults is no change", func(t *testing.T) {
		id := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &outOfSeason, IsActive: true,
			FrequencyMetadataV2: bounded(seasonal("06-01", "08-31"), nil)}).ID
		requireDue(t, outOfSeason, editChore(t, router, db, id, map[string]any{
			"frequencyMetadata": bounded(seasonal("06-01", "08-31"), &chModel.StopRepeating{Type: chModel.StopNever})}))
	})
	t.Run("changed bounds", func(t *testing.T) {
		requireDue(t, nextSeason, editChore(t, router, db, store(outOfSeason), map[string]any{
			"frequencyMetadata": bounded(seasonal("06-01", "08-30"), stopOn("2036-12-31"))}))
	})
	t.Run("changed type", func(t *testing.T) {
		updated := editChore(t, router, db, store(outOfSeason), map[string]any{"frequencyType": "weekly"})
		requireDue(t, utcDate(2036, time.June, 2, 12, 0), updated)
	})
	t.Run("changed frequency", func(t *testing.T) {
		requireDue(t, nextSeason, editChore(t, router, db, store(outOfSeason), map[string]any{"frequency": 2}))
	})
}

func TestCreateChoreWithoutAnyOccurrenceIsRefused(t *testing.T) {
	router, db := newCreateChoreTestRouter(t)
	body := map[string]any{
		"name": "water plants", "frequencyType": "daily", "assignStrategy": "random",
		"nextDueDate": noonIn(10), "frequencyMetadata": bounded(nil, stopOn(civil(noonIn(5)))),
	}
	recorder := sendJSON(t, router, http.MethodPost, "/chores", body)
	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), errNoOccurrenceLeft)
	var count int64
	require.NoError(t, db.Model(&chModel.Chore{}).Count(&count).Error)
	require.Zero(t, count)

	body["frequencyMetadata"] = bounded(nil, stopOn(civil(noonIn(10))))
	recorder = sendJSON(t, router, http.MethodPost, "/chores", body)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func TestCompletedCountCountsOnlyCompletions(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, IsActive: true})
	get := func(path string) map[string]any {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, fmt.Sprintf(path, chore.ID), nil))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var payload struct {
			Res map[string]any `json:"res"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
		return payload.Res
	}
	require.EqualValues(t, 0, get("/chores/%d")["completedCount"])
	require.EqualValues(t, 0, get("/chores/%d/details")["completedCount"])

	for i, status := range []chModel.ChoreHistoryStatus{
		chModel.ChoreHistoryStatusCompleted, chModel.ChoreHistoryStatusCompleted, chModel.ChoreHistoryStatusSkipped,
		chModel.ChoreHistoryStatusPendingApproval, chModel.ChoreHistoryStatusRejected,
		chModel.ChoreHistoryStatusMissed, chModel.ChoreHistoryStatusRescheduled, chModel.ChoreHistoryStatusStarted,
	} {
		storeHistory(t, db, chore.ID, status, nil, noonIn(-20+i))
	}
	// Two open sessions, so the details query joins every history row twice.
	started := noonIn(-1)
	for range 2 {
		require.NoError(t, db.Create(&chModel.TimeSession{ChoreID: chore.ID, StartTime: started, UpdateAt: started}).Error)
	}

	require.EqualValues(t, 2, get("/chores/%d")["completedCount"])
	details := get("/chores/%d/details")
	require.EqualValues(t, 2, details["completedCount"])
	require.EqualValues(t, 16, details["totalCompletedCount"], "the old field is left as it was")
}

func unarchive(t *testing.T, router *gin.Engine, db *gorm.DB, id int) chModel.Chore {
	t.Helper()
	recorder := sendJSON(t, router, http.MethodPut, fmt.Sprintf("/chores/%d/unarchive", id), nil)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	chore := loadChore(t, db, id)
	require.True(t, chore.IsActive)
	return chore
}

func TestUnarchiveRestartsFinishedChore(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	always := &chModel.ActivePeriod{Type: chModel.PeriodAlways}

	t.Run("completion limit", func(t *testing.T) {
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeWeekly, FrequencyMetadataV2: bounded(always, stopAfter(1))})
		due := noonIn(-10)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, &due, noonIn(-9))
		restarted := unarchive(t, router, db, chore.ID)
		requireDue(t, noonIn(4), restarted) // the weekly slots are -10, -3 and 4
		require.Nil(t, restarted.FrequencyMetadataV2.ScheduleBounds.StopRepeating)
		require.Equal(t, always, restarted.FrequencyMetadataV2.ScheduleBounds.ActivePeriod)
		require.Equal(t, "UTC", restarted.FrequencyMetadataV2.Timezone)
	})
	t.Run("stop date passed", func(t *testing.T) {
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeWeekly, FrequencyMetadataV2: bounded(nil, stopOn(civil(noonIn(-8))))})
		due := noonIn(-10)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusSkipped, &due, noonIn(-10))
		restarted := unarchive(t, router, db, chore.ID)
		requireDue(t, noonIn(4), restarted)
		require.Nil(t, restarted.FrequencyMetadataV2.ScheduleBounds)
	})
	t.Run("stop date still ahead but no occurrence before it", func(t *testing.T) {
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeWeekly, FrequencyMetadataV2: bounded(nil, stopOn(civil(noonIn(3))))})
		due := noonIn(-1)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, &due, noonIn(-1))
		requireDue(t, noonIn(6), unarchive(t, router, db, chore.ID))
	})
	t.Run("ended by an edit", func(t *testing.T) {
		due := noonIn(10)
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeWeekly, NextDueDate: &due, IsActive: true})
		ended := editChore(t, router, db, chore.ID, map[string]any{"frequencyMetadata": bounded(nil, stopOn(civil(noonIn(5))))})
		require.False(t, ended.IsActive)
		requireDue(t, due, unarchive(t, router, db, chore.ID)) // that occurrence was never done
	})
	t.Run("season is kept", func(t *testing.T) {
		start, end := noonIn(30), noonIn(60)
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily,
			FrequencyMetadataV2: bounded(seasonal(start.Format("01-02"), end.Format("01-02")), stopAfter(1))})
		due := noonIn(-2)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, &due, due)
		requireDue(t, start, unarchive(t, router, db, chore.ID))
	})
	t.Run("rolling follows the completion", func(t *testing.T) {
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeWeekly, IsRolling: true, FrequencyMetadataV2: bounded(nil, stopAfter(1))})
		due := noonIn(-6)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, &due, noonIn(-2))
		requireDue(t, noonIn(5), unarchive(t, router, db, chore.ID))
	})
	t.Run("adaptive", func(t *testing.T) {
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, FrequencyMetadataV2: bounded(nil, stopAfter(2))})
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, nil, noonIn(-11))
		due := noonIn(-1)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, &due, noonIn(-1))
		requireDue(t, noonIn(9), unarchive(t, router, db, chore.ID))
	})
	t.Run("adaptive already overdue is due now", func(t *testing.T) {
		chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, FrequencyMetadataV2: bounded(nil, stopAfter(2))})
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, nil, noonIn(-31))
		due := noonIn(-30)
		storeHistory(t, db, chore.ID, chModel.ChoreHistoryStatusCompleted, &due, noonIn(-30))
		before := time.Now()
		restarted := unarchive(t, router, db, chore.ID)
		require.NotNil(t, restarted.NextDueDate)
		require.False(t, restarted.NextDueDate.Before(before))
	})
}

func TestUnarchiveLeavesUnfinishedChoreAlone(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	overdue := noonIn(-2)
	for name, chore := range map[string]chModel.Chore{
		"limit not met":      {FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &overdue, FrequencyMetadataV2: bounded(nil, stopAfter(2))},
		"stop date ahead":    {FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &overdue, FrequencyMetadataV2: bounded(nil, stopOn(civil(noonIn(5))))},
		"undated, stop open": {FrequencyType: chModel.FrequencyTypeDaily, FrequencyMetadataV2: bounded(nil, stopOn(civil(noonIn(5))))},
		"no bounds":          {FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &overdue},
		"one-time":           {FrequencyType: chModel.FrequencyTypeOnce},
	} {
		t.Run(name, func(t *testing.T) {
			stored := storeChore(t, db, chore)
			storeHistory(t, db, stored.ID, chModel.ChoreHistoryStatusCompleted, &overdue, overdue)
			restored := unarchive(t, router, db, stored.ID)
			require.Equal(t, stored.FrequencyMetadataV2, restored.FrequencyMetadataV2)
			if stored.NextDueDate == nil {
				require.Nil(t, restored.NextDueDate)
			} else {
				requireDue(t, overdue, restored)
			}
		})
	}
}

// The app's own "Keep repeating" goes through the edit endpoint. It leaves
// scheduleBounds out altogether when no active period remains either.
func TestEditChoreKeepsRepeating(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	due := noonIn(3)
	starting := starts(civil(noonIn(-30)))
	for name, metadata := range map[string]*chModel.FrequencyMetadata{
		"active period kept": bounded(starting, nil),
		"no bounds left":     {Timezone: "UTC"},
	} {
		t.Run(name, func(t *testing.T) {
			chore := storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, FrequencyMetadataV2: bounded(starting, stopAfter(1))})
			updated := editChore(t, router, db, chore.ID, map[string]any{"isActive": true, "nextDueDate": due, "frequencyMetadata": metadata})
			require.True(t, updated.IsActive)
			requireDue(t, due, updated)
			require.Equal(t, metadata.ScheduleBounds, updated.FrequencyMetadataV2.ScheduleBounds)
		})
	}
}

func TestEditChoreWithoutMetadataKeepsBounds(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	due := noonIn(3)
	metadata := bounded(nil, stopOn(farStopDate))
	metadata.Timezone = "Europe/Berlin"
	store := func() int {
		return storeChore(t, db, chModel.Chore{FrequencyType: chModel.FrequencyTypeDaily, NextDueDate: &due, IsActive: true, FrequencyMetadataV2: metadata}).ID
	}

	updated := editChore(t, router, db, store(), map[string]any{"frequencyMetadata": nil, "frequencyType": "weekly"})
	require.Equal(t, metadata, updated.FrequencyMetadataV2, "the bounds and the timezone their dates are in are kept")

	updated = editChore(t, router, db, store(), map[string]any{"frequencyMetadata": nil, "frequencyType": "once"})
	require.Nil(t, updated.FrequencyMetadataV2, "a chore that stops repeating has no bounds")
}
