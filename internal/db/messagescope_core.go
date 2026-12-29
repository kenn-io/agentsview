package db

import (
	"time"
)

// ScopeFilter is the message-grain predicate, adapted by each backend from
// AnalyticsFilter. Models holds the already-split model CSV. DayOfWeek and Hour
// are the day/hour match targets (nil = unconstrained); DayOfWeek uses ISO
// numbering Monday=0..Sunday=6. WeekHours narrows both further when active.
type ScopeFilter struct {
	Models    map[string]struct{}
	DayOfWeek *int
	Hour      *int
	WeekHours WeekHours
}

// HasTime reports whether the filter constrains the message time.
func (f ScopeFilter) HasTime() bool {
	return f.DayOfWeek != nil || f.Hour != nil || f.WeekHours.Active()
}

// MatchesDayHour reports whether a localized time satisfies the day/hour
// filter. With no constraint it always matches (even when the time is
// unparsed); with a constraint, an unparsed time never matches.
func (f ScopeFilter) MatchesDayHour(t time.Time, has bool) bool {
	if !f.HasTime() {
		return true
	}
	if !has {
		return false
	}
	if f.DayOfWeek != nil && (int(t.Weekday())+6)%7 != *f.DayOfWeek {
		return false
	}
	if f.Hour != nil && t.Hour() != *f.Hour {
		return false
	}
	return !f.WeekHours.Active() || f.WeekHours.Contains(t)
}
