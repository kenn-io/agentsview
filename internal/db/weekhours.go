package db

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// WeekHours is a set of hours of the week. Bit h of element d stands for hour
// h of day d, with Monday=0 through Sunday=6. The zero value selects nothing
// and means the filter is off.
type WeekHours [7]uint32

// ParseWeekHours reads comma-separated hours of the week, from 0 (Monday
// 00:00) through 167 (Sunday 23:00). An empty string is the empty set.
func ParseWeekHours(s string) (WeekHours, error) {
	var set WeekHours
	if s == "" {
		return set, nil
	}
	for part := range strings.SplitSeq(s, ",") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || n >= 7*24 {
			return WeekHours{}, fmt.Errorf("invalid hour of the week %q: use 0 through 167", part)
		}
		set[n/24] |= 1 << (n % 24)
	}
	return set, nil
}

// Active reports whether any hour is selected.
func (w WeekHours) Active() bool { return w != WeekHours{} }

// Contains reports whether the local time t falls in a selected hour.
func (w WeekHours) Contains(t time.Time) bool {
	return w[(int(t.Weekday())+6)%7]&(1<<t.Hour()) != 0
}

// Indexes lists the selected hours of the week in ascending order.
func (w WeekHours) Indexes() []int {
	var out []int
	for d, hours := range w {
		for h := range 24 {
			if hours&(1<<h) != 0 {
				out = append(out, d*24+h)
			}
		}
	}
	return out
}
