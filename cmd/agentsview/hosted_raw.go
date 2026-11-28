package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const hostedLocalHistoryWarning = "warning: hosted local history is read-only and may be out of date. Choose your configured server for current results"

func unsupportedRawSyncProviders(cfg config.Config) []string {
	var providers []string
	for _, factory := range cfg.LocalProviderFactories() {
		if rawSyncProviderHasGap(cfg, factory) {
			providers = append(providers, string(factory.Definition().Type))
		}
	}
	sort.Strings(providers)
	return providers
}

// rawSyncProviderHasGap reports an uncovered source only when the provider has
// a non-empty root that is an S3 location, an explicitly configured path, or a
// directory that exists, so unused registry defaults stay out of the report.
func rawSyncProviderHasGap(cfg config.Config, factory parser.ProviderFactory) bool {
	roots := nonemptyRawSyncRoots(cfg.ResolveDirs(factory.Definition().Type))
	filesystem := rawSyncFilesystemRoots(roots)
	switch {
	case len(roots) == 0:
		return false
	case len(filesystem) < len(roots):
		return true
	case factory.Capabilities().RawCapture.Support == parser.CapabilitySupported:
		return false
	}
	return cfg.IsUserConfigured(factory.Definition().Type) || slices.ContainsFunc(filesystem, rawSyncRootExists)
}

func rawSyncRootExists(root string) bool {
	_, err := os.Stat(root)
	return err == nil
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
	var warnings []string
	if providers := unsupportedRawSyncProviders(cfg); len(providers) > 0 {
		warnings = append(warnings, "WARNING: hosted raw capture cannot cover all configured sources for "+strings.Join(providers, ", ")+". These inputs stop deriving locally and need separate collection. Check agentsview source raw status for coverage.")
	}
	var sources []string
	if len(cfg.ArchiveSources) > 0 {
		sources = append(sources, "archive attachments")
	}
	if len(cfg.RemoteHosts) > 0 {
		sources = append(sources, "remote host sync")
	}
	if len(sources) > 0 {
		warnings = append(warnings, "WARNING: "+strings.Join(sources, " and ")+" stop deriving locally and need separate collection.")
	}
	return strings.Join(warnings, "\n")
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
		return errors.New("interrupted archive compaction requires recovery. Disable raw_sync.hosted and AGENTSVIEW_RAW_SYNC_HOSTED, then restart local ingestion before retrying hosted mode")
	}
	return nil
}
