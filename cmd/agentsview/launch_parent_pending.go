package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

type pendingLaunch struct {
	Version         int       `json:"version"`
	SessionID       string    `json:"session_id"`
	ParentSessionID string    `json:"parent_session_id"`
	StartedAt       time.Time `json:"started_at"`
}

var launchParentPollInterval = time.Minute

func savePendingLaunchStarted(dataDir, child, parent string, started time.Time) error {
	path := service.PendingLauncherPath(dataDir, child)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(pendingLaunch{Version: 1, SessionID: child, ParentSessionID: parent, StartedAt: started})
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPerm(0o600))
}

func launchParentJob(dataDir string, database *db.DB, emitter sync.Emitter, idle *server.IdleTracker) poller.Job {
	return poller.Job{Name: "pending-launcher-links", Interval: launchParentPollInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		if err := prunePendingLauncherEdits(ctx, dataDir); err != nil {
			return err
		}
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
			if strings.HasSuffix(entry.Name(), ".json") {
				paths = append(paths, filepath.Join(dir, entry.Name()))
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
			if err := replayPendingLaunch(ctx, path, database, emitter); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}}
}

func prunePendingLauncherEdits(ctx context.Context, dataDir string) error {
	dir := service.PendingLauncherEditDir(dataDir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return service.WithPendingLauncherLock(ctx, dataDir, func() error {
		for _, entry := range entries {
			info, err := entry.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if time.Since(info.ModTime()) > service.PendingLauncherLifetime {
				if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		return nil
	})
}

func replayPendingLaunch(ctx context.Context, path string, database *db.DB, emitter sync.Emitter) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var pending pendingLaunch
	if json.Unmarshal(data, &pending) == nil && !pending.StartedAt.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, pending.StartedAt.Add(service.PendingLauncherLifetime))
		defer cancel()
	}
	err = database.WithSessionParentWriter(ctx, func(writer *db.SessionParentWriter) error {
		return service.WithPendingLauncherLock(ctx, filepath.Dir(filepath.Dir(path)), func() error {
			return replayPendingLaunchLocked(ctx, path, writer, emitter)
		})
	})
	if errors.Is(err, context.DeadlineExceeded) && !pending.StartedAt.IsZero() && time.Since(pending.StartedAt) > service.PendingLauncherLifetime {
		// Clean up the expired file even when its replay deadline elapsed.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return service.WithPendingLauncherLock(cleanupCtx, filepath.Dir(filepath.Dir(path)), func() error {
			current, readErr := os.ReadFile(path)
			if os.IsNotExist(readErr) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
			if bytes.Equal(data, current) {
				return discardPendingLaunch(path, "expired", err)
			}
			return nil
		})
	}
	return pendingReplayError(path, time.Now(), err)
}

func replayPendingLaunchLocked(ctx context.Context, path string, writer *db.SessionParentWriter, emitter sync.Emitter) error {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if time.Since(info.ModTime()) > service.PendingLauncherLifetime {
		return discardPendingLaunch(path, "expired", nil)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return pendingReplayError(path, info.ModTime(), err)
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return discardPendingLaunch(path, "invalid", err)
	}
	if header.Version != 1 {
		return fmt.Errorf("unsupported launcher link version %d in %q", header.Version, path)
	}
	var pending pendingLaunch
	if err := json.Unmarshal(data, &pending); err != nil {
		return discardPendingLaunch(path, "invalid", err)
	}
	// The link must expire before a later edit marker can be pruned.
	if time.Since(pending.StartedAt) > service.PendingLauncherLifetime {
		return discardPendingLaunch(path, "expired", nil)
	}
	edited, err := service.PendingLauncherEditedAfter(filepath.Dir(filepath.Dir(path)), pending.SessionID, pending.StartedAt)
	if err != nil {
		return err
	}
	if edited {
		return removePendingLaunch(path)
	}
	ctx, cancel := context.WithDeadline(ctx, pending.StartedAt.Add(service.PendingLauncherLifetime))
	defer cancel()
	_, err = writer.Get(ctx, pending.SessionID)
	if err == nil {
		return removePendingLaunch(path)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return pendingReplayError(path, pending.StartedAt, err)
	}
	link, err := writer.Set(ctx, pending.SessionID, pending.ParentSessionID)
	if errors.Is(err, db.ErrSessionExternalParentInvalid) {
		log.Printf("discarding invalid launcher link for %q to %q: %v", pending.SessionID, pending.ParentSessionID, err)
		return removePendingLaunch(path)
	}
	if err != nil {
		return pendingReplayError(path, pending.StartedAt, err)
	}
	if link.Changed && emitter != nil {
		emitter.Emit("sessions")
	}
	return removePendingLaunch(path)
}

func pendingReplayError(path string, modified time.Time, err error) error {
	if err == nil {
		return nil
	}
	if time.Since(modified) > service.PendingLauncherLifetime {
		return discardPendingLaunch(path, "expired", err)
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
