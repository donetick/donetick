package chore

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
)

const testDay = 24 * time.Hour

func historyEntry(status chModel.ChoreHistoryStatus, at time.Time) *chModel.ChoreHistory {
	return &chModel.ChoreHistory{Status: status, PerformedAt: &at}
}

// completedDaysAgo builds completions the given number of days before now.
func completedDaysAgo(now time.Time, days ...float64) []*chModel.ChoreHistory {
	var history []*chModel.ChoreHistory
	for _, d := range days {
		at := now.Add(-time.Duration(d * float64(testDay)))
		history = append(history, historyEntry(chModel.ChoreHistoryStatusCompleted, at))
	}
	return history
}

func TestScheduleAdaptiveNextDueDate(t *testing.T) {
	now := utcDate(2026, time.June, 1, 9, 0)
	weekly := completedDaysAgo(now, 7, 14, 21, 28)
	with := func(entries ...*chModel.ChoreHistory) []*chModel.ChoreHistory {
		return append(entries, weekly...)
	}

	tests := []struct {
		name     string
		dueDate  *time.Time
		history  []*chModel.ChoreHistory
		wantDays float64
	}{
		{"weekly", &now, weekly, 7},
		{"daily", &now, completedDaysAgo(now, 1, 2, 3), 1},
		{"unordered history", &now, completedDaysAgo(now, 21, 7, 28, 14), 7},

		{"first completion on time", &now, nil, 7},
		{"first completion early", timePtr(now.Add(3 * testDay)), nil, 7},
		{"first completion late", timePtr(now.Add(-2 * testDay)), nil, 7},
		{"first completion without a due date", nil, nil, 7},
		{"second completion uses the only gap", &now, completedDaysAgo(now, 10), 10},

		{"pending approval of this completion", &now, with(historyEntry(chModel.ChoreHistoryStatusPendingApproval, now)), 7},
		{"rescheduled yesterday", &now, with(historyEntry(chModel.ChoreHistoryStatusRescheduled, now.Add(-testDay))), 7},
		{"skipped yesterday", &now, with(historyEntry(chModel.ChoreHistoryStatusSkipped, now.Add(-testDay))), 7},
		{"rejected yesterday", &now, with(historyEntry(chModel.ChoreHistoryStatusRejected, now.Add(-testDay))), 7},
		{"timer started", &now, with(historyEntry(chModel.ChoreHistoryStatusStarted, now.Add(-time.Hour))), 7},
		{"completion without a date", &now, with(&chModel.ChoreHistory{Status: chModel.ChoreHistoryStatusCompleted}), 7},
		{"accidental double completion", &now, with(historyEntry(chModel.ChoreHistoryStatusCompleted, now.Add(-time.Minute))), 7},

		{"one long absence is ignored", &now, completedDaysAgo(now, 21, 28, 35, 42, 49), 7},
		{"weekly to biweekly shifts after two gaps", &now, completedDaysAgo(now, 14, 28, 35, 42, 49), 14},
		{"biweekly to weekly shifts after two gaps", &now, completedDaysAgo(now, 7, 14, 28, 42, 56), 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: tt.dueDate}
			got, err := scheduleAdaptiveNextDueDate(context.Background(), chore, now, tt.history, time.UTC)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.InDelta(t, tt.wantDays, got.Sub(now).Hours()/24, 0.01)
		})
	}
}

func TestScheduleAdaptiveNextDueDate_BackdatedFollowsLatestCompletion(t *testing.T) {
	now := utcDate(2026, time.June, 1, 9, 0)
	chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: &now}

	got, err := scheduleAdaptiveNextDueDate(context.Background(), chore, now.Add(-7*testDay), completedDaysAgo(now, 0, 14, 21), time.UTC)
	require.NoError(t, err)
	require.Equal(t, now.Add(7*testDay), *got)
}

func TestScheduleAdaptiveSkip(t *testing.T) {
	now := utcDate(2026, time.June, 1, 9, 0)
	every3Days := completedDaysAgo(now, 3, 6, 9, 12)

	tests := []struct {
		name     string
		dueDate  *time.Time
		history  []*chModel.ChoreHistory
		wantDays float64
	}{
		{"upcoming moves one interval past its due date", timePtr(now.Add(testDay)), every3Days, 4},
		{"overdue moves one interval past now", timePtr(now.Add(-20 * testDay)), every3Days, 3},
		{"no due date", nil, every3Days, 3},
		{"no history", &now, nil, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: tt.dueDate}
			got, err := scheduleAdaptiveSkip(context.Background(), chore, now, tt.history, time.UTC)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.InDelta(t, tt.wantDays, got.Sub(now).Hours()/24, 0.01)
		})
	}
}

