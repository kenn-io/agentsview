package query

import (
	"context"
	"fmt"
	"log"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

type customPricingStore interface {
	SetCustomPricing(map[string]config.CustomModelRate)
}

var OpenPGReadStore = func(
	ctx context.Context,
	cfg config.Config,
	pgCfg config.PGConfig,
) (archivedb.Store, func(), error) {
	cli.ApplyClassifierConfig(cfg)
	if err := cfg.ValidatePGRawDerivation(pgCfg); err != nil {
		return nil, nil, err
	}
	if pgCfg.RawTenant != "" {
		store, err := postgres.NewHostedStore(ctx, pgCfg.URL, pgCfg.Schema, pgCfg.RawTenant, pgCfg.AllowInsecure)
		if err != nil {
			return nil, nil, err
		}
		if err = daemonctl.ApplyRequiredCursorSecret(store, cfg); err != nil {
			store.Close()
			return nil, nil, err
		}
		return store, func() { _ = store.Close() }, nil
	}
	backend := postgres.Backend{}
	store, err := backend.OpenStore(ctx, postgres.ReplicaTarget(pgCfg))
	if err != nil {
		return nil, nil, err
	}
	if err := daemonctl.ApplyRequiredCursorSecret(store, cfg); err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, func() { _ = store.Close() }, nil
}

// NewService builds the SessionService matching the detected
// transport. The returned cleanup function must be called when
// the caller is done with the service.
func NewService(ctx context.Context,
	cfg config.Config, tr daemonctl.Transport,
) (service.SessionService, func(), error) {
	switch tr.Mode {
	case daemonctl.TransportHTTP:
		return servicehttp.NewHTTPBackend(tr.URL, cfg.AuthToken, tr.ReadOnly, tr.BrowserURL),
			func() {}, nil
	default:
		if err := daemonctl.DirectIncompatibleDaemonError(tr); err != nil {
			return nil, nil, err
		}
		d, err := daemonctl.OpenReadOnlyDB(ctx, cfg)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"opening db: %w", err,
			)
		}
		closeVectorSearcher := vectors.InstallDirectVectorSearcher(ctx, cfg, d)
		cleanup := func() {
			if closeVectorSearcher != nil {
				if cerr := closeVectorSearcher(); cerr != nil {
					log.Printf("close vectors.db: %v", cerr)
				}
			}
			d.Close()
		}
		// engine is nil — CLI reads don't need it, and Sync
		// is handled via the HTTP daemon when one is running.
		return service.NewDirectBackend(
			d, nil, service.WithModelGroups(service.NewModelGroups(cfg.ModelAliases)),
			service.WithConfiguredDocbank(cfg), service.WithT3Code(cfg.T3StateDB),
			service.WithLocalMachine(cfg.LocalSessionMachine()),
		), cleanup, nil
	}
}

// NewPGReadService builds a read-only SessionService over the
// configured PostgreSQL sync store. It shares the same store
// construction path as pg serve, but leaves schema repair/migration
// to pg push/serve because CLI read commands never mutate PG. Like
// pg serve, it runs the replica vector gate so `session search --pg
// --semantic|--hybrid` and `mcp --pg` get the same semantic search
// the SQLite direct path wires via InstallDirectVectorSearcher.
func NewPGReadService(
	ctx context.Context, cfg config.Config, pgCfg config.PGConfig, keepWarm bool,
) (service.SessionService, func(), error) {
	store, cleanup, err := OpenPGReadStore(ctx, cfg, pgCfg)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, nil, fmt.Errorf("opening pg store: %w", err)
	}
	if len(cfg.CustomModelPricing) > 0 {
		if priced, ok := store.(customPricingStore); ok {
			priced.SetCustomPricing(cfg.CustomModelPricing)
		}
	}
	var warmer *vectors.QueryWarmer
	if keepWarm {
		warmCtx, cancel := context.WithCancel(ctx)
		warmer = vectors.NewQueryWarmer(warmCtx)
		closeStore := cleanup
		cleanup = func() { cancel(); warmer.Wait(); closeStore() }
	}
	vectors.WireReplicaReadVectorSearchFn(ctx, cfg, postgres.Backend{}, store, warmer)
	return service.NewReadOnlyBackend(
		store, service.WithModelGroups(service.NewModelGroups(cfg.ModelAliases)),
		service.WithConfiguredDocbank(cfg),
	), cleanup, nil
}
