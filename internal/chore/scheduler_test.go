package chore

import (
	"context"
	"fmt"
	"testing"
	"time"
	_ "time/tzdata"

	chModel "donetick.com/core/internal/chore/model"
)

type scheduleTest struct {
	name          string
	chore         chModel.Chore
	completedDate time.Time
	want          *time.Time
	wantErr       bool
	wantErrMsg    string
}

func TestScheduleNextDueDateBasicTests(t *testing.T) {
	// location, err := time.LoadLocation("America/New_York")
	location, err := time.LoadLocation("UTC")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}

	now := time.Date(2025, 1, 2, 0, 15, 0, 0, location)
	tests := []scheduleTest{
		{
			name: "Daily",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDaily,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
			},
			completedDate: now,
			want:          timePtr(now.AddDate(0, 0, 1)),
		},
		{
			name: "Daily - (IsRolling)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDaily,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
				IsRolling: true,
			},
			completedDate: now.AddDate(0, 1, 0),
			want:          timePtr(now.AddDate(0, 1, 1)),
		},
		{
			name: "Weekly",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeWeekly,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
			},
			completedDate: now,
			want:          timePtr(now.AddDate(0, 0, 7)),
		},
		{
			name: "Weekly - (IsRolling)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeWeekly,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
				IsRolling: true,
			},
			completedDate: now.AddDate(1, 0, 0),
			want:          timePtr(now.AddDate(1, 0, 7)),
		},
		{
			name: "Monthly",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeMonthly,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
			},
			completedDate: now,
			want:          timePtr(now.AddDate(0, 1, 0)),
		},
		{
			name: "Monthly - (IsRolling)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeMonthly,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
				IsRolling: true,
			},
			completedDate: now.AddDate(0, 0, 2),
			want:          timePtr(now.AddDate(0, 1, 2)),
		},
		{
			name: "Yearly",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeYearly,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
			},
			completedDate: now,
			want:          timePtr(now.AddDate(1, 0, 0)),
		},
		{
			name: "Yearly - (IsRolling)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeYearly,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2024-07-07T14:30:00-04:00",
				},
				IsRolling: true,
			},
			completedDate: now.AddDate(0, 0, 2),
			want:          timePtr(now.AddDate(1, 0, 2)),
		},
	}
	executeTestTable(t, tests)
}

// A non-rolling chore that is overdue by more than one cycle must be
// scheduled for the next occurrence after the completion, keeping its
// original anchor, instead of a date that is already in the past.
func TestScheduleNextDueDateOverdueMultipleCycles(t *testing.T) {
	// Monday 2026-09-14 08:00 UTC
	dueDate := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	tests := []scheduleTest{
		{
			name: "Weekly - overdue by two cycles",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeWeekly,
				NextDueDate:   timePtr(dueDate),
			},
			completedDate: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)),
		},
		{
			name: "Weekly - overdue by one cycle",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeWeekly,
				NextDueDate:   timePtr(dueDate),
			},
			completedDate: time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 21, 8, 0, 0, 0, time.UTC)),
		},
		{
			name: "Weekly - completed early",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeWeekly,
				NextDueDate:   timePtr(dueDate),
			},
			completedDate: time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 21, 8, 0, 0, 0, time.UTC)),
		},
		{
			name: "Daily - overdue by a month",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDaily,
				NextDueDate:   timePtr(dueDate),
			},
			completedDate: time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC)),
		},
		{
			name: "Monthly - overdue by three cycles keeps day of month",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeMonthly,
				NextDueDate:   timePtr(time.Date(2026, 1, 10, 8, 0, 0, 0, time.UTC)),
			},
			completedDate: time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 5, 10, 8, 0, 0, 0, time.UTC)),
		},
		{
			name: "Yearly - overdue by two cycles",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeYearly,
				NextDueDate:   timePtr(time.Date(2024, 3, 1, 8, 0, 0, 0, time.UTC)),
			},
			completedDate: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)),
		},
	}
	executeTestTable(t, tests)
}

