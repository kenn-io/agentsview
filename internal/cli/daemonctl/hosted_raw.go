package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

const HostedLocalHistoryWarning = "warning: hosted local history is read-only and may be out of date. Use your configured server for current results, such as session commands with --server URL"

func UnsupportedRawSyncProviders(cfg config.Config) []string {
	var agents []string
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		if rawSyncProviderHasGap(cfg, factory) {
			agents = append(agents, string(factory.Definition().Type))
		}
	}
	slices.Sort(agents)
	return agents
}

// rawSyncProviderHasGap reports an uncovered source only when the provider has
// a non-empty root that is an S3 location, an explicitly configured path, or a
// directory that exists, so unused registry defaults stay out of the report.
func rawSyncProviderHasGap(cfg config.Config, factory parser.ProviderFactory) bool {
	agent := factory.Definition().Type
	supported := factory.Capabilities().RawCapture.Support == parser.CapabilitySupported
	explicit := cfg.IsUserConfigured(agent)
	for _, root := range cfg.ResolveDirs(agent) {
		if root == "" {
			continue
		}
		if RawSyncS3Root(root) || (!supported && (explicit || rawSyncRootExists(root))) {
			return true
		}
	}
	return false
}

func rawSyncRootExists(root string) bool {
	_, err := os.Stat(root)
	return err == nil
}

func HostedCoverageWarning(cfg config.Config) string {
	var warnings []string
	if providers := UnsupportedRawSyncProviders(cfg); len(providers) > 0 {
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

func OpenServeDBWith(ctx context.Context, cfg config.Config, openArchive func(context.Context, config.Config) (*archivedb.DB, error)) (*archivedb.DB, *runtimestate.WriteOwnerLock, error) {
	if cfg.HostedRawMode() {
		database, err := OpenReadOnlyDB(ctx, cfg)
		return database, nil, err
	}
	return openLockedArchive(ctx, cfg, openArchive)
}

func RequireNoPendingCompaction(path string) error {
	pending, err := rebuilddb.CompactRecoveryPending(path)
	if err != nil {
		return fmt.Errorf("checking archive compaction recovery: %w", err)
	}
	if pending {
		return errors.New("interrupted archive compaction requires recovery. Disable raw_sync.hosted and AGENTSVIEW_RAW_SYNC_HOSTED, then restart local ingestion before retrying hosted mode")
	}
	return nil
}

func RawSyncS3Root(root string) bool {
	return strings.HasPrefix(strings.ToLower(root), "s3://")
}
