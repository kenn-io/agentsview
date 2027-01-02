package main

import (
	"context"
	"log"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

// frictionRunnerStore is a review store that can report whether it is writable.
type frictionRunnerStore interface {
	review.Store
}

type workTracker interface {
	BeginWork() (func(), bool)
}

func configureFrictionSeatPatterns(cfg config.Config, store any) error {
	if store == nil || len(cfg.Friction.SeatPatterns) == 0 {
		return nil
	}
	setter, ok := store.(interface{ SetFrictionSeatPatterns([]friction.SeatPattern) })
	if !ok {
		return nil
	}
	patterns, err := friction.CompileSeatPatterns(cfg.Friction.SeatPatterns)
	if err != nil {
		return err
	}
	setter.SetFrictionSeatPatterns(patterns)
	return nil
}

func newFrictionRunner(cfg config.Config, store frictionRunnerStore, now func() time.Time) (*review.Runner, error) {
	if err := configureFrictionSeatPatterns(cfg, store); err != nil {
		return nil, err
	}
	if !cfg.Friction.Enabled || store == nil {
		return nil, nil
	}
	if !review.Supported(store, store.ReadOnly()) {
		log.Print("friction review disabled: store cannot run Friction Log")
		return nil, nil
	}
	loc, err := review.ResolveLocation(cfg.Friction.Timezone, store.ReadOnly())
	if err != nil {
		return nil, err
	}
	patterns, err := friction.CompileSeatPatterns(cfg.Friction.SeatPatterns)
	if err != nil {
		return nil, err
	}
	runner := &review.Runner{
		Store: store, Loc: loc, Now: now,
		BackfillDays: cfg.Friction.BackfillDays, SeatPatterns: patterns,
	}
	if source, ok := store.(review.DiagnosticSource); ok {
		if capable, ok := store.(interface{ FrictionDiagnosticsAvailable() bool }); !ok || capable.FrictionDiagnosticsAvailable() {
			runner.Diagnostics = source
		}
	}
	return runner, nil
}

// frictionExclusive keeps a detached daemon alive and serializes digest work
// with local sync and resync.
func frictionExclusive(tracker workTracker, exclusive func(func() error) error) func(func() error) error {
	return func(work func() error) error {
		if tracker != nil {
			done, ok := tracker.BeginWork()
			if !ok {
				return nil
			}
			defer done()
		}
		if exclusive == nil {
			return work()
		}
		return exclusive(work)
	}
}

// serialExclusive serializes digest work within one pg serve process.
func serialExclusive() func(func() error) error {
	var mu sync.Mutex
	return func(work func() error) error {
		mu.Lock()
		defer mu.Unlock()
		return work()
	}
}

// startFrictionReview starts the catch-up job when review writes are available.
// The caller cancels ctx before invoking the returned wait function.
func startFrictionReview(
	ctx context.Context, cfg config.Config, store frictionRunnerStore,
	exclusive func(func() error) error,
) (*review.Runner, func()) {
	runner, err := newFrictionRunner(cfg, store, time.Now)
	if err != nil {
		log.Printf("friction review disabled: %v", err)
		return nil, func() {}
	}
	if runner == nil {
		return nil, func() {}
	}
	scheduler := poller.Start(ctx, review.Job(runner, exclusive))
	return runner, scheduler.Wait
}

// startLocalFrictionReview shares the server's manual-sync barrier even when
// --no-sync leaves the background engine disabled.
func startLocalFrictionReview(
	ctx context.Context, cfg config.Config, store frictionRunnerStore,
	srv *server.Server, tracker workTracker,
) func() {
	exclusive := frictionExclusive(tracker, func(work func() error) error {
		return srv.SerializeArchiveWrite(ctx, work)
	})
	runner, wait := startFrictionReview(ctx, cfg, store, exclusive)
	server.WithFriction(runner, exclusive)(srv)
	return wait
}
