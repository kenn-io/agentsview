package db

import (
	"context"
	"errors"
	"time"
)

// PrewarmWindowDays lists the usual dashboard windows; 0 means all time.
var PrewarmWindowDays = []int{30, 90, 365, 0}

const prewarmAllTimeFrom = "2000-01-01"

// PrewarmAnalyticsWindows fills the saved dashboard and tools parts for each
// usual window at the default filter, one window at a time, so a later first
// open reads the saved parts. Each load takes the bulk-read slot and the
// existing singleflight, so a user opening a window meanwhile shares the work.
func (db *DB) PrewarmAnalyticsWindows(ctx context.Context, timezone string) error {
	if db.readOnly {
		return errors.New("analytics prewarm requires a writable archive")
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return err
	}
	for _, f := range prewarmFilters(loc, timezone) {
		if _, err := db.GetAnalyticsActivity(ctx, f, "day"); err != nil {
			return err
		}
		if _, err := db.GetAnalyticsTools(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

func prewarmFilters(loc *time.Location, timezone string) []AnalyticsFilter {
	today := time.Now().In(loc)
	filters := make([]AnalyticsFilter, 0, len(PrewarmWindowDays))
	for _, days := range PrewarmWindowDays {
		f := AnalyticsFilter{
			From:             prewarmAllTimeFrom,
			To:               today.Format("2006-01-02"),
			Timezone:         timezone,
			AutomatedScope:   "human",
			ExcludeAutomated: true,
		}
		if days > 0 {
			f.From = today.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
		}
		filters = append(filters, f)
	}
	return filters
}