// The handlers must pick the right history: other statuses are neither learned
// from nor allowed to push real completions out of the query limit.
func TestAdaptiveChoreActions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		path    string
		dueDate bool
		pending bool
	}{
		{"complete", "do", true, false},
		{"complete without due date", "do", false, false},
		{"skip", "skip", true, false},
		{"skip without due date", "skip", false, false},
		{"approve", "approve", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			router, db := newEditChoreTestRouter(t)
			now := time.Now().UTC()
			chore := chModel.Chore{Name: "adaptive", FrequencyType: chModel.FrequencyTypeAdaptive,
				AssignStrategy: chModel.AssignmentStrategyNoAssignee, CircleID: 1, CreatedBy: 1, IsActive: true}
			if tt.dueDate {
				chore.NextDueDate = &now
			}
			history := completedDaysAgo(now, 3, 6, 9)
			for i := 1; i <= adaptiveHistoryLimit; i++ {
				history = append(history, historyEntry(chModel.ChoreHistoryStatusRescheduled, now.Add(-time.Duration(i)*time.Hour)))
			}
			if tt.pending {
				chore.Status = chModel.ChoreStatusPendingApproval
				history = append(history, historyEntry(chModel.ChoreHistoryStatusPendingApproval, now))
			}
			require.NoError(t, db.Create(&chore).Error)
			for _, entry := range history {
				entry.ChoreID = chore.ID
				entry.CompletedBy = 1
				require.NoError(t, db.Create(entry).Error)
			}

			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/%s", chore.ID, tt.path), strings.NewReader("{}"))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

			var got chModel.Chore
			require.NoError(t, db.First(&got, chore.ID).Error)
			require.True(t, got.IsActive)
			require.NotNil(t, got.NextDueDate)
			require.WithinDuration(t, now.Add(3*testDay), *got.NextDueDate, time.Minute)
		})
	}
}

func completedAt(times ...time.Time) []*chModel.ChoreHistory {
	var history []*chModel.ChoreHistory
	for _, at := range times {
		history = append(history, historyEntry(chModel.ChoreHistoryStatusCompleted, at))
	}
	return history
}

// daysAfter builds times the given number of days after start.
func daysAfter(start time.Time, days ...int) []time.Time {
	var times []time.Time
	for _, d := range days {
		times = append(times, start.AddDate(0, 0, d))
	}
	return times
}

func TestAdaptivePatterns(t *testing.T) {
	monday := utcDate(2026, time.January, 5, 9, 0)
	saturday := utcDate(2026, time.January, 3, 9, 0)
	first := 1

	tests := []struct {
		name string
		// done is every completion, the last one being the one just made.
		done []time.Time
		want time.Time
		// pattern is compared without its number of completions.
		pattern chModel.AdaptivePattern
	}{
		{
			name:    "still learning",
			done:    daysAfter(monday, 0, 5),
			want:    monday.AddDate(0, 0, 10),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternLearning, IntervalDays: 5},
		},
		{
			name:    "regular gap on changing days",
			done:    daysAfter(monday, 0, 9, 18, 27, 36, 45),
			want:    monday.AddDate(0, 0, 54),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternInterval, IntervalDays: 9},
		},
		{
			name: "every two weeks on either weekend day",
			// Sat, Sun, Sun, Sat, Sun: the last gap of 15 days ends on a Sunday.
			done:    daysAfter(saturday, 0, 15, 29, 42, 57),
			want:    saturday.AddDate(0, 0, 71),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternWeekdays, IntervalDays: 15, Days: []string{"sunday", "saturday"}},
		},
		{
			name:    "every few months on a Monday",
			done:    daysAfter(monday, 0, 84, 175, 273, 357),
			want:    monday.AddDate(0, 0, 357+84),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternWeekdays, IntervalDays: 84, Days: []string{"monday"}},
		},
		{
			name:    "Mondays and Thursdays, after a Thursday",
			done:    daysAfter(monday, 0, 3, 7, 10, 14, 17, 21, 24),
			want:    monday.AddDate(0, 0, 28),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternWeekdays, IntervalDays: 3, Days: []string{"monday", "thursday"}},
		},
		{
			name:    "one late week returns to the usual day",
			done:    daysAfter(saturday, 0, 7, 14, 21, 28, 35, 42, 51),
			want:    saturday.AddDate(0, 0, 56),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternWeekdays, IntervalDays: 7, Days: []string{"saturday"}},
		},
		{
			name:    "a second week on another day drops the old one",
			done:    daysAfter(saturday, 0, 7, 14, 21, 28, 35, 42, 53, 60),
			want:    saturday.AddDate(0, 0, 67),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternInterval, IntervalDays: 7},
		},
		{
			name: "around the first of the month",
			done: []time.Time{
				utcDate(2026, time.January, 1, 9, 0), utcDate(2026, time.January, 31, 9, 0), utcDate(2026, time.March, 2, 9, 0),
				utcDate(2026, time.April, 1, 9, 0), utcDate(2026, time.May, 2, 9, 0), utcDate(2026, time.May, 31, 9, 0),
			},
			want:    utcDate(2026, time.July, 1, 9, 0),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternDayOfMonth, IntervalDays: 30, DayOfMonth: &first},
		},
		{
			name:    "repeating 4, 4, 10 days",
			done:    daysAfter(monday, 0, 4, 8, 18, 22, 26, 36, 40, 44, 54, 58, 62, 72),
			want:    monday.AddDate(0, 0, 76),
			pattern: chModel.AdaptivePattern{Type: chModel.AdaptivePatternCycle, IntervalDays: 6, CycleDays: []float64{4, 4, 10}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			last := len(tt.done) - 1
			chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive}
			got, err := scheduleAdaptiveNextDueDate(context.Background(), chore, tt.done[last], completedAt(tt.done[:last]...), time.UTC)
			require.NoError(t, err)
			require.Equal(t, tt.want, *got)

			pattern := describeAdaptivePattern(completedAt(tt.done...), time.UTC)
			require.Equal(t, len(tt.done), pattern.Completions)
			pattern.Completions = 0
			require.Equal(t, tt.pattern, *pattern)
		})
	}
}

