package main

import (
	"context"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/server"
)

// A pass reads every session row and rewrites the saved parts of every window,
// so its cost follows the archive and not the change. Sync activity therefore
// starts a pass only after writes have paused for analyticsPrewarmQuiet, or
// analyticsPrewarmMaxDelay after the first change while agents keep writing. A
// page opened before that still refills only the sessions that changed.
const (
	analyticsPrewarmQuiet    = 2 * time.Minute
	analyticsPrewarmMaxDelay = 10 * time.Minute
)

// startAnalyticsPrewarm fills the usual dashboard windows after startup, after
// sync activity, when analytics requests bring a new timezone, and after local
// midnight moves the windows.
// The returned func stops it.
func startAnalyticsPrewarm(ctx context.Context, database *archivedb.DB, broadcaster *server.Broadcaster) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	zoneWakes := database.AnalyticsTimezoneWakes()
	tz := cli.LocalTimezone()
	pass := func(ctx context.Context) error {
		return database.PrewarmAnalyticsWindows(ctx, tz)
	}
	dayKey := func() string { return database.PrewarmDayKey(tz) }
	go func() {
		defer close(done)
		runAnalyticsPrewarm(ctx, pass, dayKey, broadcaster, zoneWakes)
	}()
	return func() { cancel(); <-done }
}

// runAnalyticsPrewarm runs a pass at startup and whenever waitForPrewarm finds
// one due, until ctx ends. A failed pass is logged and repeated like a change.
func runAnalyticsPrewarm(
	ctx context.Context,
	pass func(context.Context) error,
	dayKey func() string,
	broadcaster *server.Broadcaster,
	zoneWakes <-chan struct{},
) {
	wakes, unsubscribe := broadcaster.Subscribe()
	defer unsubscribe()
	for {
		key := dayKey()
		err := pass(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("analytics prewarm: %v", err)
		}
		if !waitForPrewarm(ctx, wakes, zoneWakes, err != nil, func() bool { return dayKey() != key }) {
			return
		}
	}
}

// waitForPrewarm blocks until another pass is due: changes that have settled or
// waited long enough, a new timezone, or a date rollover found by the
// quarter-hourly check. changed says that a pass is already owed. It reports
// false when the prewarm should stop.
func waitForPrewarm(
	ctx context.Context, wakes <-chan server.Event, zoneWakes <-chan struct{},
	changed bool, rolled func() bool,
) bool {
	var due, latest time.Time
	noteChange := func() {
		now := time.Now()
		if latest.IsZero() {
			latest = now.Add(analyticsPrewarmMaxDelay)
		}
		if due = now.Add(analyticsPrewarmQuiet); due.After(latest) {
			due = latest
		}
	}
	if changed {
		noteChange()
	}
	for {
		wait := untilNextDay(time.Now())
		if !due.IsZero() {
			wait = min(wait, time.Until(due))
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case _, ok := <-wakes:
			timer.Stop()
			if !ok {
				return false
			}
			noteChange()
		case <-zoneWakes:
			timer.Stop()
			return true
		case <-timer.C:
		}
		if rolled() || !due.IsZero() && !time.Now().Before(due) {
			return true
		}
	}
}

// untilNextDay returns how long until a timezone's date can change. Offsets
// move by whole quarter hours, so waking at each quarter hour past the hour
// boundary catches every zone's midnight.
func untilNextDay(now time.Time) time.Duration {
	return now.Truncate(15 * time.Minute).Add(15*time.Minute + time.Second).Sub(now)
}
