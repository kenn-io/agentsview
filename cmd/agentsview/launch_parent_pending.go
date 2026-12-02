package main

import (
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
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
}

func savePendingLaunch(dataDir, child, parent string) error {
	path := service.PendingLauncherPath(dataDir, child)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(pendingLaunch{child, parent})
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPerm(0o600))
}

func launchParentJob(dataDir string, database *db.DB, engine *sync.Engine, idle *server.IdleTracker) poller.Job {
	return poller.Job{Name: "pending-launcher-links", Interval: time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		dir := filepath.Join(dataDir, "pending-launcher-links")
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
			if err := replayPendingLaunch(ctx, path, database, engine); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}}
}

func replayPendingLaunch(ctx context.Context, path string, database *db.DB, engine *sync.Engine) error {
	return service.WithPendingLauncherLock(func() error {
		return replayPendingLaunchLocked(ctx, path, database, engine)
	})
}

func replayPendingLaunchLocked(ctx context.Context, path string, database *db.DB, engine *sync.Engine) error {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var pending pendingLaunch
	parseErr := json.Unmarshal(data, &pending)
	if time.Since(info.ModTime()) > 7*24*time.Hour || parseErr != nil || strings.TrimSpace(pending.SessionID) == "" || strings.TrimSpace(pending.ParentSessionID) == "" {
		log.Printf("discarding expired or invalid launcher link %q for %q to %q: %v", path, pending.SessionID, pending.ParentSessionID, parseErr)
		return removePendingLaunch(path)
	}
	_, err = database.GetSessionExternalParent(ctx, pending.SessionID)
	if err == nil {
		return removePendingLaunch(path)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	link, err := database.SetSessionExternalParent(ctx, pending.SessionID, pending.ParentSessionID)
	if errors.Is(err, db.ErrSessionExternalParentInvalid) {
		log.Printf("discarding invalid launcher link for %q to %q: %v", pending.SessionID, pending.ParentSessionID, err)
		return removePendingLaunch(path)
	}
	if errors.Is(err, db.ErrWriterClosed) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("replay launcher link: %w", err)
	}
	if link.Changed && engine != nil {
		engine.NotifySessionsChanged()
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
