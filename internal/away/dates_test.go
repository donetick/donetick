package away

import (
	"testing"
	"time"

	awModel "donetick.com/core/internal/away/model"
	"github.com/stretchr/testify/require"
)

func TestPeriodDatesAreCivilDaysInItsTimezone(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	back := func(date string) *string { return &date }
	for _, test := range []struct{ timezone, start, end, startAt, returnAt string }{
		{"UTC", "2026-02-01", "2026-02-05", "2026-02-01T00:00:00Z", "2026-02-05T00:00:00Z"},
		{"Pacific/Auckland", "2026-02-01", "2026-02-05", "2026-01-31T11:00:00Z", "2026-02-04T11:00:00Z"},
		{"America/New_York", "2026-03-07", "2026-03-09", "2026-03-07T05:00:00Z", "2026-03-09T04:00:00Z"}, // clocks change on the 8th
		{"Europe/Berlin", "2026-10-25", "2026-10-26", "2026-10-24T22:00:00Z", "2026-10-25T23:00:00Z"},    // a day of 25 hours
		{"Africa/Cairo", "2026-04-24", "2026-04-25", "2026-04-23T22:00:00Z", "2026-04-24T21:00:00Z"},     // midnight does not exist on the 24th
	} {
		var period awModel.Period
		require.NoError(t, setDates(&period, PeriodReq{StartDate: test.start, ReturnDate: back(test.end), Timezone: test.timezone}, now), test.timezone)
		require.Equal(t, test.startAt, period.StartAt.Format(time.RFC3339), test.timezone)
		require.Equal(t, test.returnAt, period.ReturnAt.Format(time.RFC3339), test.timezone)
		require.True(t, period.Contains(period.StartAt))
		require.True(t, period.Contains(period.ReturnAt.Add(-time.Second)))
		require.False(t, period.Contains(*period.ReturnAt), "the return day is a normal day")
	}
}
