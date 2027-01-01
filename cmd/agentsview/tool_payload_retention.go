package main

import (
	"context"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

func toolPayloadRetentionJob(database *archivedb.DB, srv *server.Server, idle *server.IdleTracker) poller.Job {
	return poller.Job{
		Name: "tool-payload-retention", Interval: 24 * time.Hour, RunAtStart: true,
		Run: func(ctx context.Context) error {
			done, ok := idle.BeginWork()
			if !ok {
				return nil
			}
			defer done()
			return srv.SerializeArchiveWrite(ctx, func() error {
				changed, err := database.ExpireToolPayloads(ctx, time.Now())
				if changed > 0 {
					log.Printf("expired tool payloads in %d sessions", changed)
				}
				return err
			})
		},
	}
}
