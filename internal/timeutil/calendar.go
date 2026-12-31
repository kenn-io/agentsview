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
