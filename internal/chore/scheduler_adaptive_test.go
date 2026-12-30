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

	"donetick.com/core/internal/chore/adaptive"
	chModel "donetick.com/core/internal/chore/model"
	nModel "donetick.com/core/internal/notifier/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
)

const testDay = 24 * time.Hour

func historyEntry(status chModel.ChoreHistoryStatus, at time.Time) *chModel.ChoreHistory {
	return &chModel.ChoreHistory{Status: status, PerformedAt: &at}
}

// completedDaysAgo builds completions the given number of days before now.
func completedDaysAgo(now time.Time, days ...float64) []time.Time {
	var history []time.Time
	for _, d := range days {
		at := now.Add(-time.Duration(d * float64(testDay)))
		history = append(history, at)
	}
	return history
}

func TestScheduleAdaptiveNextDueDate(t *testing.T) {
	now := utcDate(2026, time.June, 1, 9, 0)
	weekly := completedDaysAgo(now, 7, 14, 21, 28)
	tests := []struct {
		name     string
		dueDate  *time.Time
		history  []time.Time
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

		{"accidental double completion", &now, append([]time.Time{now.Add(-time.Minute)}, weekly...), 7},

		{"one long absence is ignored", &now, completedDaysAgo(now, 21, 28, 35, 42, 49), 7},
		{"weekly to biweekly shifts after two gaps", &now, completedDaysAgo(now, 14, 28, 35, 42, 49), 14},
		{"biweekly to weekly shifts after two gaps", &now, completedDaysAgo(now, 7, 14, 28, 42, 56), 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: tt.dueDate}
			got, err := learnAdaptiveSchedule(append(tt.history, now), time.UTC).afterCompletion(context.Background(), chore)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.InDelta(t, tt.wantDays, got.Sub(now).Hours()/24, 0.01)
		})
	}
}

func TestScheduleAdaptiveNextDueDate_BackdatedFollowsLatestCompletion(t *testing.T) {
	now := utcDate(2026, time.June, 1, 9, 0)
	chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: &now}

	got, err := learnAdaptiveSchedule(completedDaysAgo(now, 0, 14, 21, 7), time.UTC).afterCompletion(context.Background(), chore)
	require.NoError(t, err)
	require.Equal(t, now.Add(7*testDay), *got)
}

func TestScheduleAdaptiveSkip(t *testing.T) {
	now := utcDate(2026, time.June, 1, 9, 0)
	every3Days := completedDaysAgo(now, 3, 6, 9, 12)

	tests := []struct {
		name     string
		dueDate  *time.Time
		history  []time.Time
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
			got, err := learnAdaptiveSchedule(tt.history, time.UTC).afterSkip(context.Background(), chore, now)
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
			history := completedAt(completedDaysAgo(now, 3, 6, 9)...)
			for _, status := range []chModel.ChoreHistoryStatus{chModel.ChoreHistoryStatusSkipped, chModel.ChoreHistoryStatusRejected, chModel.ChoreHistoryStatusStarted, chModel.ChoreHistoryStatusMissed} {
				history = append(history, historyEntry(status, now.Add(-2*testDay)))
			}
			history = append(history, &chModel.ChoreHistory{Status: chModel.ChoreHistoryStatusCompleted})
			for i := 1; i <= adaptive.HistoryLimit; i++ {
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
		// Compare the learned rule separately from its history statistics.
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
			schedule := learnAdaptiveSchedule(tt.done, time.UTC)
			chore := &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive}
			got, err := schedule.afterCompletion(context.Background(), chore)
			require.NoError(t, err)
			require.Equal(t, tt.want, *got)

			pattern := schedule.describe(nil)
			require.Equal(t, len(tt.done), pattern.Completions)
			pattern.Completions = 0
			pattern.Confidence = ""
			pattern.Backtests = 0
			pattern.TypicalMinDays, pattern.TypicalMaxDays = 0, 0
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
	got, err := learnAdaptiveSchedule(done, time.UTC).afterSkip(context.Background(), chore, due.AddDate(0, 0, -1))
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
	for i := range done {
		done[i] = done[i].UTC()
	}
	schedule := learnAdaptiveSchedule(done, newYork)
	got, err := schedule.afterCompletion(context.Background(), chore)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, time.March, 8, 21, 0, 0, 0, newYork).UTC(), *got)
	require.Equal(t, []string{"sunday"}, schedule.describe(nil).Days)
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
	require.Equal(t, &chModel.AdaptivePattern{Type: chModel.AdaptivePatternWeekdays, IntervalDays: 14, Days: []string{"sunday"}, Completions: 4, Confidence: "learning", TypicalMinDays: 14, TypicalMaxDays: 14}, pattern(adaptive.ID))
	require.Nil(t, pattern(daily.ID))
}

