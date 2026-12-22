package chore

import (
	"context"
	"testing"
	"time"

	chModel "donetick.com/core/internal/chore/model"
	"github.com/stretchr/testify/require"
)

func TestReturnDueDate(t *testing.T) {
	at := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339, value)
		require.NoError(t, err)
		return parsed
	}
	unit := func(u string) *string { return &u }
	const utc, berlin, newYork = "UTC", "Europe/Berlin", "America/New_York"

	tests := []struct {
		name      string
		frequency chModel.FrequencyType
		every     int
		meta      chModel.FrequencyMetadata
		due       string
		returnAt  string
		zone      string // of the person
		want      string
	}{
		{"daily goes on with the return day", "daily", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-02T09:00:00Z", "2026-01-10T00:00:00Z", utc, "2026-01-10T09:00:00Z"},
		{"daily when today's time has passed", "daily", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-02T09:00:00Z", "2026-01-10T15:00:00Z", utc, "2026-01-11T09:00:00Z"},
		{"every three days keeps its rhythm", "interval", 3, chModel.FrequencyMetadata{Timezone: utc, Unit: unit("days"), Time: "2026-01-02T09:00:00Z"},
			"2026-01-02T09:00:00Z", "2026-01-10T00:00:00Z", utc, "2026-01-11T09:00:00Z"},
		{"weekly keeps its weekday", "weekly", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-03T09:00:00Z", "2026-01-12T00:00:00Z", utc, "2026-01-17T09:00:00Z"},
		{"weekly on the return day itself", "weekly", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-05T09:00:00Z", "2026-01-12T00:00:00Z", utc, "2026-01-12T09:00:00Z"},
		{"weekly a full week off is due the next day", "weekly", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-05T09:00:00Z", "2026-01-12T15:00:00Z", utc, "2026-01-13T09:00:00Z"},
		{"every two weeks is due on the return day", "interval", 2, chModel.FrequencyMetadata{Timezone: utc, Unit: unit("weeks"), Time: "2026-01-05T09:00:00Z"},
			"2026-01-05T09:00:00Z", "2026-01-08T00:00:00Z", utc, "2026-01-08T09:00:00Z"},
		{"monthly far away is due on the return day", "monthly", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-05T09:00:00Z", "2026-01-12T00:00:00Z", utc, "2026-01-12T09:00:00Z"},
		{"monthly within a week keeps its day", "monthly", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-05T09:00:00Z", "2026-02-02T00:00:00Z", utc, "2026-02-05T09:00:00Z"},
		{"one-time", "once", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-05T18:30:00Z", "2026-01-12T00:00:00Z", utc, "2026-01-12T18:30:00Z"},
		{"adaptive", "adaptive", 1, chModel.FrequencyMetadata{Timezone: utc},
			"2026-01-05T09:00:00Z", "2026-01-12T00:00:00Z", utc, "2026-01-12T09:00:00Z"},
		{"seasonal still in season", "daily", 1, chModel.FrequencyMetadata{Timezone: utc, ScheduleBounds: &chModel.ScheduleBounds{ActivePeriod: seasonal("04-01", "09-30")}},
			"2026-09-10T09:00:00Z", "2026-09-20T00:00:00Z", utc, "2026-09-20T09:00:00Z"},
		{"seasonal resuming within a week", "daily", 1, chModel.FrequencyMetadata{Timezone: utc, ScheduleBounds: &chModel.ScheduleBounds{ActivePeriod: seasonal("04-01", "09-30")}},
			"2026-09-30T09:00:00Z", "2027-03-29T00:00:00Z", utc, "2027-04-01T09:00:00Z"},
		{"seasonal out of season", "daily", 1, chModel.FrequencyMetadata{Timezone: utc, ScheduleBounds: &chModel.ScheduleBounds{ActivePeriod: seasonal("04-01", "09-30")}},
			"2026-09-25T09:00:00Z", "2026-10-10T00:00:00Z", utc, "2026-10-10T09:00:00Z"},
		{"past its stop date", "daily", 1, chModel.FrequencyMetadata{Timezone: utc, ScheduleBounds: &chModel.ScheduleBounds{StopRepeating: stopOn("2026-01-06")}},
			"2026-01-05T09:00:00Z", "2026-01-12T00:00:00Z", utc, "2026-01-12T09:00:00Z"},
		// 09:00 in Berlin is 08:00Z before and 07:00Z after 29 March 2026.
		{"daily across the clock change", "daily", 1, chModel.FrequencyMetadata{Timezone: berlin},
			"2026-03-25T08:00:00Z", "2026-03-29T22:00:00Z", berlin, "2026-03-30T07:00:00Z"},
		{"one-time across the clock change", "once", 1, chModel.FrequencyMetadata{Timezone: berlin},
			"2026-03-25T08:00:00Z", "2026-03-29T22:00:00Z", berlin, "2026-03-30T07:00:00Z"},
		{"one-time without a timezone uses the person's", "once", 1, chModel.FrequencyMetadata{},
			"2026-03-25T08:00:00Z", "2026-03-29T22:00:00Z", berlin, "2026-03-30T07:00:00Z"},
		{"task and person in different timezones", "once", 1, chModel.FrequencyMetadata{Timezone: newYork},
			"2026-01-05T14:00:00Z", "2026-01-11T23:00:00Z", berlin, "2026-01-12T14:00:00Z"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			loc, err := time.LoadLocation(test.zone)
			require.NoError(t, err)
			due, returnAt := at(test.due), at(test.returnAt)
			year, month, day := returnAt.In(loc).Date()
			chore := &chModel.Chore{FrequencyType: test.frequency, Frequency: test.every, FrequencyMetadataV2: &test.meta, NextDueDate: &due, IsRolling: true}
			got := ReturnDueDate(context.Background(), chore, returnAt, time.Date(year, month, day, 0, 0, 0, 0, loc))
			require.Equal(t, at(test.want).UTC(), got)
		})
	}
}
