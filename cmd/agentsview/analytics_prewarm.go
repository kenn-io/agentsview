package main

import (
	"context"
	"log"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

// startAnalyticsPrewarm fills the usual dashboard windows after startup and
// after each sync that changed sessions. One fill runs at a time; events that
// arrive during a fill queue a single rerun. The returned func stops it.
func startAnalyticsPrewarm(ctx context.Context, database *db.DB, broadcaster *server.Broadcaster) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	events, unsubscribe := broadcaster.Subscribe()
	go func() {
		defer close(done)
		defer unsubscribe()
		tz := localTimezoneName()
		for {
			if err := database.PrewarmAnalyticsWindows(ctx, tz); err != nil && ctx.Err() == nil {
				log.Printf("analytics prewarm: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case _, ok := <-events:
				if !ok {
					return
				}
			}
		}
	}()
	return func() { cancel(); <-done }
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
