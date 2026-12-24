package forge

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

// parseForgeAll and parseWarpAll drive the whole Forge/Warp database through the
// provider, standing in for the deleted ParseForgeDB/ParseWarpDB free functions
// in the retained per-agent parse tests.
func parseForgeAll(dbPath, machine string) ([]parser.ParseResult, error) {
	return parsertest.ParseDBBackedAll(NewProviderFactory, parser.AgentForge, dbPath, machine)
}

func TestForgeProviderSourceMethodsAndParse(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	parsertest.AssertDBBackedWatchPlan(t, provider, root, ForgeDBFilename)
	parsertest.AssertDBBackedDiscoverFindFingerprint(
		t, provider, root, dbPath, "conv-001",
	)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "conv-001",
	})
	require.NoError(t, err)
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "forge:conv-001", result.Result.Session.ID)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Len(t, result.Result.Messages, 4)
}

func TestDBBackedProviderRawCaptureUsesOnePhysicalDatabaseSource(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	seeder.AddConversation(t.Context(),
		"conv-002", "Second", 123,
		`{"conversation_id":"conv-002","messages":[]}`,
		"2026-05-03 09:58:15.000000000",
		"2026-05-03 10:00:16.000000000", "",
	)
	root := filepath.Dir(dbPath)
	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discoverer, ok := provider.(parser.RawCaptureSourceProvider)
	require.True(t, ok, "db-backed providers must expose physical raw sources")
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	sources := discovery.Sources
	require.Len(t, sources, 1)
	assert.Equal(t, ForgeDBFilename, sources[0].Key)
	assert.Equal(t, dbPath, sources[0].DisplayPath)

	changed, err := discoverer.RawCaptureSourcesForChangedPath(
		t.Context(), parser.ChangedPathRequest{
			Path:      dbPath + "-wal",
			EventKind: "write",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	require.Equal(t, sources, changed)

	capabilities := provider.Capabilities().RawCapture
	assert.Equal(t, parser.RawCaptureCapabilities{
		Support:  parser.CapabilitySupported,
		Shape:    parser.RawCaptureShapeSQLite,
		Append:   parser.RawCaptureAppendReplaceOnly,
		Snapshot: parser.RawCaptureSnapshotOnlineBackup,
	}, capabilities)
	planner, ok := provider.(parser.RawCaptureProvider)
	require.True(t, ok)
	plan, err := planner.PlanRawCapture(t.Context(), sources[0])
	require.NoError(t, err)
	assert.Equal(t, root, plan.ConfiguredRoot)
	assert.Equal(t, root, plan.CaptureRoot)
	assert.Equal(t, ForgeDBFilename, plan.SourceKey)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, parser.RawCaptureEntry{
		Path: ForgeDBFilename, LocalPath: dbPath,
	}, plan.Entries[0])
}

func TestDBBackedProviderRawCaptureReportsDiscoveryCompleteness(t *testing.T) {
	dbPath, _, db := newForgeTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	healthyRoot := filepath.Dir(dbPath)
	nonRegularRoot := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(nonRegularRoot, ForgeDBFilename), 0o755))

	tests := []struct {
		name       string
		secondRoot string
		complete   bool
	}{
		{
			name:       "configured root unavailable",
			secondRoot: filepath.Join(t.TempDir(), "missing"),
			complete:   false,
		},
		{
			name:       "database absent from accessible root",
			secondRoot: t.TempDir(),
			complete:   true,
		},
		{
			name:       "database path is not a regular file",
			secondRoot: nonRegularRoot,
			complete:   false,
		},
	}
	danglingRoot := t.TempDir()
	if err := os.Symlink(
		filepath.Join(danglingRoot, "missing.db"),
		filepath.Join(danglingRoot, ForgeDBFilename),
	); err == nil {
		tests = append(tests, struct {
			name       string
			secondRoot string
			complete   bool
		}{
			name:       "database path is a dangling symlink",
			secondRoot: danglingRoot,
			complete:   false,
		})
	} else {
		t.Logf("dangling symlink coverage unavailable: %v", err)
	}
	linkedDatabaseRoot := t.TempDir()
	if err := os.Symlink(
		dbPath, filepath.Join(linkedDatabaseRoot, ForgeDBFilename),
	); err == nil {
		tests = append(tests, struct {
			name       string
			secondRoot string
			complete   bool
		}{
			name:       "database path is a symlink to a regular file",
			secondRoot: linkedDatabaseRoot,
			complete:   false,
		})
	} else {
		t.Logf("regular symlink coverage unavailable: %v", err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{
				Roots: []string{healthyRoot, tt.secondRoot},
			})
			require.True(t, ok)
			discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			assert.Equal(t, tt.complete, discovery.Complete)
			require.Len(t, discovery.Sources, 1)
			assert.Equal(t, dbPath, discovery.Sources[0].DisplayPath)

			var streamed []parser.SourceRef
			complete, err := parser.StreamRawCaptureSources(
				t.Context(), provider, func(source parser.SourceRef) error {
					streamed = append(streamed, source)
					return nil
				},
			)
			require.NoError(t, err)
			assert.Equal(t, tt.complete, complete)
			require.Len(t, streamed, 1)
			assert.Equal(t, dbPath, streamed[0].DisplayPath)
		})
	}
}