func TestAdaptiveWorkweek(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	monday := time.Date(2026, time.February, 2, 21, 0, 0, 0, loc)
	for _, missed := range []int{-1, 23} {
		var times []time.Time
		for day := 0; day < 33; day++ {
			if day%7 < 5 && day != missed {
				times = append(times, monday.AddDate(0, 0, day).UTC())
			}
		}
		schedule := learnAdaptiveSchedule(times, loc)
		due, err := schedule.afterCompletion(context.Background(), &chModel.Chore{FrequencyType: chModel.FrequencyTypeAdaptive})
		require.NoError(t, err)
		// Friday evening is Saturday in UTC. Next Monday is after the DST transition.
		require.Equal(t, monday.AddDate(0, 0, 35).UTC(), *due)
		d := schedule.describe(due)
		require.True(t, d.Weekly)
		require.Equal(t, []string{"monday", "tuesday", "wednesday", "thursday", "friday"}, d.Days)
		require.Equal(t, adaptive.HistoryLimit, d.Completions)
		if missed < 0 {
			require.Equal(t, "high", d.Confidence)
		}
		require.NotNil(t, d.SuggestedReminderAt)
		require.True(t, d.SuggestedReminderAt.Before(*due))
	}
}

func TestAdaptiveMonthlyDates(t *testing.T) {
	for day := 1; day <= 31; day++ {
		t.Run(fmt.Sprint(day), func(t *testing.T) {
			var times []time.Time
			for m := time.January; m <= time.August; m++ {
				first := utcDate(2025, m, 1, 9, 0)
				times = append(times, utcDate(2025, m, min(day, daysInMonth(first)), 9, 0))
			}
			s := learnAdaptiveSchedule(times, time.UTC)
			require.Equal(t, day, s.pattern.dayOfMonth)
			require.Equal(t, utcDate(2025, time.September, min(day, 30), 9, 0), s.pattern.next(s.times[0], 0))
		})
	}
}

func TestAdaptiveStopDayUsesCreatorTimezone(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	at := time.Date(2026, time.March, 1, 21, 0, 0, 0, loc)
	chore := boundedChore(chModel.FrequencyTypeAdaptive, "", at, &chModel.ScheduleBounds{StopRepeating: stopOn("2026-03-08")})
	s := learnAdaptiveSchedule([]time.Time{at.UTC()}, loc)
	due, err := s.afterCompletion(context.Background(), &chore)
	require.NoError(t, err)
	require.Equal(t, at.AddDate(0, 0, 7).UTC(), *due)
	chore.FrequencyMetadataV2.ScheduleBounds.StopRepeating = stopOn("2026-03-07")
	due, err = s.afterCompletion(context.Background(), &chore)
	require.NoError(t, err)
	require.Nil(t, due)
}

func TestAdaptiveConsecutiveSkips(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	due := now.Add(4 * testDay)
	chore := chModel.Chore{Name: "cycle", FrequencyType: chModel.FrequencyTypeAdaptive, NextDueDate: &due, AssignStrategy: chModel.AssignmentStrategyNoAssignee, CircleID: 1, CreatedBy: 1, IsActive: true}
	require.NoError(t, db.Create(&chore).Error)
	for _, e := range completedAt(daysAfter(now.Add(-72*testDay), 0, 4, 8, 18, 22, 26, 36, 40, 44, 54, 58, 62, 72)...) {
		e.ChoreID = chore.ID
		require.NoError(t, db.Create(e).Error)
	}
	for _, days := range []int{8, 18, 22} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/chores/%d/skip", chore.ID), nil)
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got chModel.Chore
		require.NoError(t, db.First(&got, chore.ID).Error)
		require.Equal(t, now.Add(time.Duration(days)*testDay), *got.NextDueDate)
	}
}

