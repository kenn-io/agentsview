package daemonctl

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/atomicfile"
)

type PendingLaunch struct {
	SessionID       string    `json:"session_id"`
	ParentSessionID string    `json:"parent_session_id"`
	StartedAt       time.Time `json:"started_at"`
}

var LaunchParentPollInterval = time.Minute

func SavePendingLaunch(dataDir, child, parent string, started time.Time) error {
	path := service.PendingLauncherPath(dataDir, child)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(PendingLaunch{SessionID: child, ParentSessionID: parent, StartedAt: started})
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPerm(0o600))
}

func LaunchParentJob(dataDir string, database *archivedb.DB, emitter sync.Emitter, idle *server.IdleTracker) poller.Job {
	return poller.Job{Name: "pending-launcher-links", Interval: LaunchParentPollInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		dir := service.PendingLauncherDir(dataDir)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var paths []string
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if filepath.Ext(path) == ".json" {
				paths = append(paths, path)
			}
		}
		if len(paths) == 0 {
			return nil
		}
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		var errs []error
		for _, path := range paths {
			if err := replayPendingLaunch(ctx, dataDir, path, database, emitter); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}}
}

func replayPendingLaunch(ctx context.Context, dataDir, path string, database *archivedb.DB, emitter sync.Emitter) error {
	err := database.WithSessionParentWriter(ctx, func(writer *db.SessionParentWriter) error {
		return replayPendingLaunchLocked(ctx, dataDir, path, database, writer, emitter)
	})
	return pendingReplayError(path, err)
}

func replayPendingLaunchLocked(ctx context.Context, dataDir, path string, database *archivedb.DB, writer *db.SessionParentWriter, emitter sync.Emitter) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return pendingReplayError(path, err)
	}
	var pending PendingLaunch
	if err := json.Unmarshal(data, &pending); err != nil {
		return discardPendingLaunch(path, "invalid", err)
	}
	if time.Since(pending.StartedAt) > service.PendingLauncherLifetime {
		return discardPendingLaunch(path, "expired", nil)
	}
	if service.PendingLauncherEditedSince(dataDir, pending.SessionID, pending.StartedAt) {
		return removePendingLaunch(path)
	}
	_, err = database.GetSessionExternalParent(ctx, pending.SessionID)
	if err == nil {
		return removePendingLaunch(path)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return pendingReplayError(path, err)
	}
	link, err := writer.Set(ctx, pending.SessionID, pending.ParentSessionID)
	if errors.Is(err, db.ErrSessionExternalParentInvalid) {
		log.Printf("discarding invalid launcher link for %q to %q: %v", pending.SessionID, pending.ParentSessionID, err)
		return removePendingLaunch(path)
	}
	if err != nil {
		return pendingReplayError(path, err)
	}
	if link.Changed && emitter != nil {
		emitter.Emit("sessions")
	}
	return removePendingLaunch(path)
}

func pendingReplayError(path string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, db.ErrWriterClosed) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return fmt.Errorf("replay launcher link %q: %w", path, err)
}

func discardPendingLaunch(path, reason string, cause error) error {
	if cause != nil {
		log.Printf("discarding %s launcher link %q: %v", reason, path, cause)
	} else {
		log.Printf("discarding %s launcher link %q", reason, path)
	}
	return removePendingLaunch(path)
}

func removePendingLaunch(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
