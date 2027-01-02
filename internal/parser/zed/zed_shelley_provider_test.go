package zed

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestZedProviderSourceMethods(t *testing.T) {
	fixture := zedProviderReadFixture(t)
	root := fixture.Root
	dbPath := fixture.DBPath
	threadID := fixture.FirstThreadID
	virtualPath := ZedSQLiteVirtualPath(dbPath, threadID)

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, filepath.Join(root, "threads"), plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"threads.db", "threads.db-*"}, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentZed, discovered[0].Provider)
	assert.Equal(t, dbPath, discovered[0].DisplayPath)
	assert.Equal(t, dbPath, discovered[0].FingerprintKey)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~zed:" + threadID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)
	assert.Equal(t, virtualPath, found.FingerprintKey)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.NotZero(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	testkit.WriteSourceFile(t, dbPath+"-wal", testkit.WALWithFrames)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: filepath.Dir(dbPath)},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, dbPath, changed[0].DisplayPath)
}

func TestZedProviderParsePhysicalAndVirtualSources(t *testing.T) {
	fixture := zedProviderReadFixture(t)
	root := fixture.Root
	threadOne := fixture.FirstThreadID
	threadTwo := fixture.SecondThreadID

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	allOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: sources[0],
	})
	require.NoError(t, err)
	require.True(t, allOutcome.ResultSetComplete)
	require.True(t, allOutcome.ForceReplace)
	require.Len(t, allOutcome.Results, 2)
	assert.Equal(t, "zed:"+threadOne, allOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "zed:"+threadTwo, allOutcome.Results[1].Result.Session.ID)

	virtualSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: threadTwo,
	})
	require.NoError(t, err)
	require.True(t, ok)
	oneOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: virtualSource,
	})
	require.NoError(t, err)
	require.True(t, oneOutcome.ResultSetComplete)
	require.True(t, oneOutcome.ForceReplace)
	require.Len(t, oneOutcome.Results, 1)
	assert.Equal(t, "zed:"+threadTwo, oneOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "devbox", oneOutcome.Results[0].Result.Session.Machine)
	assert.Len(t, oneOutcome.Results[0].Result.Messages, 1)
}

func TestZedProviderLegacySchemaPhysicalAndVirtual(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	artifact, err := os.ReadFile("../testdata/zed-legacy-threads.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), string(artifact))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO threads (id, summary, updated_at, data_type, data) VALUES (?, ?, ?, ?, ?)`,
		"legacy", "Legacy", "2026-06-08T09:14:10Z", "json", []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	physical, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, physical.Results, 1)
	assert.Equal(t, "zed:legacy", physical.Results[0].Result.Session.ID)

	virtual, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "legacy"})
	require.NoError(t, err)
	require.True(t, ok)
	fingerprint, err := provider.Fingerprint(t.Context(), virtual)
	require.NoError(t, err)
	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: virtual, Fingerprint: fingerprint})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	assert.Equal(t, "zed:legacy", parsed.Results[0].Result.Session.ID)
}

func TestZedProviderMalformedSchemaReturnsError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		summary TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		data_type TEXT NOT NULL
	)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	_, err = zedFingerprintSource(t.Context(), sourceset.MultiSessionSource{
		Root: root, Path: ZedSQLiteVirtualPath(dbPath, "malformed"),
		Container: dbPath, MemberID: "malformed",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing required Zed threads column data")
	_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing required Zed threads column data")
}

func TestZedProviderPropagatesParseAndFingerprintContext(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	threadID := "10431c84-c47b-4e6c-b2df-f9f3b9ad025b"
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id: threadID, summary: "Context", updatedAt: "2026-06-08T09:14:10Z",
		dataType: "json", data: []byte(`{"messages":[]}`),
	}})
	src := sourceset.MultiSessionSource{
		Root: root, Path: ZedSQLiteVirtualPath(dbPath, threadID),
		Container: dbPath, MemberID: threadID,
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := zedParseContainerEach(ctx, sourceset.MultiSessionSource{
		Root: root, Path: dbPath, Container: dbPath,
	}, parser.ParseRequest{}, func(parser.ParseResult) error { return nil })
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)

	_, err = zedParseMember(ctx, src, parser.ParseRequest{})
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)

	_, err = zedFingerprintSource(ctx, src)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled, "fingerprint error = %v", err)
}

