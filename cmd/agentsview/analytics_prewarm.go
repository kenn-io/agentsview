package main

import (
	"context"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

// startAnalyticsPrewarm fills the usual dashboard windows after startup, after
// sync activity, when analytics requests bring a new timezone, and after local
// midnight moves the windows. Sync events arrive at the broadcaster's coalescing interval at most.
// The returned func stops it.
func startAnalyticsPrewarm(ctx context.Context, database *db.DB, broadcaster *server.Broadcaster) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	zoneWakes := database.AnalyticsTimezoneWakes()
	tz := localTimezone()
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

// runAnalyticsPrewarm runs a pass at startup and after each wake until ctx
// ends. A failed pass is logged and the windows fill on the next wake.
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
		if err := pass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("analytics prewarm: %v", err)
		}
		if !waitForPrewarm(ctx, wakes, zoneWakes, func() bool { return dayKey() != key }) {
			return
		}
	}
}

// waitForPrewarm blocks until another pass is due: a sync wake, a new
// timezone, or a date rollover found by the quarter-hourly check. It reports
// false when the prewarm should stop.
func waitForPrewarm(ctx context.Context, wakes <-chan server.Event, zoneWakes <-chan struct{}, rolled func() bool) bool {
	for {
		timer := time.NewTimer(untilNextDay(time.Now()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case _, ok := <-wakes:
			timer.Stop()
			return ok
		case <-zoneWakes:
			timer.Stop()
			return true
		case <-timer.C:
			if rolled() {
				return true
			}
		}
	}
}

// untilNextDay returns how long until a timezone's date can change. Offsets
// move by whole quarter hours, so waking at each quarter hour past the hour
// boundary catches every zone's midnight.
func untilNextDay(now time.Time) time.Duration {
	return now.Truncate(15 * time.Minute).Add(15*time.Minute + time.Second).Sub(now)
}
