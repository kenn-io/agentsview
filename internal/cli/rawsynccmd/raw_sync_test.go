package rawsynccmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
)

type recordingRawSyncRootRegistrar struct {
	roots []filewatch.WatchRoot
}

type recordingRawSyncLoopWorker struct {
	audits int
	drains int
}

func (w *recordingRawSyncLoopWorker) AuditAll(context.Context) error {
	w.audits++
	return nil
}

func (w *recordingRawSyncLoopWorker) Drain(context.Context) error {
	w.drains++
	return nil
}

func (r *recordingRawSyncRootRegistrar) RegisterRoots(
	roots []filewatch.WatchRoot,
	_ int,
) []filewatch.RecursiveWatchResult {
	r.roots = append(r.roots, roots...)
	results := make([]filewatch.RecursiveWatchResult, len(roots))
	for i, root := range roots {
		if root.Exists {
			results[i].Watched = 1
		}
	}
	return results
}

func TestValidateRawSyncWatchConfigRejectsUnsafeServerURLs(t *testing.T) {
	base := rawSyncWatchConfig{
		Server: "https://sync.example.test", DeviceID: "device-a",
		Debounce: time.Second, Interval: time.Minute, AuditLimit: 1,
	}
	for _, server := range []string{
		"http://sync.example.test",
		"ftp://sync.example.test",
		"https://user:private-value@sync.example.test",
		"https://sync.example.test?private=value",
		"https://sync.example.test/#private-value",
	} {
		cfg := base
		cfg.Server = server

		err := validateRawSyncWatchConfig(cfg, "credential-value")

		require.Error(t, err)
		assert.NotContains(t, err.Error(), "private-value")
		assert.NotContains(t, err.Error(), "credential-value")
	}
}

func TestValidateRawSyncWatchConfigAllowsExplicitLoopbackHTTP(t *testing.T) {
	t.Parallel()
	for _, server := range []string{
		"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080",
	} {
		cfg := rawSyncWatchConfig{
			Server: server, DeviceID: "device-a", AllowInsecureHTTP: true,
			Debounce: time.Second, Interval: time.Minute, AuditLimit: 1,
		}

		require.NoError(t, validateRawSyncWatchConfig(cfg, "credential-value"))
	}
}

func TestValidateRawSyncWatchConfigRejectsNonLoopbackHTTPOverride(t *testing.T) {
	cfg := rawSyncWatchConfig{
		Server: "http://sync.example.test", DeviceID: "device-a",
		AllowInsecureHTTP: true,
		Debounce:          time.Second, Interval: time.Minute, AuditLimit: 1,
	}

	err := validateRawSyncWatchConfig(cfg, "credential-value")

	require.Error(t, err)
	assert.NotContains(t, err.Error(), cfg.Server)
}

func TestRawSyncWatchCallbackRedactsOperationalErrors(t *testing.T) {
	const sensitivePath = "/private/session/path"
	callback := rawSyncWatchCallback(func(
		context.Context, filewatch.WatchBatch,
	) error {
		return errors.New("open " + sensitivePath)
	})

	err := callback(t.Context(), filewatch.WatchBatch{})

	require.EqualError(t, err, "raw-sync watcher work failed")
	assert.NotContains(t, err.Error(), sensitivePath)
}

func TestRawSyncWatchCallbackRetainsRetryScope(t *testing.T) {
	const sensitivePath = "/private/session/path"
	tests := []struct {
		name  string
		batch filewatch.WatchBatch
		want  filewatch.WatchBatch
	}{
		{
			name: "paths",
			batch: filewatch.WatchBatch{
				Paths: []string{sensitivePath}, LostEvents: true,
			},
			want: filewatch.WatchBatch{
				Paths: []string{sensitivePath}, LostEvents: true,
			},
		},
		{
			name:  "reconciliation roots",
			batch: filewatch.WatchBatch{ReconcileRoots: []string{sensitivePath}},
			want:  filewatch.WatchBatch{ReconcileRoots: []string{sensitivePath}},
		},
		{
			name:  "full sync",
			batch: filewatch.WatchBatch{FullSync: true, LostEvents: true},
			want:  filewatch.WatchBatch{FullSync: true, LostEvents: true},
		},
		{
			name: "file rename",
			batch: filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
				Path: sensitivePath, ItemType: filewatch.ItemIsFile,
			}}},
			want: filewatch.WatchBatch{FullSync: true},
		},
		{
			name: "ambiguous rename",
			batch: filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
				Path: sensitivePath, ItemType: filewatch.ItemIsUnknown,
			}}, LostEvents: true},
			want: filewatch.WatchBatch{FullSync: true, LostEvents: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callback := rawSyncWatchCallback(func(
				context.Context, filewatch.WatchBatch,
			) error {
				return errors.New("open " + sensitivePath)
			})

			err := callback(t.Context(), tt.batch)

			require.EqualError(t, err, "raw-sync watcher work failed")
			assert.NotContains(t, err.Error(), sensitivePath)
			var retryErr filewatch.WatchRetryError
			require.ErrorAs(t, err, &retryErr)
			assert.Equal(t, tt.want, retryErr.WatchRetryBatch())
		})
	}
}