func TestZedProviderFingerprintIncludesWALSiblings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:        "10431c84-c47b-4e6c-b2df-f9f3b9ad025b",
		summary:   "Provider thread",
		updatedAt: "2026-06-08T09:14:10Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Hello Zed"}]}}]}`),
	}})

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	before, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	walPath := dbPath + "-wal"
	testkit.WriteSourceFile(t, walPath, testkit.WALWithFrames)
	walTime := time.Unix(0, before.MTimeNS+int64(time.Second))
	require.NoError(t, os.Chtimes(walPath, walTime, walTime))
	after, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	assert.Equal(t, before.Size, after.Size)
	assert.Greater(t, after.MTimeNS, before.MTimeNS)
}

func TestZedProviderClassifiesDeletedPhysicalDB(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:        "10431c84-c47b-4e6c-b2df-f9f3b9ad025b",
		summary:   "Provider thread",
		updatedAt: "2026-06-08T09:14:10Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Hello Zed"}]}}]}`),
	}})
	require.NoError(t, os.Remove(dbPath))

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath, EventKind: "remove", WatchRoot: filepath.Dir(dbPath)},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, dbPath, changed[0].DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: changed[0]})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	// The backing DB file is gone, so the outcome must not force-replace: the
	// persistent archive preserves sessions whose source file no longer exists.
	assert.False(t, outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestZedProviderStoredVirtualPathFreshness(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	threadID := "10431c84-c47b-4e6c-b2df-f9f3b9ad025b"
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:        threadID,
		summary:   "Provider thread",
		updatedAt: "2026-06-08T09:14:10Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Hello Zed"}]}}]}`),
	}})
	virtualPath := ZedSQLiteVirtualPath(dbPath, threadID)

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM threads WHERE id = ?`, threadID)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, ok, "fresh lookup must reject a deleted virtual row")

	staleSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok, "non-fresh lookup keeps tombstone source identity")
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: staleSource,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