func TestAdaptiveConfidenceAndRange(t *testing.T) {
	start := utcDate(2026, 1, 5, 9, 0)
	s := learnAdaptiveSchedule(daysAfter(start, 0, 7, 15, 24, 31, 41, 49, 58), time.UTC)
	due := start.Add(66 * testDay)
	d := s.describe(&due)
	require.Equal(t, 7.0, d.TypicalMinDays)
	require.Equal(t, 9.0, d.TypicalMaxDays)
	require.Equal(t, due.Add(-testDay), *d.SuggestedReminderAt)
	require.Equal(t, 6, d.Backtests)
	sparse := learnAdaptiveSchedule([]time.Time{start}, time.UTC).describe(&due)
	require.Equal(t, "learning", sparse.Confidence)
	require.Nil(t, sparse.SuggestedReminderAt)
	irregular := learnAdaptiveSchedule(daysAfter(start, 0, 2, 13, 16, 18, 31, 39, 40, 55, 58, 67), time.UTC).describe(nil)
	require.Equal(t, "low", irregular.Confidence)
}

func BenchmarkAdaptiveSchedule(b *testing.B) {
	for name, intervals := range map[string][]int{"weekly": {7}, "workweek": {1, 1, 1, 1, 3}, "cycle": {4, 4, 10}, "monthly": {29, 31, 30, 31}, "irregular": {3, 8, 2, 1, 7, 5, 9, 1, 6, 2, 4, 7, 11}} {
		b.Run(name, func(b *testing.B) {
			times := []time.Time{time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)}
			for i := 0; i < adaptive.HistoryLimit-1; i++ {
				times = append(times, times[i].AddDate(0, 0, intervals[i%len(intervals)]))
			}
			b.ReportAllocs()
			for b.Loop() {
				learnAdaptiveSchedule(append([]time.Time(nil), times...), time.UTC).describe(nil)
			}
		})
	}
}

func TestAdaptiveDetailsAndQueuedReminderAgree(t *testing.T) {
	router, db := newEditChoreTestRouter(t)
	require.True(t, db.Migrator().HasIndex(&chModel.ChoreHistory{}, "idx_chore_recent"))
	require.NoError(t, db.Create(&uModel.User{ID: 1, Username: "owner", CircleID: 1, Timezone: "America/New_York"}).Error)
	require.NoError(t, db.Create(&uModel.UserNotificationTarget{UserID: 1, Type: nModel.NotificationPlatformTelegram, TargetID: "123"}).Error)
	chore := chModel.Chore{Name: "Plants", FrequencyType: chModel.FrequencyTypeAdaptive, CircleID: 1, CreatedBy: 1, IsActive: true,
		AssignStrategy: chModel.AssignmentStrategyNoAssignee, Notification: true,
		FrequencyMetadataV2:    &chModel.FrequencyMetadata{Timezone: "UTC"},
		NotificationMetadataV2: &chModel.NotificationMetadata{AdaptiveReminder: true},
	}
	require.NoError(t, db.Create(&chore).Error)
	now := time.Now().UTC().Truncate(testDay).Add(-23 * time.Hour)
	for _, e := range completedAt(completedDaysAgo(now, 7, 14, 21, 28, 35, 42, 49, 56, 63, 70)...) {
		e.ChoreID = chore.ID
		require.NoError(t, db.Create(e).Error)
	}
	for _, step := range []struct {
		action string
		days   int
	}{{"do", 7}, {"skip", 14}} {
		w := httptest.NewRecorder()
		url := fmt.Sprintf("/chores/%d/", chore.ID)
		payload := "{}"
		if step.action == "do" {
			payload = fmt.Sprintf(`{"completedTime":%q}`, now.Format(time.RFC3339))
		}
		req := httptest.NewRequest(http.MethodPost, url+step.action, strings.NewReader(payload))
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url+"details", nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body struct {
			Res chModel.ChoreDetail `json:"res"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		d := body.Res.AdaptivePattern
		require.NotNil(t, d)
		require.Equal(t, "high", d.Confidence)
		require.Equal(t, 11, d.Completions)
		require.Equal(t, []string{strings.ToLower(now.Weekday().String())}, d.Days)
		require.Equal(t, now.AddDate(0, 0, step.days), *body.Res.NextDueDate)
		require.NotNil(t, d.SuggestedReminderAt)
		var notifications []nModel.Notification
		require.NoError(t, db.Where("chore_id = ?", chore.ID).Find(&notifications).Error)
		require.Len(t, notifications, 1)
		require.Equal(t, *d.SuggestedReminderAt, notifications[0].ScheduledFor)
		require.True(t, d.SuggestedReminderAt.Before(*body.Res.NextDueDate))
	}
}
