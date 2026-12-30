package main

import (
	"context"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/imagetext"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/docbank/document/glmocr"
)

func setupImageText(ctx context.Context, cfg config.Config, database *archivedb.DB) (*imagetext.Manager, error) {
	if cfg.HostedRawMode() {
		return nil, nil
	}
	manager, err := setupDaemonImageText(cfg, database)
	if err != nil {
		return nil, err
	}
	if manager == nil {
		return nil, database.ClearImageText(ctx)
	}
	return manager, nil
}

// setupDaemonImageText configures image-text OCR without running synchronous
// database deletes before HTTP readiness. When image text is disabled or
// disallowed by archive content policy it returns nil; callers schedule
// ClearImageText after HTTP listen (which is a read-only no-op when empty).
func setupDaemonImageText(cfg config.Config, database *archivedb.DB) (*imagetext.Manager, error) {
	if cfg.HostedRawMode() {
		return nil, nil
	}
	if !cfg.ImageText.Enabled || cfg.ArchiveContent.UsageOnly() || database.ArchiveContent().UsageOnly() {
		if cfg.ImageText.Enabled {
			log.Print("image_text: disabled because archive_content is usage; clearing image text")
		}
		return nil, nil
	}
	if cfg.ImageText.Local {
		return &imagetext.Manager{DB: database.DB, Client: imagetext.NewLocalReader()}, nil
	}
	policy, err := cfg.ImageText.Policy()
	if err != nil {
		return nil, err
	}
	client, err := glmocr.NewClient(policy, glmocr.ClientConfig{})
	if err != nil {
		return nil, err
	}
	processor, err := imagetext.ProcessorKey(policy)
	if err != nil {
		return nil, err
	}
	return &imagetext.Manager{DB: database.DB, Client: client, Processor: processor}, nil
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
