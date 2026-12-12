package main

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

// startAnalyticsPrewarm fills the usual dashboard windows after startup, after
// sync activity, when analytics requests bring a new timezone, and after local
// midnight moves the windows. Bursts of events collapse into one pending pass.
// The returned func stops it.
func startAnalyticsPrewarm(ctx context.Context, database *db.DB, broadcaster *server.Broadcaster) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	wakes, unsubscribe := broadcaster.SubscribeWakes()
	zoneWakes := database.AnalyticsTimezoneWakes()
	go func() {
		defer close(done)
		defer unsubscribe()
		tz := localTimezoneName()
		for {
			dayKey := database.PrewarmDayKey(tz)
			if err := database.PrewarmAnalyticsWindows(ctx, tz); err != nil && ctx.Err() == nil {
				log.Printf("analytics prewarm: %v", err)
			}
			if !waitForPrewarm(ctx, wakes, zoneWakes, func() bool {
				return database.PrewarmDayKey(tz) != dayKey
			}) {
				return
			}
		}
	}()
	return func() { cancel(); <-done }
}

// waitForPrewarm blocks until another pass is due: a sync wake, a new
// timezone, or a date rollover found by the quarter-hourly check. It reports
// false when the prewarm should stop.
func waitForPrewarm(ctx context.Context, wakes, zoneWakes <-chan struct{}, rolled func() bool) bool {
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

// localTimezoneName names the machine's IANA zone, which the browser on the
// same machine sends as its timezone. It falls back to UTC.
func localTimezoneName() string {
	if tz := os.Getenv("TZ"); tz != "" {
		return strings.TrimPrefix(tz, ":")
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if _, zone, ok := strings.Cut(target, "zoneinfo/"); ok {
			return zone
		}
	}
	return "UTC"
}