// Skipping consumes a step of the cycle instead of repeating it.
func TestAdaptiveSkipMovesAlongCycle(t *testing.T) {
	monday := utcDate(2026, time.January, 5, 9, 0)
	done := daysAfter(monday, 0, 4, 8, 18, 22, 26, 36, 40, 44, 54, 58, 62)
	due := monday.AddDate(0, 0, 72)
	chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: &due}
	got, err := scheduleAdaptiveSkip(context.Background(), chore, due.AddDate(0, 0, -1), completedAt(done...), time.UTC)
	require.NoError(t, err)
	require.Equal(t, monday.AddDate(0, 0, 76), *got)
}

// Sunday evening in New York is already Monday in UTC. The weekday and the time
// of day must be the user's, also across the daylight saving change in March.
func TestAdaptivePatternUsesLocalTime(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	sunday := time.Date(2026, time.February, 1, 21, 0, 0, 0, newYork)
	done := daysAfter(sunday, 0, 7, 14, 21, 28)

	chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive}
	got, err := scheduleAdaptiveNextDueDate(context.Background(), chore, done[4].UTC(), completedAt(done[:4]...), newYork)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, time.March, 8, 21, 0, 0, 0, newYork).UTC(), *got)
	require.Equal(t, []string{"sunday"}, describeAdaptivePattern(completedAt(done...), newYork).Days)
}

func TestChoreDetailExplainsAdaptivePattern(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	router, db := newEditChoreTestRouter(t)
	// The chore has no timezone of its own, so its creator's applies.
	require.NoError(t, db.Create(&uModel.User{ID: 1, Username: "owner", CircleID: 1, Timezone: "America/New_York"}).Error)
	adaptive := chModel.Chore{Name: "adaptive", FrequencyType: chModel.FrequencyTypeAdaptive, CircleID: 1, CreatedBy: 1, IsActive: true}
	daily := chModel.Chore{Name: "daily", FrequencyType: chModel.FrequencyTypeDaily, CircleID: 1, CreatedBy: 1, IsActive: true}
	require.NoError(t, db.Create(&adaptive).Error)
	require.NoError(t, db.Create(&daily).Error)
	for _, entry := range completedAt(daysAfter(time.Date(2026, time.February, 1, 21, 0, 0, 0, newYork), 0, 14, 28, 42)...) {
		entry.ChoreID = adaptive.ID
		require.NoError(t, db.Create(entry).Error)
	}

	pattern := func(id int) *chModel.AdaptivePattern {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/chores/%d/details", id), nil))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var response struct {
			Res chModel.ChoreDetail `json:"res"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		return response.Res.AdaptivePattern
	}
	require.Equal(t, &chModel.AdaptivePattern{Type: chModel.AdaptivePatternWeekdays, IntervalDays: 14, Days: []string{"sunday"}, Completions: 4}, pattern(adaptive.ID))
	require.Nil(t, pattern(daily.ID))
}
