package hermes

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestHermesProviderTranscriptSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	jsonlPath := filepath.Join(root, "child.jsonl")
	jsonPath := filepath.Join(root, "session_jsononly.json")
	testkit.WriteSourceFile(t, jsonlPath, hermesProviderJSONLFixture("jsonl question"))
	testkit.WriteSourceFile(t, jsonPath, hermesProviderJSONFixture("json question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "scratch.json"), "{}\n")

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"state.db", "state.db-wal", "*.jsonl", "session_*.json"}, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.ElementsMatch(t, []string{jsonlPath, jsonPath}, []string{
		discovered[0].DisplayPath,
		discovered[1].DisplayPath,
	})

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "remote~hermes:child",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, jsonlPath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "jsononly",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, jsonPath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, jsonPath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: jsonlPath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, jsonlPath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(jsonlPath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: jsonlPath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, jsonlPath, changed[0].DisplayPath)

	ignored, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "scratch.json"),
			EventKind: "write",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, ignored)
}

func TestHermesProviderStateDBSourceMethods(t *testing.T) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	transcriptPath := filepath.Join(sessionsDir, "session_child.json")
	testkit.WriteSourceFile(t, transcriptPath, hermesProviderJSONFixture("transcript question"))
	stateDB := filepath.Join(root, "state.db")

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 2)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"state.db", "state.db-wal"}, plan.Roots[0].IncludeGlobs)
	assert.Equal(t, sessionsDir, plan.Roots[1].Path)
	assert.True(t, plan.Roots[1].Recursive)
	assert.Equal(t, []string{"*.jsonl", "session_*.json"}, plan.Roots[1].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "remote~hermes:child",
	})
	require.NoError(t, err)
	require.True(t, ok)
	memberPath := parser.VirtualSourcePath(stateDB, "child")
	assert.Equal(t, memberPath, found.DisplayPath)

	stateInfo, err := os.Stat(stateDB)
	require.NoError(t, err)
	transcriptInfo, err := os.Stat(transcriptPath)
	require.NoError(t, err)
	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, memberPath, fingerprint.Key)
	assert.Equal(t, stateInfo.Size()+transcriptInfo.Size(), fingerprint.Size)
	assert.Equal(t, max(stateInfo.ModTime().UnixNano(), transcriptInfo.ModTime().UnixNano()),
		fingerprint.MTimeNS,
	)
	assert.NotEmpty(t, fingerprint.Hash)

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "state db", path: stateDB},
		{name: "archive transcript", path: transcriptPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed, err := provider.SourcesForChangedPath(
				t.Context(),
				parser.ChangedPathRequest{Path: tc.path, EventKind: "write", WatchRoot: root},
			)
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)
		})
	}

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: stateDB, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)

	require.NoError(t, os.Remove(transcriptPath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: transcriptPath, EventKind: "remove", WatchRoot: sessionsDir},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)

	require.NoError(t, os.Remove(stateDB))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: stateDB, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, stateDB, changed[0].DisplayPath)
}

