// Package adaptive shares completion history and reminder timing between
// scheduling, chore details and notification planning.
package adaptive

import (
	"slices"
	"time"
)

const HistoryLimit = 24

// Normalize takes ownership of the timestamps. Keep the latest of accidental
// double taps and allow an uncommitted, possibly backdated completion.
func Normalize(times []time.Time, loc *time.Location) []time.Time {
	slices.SortFunc(times, func(a, b time.Time) int { return b.Compare(a) })
	out := times[:0]
	for _, at := range times {
		if len(out) > 0 && out[len(out)-1].Sub(at) < 5*time.Minute {
			continue
		}
		out = append(out, at.In(loc))
		if len(out) == HistoryLimit {
			break
		}
	}
	return out
}

// ReminderAt estimates when the next completion window opens. Use the early
// quartile of recent intervals, capped to avoid sending a reminder far ahead
// of long gaps in cycles. For very regular habits give a small head start.
// The stored due date remains authoritative after skips and manual edits.
func ReminderAt(times []time.Time, due *time.Time) *time.Time {
	if due == nil || len(times) < 3 {
		return nil
	}
	remaining := due.Sub(times[0])
	if remaining <= 0 {
		return nil
	}
	var gaps [8]time.Duration
	n := min(len(times)-1, len(gaps))
	for i := range n {
		gaps[i] = times[i].Sub(times[i+1])
	}
	slices.Sort(gaps[:n])
	typical := min(gaps[n/2], remaining)
	lead := max(remaining-gaps[(n-1)/4], min(typical/8, 3*time.Hour))
	lead = min(lead, typical/4, 24*time.Hour).Truncate(time.Minute)
	if lead <= 0 {
		return nil
	}
	at := due.Add(-lead).UTC()
	return &at
}