// TestZedProviderChangedPathTombstonesDeletedThread verifies the changed-path
// classifier emits a tombstone for a stored Zed thread deleted from a
// still-present database, so the engine force-replaces it out of the archive.
// The surviving thread is left to the whole-DB fan-out; a vanished database
// emits no tombstone (stored sessions preserved per the persistent-archive
// rule).
func TestZedProviderChangedPathTombstonesDeletedThread(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	threadsDir := filepath.Join(root, "threads")
	survivingID := "10431c84-c47b-4e6c-b2df-f9f3b9ad025b"
	deletedID := "20431c84-c47b-4e6c-b2df-f9f3b9ad025b"
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{
		{
			id: survivingID, summary: "Surviving thread",
			updatedAt: "2026-06-08T09:14:10Z", dataType: "json",
			data: []byte(`{"messages":[{"User":{"content":[{"Text":"Hello"}]}}]}`),
		},
		{
			id: deletedID, summary: "Doomed thread",
			updatedAt: "2026-06-08T09:15:10Z", dataType: "json",
			data: []byte(`{"messages":[{"User":{"content":[{"Text":"Bye"}]}}]}`),
		},
	})

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	survivingPath := ZedSQLiteVirtualPath(dbPath, survivingID)
	deletedPath := ZedSQLiteVirtualPath(dbPath, deletedID)

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM threads WHERE id = ?`, deletedID)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:              dbPath,
			EventKind:         "write",
			WatchRoot:         threadsDir,
			StoredSourcePaths: []string{survivingPath, deletedPath},
		},
	)
	require.NoError(t, err)
	gotPaths := make([]string, len(changed))
	for i, src := range changed {
		gotPaths[i] = src.DisplayPath
	}
	assert.ElementsMatch(t, []string{dbPath, deletedPath}, gotPaths,
		"whole-DB source plus a tombstone for the deleted thread only")

	var tombstone parser.SourceRef
	for _, src := range changed {
		if src.DisplayPath == deletedPath {
			tombstone = src
		}
	}
	require.NotEmpty(t, tombstone.DisplayPath, "deleted-thread tombstone source")

	// The fingerprint of a deleted-but-present-DB thread must be keyed-empty:
	// it must not error (or the engine aborts before Parse) and must not carry
	// the physical DB size/mtime/hash. A DB-level fingerprint here lets the
	// engine's pre-parse freshness check skip Parse whenever stored metadata
	// happens to match, stranding the deleted thread. This mirrors Shelley and
	// Kiro tombstone fingerprinting.
	fingerprint, err := provider.Fingerprint(t.Context(), tombstone)
	require.NoError(t, err, "missing-thread fingerprint must not error")
	assert.Equal(t, tombstone.FingerprintKey, fingerprint.Key)
	assert.Zero(t, fingerprint.Size,
		"deleted-thread fingerprint must not carry the DB size")
	assert.Zero(t, fingerprint.MTimeNS,
		"deleted-thread fingerprint must not carry the DB mtime")
	assert.Empty(t, fingerprint.Hash,
		"deleted-thread fingerprint must not carry the DB hash")

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      tombstone,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace,
		"a thread deleted from a present DB is force-replaced out of the archive")
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)

	require.NoError(t, os.Remove(dbPath))
	gone, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:              dbPath,
			EventKind:         "remove",
			WatchRoot:         threadsDir,
			StoredSourcePaths: []string{survivingPath, deletedPath},
		},
	)
	require.NoError(t, err)
	for _, src := range gone {
		assert.NotEqual(t, deletedPath, src.DisplayPath,
			"a vanished database must not tombstone stored sessions")
		assert.NotEqual(t, survivingPath, src.DisplayPath)
	}
}

func TestZedProviderRejectsInvalidStoredVirtualPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	threadID := "10431c84-c47b-4e6c-b2df-f9f3b9ad025b"
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:        threadID,
		summary:   "Provider thread",
		updatedAt: "2026-06-08T09:14:10Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Hello Zed"}]}}]}`),
	}})

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, path := range []string{
		dbPath + "#",
		filepath.Join(root, "threads", "threads-copy.db") + "#" + threadID,
		filepath.Join(root, "debug", "threads.db") + "#" + threadID,
	} {
		_, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
			StoredFilePath:     path,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.False(t, ok, "stored path %q", path)
	}
}

func TestZedProviderIgnoresUnrelatedSidecarBasename(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "other", "threads.db-wal"),
			EventKind: "remove",
			WatchRoot: filepath.Join(root, "other"),
		},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestZedProviderIgnoresBareShmSiblingEvents(t *testing.T) {
	t.Parallel()
	// The provider's own read connection rewrites the -shm index, so a bare
	// -shm event must not resolve to the container or every scan would
	// schedule the next one.
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:        "10431c84-c47b-4e6c-b2df-f9f3b9ad025b",
		summary:   "Provider thread",
		updatedAt: "2026-06-08T09:14:10Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Hello Zed"}]}}]}`),
	}})

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-shm", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)

	testkit.WriteSourceFile(t, dbPath+"-wal", testkit.WALWithFrames)
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.NotEmpty(t, changed, "-wal writes still resolve to the container")
}

func TestZedProviderFingerprintIgnoresShmSibling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, zedThreadsDBRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:        "10431c84-c47b-4e6c-b2df-f9f3b9ad025b",
		summary:   "Provider thread",
		updatedAt: "2026-06-08T09:14:10Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Hello Zed"}]}}]}`),
	}})

	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	before, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	shmPath := dbPath + "-shm"
	testkit.WriteSourceFile(t, shmPath, "shm")
	shmTime := time.Unix(0, before.MTimeNS+int64(time.Hour))
	require.NoError(t, os.Chtimes(shmPath, shmTime, shmTime))
	after, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	assert.Equal(t, before.MTimeNS, after.MTimeNS)
}
