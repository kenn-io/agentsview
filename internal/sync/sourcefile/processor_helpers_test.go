package sourcefile

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// testConfig holds the engine settings that processor tests change.
type testConfig struct {
	AgentDirs                         map[parser.AgentType][]string
	SourceMachines                    map[parser.AgentType]map[string]string
	Machine                           string
	IDPrefix                          string
	PathRewriter                      func(string) string
	StoredPathResolver                func(string) (string, bool)
	IncludeCwdPrefixes                []string
	ProviderFactories                 []parser.ProviderFactory
	ProviderMigrationModes            map[parser.AgentType]parser.ProviderMigrationMode
	ToolResultImages                  config.ToolResultImages
	ArchiveContent                    config.ArchiveContent
	StagedCodexParseMinBytes          int64
	CodexStagingDir                   string
	AssetsDir                         string
	Ephemeral                         bool
	ScanProtectedPaths                bool
	DisableSignalRecomputation        bool
	DisableFilesystemProjectDiscovery bool
}

// newTestProcessor returns a processor with the defaults that an engine gives
// it, including skip entries that an earlier processor saved in the archive.
func newTestProcessor(tb testing.TB, database *db.DB, cfg testConfig) *Processor {
	tb.Helper()
	ctx := tb.Context()
	home, err := os.UserHomeDir()
	require.NoError(tb, err)
	database.SetArchiveContent(cfg.ArchiveContent)
	if cfg.AssetsDir != "" {
		database.SetAssetsDir(cfg.AssetsDir)
	}
	if cfg.ScanProtectedPaths {
		parser.SetAllowProtectedPathProbes(true)
	}
	skipCache := make(map[string]int64)
	if !cfg.Ephemeral {
		skipCache, err = database.LoadSkippedFiles(ctx)
		require.NoError(tb, err)
	}
	factories := cfg.ProviderFactories
	if factories == nil {
		factories = providers.Factories()
	}
	modes := parser.ProviderMigrationModes()
	for agent, mode := range cfg.ProviderMigrationModes {
		modes[agent] = mode
	}
	images := cfg.ToolResultImages
	if images == "" {
		images = database.ToolResultImages()
	}
	skipHashKeys, _ := sessionwrite.NormalizeSourceHashSkipCache(skipCache, nil)
	writer := &sessionwrite.Writer{
		DB: database, Stat: os.Stat, HomeDir: home, Goos: runtime.GOOS,
		Machine: cfg.Machine, IDPrefix: cfg.IDPrefix, PathRewriter: cfg.PathRewriter,
		CwdFilter:        sessionwrite.NewCwdPrefixFilter(cfg.IncludeCwdPrefixes),
		ToolResultImages: images, T3StatePath: config.T3StateDBPath(),
		SkipCache: skipCache, SkipCacheDirty: true,
		SkipFingerprints: make(map[string]string), SkipHashKeys: skipHashKeys,
		ScanProtectedPaths: cfg.ScanProtectedPaths,
		DisableSignalRecompute: cfg.DisableSignalRecomputation ||
			database.ArchiveContent().UsageOnly(),
		DisableProjectDiscovery:       cfg.DisableFilesystemProjectDiscovery,
		ProjectIdentityCache:          make(map[string]sessionwrite.ProjectIdentityCacheEntry),
		ProjectIdentityWritten:        make(map[string]sessionwrite.ProjectIdentityWrittenEntry),
		ProjectIdentityCheckoutRemote: make(map[string]string),
	}
	writer.SourceSet.Store(sessionwrite.NewSourceSet(factories, sessionwrite.SourceConfig{
		AgentDirs: cfg.AgentDirs, SourceMachines: cfg.SourceMachines,
	}))
	writer.SignalSched = sessionwrite.NewSignalScheduler(
		time.Second,
		func(ctx context.Context, sessionID string) {
			_, err := writer.RecomputeSignalsFromDB(ctx, sessionID)
			assert.NoError(tb, err)
		},
		func(flush func()) { flush() },
	)
	tb.Cleanup(writer.SignalSched.Stop)
	if writer.DisableSignalRecompute {
		writer.SignalSched.Stop()
	}
	processor := &Processor{
		Writer: writer, Lstat: os.Lstat, Ephemeral: cfg.Ephemeral,
		StagedCodexMin:         sessionwrite.StagedCodexMinBytes(cfg.StagedCodexParseMinBytes),
		StagedCodexDir:         cfg.CodexStagingDir,
		StoredPathResolver:     cfg.StoredPathResolver,
		ProviderMigrationModes: modes,
		PiebaldFailureMemo:     make(map[string]PiebaldFailureMemoEntry),
		S3CodexIndexCache:      make(map[string]S3CodexIndexSnapshot),
		DigestVerifiedAt:       make(map[string]time.Time),
	}
	if processor.StagedCodexDir == "" && !cfg.Ephemeral {
		processor.StagedCodexDir = tb.TempDir()
	}
	if !cfg.Ephemeral {
		require.NoError(tb, processor.Failures.Load(ctx, database))
	}
	return processor
}

// withProcessorSources installs a source snapshot on a hand-built processor.
func withProcessorSources(fp *Processor, sources *sessionwrite.SourceSet) *Processor {
	fp.Writer.SourceSet.Store(sources)
	return fp
}