// Same as above for the custom repeats. Unlike the plain ones they take their
// time of day from the metadata, so it is set to match the due date here.
func TestScheduleNextDueDateOverdueMultipleCyclesCustom(t *testing.T) {
	// Monday 2026-09-14 08:00 UTC
	dueDate := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	interval := func(frequency int, unit string, due time.Time, rolling bool) chModel.Chore {
		return chModel.Chore{
			FrequencyType: chModel.FrequencyTypeInterval,
			Frequency:     frequency,
			IsRolling:     rolling,
			NextDueDate:   timePtr(due),
			FrequencyMetadataV2: &chModel.FrequencyMetadata{
				Unit: &unit,
				Time: due.Format(time.RFC3339),
			},
		}
	}
	weekdays := func(due time.Time, rolling bool, days ...string) chModel.Chore {
		meta := &chModel.FrequencyMetadata{Time: due.Format(time.RFC3339)}
		for _, day := range days {
			meta.Days = append(meta.Days, &day)
		}
		return chModel.Chore{
			FrequencyType:       chModel.FrequencyTypeDayOfTheWeek,
			IsRolling:           rolling,
			NextDueDate:         timePtr(due),
			FrequencyMetadataV2: meta,
		}
	}
	occurrences := func(pattern chModel.Weekpattern, occurrence int, due time.Time) chModel.Chore {
		chore := weekdays(due, false, "monday")
		chore.FrequencyMetadataV2.WeekPattern = &pattern
		chore.FrequencyMetadataV2.Occurrences = []*int{&occurrence}
		return chore
	}

	tests := []scheduleTest{
		{
			name:          "Interval - every 2 weeks overdue by two cycles keeps its rhythm",
			chore:         interval(2, "weeks", dueDate, false),
			completedDate: time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 26, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - every 3 days overdue by many cycles",
			chore:         interval(3, "days", dueDate, false),
			completedDate: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - every 6 hours overdue by many cycles",
			chore:         interval(6, "hours", dueDate, false),
			completedDate: time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 16, 14, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - every 3 months overdue by two cycles",
			chore:         interval(3, "months", dueDate, false),
			completedDate: time.Date(2027, 4, 1, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2027, 6, 14, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - every 2 years overdue by two cycles",
			chore:         interval(2, "years", dueDate, false),
			completedDate: time.Date(2031, 1, 1, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2032, 9, 14, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - completed at the exact time of a missed occurrence",
			chore:         interval(1, "weeks", dueDate, false),
			completedDate: time.Date(2026, 9, 28, 8, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - overdue by less than one cycle",
			chore:         interval(2, "weeks", dueDate, false),
			completedDate: time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 28, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - completed early",
			chore:         interval(2, "weeks", dueDate, false),
			completedDate: time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 28, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - skipped, which schedules from the due date",
			chore:         interval(2, "weeks", dueDate, false),
			completedDate: dueDate,
			want:          timePtr(time.Date(2026, 9, 28, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - rolling still counts from the completion",
			chore:         interval(2, "weeks", dueDate, true),
			completedDate: time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 28, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Interval - a frequency of zero cannot advance and must not hang",
			chore:         interval(0, "days", dueDate, false),
			completedDate: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
			want:          timePtr(dueDate),
		},
		{
			name:          "Interval - hours past what a duration can hold must not hang",
			chore:         interval(1, "hours", time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), false),
			completedDate: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Add(2562047 * time.Hour)),
		},
		{
			name:          "Days of the week - overdue by two weeks",
			chore:         weekdays(dueDate, false, "monday"),
			completedDate: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Days of the week - several days, missed ones are passed over",
			chore:         weekdays(dueDate, false, "monday", "wednesday", "friday"),
			completedDate: time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 25, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Days of the week - later the same day is still ahead",
			chore:         weekdays(dueDate, false, "monday"),
			completedDate: time.Date(2026, 9, 28, 6, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 28, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Days of the week - completed early",
			chore:         weekdays(dueDate, false, "monday"),
			completedDate: time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 9, 21, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Days of the week - rolling still counts from the completion",
			chore:         weekdays(dueDate, true, "monday"),
			completedDate: time.Date(2026, 9, 28, 6, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Days of the week - second Monday of the month, overdue by two months",
			chore:         occurrences(chModel.WeekPatternWeekOfMonth, 2, dueDate),
			completedDate: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:          "Days of the week - first Monday of the quarter, overdue by two quarters",
			chore:         occurrences(chModel.WeekPatternWeekOfQuarter, 1, time.Date(2026, 7, 6, 8, 0, 0, 0, time.UTC)),
			completedDate: time.Date(2027, 1, 20, 10, 0, 0, 0, time.UTC),
			want:          timePtr(time.Date(2027, 4, 5, 8, 0, 0, 0, time.UTC)),
		},
	}
	executeTestTable(t, tests)
}

// Catching up must not cost the chore its local time of day when a daylight
// saving transition lies between the due date and the completion.
func TestScheduleNextDueDateOverdueAcrossDST(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}
	// Monday 06:45 CEST; clocks go back on 2026-10-25.
	dueDate := time.Date(2026, 10, 12, 6, 45, 0, 0, berlin)
	completed := time.Date(2026, 11, 4, 10, 0, 0, 0, berlin)
	want := timePtr(time.Date(2026, 11, 9, 6, 45, 0, 0, berlin).UTC())
	unit, monday := "weeks", "monday"

	executeTestTable(t, []scheduleTest{
		{
			name: "Interval",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeInterval,
				Frequency:     1,
				NextDueDate:   timePtr(dueDate.UTC()),
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Unit:     &unit,
					Time:     dueDate.Format(time.RFC3339),
					Timezone: "Europe/Berlin",
				},
			},
			completedDate: completed.UTC(),
			want:          want,
		},
		{
			name: "Days of the week",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				NextDueDate:   timePtr(dueDate.UTC()),
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:     []*string{&monday},
					Time:     dueDate.Format(time.RFC3339),
					Timezone: "Europe/Berlin",
				},
			},
			completedDate: completed.UTC(),
			want:          want,
		},
	})
}

