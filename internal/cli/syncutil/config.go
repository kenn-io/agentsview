// Package syncutil holds what several commands share about a sync pass: its options,
// the engine settings, progress and summary output, and profiling.
package syncutil

import (
	"context"

	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/sync"
)

// SyncConfig holds parsed CLI options for the sync command.
type Config struct {
	Full bool
	// Rescan runs a full discovery pass through a running daemon instead of
	// syncing only the changes its file watchers collected.
	Rescan bool
	Host   string
	Target string
	// CPUProfile, MemProfile, and Trace are hidden flags that capture a
	// pprof CPU profile, allocation snapshot, and runtime trace for the
	// sync pass. Empty strings disable each independently.
	CPUProfile string
	MemProfile string
	Trace      string
}

func EngineConfig(appCfg config.Config) sync.EngineConfig {
	return sync.EngineConfig{
		AgentDirs: appCfg.AgentDirs,
		RebuildSources: func(ctx context.Context) (sync.RebuildOptions, error) {
			return archivesource.RebuildContributors(ctx, appCfg)
		},
		SourceMachines:          appCfg.SourceMachines,
		SourceIdentities:        appCfg.SourceIdentities,
		ProviderMetadata:        appCfg.ProviderMetadata,
		DisabledAgents:          appCfg.DisabledAgents,
		IncludeCwdPrefixes:      appCfg.SyncIncludeCwdPrefixes,
		ScanProtectedPaths:      appCfg.ScanProtectedPaths,
		Machine:                 appCfg.LocalSessionMachine(),
		BlockedResultCategories: appCfg.ResultContentBlockedCategories,
		ArchiveContent:          appCfg.ArchiveContent,
		FrictionEnabled:         appCfg.Friction.Enabled,
		NoTrailerScan:           appCfg.NoTrailerScan,
	}
}
