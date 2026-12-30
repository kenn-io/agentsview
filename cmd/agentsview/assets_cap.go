package main

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

func enforceAssetsCap(ctx context.Context, dataDir string, maxMB int, database *archivedb.DB) error {
	removed, err := assets.EvictOldest(ctx, filepath.Join(dataDir, "assets"), int64(maxMB)*(1<<20), database.AssetReferenceTimes)
	if removed > 0 {
		log.Printf("asset storage: evicted %d images", removed)
	}
	if err != nil {
		return fmt.Errorf("evicting assets: %w", err)
	}
	return nil
}

func assetsCapJob(dataDir string, maxMB int, database *archivedb.DB, srv *server.Server) poller.Job {
	return poller.Job{
		Name: "asset-storage-cap", Interval: time.Minute, RunAtStart: true,
		Run: func(ctx context.Context) error {
			return srv.SerializeArchiveWrite(ctx, func() error { return enforceAssetsCap(ctx, dataDir, maxMB, database) })
		},
	}
}