func TestScheduleNextDueDateInterval(t *testing.T) {
	// location, err := time.LoadLocation("America/New_York")
	location, err := time.LoadLocation("UTC")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}

	now := time.Date(2025, 1, 2, 0, 15, 0, 0, location)
	tests := []scheduleTest{
		{
			name: "Interval - 2 Days",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeInterval,
				Frequency:     2,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{ // for backward compatibility
					Time: "2024-07-07T14:30:00-04:00",
					Unit: jsonPtr("days"),
				},
			},
			completedDate: now,
			want:          timePtr(truncateToDay(now.AddDate(0, 0, 2)).Add(18*time.Hour + 30*time.Minute)),
		},
		{
			name: "Interval - 4 Weeks",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeInterval,
				Frequency:     4,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{ // for backward compatibility
					Time: "2024-07-07T14:30:00-04:00",
					Unit: jsonPtr("weeks"), // this is needed for interval calculations
				},
			},
			completedDate: now,
			want:          timePtr(truncateToDay(now.AddDate(0, 0, 4*7)).Add(18*time.Hour + 30*time.Minute)),
		},
		{
			name: "Interval - 3 Months",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeInterval,
				Frequency:     3,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{ // for backward compatibility
					Time: "2024-07-07T14:30:00-04:00", // this is needed for interval calculations
					Unit: jsonPtr("months"),
				},
			},
			completedDate: now,
			want:          timePtr(truncateToDay(now.AddDate(0, 3, 0)).Add(18*time.Hour + 30*time.Minute)),
		},
		{
			name: "Interval - 2 Years",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeInterval,
				Frequency:     2,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{ // for backward compatibility
					Time: "2024-07-07T14:30:00-04:00", // this is needed for interval calculations
					Unit: jsonPtr("years"),
				},
			},
			completedDate: now,
			want:          timePtr(truncateToDay(now.AddDate(2, 0, 0)).Add(18*time.Hour + 30*time.Minute)),
		},
	}
	executeTestTable(t, tests)
}

func TestScheduleNextDueDateDayOfWeek(t *testing.T) {
	// location, err := time.LoadLocation("America/New_York")
	location, err := time.LoadLocation("UTC")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}

	now := time.Date(2025, 1, 2, 0, 15, 0, 0, location)
	tests := []scheduleTest{
		{
			name: "Days of the week - next Monday",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				NextDueDate:   timePtr(time.Date(2025, 1, 2, 0, 12, 0, 0, location)),
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days: []*string{jsonPtr("monday")},
					Time: "2025-01-20T01:00:00-05:00",
				},
			},
			completedDate: now,
			want: func() *time.Time {
				// Calculate next Monday at 18:00 EST
				nextMonday := now.AddDate(0, 0, (int(time.Monday)-int(now.Weekday())+7)%7)
				// print the nextMonday date and time:
				fmt.Println("nextMonday:", nextMonday)
				nextMonday = truncateToDay(nextMonday).Add(6*time.Hour + 0*time.Minute)
				return &nextMonday
			}(),
		},
		// {
		// 	name: "Days of the week - next Monday(IsRolling)",
		// 	chore: chModel.Chore{
		// 		FrequencyType:     chModel.FrequencyTypeDayOfTheWeek,
		// 		IsRolling:         true,
		// 		FrequencyMetadata: jsonPtr(`{"days": ["monday"], "time": "2025-01-20T01:00:00-05:00"}`),
		// 	},

		// 	completedDate: now.AddDate(0, 1, 0),
		// 	want: func() *time.Time {
		// 		// Calculate next Thursday at 18:00 EST
		// 		completedDate := now.AddDate(0, 1, 0)
		// 		nextMonday := completedDate.AddDate(0, 0, (int(time.Monday)-int(completedDate.Weekday())+7)%7)
		// 		nextMonday = truncateToDay(nextMonday).Add(6*time.Hour + 0*time.Minute)
		// 		return &nextMonday
		// 	}(),
		// },
	}
	executeTestTable(t, tests)
}

