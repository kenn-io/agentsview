package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const hostedLocalHistoryWarning = "warning: hosted local history is read-only and may be out of date; choose your configured server for current results"

func supportsRawCapture(factory parser.ProviderFactory) bool {
	return factory.Capabilities().RawCapture.Support == parser.CapabilitySupported
}

func unsupportedRawSyncProviders(cfg config.Config) []string {
	var providers []string
	for _, factory := range cfg.LocalProviderFactories() {
		roots := cfg.ResolveDirs(factory.Definition().Type)
		if !supportsRawCapture(factory) || len(rawSyncFilesystemRoots(roots)) < len(nonemptyRawSyncRoots(roots)) {
			providers = append(providers, string(factory.Definition().Type))
		}
	}
	sort.Strings(providers)
	return providers
}

func nonemptyRawSyncRoots(roots []string) []string {
	var nonempty []string
	for _, root := range roots {
		if root != "" {
			nonempty = append(nonempty, root)
		}
	}
	return nonempty
}

func hostedCoverageWarning(cfg config.Config) string {
	providers := unsupportedRawSyncProviders(cfg)
	if len(providers) == 0 {
		return ""
	}
	return "WARNING: hosted raw capture cannot cover all configured sources for: " + strings.Join(providers, ", ") + "; these inputs stop deriving locally and need separate collection. Check agentsview source raw status or agentsview doctor for coverage."
}

func openServeDBWith(ctx context.Context, cfg config.Config, openArchive func(context.Context, config.Config) (*db.DB, error)) (*db.DB, *writeOwnerLock, error) {
	if cfg.HostedRawMode() {
		database, err := openReadOnlyDB(ctx, cfg)
		return database, nil, err
	}
	return openWriteDBWith(ctx, cfg, openArchive)
}

func requireNoPendingCompaction(path string) error {
	pending, err := db.CompactRecoveryPending(path)
	if err != nil {
		return fmt.Errorf("checking archive compaction recovery: %w", err)
	}
	if pending {
		return errors.New("interrupted archive compaction requires recovery; disable raw_sync.hosted and AGENTSVIEW_RAW_SYNC_HOSTED, then restart local ingestion before retrying hosted mode")
	}
	return nil
}