func TestRunRawSyncLoopAuditsRetriesAndStopsOnCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		worker := &recordingRawSyncLoopWorker{}
		done := make(chan error, 1)
		go func() {
			done <- runRawSyncLoop(ctx, worker, time.Hour, time.Hour, nil)
		}()

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, 1, worker.audits)
		assert.Equal(t, 1, worker.drains)
		cancel()
		synctest.Wait()
		require.NoError(t, <-done)
	})
}

func TestRawSyncStatusWithoutCheckpointDoesNotCreateState(t *testing.T) {
	clitest.ClearConfiguredAgentEnvVars(t)
	t.Setenv("CODEBUDDY_CONFIG_DIR", "")
	clitest.IsolateDefaultAgentDirs(t, t.TempDir())
	t.Setenv("T3CODE_HOME", t.TempDir())
	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)

	output, err := clitest.ExecuteCommand(newRootCommand(), "source", "raw", "status")

	require.NoError(t, err)
	assert.JSONEq(t, `{
		"device_id":"",
		"pending_generations":0,
		"pending_objects":0,
		"pending_object_bytes":0,
		"outbox":{"used_bytes":0,"reserved_bytes":0,"limit_bytes":0},
		"permanent_failures":0
	}`, output)
	_, err = os.Stat(filepath.Join(dataDir, "raw-sync"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestRawSyncMissingRootIsCountedAndRegisteredAfterCreation(t *testing.T) {
	t.Parallel()
	rootPath := filepath.Join(t.TempDir(), "later")
	roots := []filewatch.WatchRoot{{Path: rootPath, Recursive: true, Exists: false}}
	registrar := &recordingRawSyncRootRegistrar{}

	pending, uncovered := registerRawSyncRoots(registrar, roots)

	assert.Equal(t, 1, uncovered)
	require.Len(t, pending, 1)
	require.Len(t, registrar.roots, 1)
	assert.False(t, registrar.roots[0].Exists)
	require.NoError(t, os.Mkdir(rootPath, 0o700))
	pending, err := refreshRawSyncRoots(registrar, pending)
	require.NoError(t, err)
	assert.Empty(t, pending)
	require.Len(t, registrar.roots, 2)
	assert.True(t, registrar.roots[1].Exists)
}

func TestRefreshRawSyncRootsKeepsStillMissingRoot(t *testing.T) {
	t.Parallel()
	rootPath := filepath.Join(t.TempDir(), "still-missing")
	registrar := &recordingRawSyncRootRegistrar{}

	pending, err := refreshRawSyncRoots(registrar, []filewatch.WatchRoot{{
		Path: rootPath, Recursive: true,
	}})

	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Empty(t, registrar.roots)
	_, statErr := os.Stat(rootPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestRawSyncProvidersExcludeS3Roots(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	assert.Equal(t, []string{localRoot}, rawSyncFilesystemRoots([]string{
		"", localRoot, "s3://example-bucket/raw/claude",
	}))
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentClaude: {localRoot, "s3://example-bucket/raw/claude"},
	}}

	providers, roots, err := RawSyncProvidersAndRoots(t.Context(), cfg)

	require.NoError(t, err)
	require.Len(t, providers, 1)
	require.Len(t, roots, 1)
	assert.Equal(t, localRoot, roots[0].Path)
}

func TestRawSyncProvidersNormalizeRelativeRootsForCapture(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	absoluteRoot := filepath.Join(base, "sessions")
	sessionPath := filepath.Join(absoluteRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o700))
	require.NoError(t, os.WriteFile(sessionPath, []byte("{}\n"), 0o600))
	relativeRoot := "sessions"
	require.False(t, filepath.IsAbs(relativeRoot))
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentClaude: {relativeRoot},
	}}

	providers, roots, err := RawSyncProvidersAndRoots(t.Context(), cfg)
	require.NoError(t, err)
	require.Len(t, providers, 1)
	require.Len(t, roots, 1)
	assert.True(t, filepath.IsAbs(roots[0].Path))
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), providers[0])
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	plan, supported, err := parser.ResolveRawCapturePlan(
		t.Context(), providers[0], discovery.Sources[0],
	)
	require.NoError(t, err)
	require.True(t, supported)
	assert.True(t, filepath.IsAbs(plan.ConfiguredRoot))
	watchedRoot, err := os.Stat(roots[0].Path)
	require.NoError(t, err)
	plannedRoot, err := os.Stat(plan.ConfiguredRoot)
	require.NoError(t, err)
	assert.True(t, os.SameFile(watchedRoot, plannedRoot),
		"capture plan must retain the normalized watched root")
}

func TestRawSyncProvidersWatchAliasHomeIndexes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	primary := filepath.Join(base, "codex")
	alias := filepath.Join(base, "codex-alt")
	require.NoError(t, os.MkdirAll(filepath.Join(primary, "sessions"), 0o700))
	require.NoError(t, os.MkdirAll(alias, 0o700))
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {filepath.Join(primary, "sessions")},
		},
		ProviderMetadata: map[parser.AgentType]map[string][]string{
			parser.AgentCodex: {
				filepath.Join(primary, "sessions"): {primary, alias},
			},
		},
	}

	_, roots, err := RawSyncProvidersAndRoots(t.Context(), cfg)
	require.NoError(t, err)

	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, root.Path)
	}
	assert.Contains(t, paths, alias,
		"the alias home must be watched for its own session_index.jsonl")
}