func TestScheduleNextDueDateDayOfMonth(t *testing.T) {
	// location, err := time.LoadLocation("America/New_York")
	location, err := time.LoadLocation("UTC")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}

	now := time.Date(2025, 1, 2, 0, 15, 0, 0, location)
	tests := []scheduleTest{
		{
			name: "Day of the month - 15th of January",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheMonth,
				Frequency:     15,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2025-01-20T14:00:00-05:00",
					Unit: jsonPtr("days"),
					Months: []*string{
						jsonPtr("january"),
					},
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 15, 19, 0, 0, 0, location)),
		},
		{
			name: "Day of the month - 15th of January(isRolling)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheMonth,
				Frequency:     15,
				IsRolling:     true,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2025-01-20T02:00:00-05:00", // this is needed for interval calculations
					Unit: jsonPtr("days"),
					Months: []*string{
						jsonPtr("january"),
					},
				},
			},
			completedDate: now.AddDate(1, 1, 0),
			want:          timePtr(time.Date(2027, 1, 15, 7, 0, 0, 0, location)),
		},
		// test if completed before the 15th of the month:
		{
			name: "Day of the month - 15th of January(isRolling)(Completed before due date)",
			chore: chModel.Chore{
				NextDueDate:   timePtr(time.Date(2025, 1, 15, 18, 0, 0, 0, location)),
				FrequencyType: chModel.FrequencyTypeDayOfTheMonth,
				Frequency:     15,
				IsRolling:     true,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Time: "2025-01-20T18:00:00-05:00", // this is needed for interval calculations
					Unit: jsonPtr("days"),             // this is needed for interval calculations
					Months: []*string{
						jsonPtr("january"),
					},
				},
			},
			completedDate: now.AddDate(0, 0, 2),
			want:          timePtr(time.Date(2026, 1, 15, 18, 0, 0, 0, location)),
		},
	}
	executeTestTable(t, tests)

}

func TestScheduleNextDueDateErrors(t *testing.T) {
	// location, err := time.LoadLocation("America/New_York")
	location, err := time.LoadLocation("UTC")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}

	now := time.Date(2025, 1, 2, 0, 15, 0, 0, location)
	tests := []scheduleTest{
		{
			name: "Invalid frequency Metadata",
			chore: chModel.Chore{
				FrequencyType:       "invalid",
				FrequencyMetadataV2: &chModel.FrequencyMetadata{},
			},
			completedDate: now,
			wantErr:       true,
			wantErrMsg:    "invalid frequency type: invalid",
		},
	}
	executeTestTable(t, tests)
}
func TestScheduleNextDueDate(t *testing.T) {

}

func executeTestTable(t *testing.T, tests []scheduleTest) {

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := scheduleNextDueDate(context.TODO(), &tt.chore, tt.completedDate)
			if (err != nil) != tt.wantErr {
				t.Errorf("testcase: %s", tt.name)
				t.Errorf("scheduleNextDueDate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr {
				if err.Error() != tt.wantErrMsg {
					t.Errorf("testcase: %s", tt.name)
					t.Errorf("scheduleNextDueDate() error message = %v, wantErrMsg %v", err.Error(), tt.wantErrMsg)
				}
				return
			}

			if !equalTime(got, tt.want) {
				t.Errorf("testcase: %s", tt.name)
				t.Errorf("scheduleNextDueDate() = %v, want %v", got, tt.want)

			}
		})
	}
}
func equalTime(t1, t2 *time.Time) bool {
	if t1 == nil && t2 == nil {
		return true
	}
	if t1 == nil || t2 == nil {
		return false
	}
	return t1.Equal(*t2)
}

func timePtr(t time.Time) *time.Time {
	return &t
}

func jsonPtr(s string) *string {
	return &s
}

func truncateToDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

func intPtr(i int) *int {
	return &i
}