func TestHermesStreamingDiscoveryYieldsFallbackAndReportsUnreadableStateDB(
	t *testing.T,
) {
	tests := []struct {
		name    string
		setupDB func(*testing.T, string)
	}{
		{
			name: "malformed database",
			setupDB: func(t *testing.T, path string) {
				t.Helper()
				testkit.WriteSourceFile(t, path, "not a sqlite database")
			},
		},
		{
			name: "incompatible schema",
			setupDB: func(t *testing.T, path string) {
				t.Helper()

				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), "CREATE TABLE unrelated (id TEXT PRIMARY KEY)")
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			},
		},
		{
			name: "first row scan failure",
			setupDB: func(t *testing.T, path string) {
				t.Helper()

				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					CREATE TABLE sessions (id TEXT);
					INSERT INTO sessions (id) VALUES (NULL);
				`)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
			tt.setupDB(t, filepath.Join(root, "state.db"))
			jsonlPath := filepath.Join(sessionsDir, "orphan.jsonl")
			testkit.WriteSourceFile(t, jsonlPath, hermesProviderJSONLFixture("question"))
			testkit.WriteSourceFile(t, filepath.Join(sessionsDir, "session_orphan.json"),
				hermesProviderJSONFixture("duplicate"))
			jsonPath := filepath.Join(sessionsDir, "session_jsononly.json")
			testkit.WriteSourceFile(t, jsonPath, hermesProviderJSONFixture("json question"))

			provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
				RawSessionID: "orphan",
			})
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, jsonlPath, found.DisplayPath,
				"FindSource establishes transcript fallback parity")

			discoverer, ok := provider.(parser.StreamingDiscoverer)
			require.True(t, ok)
			var paths []string
			err = discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
				paths = append(paths, source.DisplayPath)
				return nil
			})

			require.Error(t, err,
				"transcript fallback must not make the state scope authoritative")
			assert.ElementsMatch(t, []string{jsonlPath, jsonPath}, paths)
			assert.Len(t, paths, 2,
				"JSONL and legacy JSON copies of one session must yield once")
		})
	}
}

func TestHermesStreamingDiscoveryPreservesStateYieldError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	testkit.WriteSourceFile(t, filepath.Join(sessionsDir, "orphan.jsonl"),
		hermesProviderJSONLFixture("orphan question"))
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	wantErr := errors.New("stop streaming")
	calls := 0

	err := discoverer.DiscoverEach(t.Context(), func(parser.SourceRef) error {
		calls++
		return wantErr
	})

	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, calls,
		"a state callback failure must not restart transcript discovery")
}

func TestHermesStreamingFallbackErrorPrecedence(t *testing.T) {
	newDiscoverer := func(t *testing.T) parser.StreamingDiscoverer {
		t.Helper()

		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
		testkit.WriteSourceFile(t, filepath.Join(root, "state.db"), "not a sqlite database")
		testkit.WriteSourceFile(t, filepath.Join(sessionsDir, "orphan.jsonl"),
			hermesProviderJSONLFixture("orphan question"))
		testkit.WriteSourceFile(t, filepath.Join(sessionsDir, "session_orphan.json"),
			hermesProviderJSONFixture("duplicate legacy question"))
		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		discoverer, ok := provider.(parser.StreamingDiscoverer)
		require.True(t, ok)
		return discoverer
	}

	t.Run("yield error", func(t *testing.T) {
		discoverer := newDiscoverer(t)
		wantErr := errors.New("stop transcript fallback")
		calls := 0

		err := discoverer.DiscoverEach(t.Context(), func(parser.SourceRef) error {
			calls++
			return wantErr
		})

		assert.Same(t, wantErr, err,
			"callback failure must take precedence over state incompleteness")
		assert.Equal(t, 1, calls,
			"fallback deduplication must not invoke the callback for legacy JSON")
	})

	t.Run("context cancellation", func(t *testing.T) {
		discoverer := newDiscoverer(t)
		ctx, cancel := context.WithCancel(t.Context())
		ctx = parser.WithStreamingDirectoryReader(ctx, func(
			ctx context.Context, _ string, _ func(os.DirEntry) error,
		) error {
			cancel()
			return ctx.Err()
		})

		err := discoverer.DiscoverEach(ctx, func(parser.SourceRef) error { return nil })

		assert.Equal(t, context.Canceled, err,
			"cancellation must take precedence over state incompleteness")
	})

	t.Run("transcript traversal error", func(t *testing.T) {
		discoverer := newDiscoverer(t)
		fallbackErr := errors.New("read transcript directory")
		ctx := parser.WithStreamingDirectoryReader(t.Context(), func(
			context.Context, string, func(os.DirEntry) error,
		) error {
			return fallbackErr
		})

		err := discoverer.DiscoverEach(ctx, func(parser.SourceRef) error { return nil })

		require.ErrorIs(t, err, fallbackErr)
		assert.Contains(t, err.Error(), "check hermes state schema",
			"joined error must retain the original state failure")
	})
}

func TestHermesStreamingFallbackContinuesAcrossRoots(t *testing.T) {
	t.Parallel()
	malformedRoot := t.TempDir()
	malformedSessions := filepath.Join(malformedRoot, "sessions")
	require.NoError(t, os.MkdirAll(malformedSessions, 0o755))
	testkit.WriteSourceFile(t, filepath.Join(malformedRoot, "state.db"), "not a sqlite database")
	malformedTranscript := filepath.Join(malformedSessions, "first.jsonl")
	testkit.WriteSourceFile(t, malformedTranscript, hermesProviderJSONLFixture("first fallback"))

	incompatibleRoot := t.TempDir()
	incompatibleSessions := filepath.Join(incompatibleRoot, "sessions")
	require.NoError(t, os.MkdirAll(incompatibleSessions, 0o755))
	conn, err := sql.Open("sqlite3", filepath.Join(incompatibleRoot, "state.db"))
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE unrelated (id TEXT PRIMARY KEY)")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	incompatibleTranscript := filepath.Join(incompatibleSessions, "second.jsonl")
	testkit.WriteSourceFile(t, incompatibleTranscript, hermesProviderJSONLFixture("second fallback"))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots: []string{malformedRoot, incompatibleRoot},
	})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	var paths []string

	err = discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		paths = append(paths, source.DisplayPath)
		return nil
	})

	require.Error(t, err)
	assert.ElementsMatch(t, []string{malformedTranscript, incompatibleTranscript}, paths,
		"a failed root must not prevent safe fallback discovery for later roots")
	assert.Contains(t, err.Error(), "file is not a database")
	assert.Contains(t, err.Error(), "no such table: sessions")
}

func TestHermesStreamingTranscriptFailureContinuesLaterRoots(t *testing.T) {
	t.Parallel()
	failedRoot := t.TempDir()
	healthyRoot := t.TempDir()
	healthyPath := filepath.Join(healthyRoot, "healthy.jsonl")
	testkit.WriteSourceFile(t, healthyPath, hermesProviderJSONLFixture("healthy root"))
	discoveryErr := errors.New("read failed transcript root")
	ctx := parser.WithStreamingDirectoryReader(t.Context(), func(
		ctx context.Context, dir string, yield func(os.DirEntry) error,
	) error {
		if parser.SamePath(dir, failedRoot) {
			return discoveryErr
		}
		return parser.StreamDirectoryEntriesDirect(ctx, dir, yield)
	})
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots: []string{failedRoot, healthyRoot},
	})
	require.True(t, ok)
	var paths []string

	err := provider.(parser.StreamingDiscoverer).DiscoverEach(
		ctx, func(source parser.SourceRef) error {
			paths = append(paths, source.DisplayPath)
			return nil
		},
	)

	require.ErrorIs(t, err, discoveryErr)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	assert.Equal(t, parser.AgentHermes, incomplete.Provider)
	assert.Equal(t, []string{healthyPath}, paths,
		"a root-local transcript failure must not starve later roots")
}

// TestHermesProfilesContainerEnumerationFailureIsIncompleteDiscovery guards
// the reconciliation tombstoning path: hermesProfileArchiveRoots used to
// convert every os.ReadDir failure into an empty profile list, so a
// transient permission or I/O failure on the profiles container made
// discovery look authoritatively empty while the resolved reconciliation
// scope still proved the whole container — and the engine tombstoned every
// stored hermes session under it as source_missing. Enumeration failures
// must surface as DiscoveryIncompleteError so the engine retains
// reconciliation markers and retries instead.
func TestHermesProfilesContainerEnumerationFailureIsIncompleteDiscovery(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("directory-permission read failures are not portable to Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}

	profilesRoot := filepath.Join(t.TempDir(), ".hermes", "profiles")
	profileRoot := filepath.Join(profilesRoot, "research")
	require.NoError(t, os.MkdirAll(profileRoot, 0o755))
	createHermesStateDB(t, profileRoot)

	healthyRoot := t.TempDir()
	healthyPath := filepath.Join(healthyRoot, "healthy.jsonl")
	testkit.WriteSourceFile(t, healthyPath, hermesProviderJSONLFixture("healthy root"))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots: []string{profilesRoot, healthyRoot},
	})
	require.True(t, ok)

	require.NoError(t, os.Chmod(profilesRoot, 0o000))
	t.Cleanup(func() {
		require.NoError(t, os.Chmod(profilesRoot, 0o755))
	})

	var paths []string
	err := provider.(parser.StreamingDiscoverer).DiscoverEach(
		t.Context(), func(source parser.SourceRef) error {
			paths = append(paths, source.DisplayPath)
			return nil
		},
	)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete,
		"an unreadable profiles container must make streamed discovery incomplete, not empty")
	assert.Equal(t, parser.AgentHermes, incomplete.Provider)
	assert.Equal(t, []string{healthyPath}, paths,
		"a failed profiles container must not starve other configured roots")

	_, err = provider.Discover(t.Context())
	require.ErrorAs(t, err, &incomplete,
		"an unreadable profiles container must make batch discovery incomplete, not empty")

	resolver, ok := provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	_, found, err := resolver.SourceForReconciliation(
		t.Context(), filepath.Join(profileRoot, "state.db"), "",
	)
	assert.False(t, found)
	require.ErrorAs(t, err, &incomplete,
		"not-found under a failed container expansion must not be authoritative")
}

func TestHermesStreamingArchiveTranscriptFailureContinuesLaterRoots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state func(*testing.T, string)
	}{
		{
			name: "after state discovery",
			state: func(t *testing.T, root string) {
				t.Helper()

				createHermesStateDB(t, root)
			},
		},
		{
			name: "during state fallback",
			state: func(t *testing.T, root string) {
				t.Helper()

				testkit.WriteSourceFile(t, filepath.Join(root, "state.db"), "not sqlite")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failedRoot := t.TempDir()
			failedSessions := filepath.Join(failedRoot, "sessions")
			require.NoError(t, os.MkdirAll(failedSessions, 0o755))
			tc.state(t, failedRoot)
			healthyRoot := t.TempDir()
			healthyPath := filepath.Join(healthyRoot, "healthy.jsonl")
			testkit.WriteSourceFile(t, healthyPath, hermesProviderJSONLFixture("healthy root"))
			discoveryErr := errors.New("read failed archive transcripts")
			ctx := parser.WithStreamingDirectoryReader(t.Context(), func(
				ctx context.Context, dir string, yield func(os.DirEntry) error,
			) error {
				if parser.SamePath(dir, failedSessions) {
					return discoveryErr
				}
				return parser.StreamDirectoryEntriesDirect(ctx, dir, yield)
			})
			provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
				Roots: []string{failedRoot, healthyRoot},
			})
			require.True(t, ok)
			var paths []string

			err := provider.(parser.StreamingDiscoverer).DiscoverEach(
				ctx, func(source parser.SourceRef) error {
					paths = append(paths, source.DisplayPath)
					return nil
				},
			)

			require.ErrorIs(t, err, discoveryErr)
			assert.Contains(t, paths, healthyPath,
				"an archive transcript failure must not starve later roots")
		})
	}
}

func TestHermesSourceForReconciliationPreservesOrdinaryTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	transcriptPath := filepath.Join(sessionsDir, "orphan.jsonl")
	testkit.WriteSourceFile(t, transcriptPath, hermesProviderJSONLFixture("orphan question"))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	resolver, ok := provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	source, found, err := resolver.SourceForReconciliation(
		t.Context(), transcriptPath, "project",
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, transcriptPath, source.DisplayPath)
	assert.Equal(t, transcriptPath, source.FingerprintKey)
	assert.Equal(t, "project", source.ProjectHint)
}

func TestHermesStateMemberFingerprintIncludesSelectedTranscriptMetadata(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	transcriptPath := filepath.Join(sessionsDir, "session_child.json")
	testkit.WriteSourceFile(t, transcriptPath, hermesProviderJSONFixture("transcript question"))
	transcriptTime := time.Now().Add(2 * time.Second).Truncate(time.Second)
	require.NoError(t, os.Chtimes(transcriptPath, transcriptTime, transcriptTime))
	stateDB := filepath.Join(root, "state.db")

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "child",
	})
	require.NoError(t, err)
	require.True(t, found)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	stateInfo, err := os.Stat(stateDB)
	require.NoError(t, err)
	transcriptInfo, err := os.Stat(transcriptPath)
	require.NoError(t, err)
	assert.Equal(t, stateInfo.Size()+transcriptInfo.Size(), fingerprint.Size)
	assert.Equal(t, transcriptInfo.ModTime().UnixNano(), fingerprint.MTimeNS)
}

// TestHermesFingerprintsIgnoreTheLocalFolder pins fingerprints to the files
// under the Hermes root, not to where that root sits on disk. Legacy HTTP
// remote imports unpack every archive into a fresh folder, so a folder-bound
// fingerprint would resync identical sessions on every import. Renaming a
// file or changing its bytes must still change the fingerprint.
func TestHermesFingerprintsIgnoreTheLocalFolder(t *testing.T) {
	t.Parallel()
	seed := t.TempDir()
	createHermesStateDB(t, seed)
	stateBytes, err := os.ReadFile(filepath.Join(seed, "state.db"))
	require.NoError(t, err)
	mtime := time.Date(2026, 5, 14, 14, 0, 0, 0, time.UTC)
	transcript := hermesProviderJSONFixture("transcript question")
	writeRoot := func(transcriptName, content string) string {
		t.Helper()
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
		files := map[string]string{
			filepath.Join(root, "state.db"):                 string(stateBytes),
			filepath.Join(root, "sessions", transcriptName): content,
		}
		for path, content := range files {
			testkit.WriteSourceFile(t, path, content)
			require.NoError(t, os.Chtimes(path, mtime, mtime))
		}
		return root
	}
	archiveHash := func(root string) string {
		t.Helper()
		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		source, found, err := provider.(parser.ReconciliationSourceResolver).SourceForReconciliation(
			t.Context(), filepath.Join(root, "state.db"), "",
		)
		require.NoError(t, err)
		require.True(t, found)
		fp, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)
		return fp.Hash
	}
	// memberHashes returns the child member's hash with its transcript
	// present, then again after the transcript vanishes while a reconciliation
	// cache still lists it, which hashes the unreadable-candidate marker.
	memberHashes := func(root string) (string, string) {
		t.Helper()
		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "child"})
		require.NoError(t, err)
		require.True(t, found)
		ctx, cleanup, err := parser.WithReconciliationCache(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, cleanup()) }()
		present, err := provider.Fingerprint(ctx, source)
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(root, "sessions", "session_child.json")))
		vanished, err := provider.Fingerprint(ctx, source)
		require.NoError(t, err)
		require.NotEqual(t, present.Hash, vanished.Hash)
		return present.Hash, vanished.Hash
	}

	first := writeRoot("session_child.json", transcript)
	second := writeRoot("session_child.json", transcript)
	assert.Equal(t, archiveHash(first), archiveHash(second),
		"the archive fingerprint must not depend on the local folder")
	renamed := writeRoot("session_other.json", transcript)
	assert.NotEqual(t, archiveHash(first), archiveHash(renamed),
		"renaming a transcript must change the archive fingerprint")
	edited := writeRoot("session_child.json", strings.Replace(transcript, "question", "answers!", 1))
	assert.NotEqual(t, archiveHash(first), archiveHash(edited),
		"same-size content edits with the same mtime must change the archive fingerprint")

	firstPresent, firstVanished := memberHashes(first)
	secondPresent, secondVanished := memberHashes(second)
	assert.Equal(t, firstPresent, secondPresent,
		"the member fingerprint must not depend on the local folder")
	assert.Equal(t, firstVanished, secondVanished,
		"the unreadable-candidate marker must not depend on the local folder")
}

// TestHermesArchiveFingerprintIgnoresEmptyWAL pins fingerprint determinism
// across a parse: opening state.db read-only creates a zero-length -wal as a
// side effect, and if its mtime entered the fingerprint, the identity stored
// before a parse would never match the one computed after it, so every sync
// would re-parse an unchanged archive. A WAL with committed frames must still
// change the fingerprint.
func TestHermesArchiveFingerprintIgnoresEmptyWAL(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, found, err := provider.(parser.ReconciliationSourceResolver).SourceForReconciliation(t.Context(), stateDB, "")
	require.NoError(t, err)
	require.True(t, found)

	before, err := provider.Fingerprint(t.Context(), discovered)
	require.NoError(t, err)

	walPath := stateDB + "-wal"
	require.NoError(t, os.WriteFile(walPath, nil, 0o644))
	walTime := time.Now().Add(2 * time.Second).Truncate(time.Second)
	require.NoError(t, os.Chtimes(walPath, walTime, walTime))

	after, err := provider.Fingerprint(t.Context(), discovered)
	require.NoError(t, err)
	assert.Equal(t, before.Size, after.Size,
		"a zero-length WAL must not change the archive size")
	assert.Equal(t, before.MTimeNS, after.MTimeNS,
		"a zero-length WAL's mtime must not change the archive freshness")
	assert.Equal(t, before.Hash, after.Hash,
		"a zero-length WAL must not change the archive hash")

	require.NoError(t, os.WriteFile(walPath, []byte(testkit.WALWithFrames), 0o644))
	committedTime := walTime.Add(2 * time.Second)
	require.NoError(t, os.Chtimes(walPath, committedTime, committedTime))

	committed, err := provider.Fingerprint(t.Context(), discovered)
	require.NoError(t, err)
	assert.Equal(t, before.Size+int64(len(testkit.WALWithFrames)), committed.Size,
		"a WAL with frames must add its size to the archive fingerprint")
	assert.Equal(t, committedTime.UnixNano(), committed.MTimeNS,
		"a WAL with frames must advance the archive freshness")
	assert.NotEqual(t, before.Hash, committed.Hash,
		"a WAL with frames must change the archive hash")
}

func TestHermesStateMemberFingerprintIncludesStateMetadataWhenTranscriptWins(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	transcriptPath := filepath.Join(sessionsDir, "session_child.json")
	testkit.WriteSourceFile(t, transcriptPath, hermesProviderJSONFixture("transcript question"))
	stateDB := filepath.Join(root, "state.db")

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "child",
	})
	require.NoError(t, err)
	require.True(t, found)
	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	stateInfo, err := os.Stat(stateDB)
	require.NoError(t, err)

	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "UPDATE sessions SET title = ? WHERE id = ?", "Other Session", "child")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, os.Chtimes(stateDB, stateInfo.ModTime(), stateInfo.ModTime()))
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.NotEqual(t, before.Hash, after.Hash,
		"state metadata used by parsing must participate even when transcript messages win")
}

func TestHermesStateMemberFingerprintIncludesCronAncestry(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		t.Run(fmt.Sprintf("seeded=%t", seeded), func(t *testing.T) {
			root := t.TempDir()
			createHermesStateDB(t, root)
			conn, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			_, err = conn.ExecContext(t.Context(), `
				UPDATE sessions SET source = 'cron' WHERE id = 'child';
				INSERT INTO sessions (id, source, parent_session_id, started_at)
				VALUES ('parent', 'cron', 'middle', 1), ('ordinary', 'cli', 'parent', 1);
				INSERT INTO messages (session_id, role, content, timestamp)
				VALUES ('ordinary', 'user', 'hello', 1)`)
			require.NoError(t, err)
			provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			child, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "child"})
			require.NoError(t, err)
			require.True(t, found)
			ordinary, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "ordinary"})
			require.NoError(t, err)
			require.True(t, found)
			fingerprint := func(source parser.SourceRef) string {
				t.Helper()
				ctx := t.Context()
				if seeded {
					var cleanup func() error
					ctx, cleanup, err = parser.WithReconciliationCache(ctx)
					require.NoError(t, err)
					defer func() { require.NoError(t, cleanup()) }()
				}
				fp, err := provider.Fingerprint(ctx, source)
				require.NoError(t, err)
				require.NotEmpty(t, fp.Hash)
				if seeded {
					direct, err := provider.Fingerprint(t.Context(), source)
					require.NoError(t, err)
					assert.Equal(t, direct.Hash, fp.Hash)
				}
				return fp.Hash
			}
			before := fingerprint(child)
			ordinaryBefore := fingerprint(ordinary)
			_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions (id, source, parent_session_id, started_at)
				VALUES ('middle', 'cron', 'cron_job-a_20261009_120000', 1)`)
			require.NoError(t, err)
			restored := fingerprint(child)
			assert.NotEqual(t, before, restored, "restoring an intermediate ancestor must invalidate the unchanged child")
			assert.Equal(t, ordinaryBefore, fingerprint(ordinary))
			_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = 'cron_job-b_20261009_120000' WHERE id = 'middle'`)
			require.NoError(t, err)
			assert.NotEqual(t, restored, fingerprint(child), "changing an ancestor's parent must invalidate the unchanged child")
			assert.Equal(t, ordinaryBefore, fingerprint(ordinary))
		})
	}
}

func TestHermesProviderArchiveWatchRoots(t *testing.T) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")

	for _, tc := range []struct {
		name       string
		configRoot string
	}{
		{name: "archive parent", configRoot: root},
		{name: "sessions directory", configRoot: sessionsDir},
		{name: "state db file", configRoot: stateDB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
				Roots:   []string{tc.configRoot},
				Machine: "devbox",
			})
			require.True(t, ok)

			plan, err := provider.WatchPlan(t.Context())
			require.NoError(t, err)
			require.Len(t, plan.Roots, 2)
			assert.Equal(t, root, plan.Roots[0].Path)
			assert.False(t, plan.Roots[0].Recursive)
			assert.Equal(t, []string{"state.db", "state.db-wal"}, plan.Roots[0].IncludeGlobs)
			assert.Equal(t, sessionsDir, plan.Roots[1].Path)
			assert.True(t, plan.Roots[1].Recursive)
			assert.Equal(t, []string{"*.jsonl", "session_*.json"}, plan.Roots[1].IncludeGlobs)

			changed, err := provider.SourcesForChangedPath(
				t.Context(),
				parser.ChangedPathRequest{Path: stateDB, EventKind: "write", WatchRoot: root},
			)
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)
		})
	}
}

func TestHermesProviderDiscoversProfileCreatedAfterInitialization(t *testing.T) {
	t.Parallel()
	profilesRoot := filepath.Join(t.TempDir(), ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(profilesRoot, 0o755))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{profilesRoot},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, profilesRoot, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)

	before, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, before)

	profileRoot := filepath.Join(profilesRoot, "research")
	require.NoError(t, os.MkdirAll(profileRoot, 0o755))
	createHermesStateDB(t, profileRoot)
	stateDB := filepath.Join(profileRoot, "state.db")

	after, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), after[0].DisplayPath)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      stateDB,
			EventKind: "create",
			WatchRoot: profilesRoot,
		},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)

	require.NoError(t, os.Remove(stateDB))
	removed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      stateDB,
			EventKind: "remove",
			WatchRoot: profilesRoot,
		},
	)
	require.NoError(t, err)
	require.Len(t, removed, 1)
	assert.Equal(t, stateDB, removed[0].DisplayPath)
}

func setupHermesProfileChangedPathFixture(tb testing.TB, profileCount int) (parser.Provider, parser.ChangedPathRequest, string) {
	tb.Helper()
	profilesRoot := filepath.Join(tb.TempDir(), ".hermes", "profiles")
	for i := range profileCount {
		require.NoError(tb, os.MkdirAll(filepath.Join(
			profilesRoot, fmt.Sprintf("archive-%04d", i),
		), 0o755))
	}
	targetRoot := filepath.Join(profilesRoot, "current")
	targetPath := filepath.Join(targetRoot, "sessions", "child.jsonl")
	testkit.WriteSourceFile(tb, targetPath, hermesProviderJSONLFixture("bounded"))
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots: []string{profilesRoot},
	})
	require.True(tb, ok)
	request := parser.ChangedPathRequest{
		Path: targetPath, EventKind: "write", WatchRoot: profilesRoot,
	}
	return provider, request, targetPath
}

func TestHermesProfileChangedPathResolvesTarget(t *testing.T) {
	t.Parallel()
	provider, request, targetPath := setupHermesProfileChangedPathFixture(t, 10)
	sources, err := provider.SourcesForChangedPath(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, targetPath, sources[0].DisplayPath)
}

func BenchmarkHermesProfileChangedPath(b *testing.B) {
	for _, profileCount := range []int{10, 1000} {
		b.Run(fmt.Sprintf("profiles_%d", profileCount), func(b *testing.B) {
			provider, request, targetPath := setupHermesProfileChangedPathFixture(b, profileCount)
			warm, err := provider.SourcesForChangedPath(b.Context(), request)
			require.NoError(b, err)
			require.Len(b, warm, 1)
			require.Equal(b, targetPath, warm[0].DisplayPath)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				sources, err := provider.SourcesForChangedPath(b.Context(), request)
				require.NoError(b, err)
				require.Len(b, sources, 1)
			}
		})
	}
}

func TestHermesMemberCoreSeedRetainedIDBytesStayBounded(t *testing.T) {
	measure := func(t *testing.T, source string, sessionCount int) int64 {
		t.Helper()

		root := t.TempDir()
		createHermesStateDB(t, root)
		stateDB := filepath.Join(root, "state.db")
		conn, err := sql.Open("sqlite3", stateDB)
		require.NoError(t, err)
		tx, err := conn.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(t.Context(), "DELETE FROM messages; DELETE FROM sessions")
		require.NoError(t, err)
		for i := range sessionCount {
			id := fmt.Sprintf("member-%06d", i)
			parent := ""
			if i%3 == 0 && source == "cron" {
				id = fmt.Sprintf("cron_job-%06d_20261009_120000", i)
			} else if i%3 == 1 {
				parent = fmt.Sprintf("member-%06d", i-1)
				if source == "cron" {
					parent = fmt.Sprintf("cron_job-%06d_20261009_120000", i-1)
				}
			} else if i%3 == 2 {
				parent = fmt.Sprintf("member-%06d", i-1)
			}
			_, err = tx.ExecContext(t.Context(), `INSERT INTO sessions
				(id, source, parent_session_id, started_at, estimated_cost_usd, actual_cost_usd)
				VALUES (?, ?, ?, ?, 0, 0)`, id, source, parent, i)
			require.NoError(t, err)
			_, err = tx.ExecContext(t.Context(), `INSERT INTO messages
				(session_id, role, content, timestamp)
				VALUES (?, 'user', 'hello', ?)`, id, i)
			require.NoError(t, err)
		}
		require.NoError(t, tx.Commit())
		require.NoError(t, conn.Close())

		var retained, peak int64
		ctx := parser.WithStreamingRetainedBytesObserver(t.Context(), func(delta int64) {
			retained += delta
			peak = max(peak, retained)
		})
		ctx, cleanup, err := parser.WithReconciliationCache(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		require.NoError(t, seedHermesMemberCoresLocked(ctx, stateDB))
		assert.Zero(t, retained, "seeded IDs must be released before the pass returns")
		return peak
	}

	for _, source := range []string{"cli", "cron"} {
		t.Run(source, func(t *testing.T) {
			small := measure(t, source, 3)
			large := measure(t, source, 300)
			assert.Positive(t, small, "the retained-ID allocation boundary must be observed")
			assert.LessOrEqual(t, large, small*2,
				"peak retained ID bytes must not scale with Hermes archive cardinality")
		})
	}
}

// The reconciliation seed resolves cron ancestry per member on a shared
// connection. Its digests must match the bulk parse, which resolves every
// member against one in-memory parent map, including deep chains, cycles,
// pruned parents, and non-cron members whose parent is a cron run.
func TestHermesMemberCoreSeedMatchesBulkCronAncestry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	defer conn.Close()
	insert := func(id, source, parent string) {
		t.Helper()
		_, err := conn.ExecContext(t.Context(), `INSERT INTO sessions
			(id, source, parent_session_id, started_at, title)
			VALUES (?, ?, NULLIF(?, ''), 1, 'Daily digest · Oct 07')`, id, source, parent)
		require.NoError(t, err)
	}
	_, err = conn.ExecContext(t.Context(), "DELETE FROM messages; DELETE FROM sessions")
	require.NoError(t, err)
	insert("cron_job-a_20261007_120000", "cron", "")
	parent := "cron_job-a_20261007_120000"
	for i := range 300 {
		id := fmt.Sprintf("hop-%03d", i)
		insert(id, "cron", parent)
		parent = id
	}
	insert("pruned-run-child", "cron", "cron_job-gone_20261001_120000")
	insert("missing", "cron", "pruned")
	insert("cycle", "cron", "cycle")
	insert("loop-a", "cron", "loop-b")
	insert("loop-b", "cron", "loop-a")
	insert("ordinary", "cli", "cron_job-a_20261007_120000")
	_, err = conn.ExecContext(t.Context(), `INSERT INTO messages(session_id, role, content, timestamp)
		SELECT id, 'user', 'run message', started_at FROM sessions`)
	require.NoError(t, err)

	sessions, err := readHermesStateSessions(t.Context(), conn)
	require.NoError(t, err)
	messages, _, err := readHermesStateMessages(t.Context(), conn)
	require.NoError(t, err)
	parents := make(map[string]string, len(sessions))
	for _, ss := range sessions {
		parents[ss.id] = ss.parentSessionID
	}
	bulkJobs := make(map[string]string, len(sessions))
	bulkDigests := make(map[string][]byte, len(sessions))
	for _, ss := range sessions {
		require.NoError(t, resolveHermesStateCronJob(&ss, func(id string) (string, error) { return parents[id], nil }))
		bulkJobs[ss.id] = ss.cronJob
		h := sha256.New()
		require.NoError(t, addHermesStateSessionFingerprint(h, ss, messages[ss.id]))
		bulkDigests[ss.id] = h.Sum(nil)
	}
	for id, job := range map[string]string{
		"hop-299": "job-a", "pruned-run-child": "job-gone",
		"missing": "", "cycle": "", "loop-a": "", "ordinary": "",
	} {
		assert.Equal(t, job, bulkJobs[id], id)
	}

	ctx, cleanup, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	require.NoError(t, seedHermesMemberCoresLocked(ctx, stateDB))
	require.Len(t, bulkDigests, 307)
	for id, want := range bulkDigests {
		h, _, _, ok := cachedHermesMemberCore(ctx, hermesSource{Path: parser.VirtualSourcePath(stateDB, id)})
		require.True(t, ok, id)
		assert.Equal(t, want, h.Sum(nil), id)
	}
}

func TestHermesProviderArchiveWatchRootsBeforeArchiveComplete(t *testing.T) {
	t.Run("state db exists before sessions directory", func(t *testing.T) {
		root := t.TempDir()
		createHermesStateDB(t, root)
		stateDB := filepath.Join(root, "state.db")
		sessionsDir := filepath.Join(root, "sessions")

		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
			Roots:   []string{root},
			Machine: "devbox",
		})
		require.True(t, ok)

		plan, err := provider.WatchPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.Roots, 2)
		assert.Equal(t, root, plan.Roots[0].Path)
		assert.False(t, plan.Roots[0].Recursive)
		assert.Equal(t, []string{"state.db", "state.db-wal"}, plan.Roots[0].IncludeGlobs)
		assert.Equal(t, sessionsDir, plan.Roots[1].Path)
		assert.True(t, plan.Roots[1].Recursive)
		assert.Equal(t, []string{"*.jsonl", "session_*.json"}, plan.Roots[1].IncludeGlobs)

		changed, err := provider.SourcesForChangedPath(
			t.Context(),
			parser.ChangedPathRequest{Path: stateDB, EventKind: "write", WatchRoot: root},
		)
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)
	})

	t.Run("direct state db root before file exists", func(t *testing.T) {
		root := t.TempDir()
		stateDB := filepath.Join(root, "state.db")
		sessionsDir := filepath.Join(root, "sessions")

		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
			Roots:   []string{stateDB},
			Machine: "devbox",
		})
		require.True(t, ok)

		plan, err := provider.WatchPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.Roots, 2)
		assert.Equal(t, root, plan.Roots[0].Path)
		assert.False(t, plan.Roots[0].Recursive)
		assert.Equal(t, []string{"state.db", "state.db-wal"}, plan.Roots[0].IncludeGlobs)
		assert.Equal(t, sessionsDir, plan.Roots[1].Path)
		assert.True(t, plan.Roots[1].Recursive)
		assert.Equal(t, []string{"*.jsonl", "session_*.json"}, plan.Roots[1].IncludeGlobs)

		createHermesStateDB(t, root)
		changed, err := provider.SourcesForChangedPath(
			t.Context(),
			parser.ChangedPathRequest{Path: stateDB, EventKind: "write", WatchRoot: root},
		)
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)
	})

	t.Run("sessions directory root before state db exists", func(t *testing.T) {
		root := t.TempDir()
		stateDB := filepath.Join(root, "state.db")
		sessionsDir := filepath.Join(root, "sessions")
		require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
			Roots:   []string{sessionsDir},
			Machine: "devbox",
		})
		require.True(t, ok)

		plan, err := provider.WatchPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.Roots, 2)
		assert.Equal(t, root, plan.Roots[0].Path)
		assert.False(t, plan.Roots[0].Recursive)
		assert.Equal(t, []string{"state.db", "state.db-wal"}, plan.Roots[0].IncludeGlobs)
		assert.Equal(t, sessionsDir, plan.Roots[1].Path)
		assert.True(t, plan.Roots[1].Recursive)
		assert.Equal(t, []string{"*.jsonl", "session_*.json"}, plan.Roots[1].IncludeGlobs)

		createHermesStateDB(t, root)
		changed, err := provider.SourcesForChangedPath(
			t.Context(),
			parser.ChangedPathRequest{Path: stateDB, EventKind: "write", WatchRoot: root},
		)
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), changed[0].DisplayPath)
	})
}

func TestHermesProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "child.jsonl")
	testkit.WriteSourceFile(t, sourcePath, hermesProviderJSONLFixture("parse question"))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: parser.SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.False(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "hermes:child", result.Result.Session.ID)
	assert.Equal(t, parser.AgentHermes, result.Result.Session.Agent)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, sourcePath, result.Result.Session.File.Path)
	assert.Equal(t, "abc123", result.Result.Session.File.Hash)
	assert.Equal(t, "parse question", result.Result.Session.FirstMessage)
	assert.Len(t, result.Result.Messages, 2)
}

func TestHermesProviderParseStateDB(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	transcriptPath := filepath.Join(sessionsDir, "session_child.json")
	testkit.WriteSourceFile(
		t,
		transcriptPath,
		hermesProviderJSONFixture("archive transcript"),
	)
	stateDB := filepath.Join(root, "state.db")

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "hermes:child", result.Result.Session.ID)
	assert.Equal(t, "hermes:parent", result.Result.Session.ParentSessionID)
	assert.Equal(t, parser.RelContinuation, result.Result.Session.RelationshipType)
	assert.Equal(t, "Child Session", result.Result.Session.SessionName)
	assert.Equal(t, "hermes-state-db", result.Result.Session.SourceVersion)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	require.Len(t, result.Result.UsageEvents, 1)
	assert.Len(t, result.Result.Messages, 2)

	stateInfo, err := os.Stat(stateDB)
	require.NoError(t, err)
	transcriptInfo, err := os.Stat(transcriptPath)
	require.NoError(t, err)
	assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), result.Result.Session.File.Path)
	assert.Equal(t,
		stateInfo.Size()+transcriptInfo.Size(),
		result.Result.Session.File.Size,
	)
	assert.Equal(t,
		max(stateInfo.ModTime().UnixNano(), transcriptInfo.ModTime().UnixNano()),
		result.Result.Session.File.Mtime,
	)
}

func TestHermesDefaultRootsDiscoverWindowsStateDB(t *testing.T) {
	newProvider := func(t *testing.T) (parser.Provider, string, string) {
		t.Helper()
		home := t.TempDir()
		windowsRoot := filepath.Join(home, "AppData", "Local", "hermes", "sessions")
		hermesHome := filepath.Dir(windowsRoot)
		require.NoError(t, os.MkdirAll(hermesHome, 0o755))
		createHermesStateDB(t, hermesHome)

		var def parser.AgentDef
		for _, candidate := range parser.Registry {
			if candidate.Type == parser.AgentHermes {
				def = candidate
				break
			}
		}
		require.NotEmpty(t, def.DefaultDirs)
		roots := make([]string, 0, len(def.DefaultDirs))
		for _, relative := range def.DefaultDirs {
			roots = append(roots, filepath.Join(home, filepath.FromSlash(relative)))
		}

		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
			Roots:   roots,
			Machine: "test-machine",
		})
		require.True(t, ok)
		return provider, windowsRoot, filepath.Join(hermesHome, "state.db")
	}

	t.Run("state_db_under_windows_hermes_home", func(t *testing.T) {
		provider, windowsRoot, stateDB := newProvider(t)

		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, windowsRoot, sources[0].ConfiguredRoot)
		assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), sources[0].DisplayPath)

		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source:      sources[0],
			Fingerprint: parser.SourceFingerprint{Key: stateDB, Hash: "aggregate-hash"},
		})
		require.NoError(t, err)
		require.True(t, outcome.ResultSetComplete)
		require.True(t, outcome.ForceReplace)
		require.Len(t, outcome.Results, 1)
		result := outcome.Results[0]
		assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
		assert.Equal(t, "hermes:child", result.Result.Session.ID)
		assert.Equal(t, "child", result.Result.Session.SourceSessionID)
		assert.Equal(t, "hermes:parent", result.Result.Session.ParentSessionID)
		assert.Equal(t, parser.RelContinuation, result.Result.Session.RelationshipType)
		assert.Equal(t, "hermes-state-db", result.Result.Session.SourceVersion)
		assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), result.Result.Session.File.Path)
	})

	t.Run("streamed_state_member", func(t *testing.T) {
		provider, windowsRoot, stateDB := newProvider(t)
		discoverer, ok := provider.(parser.StreamingDiscoverer)
		require.True(t, ok)

		var sources []parser.SourceRef
		err := discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
			sources = append(sources, source)
			return nil
		})
		require.NoError(t, err)
		require.Len(t, sources, 1)

		memberPath := parser.VirtualSourcePath(stateDB, "child")
		assert.Equal(t, windowsRoot, sources[0].ConfiguredRoot)
		assert.Equal(t, memberPath, sources[0].DisplayPath)

		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source:      sources[0],
			Fingerprint: parser.SourceFingerprint{Key: memberPath, Hash: "streamed-hash"},
		})
		require.NoError(t, err)
		require.True(t, outcome.ResultSetComplete)
		require.True(t, outcome.ForceReplace)
		require.Len(t, outcome.Results, 1)
		result := outcome.Results[0]
		assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
		assert.Equal(t, "hermes:child", result.Result.Session.ID)
		assert.Equal(t, "child", result.Result.Session.SourceSessionID)
		assert.Equal(t, "hermes:parent", result.Result.Session.ParentSessionID)
		assert.Equal(t, parser.RelContinuation, result.Result.Session.RelationshipType)
		assert.Equal(t, "hermes-state-db", result.Result.Session.SourceVersion)
		assert.Equal(t, memberPath, result.Result.Session.File.Path)
		require.Len(t, result.Result.Messages, 1)
		assert.Equal(t, "state db only has one message", result.Result.Messages[0].Content)
	})

	t.Run("watch_plan_before_hermes_home_exists", func(t *testing.T) {
		home := t.TempDir()
		windowsRoot := filepath.Join(home, "AppData", "Local", "hermes", "sessions")
		var def parser.AgentDef
		for _, candidate := range parser.Registry {
			if candidate.Type == parser.AgentHermes {
				def = candidate
				break
			}
		}
		roots := make([]string, 0, len(def.DefaultDirs))
		for _, relative := range def.DefaultDirs {
			roots = append(roots, filepath.Join(home, filepath.FromSlash(relative)))
		}
		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: roots})
		require.True(t, ok)

		plan, err := provider.WatchPlan(t.Context())
		require.NoError(t, err)
		hermesHome := filepath.Dir(windowsRoot)
		var homeWatch, sessionsWatch *parser.WatchRoot
		for i := range plan.Roots {
			root := &plan.Roots[i]
			if parser.SamePath(root.Path, hermesHome) {
				homeWatch = root
			}
			if parser.SamePath(root.Path, windowsRoot) {
				sessionsWatch = root
			}
			assert.False(t, parser.SamePath(root.Path, hermesHome) && root.Recursive)
		}
		require.NotNil(t, homeWatch)
		assert.False(t, homeWatch.Recursive)
		assert.Equal(t, []string{"state.db", "state.db-wal"}, homeWatch.IncludeGlobs)
		require.NotNil(t, sessionsWatch)
		assert.True(t, sessionsWatch.Recursive)
		assert.Equal(t, []string{"*.jsonl", "session_*.json"}, sessionsWatch.IncludeGlobs)
	})
}

func TestHermesStateMembershipHonorsCallerCancellation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createHermesStateDB(t, root)
	membership, err := openHermesStateMembership(t.Context(), filepath.Join(root, "state.db"))
	require.NoError(t, err)
	t.Cleanup(membership.Close)

	found, err := membership.Has(t.Context(), "child")
	require.NoError(t, err)
	require.True(t, found)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = membership.Has(ctx, "child")
	require.ErrorIs(t, err, context.Canceled)
}

func TestHermesStateMembershipReturnsQueryFailures(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "DROP TABLE messages")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	membership, err := openHermesStateMembership(t.Context(), stateDB)
	require.NoError(t, err)
	t.Cleanup(membership.Close)

	found, err := membership.Has(t.Context(), "child")

	require.Error(t, err, "a failed messages query must not read as a missing member")
	assert.False(t, found)
}

func TestHermesProviderFindSourceDoesNotReturnStateDBForMissingRawID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
	createHermesStateDB(t, root)

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "missing-valid-id",
	})

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, source)
}

func TestHermesProviderFindSourceFallsBackToTranscriptWhenStateDBUnreadable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

	// A present-but-unreadable state.db: hermesStateDBHasSession opens it
	// lazily, then errors on the first query because the bytes are not a
	// SQLite database. parseArchive logs and falls back to transcripts in this
	// case, so FindSource must do the same rather than aborting the lookup.
	stateDB := filepath.Join(root, "state.db")
	testkit.WriteSourceFile(t, stateDB, "not a sqlite database")

	transcriptPath := filepath.Join(sessionsDir, "freshchild.jsonl")
	testkit.WriteSourceFile(t, transcriptPath, hermesProviderJSONLFixture("transcript question"))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "freshchild",
	})

	require.NoError(t, err, "unreadable state.db must not abort transcript lookup")
	require.True(t, ok, "valid transcript next to a bad state.db must be found")
	assert.Equal(t, transcriptPath, source.DisplayPath)
}

func TestHermesProviderFindSourceResolvesStoredTranscriptInItsOwnRoot(t *testing.T) {
	t.Parallel()
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(firstRoot, "shared-id.jsonl"),
		hermesProviderJSONLFixture("unrelated session in the first root"))
	storedPath := filepath.Join(secondRoot, "shared-id.jsonl")
	testkit.WriteSourceFile(t, storedPath, hermesProviderJSONLFixture("archived session"))

	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{firstRoot, secondRoot},
		Machine: "devbox",
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:   "shared-id",
		StoredFilePath: storedPath,
	})

	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, storedPath, source.DisplayPath)
}

// A stored state.db path names the root that owns the session. When that
// root no longer has the row, or the path is a legacy bare state.db, the
// session-ID lookup must try the owning root before an unrelated root that
// happens to hold the same ID.
func TestHermesProviderFindSourcePrefersArchiveHintOwningRoot(t *testing.T) {
	newRoots := func(t *testing.T) (firstRoot, secondRoot string) {
		t.Helper()
		firstRoot = t.TempDir()
		secondRoot = t.TempDir()
		for _, root := range []string{firstRoot, secondRoot} {
			createHermesStateDB(t, root)
		}
		testkit.WriteSourceFile(t, filepath.Join(firstRoot, "sessions", "shared-id.jsonl"),
			hermesProviderJSONLFixture("unrelated session in the first root"))
		return firstRoot, secondRoot
	}
	findSource := func(t *testing.T, roots []string, storedPath string) parser.SourceRef {
		t.Helper()
		provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{
			Roots:   roots,
			Machine: "devbox",
		})
		require.True(t, ok)
		source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
			RawSessionID:   "shared-id",
			StoredFilePath: storedPath,
		})
		require.NoError(t, err)
		require.True(t, ok)
		return source
	}

	t.Run("member whose row is gone uses its own root's transcript", func(t *testing.T) {
		firstRoot, secondRoot := newRoots(t)
		ownTranscript := filepath.Join(secondRoot, "sessions", "shared-id.jsonl")
		testkit.WriteSourceFile(t, ownTranscript, hermesProviderJSONLFixture("archived session"))

		source := findSource(t, []string{firstRoot, secondRoot},
			filepath.Join(secondRoot, "state.db")+"#shared-id")

		assert.Equal(t, ownTranscript, source.DisplayPath)
	})

	t.Run("member whose state.db is deleted uses its own root's transcript", func(t *testing.T) {
		firstRoot, secondRoot := newRoots(t)
		stateDB := filepath.Join(secondRoot, "state.db")
		require.NoError(t, os.Remove(stateDB))
		ownTranscript := filepath.Join(secondRoot, "sessions", "shared-id.jsonl")
		testkit.WriteSourceFile(t, ownTranscript, hermesProviderJSONLFixture("archived session"))

		source := findSource(t, []string{firstRoot, secondRoot}, stateDB+"#shared-id")

		assert.Equal(t, ownTranscript, source.DisplayPath)
	})

	t.Run("legacy bare state.db hint uses its own root's member", func(t *testing.T) {
		firstRoot, secondRoot := newRoots(t)
		stateDB := filepath.Join(secondRoot, "state.db")
		conn, err := sql.Open("sqlite3", stateDB)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `
			INSERT INTO sessions (id, source, started_at)
			VALUES ('shared-id', 'cli', 1778767200.0)`)
		require.NoError(t, err)
		require.NoError(t, conn.Close())

		source := findSource(t, []string{firstRoot, secondRoot}, stateDB)

		assert.Equal(t, stateDB+"#shared-id", source.DisplayPath)
	})
}

func hermesProviderJSONLFixture(firstMessage string) string {
	return `{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00.000000"}` + "\n" +
		`{"role":"user","content":"` + firstMessage + `","timestamp":"2026-05-14T10:01:00.000000"}` + "\n" +
		`{"role":"assistant","content":"Done.","timestamp":"2026-05-14T10:02:00.000000"}` + "\n"
}

func hermesProviderJSONFixture(firstMessage string) string {
	return `{
		"platform":"cli",
		"session_start":"2026-05-14T10:00:00Z",
		"last_updated":"2026-05-14T10:02:00Z",
		"messages":[
			{"role":"user","content":"` + firstMessage + `","timestamp":"2026-05-14T10:01:00Z"},
			{"role":"assistant","content":"Done.","timestamp":"2026-05-14T10:02:00Z"}
		]
	}`
}

func TestHermesCronStateGroups(t *testing.T) {
	root := t.TempDir()
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions(id, source, parent_session_id, started_at, title) VALUES
        ('cron_job-a_20261007_120000', 'cron', NULL, 1, 'Daily digest · Oct 07'),
        ('cron_job-a_20261008_120000', 'cron', NULL, 2, 'Research digest · Oct 08'),
        ('middle', 'cron', 'cron_job-a_20261008_120000', 3, 'Research digest · Oct 08'),
        ('tip', 'cron', 'middle', 4, 'Research digest · Oct 08'),
        ('ordinary', 'cli', 'cron_job-a_20261007_120000', 5, 'CLI session'),
        ('missing', 'cron', 'pruned', 6, 'Unknown · Oct 08'),
        ('cycle', 'cron', 'cycle', 7, 'Unknown · Oct 08');
        INSERT INTO messages(session_id, role, content, timestamp) SELECT id, 'user', 'run message', started_at FROM sessions;`)
	require.NoError(t, err)
	parent := "cron_job-a_20261007_120000"
	for i := range 180 {
		id := fmt.Sprintf("hop-%d", i)
		_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions(id, source, parent_session_id, started_at, title) VALUES (?, 'cron', ?, 8, 'Daily digest · Oct 07');`, id, parent)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `INSERT INTO messages(session_id, role, content, timestamp) VALUES (?, 'user', 'run message', 8);`, id)
		require.NoError(t, err)
		parent = id
	}
	provider := newHermesTestProvider(t, root)
	source, found, err := provider.SourceForReconciliation(t.Context(), filepath.Join(root, "state.db"), "")
	require.NoError(t, err)
	require.True(t, found)
	bulk, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, bulk.Results, 188)
	for _, tc := range []struct{ id, key string }{
		{"cron_job-a_20261007_120000", "job-a"},
		{"cron_job-a_20261008_120000", "job-a"},
		{"tip", "job-a"},
		{"hop-179", "job-a"},
		{"ordinary", ""},
		{"missing", ""},
		{"cycle", ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: tc.id})
			require.NoError(t, err)
			require.True(t, found)
			member, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, member.Results, 1)
			sessions := []parser.ParsedSession{member.Results[0].Result.Session}
			for _, result := range bulk.Results {
				if result.Result.Session.SourceSessionID == tc.id {
					sessions = append(sessions, result.Result.Session)
				}
			}
			require.Len(t, sessions, 2)
			for _, session := range sessions {
				job, _, _ := strings.Cut(session.GroupKey, ":")
				assert.Equal(t, tc.key, job)
			}
			assert.Equal(t, sessions[0].GroupKey, sessions[1].GroupKey)
		})
	}
	for _, tc := range []struct {
		id, source, group string
		keepStored        bool
	}{
		{"cron_job-1_20261007_120000", "cron", "job-1", false},
		{"child", "cron", "", true},
		{"cron_job-1_20261007_120000", "cli", "", false},
	} {
		for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
			for _, source := range []string{"cron", "cli", ""} {
				if agent == parser.AgentHermes && source == "" {
					continue
				}
				t.Run(string(agent)+"/"+tc.id+"/transcript="+tc.source+"/state="+source, func(t *testing.T) {
					name := "session_" + tc.id + ".json"
					body := fmt.Sprintf(`{"platform":%q,"messages":[{"role":"user","content":"hello"}]}`, tc.source)
					root := t.TempDir()
					createHermesStateDB(t, root)
					conn, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `DELETE FROM messages; DELETE FROM sessions`)
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions (id, source, started_at) VALUES (?, ?, 1791374400)`, tc.id, source)
					require.NoError(t, err)
					require.NoError(t, conn.Close())
					sessionsDir := filepath.Join(root, "sessions")
					require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, name), []byte(body), 0o644))
					provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
					require.True(t, ok)
					sources, err := provider.Discover(t.Context())
					require.NoError(t, err)
					require.Len(t, sources, 1)
					outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
					require.NoError(t, err)
					require.Len(t, outcome.Results, 1)
					parsed := outcome.Results[0].Result
					assert.Equal(t, string(agent)+":"+tc.id, parsed.Session.ID)
					require.Len(t, parsed.Messages, 1)
					assert.Equal(t, "hello", parsed.Messages[0].Content)
					wantGroup, wantKeep := tc.group, tc.keepStored
					switch source {
					case "cli":
						wantGroup, wantKeep = "", false
						assert.Equal(t, string(agent)+"-cli", parsed.Session.Project)
					case "cron":
						wantGroup, wantKeep = "job-1", false
						assert.Equal(t, string(agent)+"-cron", parsed.Session.Project)
						if tc.id == "child" {
							wantGroup, wantKeep = "", true
						}
					default:
						assert.Equal(t, string(agent)+"-"+tc.source, parsed.Session.Project)
					}
					job, _, _ := strings.Cut(parsed.Session.GroupKey, ":")
					assert.Equal(t, wantGroup, job)
					assert.Equal(t, wantKeep, parsed.Session.KeepStoredGroupKey)
				})
			}
		}
	}
	t.Run("home scopes", func(t *testing.T) {
		var homeKeys []string
		for _, profile := range []string{"", "", "profile-a", "profile-a", "profile-b", `remote:C:\profiles\a`, `remote:C:\profiles\b`} {
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
			createHermesStateDB(t, root)
			conn, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET id = 'cron_job-1_20261006_120000', source = 'cron', parent_session_id = NULL; UPDATE messages SET session_id = 'cron_job-1_20261006_120000'`)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			for _, transcript := range []struct{ name, body string }{
				{"session_cron_job-1_20261007_120000.json", `{"platform":"cron","messages":[{"role":"user","content":"hello"}]}`},
				{"cron_job-1_20261008_120000.jsonl", "{\"role\":\"session_meta\",\"platform\":\"cron\"}\n{\"role\":\"user\",\"content\":\"hello\"}\n"},
			} {
				path := filepath.Join(sessionsDir, transcript.name)
				require.NoError(t, os.WriteFile(path, []byte(transcript.body), 0o644))
			}
			provider := newHermesTestProvider(t, root)
			if profile != "" {
				provider.Config.PathRewriter = func(path string) string {
					relative, err := filepath.Rel(root, path)
					require.NoError(t, err)
					if strings.HasPrefix(profile, "remote:") {
						return profile + `\` + strings.ReplaceAll(filepath.ToSlash(relative), "/", `\`)
					}
					return "capture://" + profile + "/" + filepath.ToSlash(relative)
				}
			}
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 3)
			var key string
			for _, source := range sources {
				outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
				require.NoError(t, err)
				require.Len(t, outcome.Results, 1)
				for _, result := range outcome.Results {
					group := result.Result.Session.GroupKey
					if key == "" {
						key = group
					}
					assert.Equal(t, key, group)
				}
			}
			homeKeys = append(homeKeys, key)
		}
		assert.NotEqual(t, homeKeys[0], homeKeys[1])
		assert.Equal(t, homeKeys[2], homeKeys[3])
		assert.NotEqual(t, homeKeys[2], homeKeys[4])
		assert.NotEqual(t, homeKeys[5], homeKeys[6])
	})
}

func TestHermesChangedPathIgnoresReaderWALEvents(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			createHermesStateDB(t, root)
			stateDB := filepath.Join(root, "state.db")
			walPath := stateDB + "-wal"
			provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			for _, event := range []string{"create", "write", "remove"} {
				t.Run(event, func(t *testing.T) {
					require.NoError(t, os.WriteFile(walPath, nil, 0o600))
					if event == "remove" {
						require.NoError(t, os.Remove(walPath))
					}
					scans := 0
					ctx := parser.WithSharedContainerScanObserver(t.Context(), func() { scans++ })
					sources, err := provider.SourcesForChangedPath(ctx, parser.ChangedPathRequest{
						Path: walPath, EventKind: event, WatchRoot: root,
					})
					require.NoError(t, err)
					assert.Empty(t, sources, "a reader's empty WAL must not schedule another container scan")
					assert.Zero(t, scans)
				})
			}
			conn, err := sql.Open("sqlite3", stateDB)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			_, err = conn.ExecContext(t.Context(), "PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE sessions SET title='Committed title' WHERE id='child'")
			require.NoError(t, err)
			sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				Path: walPath, EventKind: "write", WatchRoot: root,
			})
			require.NoError(t, err)
			require.Len(t, sources, 1, "committed WAL frames must still refresh their members")
			assert.Equal(t, parser.VirtualSourcePath(stateDB, "child"), sources[0].DisplayPath)
		})
	}
}

func TestHermesStandaloneEventsPreferJSONL(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			createHermesStateDB(t, root)
			dir := filepath.Join(root, "sessions")
			jsonlPath := filepath.Join(dir, "standalone.jsonl")
			jsonPath := filepath.Join(dir, "session_standalone.json")
			testkit.WriteSourceFile(t, jsonlPath, hermesProviderJSONLFixture("current prompt"))
			testkit.WriteSourceFile(t, jsonPath, hermesProviderJSONFixture("stale prompt"))
			provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			for _, test := range []struct {
				path, event, want string
			}{
				{path: jsonPath, event: "write", want: jsonlPath},
				{path: jsonlPath, event: "remove", want: jsonPath},
			} {
				if test.event == "remove" {
					require.NoError(t, os.Remove(jsonlPath))
				}
				sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
					Path: test.path, EventKind: test.event, WatchRoot: dir,
				})
				require.NoError(t, err)
				require.Len(t, sources, 1)
				assert.Equal(t, test.want, sources[0].DisplayPath)
			}
		})
	}
}

func TestHermesLedgerFingerprintChangesOnlyItsMember(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	defer conn.Close()
	hermesfixture.CreateLedger(t, conn)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions (id, source, model, started_at) VALUES ('sibling', 'cli', 'main', 1778767200)`)
	require.NoError(t, err)
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}, Machine: "test"})
	require.True(t, ok)
	fingerprints := func() map[string]string {
		t.Helper()
		ctx, cleanup, err := parser.WithReconciliationCache(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, cleanup()) }()
		require.NoError(t, seedHermesMemberCoresLocked(ctx, stateDB))
		out := map[string]string{}
		for _, id := range []string{"child", "sibling"} {
			source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{FullSessionID: "hermes:" + id})
			require.NoError(t, err)
			require.True(t, found)
			direct, err := provider.Fingerprint(t.Context(), source)
			require.NoError(t, err)
			seeded, err := provider.Fingerprint(ctx, source)
			require.NoError(t, err)
			assert.Equal(t, direct.Hash, seeded.Hash)
			out[id] = direct.Hash
		}
		return out
	}
	before := fingerprints()
	for _, query := range []string{
		`INSERT INTO session_model_usage (session_id, model, task, input_tokens) VALUES ('child', 'review', 'background_review', 20)`,
		`UPDATE session_model_usage SET input_tokens = 30`,
		`DELETE FROM session_model_usage`,
	} {
		_, err := conn.ExecContext(t.Context(), query)
		require.NoError(t, err)
		after := fingerprints()
		assert.NotEqual(t, before["child"], after["child"])
		assert.Equal(t, before["sibling"], after["sibling"])
		before = after
	}
}
