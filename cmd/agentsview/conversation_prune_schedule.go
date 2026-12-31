package main

import (
	"context"
	"errors"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

const (
	conversationPruneJobName  = "conversation-tombstone-prune"
	conversationPruneInterval = time.Hour
	conversationPruneJitter   = 5 * time.Minute
)

// conversationPruneJob prunes expired tombstones and tombstones from churned
// sessions while the daemon serves requests.
func conversationPruneJob(database *archivedb.DB, idle *server.IdleTracker) poller.Job {
	return poller.Job{
		Name:       conversationPruneJobName,
		Interval:   conversationPruneInterval,
		Jitter:     conversationPruneJitter,
		RunAtStart: true,
		Run: func(ctx context.Context) error {
			done, ok := idle.BeginWork()
			if !ok {
				return nil
			}
			defer done()
			pruned, err := database.PruneExpiredConversationTombstones(ctx, time.Now(), conversationdb.ConversationTombstoneRetention)
			var churned int64
			if err == nil {
				churned, err = database.PruneChurnedConversationTombstones(ctx)
			}
			if pruned > 0 || churned > 0 {
				log.Printf("conversation export: pruned %d expired and %d churned tombstones", pruned, churned)
			}
			if errors.Is(err, db.ErrWriterClosed) {
				// Compaction or maintenance holds the writer; the next run retries.
				return nil
			}
			return err
		},
	}
}