func TestScheduleNextDueDateWeekPatterns(t *testing.T) {
	location, err := time.LoadLocation("UTC")
	if err != nil {
		t.Fatalf("error loading location: %v", err)
	}

	// January 2025 calendar:
	// Sun Mon Tue Wed Thu Fri Sat
	//           1   2   3   4
	//  5   6   7   8   9  10  11
	// 12  13  14  15  16  17  18
	// 19  20  21  22  23  24  25
	// 26  27  28  29  30  31

	// Starting from Thursday, January 1, 2025
	now := time.Date(2025, 1, 1, 10, 0, 0, 0, location)

	tests := []scheduleTest{
		{
			name: "1st Monday of month",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("monday")},
					Time:        "2025-01-06T10:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
					Occurrences: []*int{intPtr(1)},
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 6, 10, 0, 0, 0, location)), // First Monday (Jan 6th)
		},
		{
			name: "2nd Tuesday of month",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("tuesday")},
					Time:        "2025-01-14T14:30:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
					Occurrences: []*int{intPtr(2)},
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 14, 14, 30, 0, 0, location)), // Second Tuesday (Jan 14th)
		},
		{
			name: "1st Friday of quarter",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("friday")},
					Time:        "2025-01-03T09:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfQuarter; return &w }(),
					Occurrences: []*int{intPtr(1)},
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 3, 9, 0, 0, 0, location)), // First Friday of Q1
		},
		{
			name: "Every week pattern (default behavior)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("wednesday")},
					Time:        "2025-01-08T16:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekpatternEveryWeek; return &w }(),
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 8, 16, 0, 0, 0, location)), // Next Wednesday
		},
		{
			name: "No week pattern specified (default behavior)",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days: []*string{jsonPtr("saturday")},
					Time: "2025-01-04T12:00:00Z",
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 4, 12, 0, 0, 0, location)), // Next Saturday
		},
		{
			name: "1st and 3rd Monday of month",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("monday")},
					Time:        "2025-01-03T08:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
					Occurrences: []*int{intPtr(1), intPtr(3)},
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 6, 8, 0, 0, 0, location)), // First Monday (Jan 6th)
		},
		{
			name: "Last Friday of month",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("friday")},
					Time:        "2025-01-31T17:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
					Occurrences: []*int{intPtr(-1)},
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 31, 17, 0, 0, 0, location)), // Last Friday (Jan 31st)
		},
		{
			name: "Error - week_of_month without occurrences",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("monday")},
					Time:        "2025-01-06T10:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
					Occurrences: []*int{},
				},
			},
			completedDate: now,
			wantErr:       true,
			wantErrMsg:    "week_of_month requires at least one occurrence",
		},
		{
			name: "Error - week_of_quarter without occurrences",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("friday")},
					Time:        "2025-01-03T09:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfQuarter; return &w }(),
					Occurrences: []*int{},
				},
			},
			completedDate: now,
			wantErr:       true,
			wantErrMsg:    "week_of_quarter requires at least one occurrence",
		},
		{
			name: "Backward compatibility - legacy WeekNumbers",
			chore: chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Days:        []*string{jsonPtr("monday")},
					Time:        "2025-01-06T10:00:00Z",
					WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
					WeekNumbers: []int{1}, // This should still work
				},
			},
			completedDate: now,
			want:          timePtr(time.Date(2025, 1, 6, 10, 0, 0, 0, location)), // First Monday
		},
		// {
		// 	name: "Week of month - 2nd week Tuesday",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days:        []*string{jsonPtr("tuesday")},
		// 			Time:        "2025-01-14T14:30:00Z",
		// 			WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
		// 			WeekNumbers: []int{2},
		// 		},
		// 	},
		// 	completedDate: now,
		// 	want:          timePtr(time.Date(2025, 1, 14, 14, 30, 0, 0, location)), // Second Tuesday (2nd week)
		// },
		// {
		// 	name: "Week of quarter - 1st week Friday",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days:        []*string{jsonPtr("friday")},
		// 			Time:        "2025-01-03T09:00:00Z",
		// 			WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfQuarter; return &w }(),
		// 			WeekNumbers: []int{1},
		// 		},
		// 	},
		// 	completedDate: now,
		// 	want:          timePtr(time.Date(2025, 1, 3, 9, 0, 0, 0, location)), // First Friday of Q1
		// },
		// {
		// 	name: "Every week pattern (default behavior)",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days:        []*string{jsonPtr("wednesday")},
		// 			Time:        "2025-01-08T16:00:00Z",
		// 			WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekpatternEveryWeek; return &w }(),
		// 		},
		// 	},
		// 	completedDate: now,
		// 	want:          timePtr(time.Date(2025, 1, 8, 16, 0, 0, 0, location)), // Next Wednesday
		// },
		// {
		// 	name: "No week pattern specified (default behavior)",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days: []*string{jsonPtr("saturday")},
		// 			Time: "2025-01-04T12:00:00Z",
		// 		},
		// 	},
		// 	completedDate: now,
		// 	want:          timePtr(time.Date(2025, 1, 4, 12, 0, 0, 0, location)), // Next Saturday
		// },
		// {
		// 	name: "Week of month - multiple days and weeks",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days:        []*string{jsonPtr("monday"), jsonPtr("friday")},
		// 			Time:        "2025-01-03T08:00:00Z",
		// 			WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
		// 			WeekNumbers: []int{1, 3},
		// 		},
		// 	},
		// 	completedDate: now,
		// 	want:          timePtr(time.Date(2025, 1, 3, 8, 0, 0, 0, location)), // First Friday (1st week)
		// },
		// {
		// 	name: "Error - week_of_month without week numbers",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days:        []*string{jsonPtr("monday")},
		// 			Time:        "2025-01-06T10:00:00Z",
		// 			WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfMonth; return &w }(),
		// 			WeekNumbers: []int{},
		// 		},
		// 	},
		// 	completedDate: now,
		// 	wantErr:       true,
		// 	wantErrMsg:    "week_of_month requires at least one week number",
		// },
		// {
		// 	name: "Error - week_of_quarter without week numbers",
		// 	chore: chModel.Chore{
		// 		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		// 		FrequencyMetadataV2: &chModel.FrequencyMetadata{
		// 			Days:        []*string{jsonPtr("friday")},
		// 			Time:        "2025-01-03T09:00:00Z",
		// 			WeekPattern: func() *chModel.Weekpattern { w := chModel.WeekPatternWeekOfQuarter; return &w }(),
		// 			WeekNumbers: []int{},
		// 		},
		// 	},
		// 	completedDate: now,
		// 	wantErr:       true,
		// 	wantErrMsg:    "week_of_quarter requires at least one week number",
		// },
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := scheduleNextDueDate(context.Background(), &tt.chore, tt.completedDate)
			if tt.wantErr {
				if err == nil {
					t.Errorf("scheduleNextDueDate() expected error but got none")
					return
				}
				if tt.wantErrMsg != "" && err.Error() != tt.wantErrMsg {
					t.Errorf("scheduleNextDueDate() error = %v, wantErrMsg %v", err.Error(), tt.wantErrMsg)
				}
				return
			}
			if err != nil {
				t.Errorf("scheduleNextDueDate() error = %v", err)
				return
			}
			if !equalTime(got, tt.want) {
				t.Errorf("scheduleNextDueDate() = %v, want %v", got, tt.want)
			}
		})
	}
}