func TestDBBackedProviderRawSnapshotSessionsFanOutLogicalSessions(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	seeder.AddConversation(t.Context(),
		"conv-002", "Second", 123,
		`{"conversation_id":"conv-002","messages":[]}`,
		"2026-05-03 09:58:15.000000000",
		"2026-05-03 10:00:16.000000000", "",
	)
	root := filepath.Dir(dbPath)
	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)

	sessions, supported, err := parser.ResolveRawSnapshotSessions(
		t.Context(), provider, discovery.Sources[0],
	)
	require.NoError(t, err)
	require.True(t, supported, "db-backed providers must fan raw snapshots out to sessions")
	require.Len(t, sessions, 2)
	assert.Equal(t, dbPath+"#conv-001", sessions[0].Key)
	assert.Equal(t, dbPath+"#conv-001", sessions[0].DisplayPath)
	assert.Equal(t, dbPath+"#conv-002", sessions[1].Key)
	assert.Equal(t, time.Date(2026, 5, 2, 10, 0, 16, 848497543, time.UTC).UnixNano(),
		sessions[0].DiscoveryMTimeNS)

	// The ordinary per-session contract must accept each enumerated session.
	fingerprint, err := provider.Fingerprint(t.Context(), sessions[0])
	require.NoError(t, err)
	assert.Equal(t, dbPath+"#conv-001", fingerprint.Key)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sessions[0],
		Fingerprint: fingerprint,
		Machine:     "hosted-worker",
		ForceParse:  true,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, dbPath+"#conv-001", outcome.Results[0].Result.Session.File.Path)
	assert.Equal(t, "forge:conv-001", outcome.Results[0].Result.Session.ID)

	_, _, err = parser.ResolveRawSnapshotSessions(t.Context(), provider, parser.SourceRef{
		Provider: parser.AgentForge, Key: ForgeDBFilename,
	})
	assert.ErrorIs(t, err, parser.ErrInvalidRawCapturePlan,
		"a source without provider-owned raw state must not fan out")
}

func TestDBBackedProviderFingerprintIgnoresUnrelatedRows(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "conv-001",
	})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, dbPath+"#conv-001", before.Key)
	assert.NotZero(t, before.MTimeNS)
	assert.Zero(t, before.Size)
	assert.Empty(t, before.Hash)

	seeder.AddConversation(t.Context(),
		"conv-002",
		"Unrelated",
		123,
		`{"conversation_id":"conv-002","messages":[]}`,
		"2026-05-03 09:58:15.000000000",
		"2026-05-03 10:00:16.000000000",
		"",
	)

	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestDBBackedProviderIgnoresBareShmSiblingEvents(t *testing.T) {
	t.Parallel()
	// Opening a WAL-mode database as a reader rewrites its -shm index. If that
	// event resolved to the container, every scan would schedule the next
	// one and rewrite every member session in between.
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-shm", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)

	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.NotEmpty(t, changed, "-wal writes still resolve to the container")
}

func TestDBBackedProviderDeletedRowFingerprintsTombstoneAndSkips(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "conv-001",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, dbPath+"#conv-001", source.DisplayPath)
	_, err = db.ExecContext(t.Context(), `DELETE FROM conversations WHERE conversation_id = ?`, "conv-001")
	require.NoError(t, err)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:              dbPath,
			EventKind:         "write",
			WatchRoot:         root,
			StoredSourcePaths: []string{dbPath + "#conv-001"},
		},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	source = changed[0]

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, parser.SourceFingerprint{Key: dbPath + "#conv-001"}, fingerprint)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestDBBackedProviderStoredVirtualPathFreshness(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)
	virtualPath := dbPath + "#conv-001"

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)

	_, err = db.ExecContext(t.Context(), `DELETE FROM conversations WHERE conversation_id = ?`, "conv-001")
	require.NoError(t, err)
	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, ok, "fresh lookup must reject a deleted DB row")

	staleSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok, "non-fresh lookup keeps virtual tombstone identity")
	assert.Equal(t, virtualPath, staleSource.DisplayPath)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: staleSource,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)

	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))
	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, ok, "fresh lookup must reject a deleted DB file")
}

func TestDBBackedProviderRejectsInvalidStoredVirtualPaths(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)
	virtualPath := dbPath + "#conv-001"
	otherPath := dbPath + "#conv-002"
	seeder.AddConversation(t.Context(),
		"conv-002",
		"Other",
		123,
		`{"conversation_id":"conv-002","messages":[]}`,
		"2026-05-03 09:58:15.000000000",
		"2026-05-03 10:00:16.000000000",
		"",
	)

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	for _, path := range []string{
		dbPath + "#",
		filepath.Join(root, "forge-copy.db") + "#conv-001",
		filepath.Join(root, "nested", ForgeDBFilename) + "#conv-001",
	} {
		_, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
			StoredFilePath:     path,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.False(t, ok, "stored path %q", path)
	}

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:       "conv-001",
		StoredFilePath:     otherPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, source.DisplayPath,
		"raw session identity must remain authoritative when a stored-path hint is stale")

	source, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, source.DisplayPath)
}

func TestDBBackedProviderMissingDBSkipsAndPreservesSessions(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newForgeTestDB(t)
	seedForgeConversation(t, seeder)
	root := filepath.Dir(dbPath)
	virtualPath := dbPath + "#conv-001"

	provider, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, source.DisplayPath)

	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:              dbPath,
			EventKind:         "remove",
			WatchRoot:         root,
			StoredSourcePaths: []string{virtualPath},
		},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	source = changed[0]

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, parser.SourceFingerprint{Key: virtualPath}, fingerprint)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	// The backing DB file is gone, so the outcome must NOT force-replace: the
	// persistent archive preserves sessions whose source file no longer exists
	// on disk rather than letting the engine delete them.
	assert.False(t, outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}
