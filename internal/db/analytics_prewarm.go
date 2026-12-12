package db

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// PrewarmWindowDays lists the usual dashboard windows; 0 means all time.
var PrewarmWindowDays = []int{30, 90, 365, 0}

// prewarmZones remembers the timezones that analytics requests arrived with,
// so the fill keys its saved parts for the zones real browsers use.
type prewarmZones struct {
	mu    sync.Mutex
	seen  map[string]struct{}
	wakes chan struct{}
}

// NoteAnalyticsTimezone records a request's timezone and wakes the prewarm
// when it is new.
func (db *DB) NoteAnalyticsTimezone(tz string) {
	z := &db.prewarmZones
	z.mu.Lock()
	defer z.mu.Unlock()
	if _, ok := z.seen[tz]; ok {
		return
	}
	if z.seen == nil {
		z.seen = map[string]struct{}{}
		z.wakes = make(chan struct{}, 1)
	}
	z.seen[tz] = struct{}{}
	select {
	case z.wakes <- struct{}{}:
	default:
	}
}

// AnalyticsTimezoneWakes signals when a request brings a timezone the prewarm
// has not filled.
func (db *DB) AnalyticsTimezoneWakes() <-chan struct{} {
	z := &db.prewarmZones
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.wakes == nil {
		z.seen = map[string]struct{}{}
		z.wakes = make(chan struct{}, 1)
	}
	return z.wakes
}

func (db *DB) seenAnalyticsTimezones() []string {
	z := &db.prewarmZones
	z.mu.Lock()
	defer z.mu.Unlock()
	zones := make([]string, 0, len(z.seen))
	for tz := range z.seen {
		zones = append(zones, tz)
	}
	slices.Sort(zones)
	return zones
}

// PrewarmDayKey names today's date in each prewarmed timezone. It changes when
// a date rolls over, which moves the windows.
func (db *DB) PrewarmDayKey(fallbackTimezone string) string {
	zones := db.seenAnalyticsTimezones()
	if !slices.Contains(zones, fallbackTimezone) {
		zones = append(zones, fallbackTimezone)
	}
	key := ""
	for _, tz := range zones {
		if loc, err := time.LoadLocation(tz); err == nil {
			key += tz + "=" + time.Now().In(loc).Format("2006-01-02") + ";"
		}
	}
	return key
}

// PrewarmAnalyticsWindows fills the saved dashboard and tools parts for each
// usual window at the page's default filter, in the fallback timezone and in
// each timezone analytics requests have used, one window at a time, so a later
// first open reads the saved parts. Each load takes the bulk-read slot and the
// existing singleflight, so a user opening a window meanwhile shares the work.
func (db *DB) PrewarmAnalyticsWindows(ctx context.Context, fallbackTimezone string) error {
	if db.readOnly {
		return errors.New("analytics prewarm requires a writable archive")
	}
	zones := db.seenAnalyticsTimezones()
	if !slices.Contains(zones, fallbackTimezone) {
		zones = append(zones, fallbackTimezone)
	}
	earliest := ""
	if stats, err := db.GetStats(ctx, false, true); err != nil {
		return err
	} else if stats.EarliestSession != nil && len(*stats.EarliestSession) >= 10 {
		earliest = (*stats.EarliestSession)[:10]
	}
	for _, tz := range zones {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return err
		}
		for _, f := range prewarmFilters(time.Now().In(loc), tz, earliest) {
			if _, err := db.GetAnalyticsActivity(ctx, f, "day"); err != nil {
				return err
			}
			if _, err := db.GetAnalyticsTools(ctx, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// prewarmFilters builds the page's preset filters. The all-time start is the
// earliest session's date, or a year back for an empty archive, as the page
// does.
func prewarmFilters(today time.Time, timezone, earliest string) []AnalyticsFilter {
	filters := make([]AnalyticsFilter, 0, len(PrewarmWindowDays))
	for _, days := range PrewarmWindowDays {
		f := AnalyticsFilter{
			To:               today.Format("2006-01-02"),
			Timezone:         timezone,
			AutomatedScope:   "human",
			ExcludeAutomated: true,
		}
		switch {
		case days > 0:
			f.From = today.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
		case earliest != "":
			f.From = earliest
		default:
			f.From = today.AddDate(0, 0, -365).Format("2006-01-02")
		}
		filters = append(filters, f)
	}
	return filters
}