// --- DST regression tests -------------------------------------------------
//
// Europe/Berlin switches CEST -> CET on 2026-10-25 and CET -> CEST on
// 2026-03-29. A chore configured for a given local time of day must keep
// that local time across both transitions.
//
// Note on constructing these cases: frequencyMetadata.Time must carry the
// offset that was in effect when the chore was created, not the offset of
// the base date. Deriving Time from the base date hides the bug, because
// the UTC hour then happens to match.

func TestScheduleNextDueDateDSTAutumnDaily(t *testing.T) {
	berlin := mustLoadBerlin(t)

	// Created in summer: 06:45 CEST == 04:45 UTC
	createdAt := time.Date(2026, 7, 1, 6, 45, 0, 0, berlin)
	// Last due the day before the transition
	lastDue := time.Date(2026, 10, 24, 6, 45, 0, 0, berlin)

	chore := chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDaily,
		Frequency:     1,
		NextDueDate:   timePtr(lastDue),
		FrequencyMetadataV2: &chModel.FrequencyMetadata{
			Time:     createdAt.Format(time.RFC3339),
			Timezone: "Europe/Berlin",
		},
	}

	got, err := scheduleNextDueDate(context.Background(), &chore, lastDue)
	if err != nil {
		t.Fatalf("scheduleNextDueDate() error = %v", err)
	}
	assertLocalTime(t, got, berlin, 2026, 10, 25, 6, 45)
}

func TestScheduleNextDueDateDSTAutumnDaysOfWeek(t *testing.T) {
	berlin := mustLoadBerlin(t)

	createdAt := time.Date(2026, 7, 1, 6, 45, 0, 0, berlin)
	// Monday after the transition; the next occurrence is the one that drifts
	lastDue := time.Date(2026, 10, 26, 6, 45, 0, 0, berlin)
	monday := "monday"

	chore := chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		Frequency:     1,
		NextDueDate:   timePtr(lastDue),
		FrequencyMetadataV2: &chModel.FrequencyMetadata{
			Days:     []*string{&monday},
			Time:     createdAt.Format(time.RFC3339),
			Timezone: "Europe/Berlin",
		},
	}

	got, err := scheduleNextDueDate(context.Background(), &chore, lastDue)
	if err != nil {
		t.Fatalf("scheduleNextDueDate() error = %v", err)
	}
	assertLocalTime(t, got, berlin, 2026, 11, 2, 6, 45)
}

func TestScheduleNextDueDateDSTSpringInterval(t *testing.T) {
	berlin := mustLoadBerlin(t)

	// Created in winter: 06:45 CET == 05:45 UTC
	createdAt := time.Date(2026, 1, 15, 6, 45, 0, 0, berlin)
	lastDue := time.Date(2026, 3, 27, 6, 45, 0, 0, berlin)
	unit := "days"

	chore := chModel.Chore{
		FrequencyType: chModel.FrequencyTypeInterval,
		Frequency:     3,
		NextDueDate:   timePtr(lastDue),
		FrequencyMetadataV2: &chModel.FrequencyMetadata{
			Unit:     &unit,
			Time:     createdAt.Format(time.RFC3339),
			Timezone: "Europe/Berlin",
		},
	}

	got, err := scheduleNextDueDate(context.Background(), &chore, lastDue)
	if err != nil {
		t.Fatalf("scheduleNextDueDate() error = %v", err)
	}
	// 27.03. + 3 days = 30.03., after the CET -> CEST transition
	assertLocalTime(t, got, berlin, 2026, 3, 30, 6, 45)
}

// TestScheduleNextDueDateRollingDayOfMonthKeepsLocalTime covers the rolling
// branch of day_of_the_month, which replaces baseDate with the stored due
// date. Reading that back in UTC and re-labeling its hour in the chore's
// location shifts the chore by the UTC offset, independent of any DST
// transition.
func TestScheduleNextDueDateRollingDayOfMonthKeepsLocalTime(t *testing.T) {
	berlin := mustLoadBerlin(t)

	createdAt := time.Date(2026, 1, 15, 6, 45, 0, 0, berlin)
	lastDue := time.Date(2026, 1, 15, 6, 45, 0, 0, berlin)
	// completed before the due date, so the rolling branch takes effect
	completed := time.Date(2026, 1, 13, 18, 0, 0, 0, berlin)

	jan := "January"
	feb := "February"

	chore := chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDayOfTheMonth,
		Frequency:     15,
		IsRolling:     true,
		NextDueDate:   timePtr(lastDue),
		FrequencyMetadataV2: &chModel.FrequencyMetadata{
			Months:   []*string{&jan, &feb},
			Time:     createdAt.Format(time.RFC3339),
			Timezone: "Europe/Berlin",
		},
	}

	got, err := scheduleNextDueDate(context.Background(), &chore, completed)
	if err != nil {
		t.Fatalf("scheduleNextDueDate() error = %v", err)
	}
	assertLocalTime(t, got, berlin, 2026, 2, 15, 6, 45)
}

