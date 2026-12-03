package main

import (
	"context"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/imagetext"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/docbank/document/glmocr"
)

func setupImageText(ctx context.Context, cfg config.Config, database *db.DB) (*imagetext.Manager, error) {
	manager, clearPending, err := setupDaemonImageText(ctx, cfg, database)
	if err != nil {
		return nil, err
	}
	if clearPending {
		return nil, database.ClearImageText(ctx)
	}
	return manager, nil
}

// setupDaemonImageText configures image-text OCR without running synchronous
// database deletes before HTTP readiness. When image text is disabled or
// disallowed by archive content policy, clearPending reports whether existing
// image-text rows need background cleanup after the server is listening.
func setupDaemonImageText(ctx context.Context, cfg config.Config, database *db.DB) (*imagetext.Manager, bool, error) {
	if !cfg.ImageText.Enabled || cfg.ArchiveContent.OmitsToolContent() || database.ArchiveContent().OmitsToolContent() {
		if cfg.ImageText.Enabled {
			log.Print("image_text: disabled because archive_content omits tool results; clearing image text")
		}
		hasData, err := database.HasImageTextData(ctx)
		if err != nil {
			return nil, false, err
		}
		return nil, hasData, nil
	}
	policy, err := cfg.ImageText.Policy()
	if err != nil {
		return nil, false, err
	}
	client, err := glmocr.NewClient(policy, glmocr.ClientConfig{})
	if err != nil {
		return nil, false, err
	}
	processor, err := imagetext.ProcessorKey(policy)
	if err != nil {
		return nil, false, err
	}
	return &imagetext.Manager{DB: database, Client: client, Processor: processor}, false, nil
}

func imageTextJob(manager *imagetext.Manager, idle *server.IdleTracker) poller.Job {
	return poller.Job{Name: "image-text", Interval: time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		return manager.Run(ctx)
	}}
}
