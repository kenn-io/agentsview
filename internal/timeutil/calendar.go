package timeutil

import (
	"time"

	"cloud.google.com/go/civil"
	"go.kenn.io/kit/civiltime"
)

// DateBounds parses a calendar date without first assigning it a wall clock.
// Skipped dates have an empty interval at the next existing day's start.
func DateBounds(date string, loc *time.Location) (time.Time, time.Time, error) {
	d, err := civil.ParseDate(date)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	start, end, _ := civiltime.DayBounds(d, loc)
	return start, end, nil
}

// ReportDate places an instant in the same half-open day as DateBounds. When a
// clock rolls back across midnight, the wall calendar can briefly show yesterday
// after today's interval has begun. Such instants still belong to today's report.
func ReportDate(at time.Time, loc *time.Location) civil.Date {
	if loc == nil {
		loc = time.UTC
	}
	local := at.In(loc)
	date := civil.DateOf(local)
	// Most instants need no boundary calculation. A rollback can only matter
	// while the date is earlier than it was immediately before this zone regime.
	if start, _ := local.ZoneBounds(); !start.IsZero() {
		previous := civil.DateOf(start.Add(-time.Nanosecond).In(loc))
		if previous.After(date) {
			_, end, _ := civiltime.DayBounds(date, loc)
			for !at.Before(end) {
				date = date.AddDays(1)
				_, end, _ = civiltime.DayBounds(date, loc)
			}
		}
	}
	return date
}