// TestScheduleNextDueDateDayOfMonthAdvancesWhenUTCMonthDiffers covers a stored
// due date whose month in UTC differs from its month in the chore's timezone.
// The next occurrence must still land in the following month instead of
// repeating the same due date.
func TestScheduleNextDueDateDayOfMonthAdvancesWhenUTCMonthDiffers(t *testing.T) {
	allMonths := []*string{
		jsonPtr("January"), jsonPtr("February"), jsonPtr("March"), jsonPtr("April"),
		jsonPtr("May"), jsonPtr("June"), jsonPtr("July"), jsonPtr("August"),
		jsonPtr("September"), jsonPtr("October"), jsonPtr("November"), jsonPtr("December"),
	}

	tests := []struct {
		name     string
		timezone string
		day      int
		due      [5]int
		want     [5]int
	}{
		{
			name:     "east of UTC, early on the 1st",
			timezone: "Europe/Berlin",
			day:      1,
			due:      [5]int{2026, 1, 1, 0, 30},
			want:     [5]int{2026, 2, 1, 0, 30},
		},
		{
			name:     "west of UTC, late on the last day",
			timezone: "America/New_York",
			day:      31,
			due:      [5]int{2026, 1, 31, 23, 0},
			want:     [5]int{2026, 2, 28, 23, 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tt.timezone)
			if err != nil {
				t.Fatalf("loading %s failed despite embedded tzdata: %v", tt.timezone, err)
			}
			due := time.Date(tt.due[0], time.Month(tt.due[1]), tt.due[2], tt.due[3], tt.due[4], 0, 0, loc)

			chore := chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheMonth,
				Frequency:     tt.day,
				NextDueDate:   timePtr(due.UTC()),
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Months:   allMonths,
					Time:     due.Format(time.RFC3339),
					Timezone: tt.timezone,
				},
			}

			got, err := scheduleNextDueDate(context.Background(), &chore, due)
			if err != nil {
				t.Fatalf("scheduleNextDueDate() error = %v", err)
			}
			assertLocalTime(t, got, loc, tt.want[0], time.Month(tt.want[1]), tt.want[2], tt.want[3], tt.want[4])
		})
	}
}

// TestScheduleNextDueDateWithoutTimezoneUnchanged guards the backwards
// compatible path: without a configured timezone the scheduler must behave
// exactly as before, i.e. purely in UTC.
func TestScheduleNextDueDateWithoutTimezoneUnchanged(t *testing.T) {
	lastDue := time.Date(2026, 10, 19, 8, 30, 0, 0, time.UTC)
	monday := "monday"

	chore := chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		Frequency:     1,
		NextDueDate:   timePtr(lastDue),
		FrequencyMetadataV2: &chModel.FrequencyMetadata{
			Days: []*string{&monday},
			Time: lastDue.Format(time.RFC3339),
			// no Timezone on purpose
		},
	}

	got, err := scheduleNextDueDate(context.Background(), &chore, lastDue)
	if err != nil {
		t.Fatalf("scheduleNextDueDate() error = %v", err)
	}
	want := time.Date(2026, 10, 26, 8, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("scheduleNextDueDate() = %v, want %v", got.UTC(), want)
	}
}

// TestScheduleNextDueDateInvalidTimezoneFallsBackToUTC ensures a bad
// timezone string does not break scheduling.
func TestScheduleNextDueDateInvalidTimezoneFallsBackToUTC(t *testing.T) {
	lastDue := time.Date(2026, 10, 19, 8, 30, 0, 0, time.UTC)
	monday := "monday"

	chore := chModel.Chore{
		FrequencyType: chModel.FrequencyTypeDayOfTheWeek,
		Frequency:     1,
		NextDueDate:   timePtr(lastDue),
		FrequencyMetadataV2: &chModel.FrequencyMetadata{
			Days:     []*string{&monday},
			Time:     lastDue.Format(time.RFC3339),
			Timezone: "Not/AZone",
		},
	}

	got, err := scheduleNextDueDate(context.Background(), &chore, lastDue)
	if err != nil {
		t.Fatalf("scheduleNextDueDate() error = %v", err)
	}
	want := time.Date(2026, 10, 26, 8, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("scheduleNextDueDate() = %v, want %v", got.UTC(), want)
	}
}

