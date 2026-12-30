package main

import (
	"context"
	"log"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/imagetext"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/power"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/docbank/document/glmocr"
)

func setupImageText(ctx context.Context, cfg config.Config, database *archivedb.DB) (*imagetext.Manager, error) {
	if cfg.HostedRawMode() {
		return nil, nil
	}
	manager, err := setupDaemonImageText(cfg, database, imagetext.NewLocalReader())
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
func setupDaemonImageText(cfg config.Config, database *archivedb.DB, reader *imagetext.LocalReader) (*imagetext.Manager, error) {
	if cfg.HostedRawMode() {
		return nil, nil
	}
	if !cfg.ImageText.Enabled || cfg.ArchiveContent.UsageOnly() || database.ArchiveContent().UsageOnly() {
		if cfg.ImageText.Enabled {
			log.Print("image_text: disabled because archive_content is usage; clearing image text")
		}
		return nil, nil
	}
	manager := &imagetext.Manager{DB: database.DB, OnBattery: power.OnBattery}
	if cfg.ImageText.Local {
		manager.Client = reader
		return manager, nil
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
	manager.Client, manager.Processor = client, processor
	return manager, nil
}

type imageTextRuntime struct {
	mu        sync.Mutex
	cfg       config.Config
	database  *archivedb.DB
	manager   *imagetext.Manager
	offer     *imagetext.LocalReader
	scheduler *poller.Scheduler
	paused    bool
	cancel    context.CancelFunc
}

func newImageTextRuntime(cfg config.Config, database *archivedb.DB) (*imageTextRuntime, error) {
	if cfg.HostedRawMode() || database.ReadOnly() {
		return nil, nil
	}
	reader := imagetext.NewLocalReader()
	manager, err := setupDaemonImageText(cfg, database, reader)
	if err != nil {
		return nil, err
	}
	return &imageTextRuntime{cfg: cfg, database: database, manager: manager, offer: reader, paused: cfg.ImageText.Paused}, nil
}

func (r *imageTextRuntime) Status(ctx context.Context) (imagetext.ImageTextStatus, error) {
	r.mu.Lock()
	manager, paused := r.manager, r.paused
	r.mu.Unlock()
	if manager == nil {
		saved, err := config.From(r.cfg.Env()).LoadReadOnlyAt(r.cfg.DataDir)
		if err != nil {
			return imagetext.ImageTextStatus{}, err
		}
		if saved.ImageText.Endpoint != "" {
			return imagetext.ImageTextStatus{Configured: true}, nil
		}
		tiny, size, err := r.offer.Offer(ctx)
		return imagetext.ImageTextStatus{Tiny: tiny, DownloadBytes: size}, err
	}
	s, err := manager.Status(ctx)
	if paused {
		s.Paused = true
		s.ETAMilliseconds = 0
	}
	return s, err
}

func (r *imageTextRuntime) SetPaused(paused bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	turnOn := r.manager == nil
	if turnOn && paused {
		return nil
	}
	saved, err := r.cfg.SaveImageText(turnOn, paused)
	if err != nil {
		return err
	}
	if turnOn {
		cfg := r.cfg
		cfg.ImageText = saved
		r.manager, err = setupDaemonImageText(cfg, r.database, r.offer)
		if err != nil {
			return err
		}
	}
	r.paused = paused
	if paused {
		if r.cancel != nil {
			r.cancel()
		}
	} else if r.scheduler != nil {
		// TriggerNow waits for the pass, which belongs to the daemon scheduler.
		go func() { _ = r.scheduler.TriggerNow("image-text") }()
	}
	return nil
}

func (r *imageTextRuntime) job(idle *server.IdleTracker) poller.Job {
	return poller.Job{Name: "image-text", Interval: time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		r.mu.Lock()
		manager := r.manager
		if manager == nil || r.paused {
			r.mu.Unlock()
			return nil
		}
		pass, cancel := context.WithCancel(ctx)
		r.cancel = cancel
		r.mu.Unlock()
		defer cancel()
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		err := manager.Run(pass)
		if pass.Err() != nil && ctx.Err() == nil {
			return nil
		}
		return err
	}}
}