// TestFirstDueDateOnSelectedWeekdayUsesLocation checks that the selected
// weekday is matched in the location the caller resolved for the chore.
func TestFirstDueDateOnSelectedWeekdayUsesLocation(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("loading Asia/Tokyo failed despite embedded tzdata: %v", err)
	}
	due := time.Date(2026, 9, 18, 15, 0, 0, 0, time.UTC) // Fri in UTC, Sat 00:00 in Tokyo
	days := []*string{jsonPtr("saturday")}

	tests := []struct {
		name string
		loc  *time.Location
		want time.Time
	}{
		{name: "already saturday in tokyo", loc: tokyo, want: due},
		{name: "friday in utc moves to saturday", loc: time.UTC, want: due.AddDate(0, 0, 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := firstDueDateOnSelectedWeekday(due, days, test.loc)
			if !got.Equal(test.want) || got.Location() != time.UTC {
				t.Errorf("firstDueDateOnSelectedWeekday() = %v, want %v", got, test.want)
			}
		})
	}
}

func mustLoadBerlin(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("loading Europe/Berlin failed despite embedded tzdata: %v", err)
	}
	return loc
}

func assertLocalTime(t *testing.T, got *time.Time, loc *time.Location,
	year int, month time.Month, day, hour, minute int) {
	t.Helper()
	if got == nil {
		t.Fatalf("scheduleNextDueDate() returned nil")
	}
	want := time.Date(year, month, day, hour, minute, 0, 0, loc)
	if !got.Equal(want) {
		t.Errorf("scheduleNextDueDate() = %v (local %v), want %v (local %v)",
			got.UTC(), got.In(loc), want.UTC(), want)
	}
}

// TestScheduleNextDueDateRollingDayOfMonthSkipsMissedDates covers a rolling
// day_of_the_month chore completed late. Dates that passed while it was open
// are skipped, so the next one is always later than the completion.
func TestScheduleNextDueDateRollingDayOfMonthSkipsMissedDates(t *testing.T) {
	allMonths := []string{
		"january", "february", "march", "april", "may", "june",
		"july", "august", "september", "october", "november", "december",
	}
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("loading America/New_York failed despite embedded tzdata: %v", err)
	}
	at := func(year int, month time.Month, day, hour int) time.Time {
		return time.Date(year, month, day, hour, 0, 0, 0, newYork)
	}

	tests := []struct {
		name      string
		day       int
		months    []string
		rolling   bool
		due       time.Time
		completed time.Time
		want      time.Time
	}{
		{
			name: "after this month's date has passed", day: 21, months: allMonths, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2027, 1, 25, 10), want: at(2027, 2, 21, 9),
		},
		{
			name: "before this month's date", day: 21, months: allMonths, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2027, 1, 10, 10), want: at(2027, 1, 21, 9),
		},
		{
			name: "on this month's date, as for weekdays", day: 21, months: allMonths, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2027, 1, 21, 7), want: at(2027, 2, 21, 9),
		},
		{
			name: "late within the month it was due", day: 21, months: allMonths, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2026, 12, 28, 10), want: at(2027, 1, 21, 9),
		},
		{
			name: "a last day clamped to a short month", day: 31, months: allMonths, rolling: true,
			due: at(2027, 1, 31, 9), completed: at(2027, 2, 28, 10), want: at(2027, 3, 31, 9),
		},
		{
			name: "same month a year later, before the date", day: 21, months: []string{"december"}, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2027, 12, 10, 10), want: at(2027, 12, 21, 9),
		},
		{
			name: "same month a year later, after the date", day: 21, months: []string{"december"}, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2027, 12, 25, 10), want: at(2028, 12, 21, 9),
		},
		{
			name: "the day is the chore's own, not UTC's", day: 21, months: allMonths, rolling: true,
			due: at(2026, 12, 21, 9), completed: at(2027, 1, 20, 22), want: at(2027, 1, 21, 9),
		},
		{
			name: "moved earlier and done early does not come back the same month", day: 21, months: allMonths, rolling: true,
			due: at(2027, 1, 18, 9), completed: at(2027, 1, 18, 10), want: at(2027, 2, 21, 9),
		},
		{
			name: "staying on schedule still returns the missed date", day: 21, months: allMonths, rolling: false,
			due: at(2026, 12, 21, 9), completed: at(2027, 1, 25, 10), want: at(2027, 1, 21, 9),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			months := make([]*string, len(tt.months))
			for i := range tt.months {
				months[i] = &tt.months[i]
			}
			chore := chModel.Chore{
				FrequencyType: chModel.FrequencyTypeDayOfTheMonth,
				Frequency:     tt.day,
				IsRolling:     tt.rolling,
				NextDueDate:   timePtr(tt.due.UTC()),
				FrequencyMetadataV2: &chModel.FrequencyMetadata{
					Months:   months,
					Time:     at(2026, 12, 21, 9).Format(time.RFC3339),
					Timezone: "America/New_York",
				},
			}

			got, err := scheduleNextDueDate(context.Background(), &chore, tt.completed.UTC())
			if err != nil {
				t.Fatalf("scheduleNextDueDate() error = %v", err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("scheduleNextDueDate() = %v, want %v", got.In(newYork), tt.want)
			}
		})
	}
}
