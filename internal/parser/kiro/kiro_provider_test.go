package kiro

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestKiroProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/shadowed", "shadowed-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012040000,
	)
	legacyPath := filepath.Join(root, "legacy-session.jsonl")
	testkit.WriteSourceFile(t, legacyPath, kiroProviderJSONLFixture("Legacy question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "legacy-session.json"),
		kiroProviderMetaFixture("legacy-session", "/home/user/code/legacy"))
	shadowedPath := filepath.Join(root, "shadowed-session.jsonl")
	testkit.WriteSourceFile(t, shadowedPath, kiroProviderJSONLFixture("Shadowed question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "notes", "nested.jsonl"), "{}\n")

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, "*.jsonl")
	assert.Contains(t, plan.Roots[0].IncludeGlobs, kiroSQLiteDBName)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, kiroSQLiteDBName+"-*")

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, dbPath, discovered[0].DisplayPath)
	assert.Equal(t, legacyPath, discovered[1].DisplayPath)

	foundSQLite, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~kiro:sqlite-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, KiroSQLiteVirtualPath(dbPath, "sqlite-session"), foundSQLite.DisplayPath)
	assert.Equal(t, foundSQLite.DisplayPath, foundSQLite.FingerprintKey)

	foundLegacy, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "legacy-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, legacyPath, foundLegacy.DisplayPath)

	testkit.WriteSourceFile(t, dbPath+"-wal", testkit.WALWithFrames)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, dbPath, changed[0].DisplayPath)
}

func TestKiroProviderParsePhysicalVirtualAndLegacySources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	legacyPath := filepath.Join(root, "legacy-session.jsonl")
	testkit.WriteSourceFile(t, legacyPath, kiroProviderJSONLFixture("Legacy question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "legacy-session.json"), `{"title":"Legacy title"}`)

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	allOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.True(t, allOutcome.ResultSetComplete)
	require.True(t, allOutcome.ForceReplace)
	require.Len(t, allOutcome.Results, 1)
	assert.Equal(t, "kiro:sqlite-session", allOutcome.Results[0].Result.Session.ID)

	virtualSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "sqlite-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	oneOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: virtualSource})
	require.NoError(t, err)
	require.True(t, oneOutcome.ResultSetComplete)
	require.True(t, oneOutcome.ForceReplace)
	require.Len(t, oneOutcome.Results, 1)
	assert.Equal(t, "devbox", oneOutcome.Results[0].Result.Session.Machine)

	legacySource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: legacyPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	legacyOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      legacySource,
		Fingerprint: parser.SourceFingerprint{Hash: "legacy-hash"},
	})
	require.NoError(t, err)
	require.True(t, legacyOutcome.ResultSetComplete)
	require.False(t, legacyOutcome.ForceReplace)
	require.Len(t, legacyOutcome.Results, 1)
	assert.Equal(t, "kiro:legacy-session", legacyOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "legacy-hash", legacyOutcome.Results[0].Result.Session.File.Hash)
	assert.Equal(t, "Legacy title", legacyOutcome.Results[0].Result.Session.SessionName)
	assert.Equal(t, "Legacy question", legacyOutcome.Results[0].Result.Session.FirstMessage)

	// Close the setup handle before deleting; Windows will not unlink a file
	// this process still holds open.
	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))
	missingOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	assert.True(t, missingOutcome.ResultSetComplete)
	// The backing DB file was deleted; preserve the stored sessions by not
	// force-replacing, which would delete them from the archive.
	assert.False(t, missingOutcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, missingOutcome.SkipReason)
}

func TestKiroProviderSQLiteProjectDiscoveryPolicy(t *testing.T) {
	root := t.TempDir()
	_, db := newKiroProviderSQLiteDBAt(t, root)
	repo := filepath.Join(t.TempDir(), "local-repository")
	cwd := filepath.Join(repo, "recorded-project")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(cwd, 0o755))
	seedKiroSQLiteSession(t, db, cwd, "sqlite-session",
		readKiroFixture(t, "standard_payload.json"), 1779012000000, 1779012030000)

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	member, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "sqlite-session",
	})
	require.NoError(t, err)
	require.True(t, ok)

	origStat, origLstat := parser.OsStat, parser.OsLstat
	t.Cleanup(func() { parser.OsStat, parser.OsLstat = origStat, origLstat })
	var probes int
	parser.OsStat = func(path string) (os.FileInfo, error) {
		probes++
		return origStat(path)
	}
	parser.OsLstat = func(path string) (os.FileInfo, error) {
		probes++
		return origLstat(path)
	}
	for _, route := range []struct {
		name   string
		source parser.SourceRef
	}{
		{"bulk", sources[0]},
		{"session", member},
	} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disabled=%t", route.name, disabled), func(t *testing.T) {
				ctx := parser.WithProjectRootMemo(t.Context())
				if disabled {
					ctx = parser.WithoutFilesystemProjectDiscovery(ctx)
				}
				probes = 0
				outcome, err := provider.Parse(ctx, parser.ParseRequest{Source: route.source, Machine: "remote"})
				require.NoError(t, err)
				require.Len(t, outcome.Results, 1)
				if disabled {
					assert.Equal(t, "recorded_project", outcome.Results[0].Result.Session.Project)
					assert.Zero(t, probes)
				} else {
					assert.Equal(t, "local_repository", outcome.Results[0].Result.Session.Project)
					assert.Positive(t, probes)
				}
			})
		}
	}
}

func TestKiroProviderSkipsShadowedLegacySource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/shadowed", "shadowed-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	shadowedPath := filepath.Join(root, "shadowed-session.jsonl")
	testkit.WriteSourceFile(t, shadowedPath, kiroProviderJSONLFixture("Shadowed question"))

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:   "shadowed-session",
		StoredFilePath: shadowedPath,
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.Len(t, outcome.Results, 1)
	assert.Equal(t, "kiro:shadowed-session", outcome.Results[0].Result.Session.ID)

	source, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID:  "host~kiro:shadowed-session",
		StoredFilePath: shadowedPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, KiroSQLiteVirtualPath(dbPath, "shadowed-session"), source.DisplayPath)
}

func TestKiroProviderShadowsLegacyAcrossAllRoots(t *testing.T) {
	t.Parallel()
	sqliteRoot := t.TempDir()
	legacyRoot := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, sqliteRoot)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/current", "shared-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	legacyPath := filepath.Join(legacyRoot, "legacy-storage.jsonl")
	testkit.WriteSourceFile(t, legacyPath, kiroProviderJSONLFixture("Legacy question"))
	testkit.WriteSourceFile(t, filepath.Join(legacyRoot, "legacy-storage.json"),
		kiroProviderMetaFixture("shared-session", "/home/user/code/legacy"))

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{
		Roots: []string{sqliteRoot, legacyRoot},
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, dbPath, discovered[0].DisplayPath)

	legacySource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:   "shared-session",
		StoredFilePath: legacyPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: legacySource,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.Len(t, outcome.Results, 1)
	assert.Equal(t, "kiro:shared-session", outcome.Results[0].Result.Session.ID)
}

func TestKiroProviderZeroWinnerSQLitePreservesArchive(t *testing.T) {
	t.Parallel()
	currentRoot := t.TempDir()
	sqliteRoot := t.TempDir()
	rawID := "sess_0123456789abcdef"
	winnerDBPath, winnerDB := newKiroProviderSQLiteDBAt(t, currentRoot)
	seedKiroSQLiteSession(
		t, winnerDB, "/home/user/code/current", rawID,
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	dbPath, db := newKiroProviderSQLiteDBAt(t, sqliteRoot)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/current", rawID,
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{
		Roots: []string{currentRoot, sqliteRoot},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	var database parser.SourceRef
	var foundWinner bool
	for _, source := range discovered {
		if source.DisplayPath == dbPath {
			database = source
		}
		if source.DisplayPath == winnerDBPath {
			foundWinner = true
		}
	}
	require.True(t, foundWinner)
	require.Equal(t, dbPath, database.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: database})
	require.NoError(t, err)
	assert.Empty(t, outcome.Results)
	assert.False(t, outcome.ForceReplace)
	assert.Equal(t, []string{"kiro:" + rawID}, provider.(interface {
		PreservedSessionIDs(parser.SourceRef) []string
	}).PreservedSessionIDs(database))
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
}

func TestKiroProviderFingerprintsSQLiteAndLegacySources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	payload := readKiroFixture(t, "standard_payload.json")
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		payload,
		1779012000000, 1779012030000,
	)
	legacyPath := filepath.Join(root, "legacy-session.jsonl")
	testkit.WriteSourceFile(t, legacyPath, kiroProviderJSONLFixture("Legacy question"))

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	virtualSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "sqlite-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	virtualFingerprint, err := provider.Fingerprint(t.Context(), virtualSource)
	require.NoError(t, err)
	assert.Equal(t, KiroSQLiteVirtualPath(dbPath, "sqlite-session"), virtualFingerprint.Key)
	assert.Equal(t, int64(len(payload)), virtualFingerprint.Size)
	assert.Equal(t, int64(1779012030000)*1_000_000, virtualFingerprint.MTimeNS)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, sources)
	sqliteSource := sources[0]
	require.Equal(t, dbPath, sqliteSource.DisplayPath)
	beforePhysical, err := provider.Fingerprint(t.Context(), sqliteSource)
	require.NoError(t, err)
	walPath := dbPath + "-wal"
	testkit.WriteSourceFile(t, walPath, testkit.WALWithFrames)
	walTime := time.Unix(0, beforePhysical.MTimeNS+int64(time.Second))
	require.NoError(t, os.Chtimes(walPath, walTime, walTime))
	afterPhysical, err := provider.Fingerprint(t.Context(), sqliteSource)
	require.NoError(t, err)
	assert.Greater(t, afterPhysical.MTimeNS, beforePhysical.MTimeNS)

	legacySource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: legacyPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	legacyFingerprint, err := provider.Fingerprint(t.Context(), legacySource)
	require.NoError(t, err)
	assert.Equal(t, legacyPath, legacyFingerprint.Key)
	assert.NotEmpty(t, legacyFingerprint.Hash)
}

func TestKiroProviderMissingSQLiteSourcesCanReachParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	physicalSource := sources[0]
	virtualSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "sqlite-session",
	})
	require.NoError(t, err)
	require.True(t, ok)

	_, err = db.ExecContext(t.Context(), `DELETE FROM conversations_v2 WHERE conversation_id = ?`, "sqlite-session")
	require.NoError(t, err)
	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualSource.DisplayPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, ok, "fresh lookup must reject a deleted SQLite row")
	staleVirtualSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtualSource.DisplayPath,
	})
	require.NoError(t, err)
	require.True(t, ok, "non-fresh lookup keeps virtual tombstone identity")
	assert.Equal(t, virtualSource.DisplayPath, staleVirtualSource.DisplayPath)
	virtualFingerprint, err := provider.Fingerprint(t.Context(), virtualSource)
	require.NoError(t, err)
	assert.Equal(t, virtualSource.FingerprintKey, virtualFingerprint.Key)
	virtualOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      virtualSource,
		Fingerprint: virtualFingerprint,
	})
	require.NoError(t, err)
	assert.True(t, virtualOutcome.ResultSetComplete)
	assert.True(t, virtualOutcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, virtualOutcome.SkipReason)

	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))
	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     physicalSource.DisplayPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, ok, "fresh lookup must reject a deleted SQLite DB")
	physicalFingerprint, err := provider.Fingerprint(t.Context(), physicalSource)
	require.NoError(t, err)
	assert.Equal(t, physicalSource.FingerprintKey, physicalFingerprint.Key)
	physicalOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      physicalSource,
		Fingerprint: physicalFingerprint,
	})
	require.NoError(t, err)
	assert.True(t, physicalOutcome.ResultSetComplete)
	// The whole DB file was removed: preserve the stored sessions by not
	// force-replacing. (The virtual case above keeps ForceReplace because the
	// DB file is still present and only the row was deleted.)
	assert.False(t, physicalOutcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, physicalOutcome.SkipReason)
}

// TestKiroProviderChangedPathTombstonesDeletedRow verifies the changed-path
// classifier emits a per-session tombstone for a stored Kiro SQLite member
// whose row was deleted from a still-present database, so the engine can
// force-replace it out of the archive. The surviving member is left to the
// whole-DB fan-out, and a vanished database emits no tombstone (the stored
// sessions are preserved per the persistent-archive rule).
func TestKiroProviderChangedPathTombstonesDeletedRow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "surviving",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "deleted",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012040000,
	)

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	survivingPath := KiroSQLiteVirtualPath(dbPath, "surviving")
	deletedPath := KiroSQLiteVirtualPath(dbPath, "deleted")

	// Delete one row while the database file stays present.
	_, err := db.ExecContext(t.Context(), `DELETE FROM conversations_v2 WHERE conversation_id = ?`, "deleted")
	require.NoError(t, err)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:              dbPath,
			EventKind:         "write",
			WatchRoot:         root,
			StoredSourcePaths: []string{survivingPath, deletedPath},
		},
	)
	require.NoError(t, err)
	gotPaths := make([]string, len(changed))
	for i, src := range changed {
		gotPaths[i] = src.DisplayPath
	}
	assert.ElementsMatch(t, []string{dbPath, deletedPath}, gotPaths,
		"whole-DB source plus a tombstone for the deleted row only")

	var tombstone parser.SourceRef
	for _, src := range changed {
		if src.DisplayPath == deletedPath {
			tombstone = src
		}
	}
	require.NotEmpty(t, tombstone.DisplayPath, "deleted-row tombstone source")
	fingerprint, err := provider.Fingerprint(t.Context(), tombstone)
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      tombstone,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace,
		"a row deleted from a present DB is force-replaced out of the archive")
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)

	// When the whole database file is gone, no tombstone is emitted so the
	// stored sessions are preserved.
	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))
	gone, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:              dbPath,
			EventKind:         "remove",
			WatchRoot:         root,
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

func TestKiroProviderRejectsInvalidStoredSQLitePaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, path := range []string{
		dbPath + "#",
		filepath.Join(root, "data-copy.sqlite3") + "#sqlite-session",
		filepath.Join(root, "nested", kiroSQLiteDBName) + "#sqlite-session",
	} {
		_, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
			StoredFilePath:     path,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.False(t, ok, "stored path %q", path)
	}
}

// Synthetic reproduction: the reporter supplied no loadable transcript.
func TestKiroProviderCurrentLayoutParsesMessages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "workspace", "sess_0123456789abcdef", "messages.jsonl")
	testkit.WriteSourceFile(t, path, strings.Join([]string{
		`{"payload":{"type":"user","content":"hello"}}`,
		`{"payload":{"type":"assistant","content":"hi"}}`,
		`{"payload":{"type":"tool_call","toolName":"read","toolCallId":"call-1","args":{"path":"a.go"}}}`,
		`{"payload":{"type":"tool_result","toolCallId":"call-1","content":"ok"}}`,
		`{"payload":{"type":"informational","content":"skip"}}`,
	}, "\n")+"\n")
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "kiro:sess_0123456789abcdef", outcome.Results[0].Result.Session.ID)
	assert.Len(t, outcome.Results[0].Result.Messages, 4)
}

func TestKiroProviderMarksFailedToolResults(t *testing.T) {
	t.Parallel()
	for name, layout := range map[string]struct {
		path, prompt string
		results      []string
	}{
		"current": {filepath.Join("workspace", "sess_0123456789abcdef", "messages.jsonl"), `{"payload":{"type":"user","content":"Read it"}}`, []string{
			`{"payload":{"type":"tool_result","toolCallId":"failed","success":false,"content":"No such file"}}`,
			`{"payload":{"type":"tool_result","toolCallId":"ran","success":true,"content":"ok"}}`,
			`{"payload":{"type":"tool_result","toolCallId":"unknown","success":null,"content":"ok"}}`,
		}},
		"legacy": {"legacy.jsonl", `{"kind":"Prompt","data":{"content":[{"kind":"text","data":"Read it"}]}}`, []string{
			`{"kind":"ToolResults","data":{"content":[{"kind":"toolResult","data":{"toolUseId":"failed","content":[{"kind":"text","data":"No such file"}],"status":"error"}}]}}`,
			`{"kind":"ToolResults","data":{"content":[{"kind":"toolResult","data":{"toolUseId":"failed_command","content":[{"kind":"json","data":{"exit_status":"exit status: 1","stdout":"checked","stderr":"No such file"}}],"status":"success"}}]}}`,
			`{"kind":"ToolResults","data":{"content":[{"kind":"toolResult","data":{"toolUseId":"ran","content":[{"kind":"json","data":{"exit_status":"exit status: 0","stdout":"ok","stderr":""}}],"status":"success"}}]}}`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testkit.WriteSourceFile(t, filepath.Join(root, layout.path), layout.prompt+"\n"+strings.Join(layout.results, "\n")+"\n")
			provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			results := 0
			for _, message := range outcome.Results[0].Result.Messages {
				for _, result := range message.ToolResults {
					results++
					source, status, text := "", "", "ok"
					if strings.HasPrefix(result.ToolUseID, "failed") {
						source, status, text = "tool_result", "errored", "No such file"
					} else if name == "legacy" {
						// A known success keeps error text in the output from counting as a failure.
						source, status = "tool_result", "completed"
					}
					assert.Contains(t, result.DecodedContent(), text, result.ToolUseID)
					assert.Equal(t, source, result.Source, result.ToolUseID)
					assert.Equal(t, status, result.Status, result.ToolUseID)
				}
			}
			assert.Equal(t, len(layout.results), results)
		})
	}
}

func TestKiroProviderCurrentLayoutRejectsLookalikesAndEscapes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	valid := filepath.Join(root, "project-a", "sess_0123456789abcdef", "messages.jsonl")
	testkit.WriteSourceFile(t, valid, `{"payload":{"type":"user","content":"ok"}}`+"\n")
	nestedSession := filepath.Join(root, "sess_fedcba9876543210", "sess_aaaaaaaaaaaaaaaa", "messages.jsonl")
	testkit.WriteSourceFile(t, nestedSession, `{"payload":{"type":"user","content":"bad"}}`+"\n")
	for _, path := range []string{
		filepath.Join(root, ".history", "sess_0123456789abcdef", "messages.jsonl"),
		filepath.Join(root, "snapshots", "sess_0123456789abcdef", "messages.jsonl"),
		filepath.Join(root, "workspace", ".history", "sess_0123456789abcdef", "messages.jsonl"),
		filepath.Join(root, "workspace", "sess_0123456789abcdef", "snapshots", "messages.jsonl"),
		filepath.Join(root, "workspace", "nested", "sess_0123456789abcdef", "messages.jsonl"),
		filepath.Join(root, "workspace", "session_0123456789abcdef", "messages.jsonl"),
		filepath.Join(root, "project-a", "sess_bad.id", "messages.jsonl"),
	} {
		testkit.WriteSourceFile(t, path, `{"payload":{"type":"user","content":"bad"}}`+"\n")
	}
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, valid, sources[0].DisplayPath)
	for _, tc := range []struct{ id, path string }{
		{"sess_0123456789abcdef", valid},
	} {
		found, foundOK, findErr := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: tc.id})
		require.NoError(t, findErr)
		require.True(t, foundOK)
		assert.Equal(t, tc.path, found.DisplayPath)
	}
	sidecar := filepath.Join(filepath.Dir(valid), "session.json")
	testkit.WriteSourceFile(t, sidecar, `{"title":"Synthetic"}`)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: sidecar, WatchRoot: root, EventKind: "write"})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, valid, changed[0].DisplayPath)
	changed, err = provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: valid, WatchRoot: root, EventKind: "write"})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, valid, changed[0].DisplayPath)
	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "sess_../escape"})
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestKiroProviderCurrentLayoutLifecycleAndExactLookup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "sess_0123456789abcdef", "messages.jsonl")
	testkit.WriteSourceFile(t, path, `{"payload":{"type":"user","content":"hello"}}`+"\n")
	sidecar := filepath.Join(filepath.Dir(path), "session.json")
	testkit.WriteSourceFile(t, sidecar, `{"title":"Synthetic","workspacePaths":["/home/user/project"]}`)
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: sidecar, WatchRoot: root, EventKind: "write"})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, path, changed[0].DisplayPath)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "sess_0123456789abcdef"})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, path, found.DisplayPath)
	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Greater(t, fingerprint.Size, int64(len(`{"payload":{"type":"user","content":"hello"}}`)+1))
}

func TestKiroProviderCurrentFingerprintIncludesSidecarContent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	sidecar := filepath.Join(filepath.Dir(path), "session.json")
	testkit.WriteSourceFile(t, path, `{"payload":{"type":"user","content":"hello"}}`+"\n")
	testkit.WriteSourceFile(t, sidecar, `{"title":"A"}`)

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rawID})
	require.NoError(t, err)
	require.True(t, found)
	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sidecar, []byte(`{"title":"B"}`), 0o644))
	transcriptInfo, err := os.Stat(path)
	require.NoError(t, err)
	earlier := transcriptInfo.ModTime().Add(-time.Minute)
	require.NoError(t, os.Chtimes(sidecar, earlier, earlier))
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestKiroProviderCurrentMetadataDecodeFailureIsRetryable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	sidecar := filepath.Join(filepath.Dir(path), "session.json")
	testkit.WriteSourceFile(t, path, `{"payload":{"type":"user","content":"hello"}}`+"\n")
	testkit.WriteSourceFile(t, sidecar, "{")

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rawID})
	require.NoError(t, err)
	require.True(t, found)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode Kiro current metadata")
}

func TestKiroProviderCurrentBoundsUseAcceptedMessageTimestamps(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, path, strings.Join([]string{
		`{"timestamp":"2099-01-01T00:00:00Z","payload":{"type":"session_metadata"}}`,
		`{"timestamp":"2026-08-24T12:30:00Z","payload":{"type":"assistant","content":"latest"}}`,
		`{"timestamp":"2026-08-24T12:00:00Z","payload":{"type":"user","content":"earliest"}}`,
	}, "\n")+"\n")

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rawID})
	require.NoError(t, err)
	require.True(t, found)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	session := outcome.Results[0].Result.Session
	assert.Equal(t, time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC), session.StartedAt)
	assert.Equal(t, time.Date(2026, 8, 24, 12, 30, 0, 0, time.UTC), session.EndedAt)
}

func TestKiroProviderStablePathTieBreak(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	direct := filepath.Join(root, rawID, "messages.jsonl")
	workspace := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	fixture := `{"timestamp":"2026-08-24T12:00:00Z","payload":{"type":"user","content":"same"}}` + "\n"
	testkit.WriteSourceFile(t, direct, fixture)
	testkit.WriteSourceFile(t, workspace, fixture)
	tie := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(direct, tie, tie))
	require.NoError(t, os.Chtimes(workspace, tie, tie))

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	found, foundOK, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rawID})
	require.NoError(t, err)
	require.True(t, foundOK)
	assert.Equal(t, direct, found.DisplayPath)
}

func TestKiroProviderDiscoveryFailsOnSQLiteMetadataError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, kiroSQLiteDBName)
	testkit.WriteSourceFile(t, dbPath, "not a sqlite database")
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	_, err := provider.Discover(t.Context())
	assert.Error(t, err)
}

func TestKiroProviderLogicalIdentityAndRankUnifyLegacyAndCurrent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	legacy := filepath.Join(root, rawID+".jsonl")
	current := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, legacy, kiroProviderJSONLFixture("legacy"))
	testkit.WriteSourceFile(t, current, `{"timestamp":"2026-08-24T12:34:56Z","payload":{"type":"user","content":"current"}}`+"\n")

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, current, discovered[0].DisplayPath)
	assert.Equal(t, rawID, discovered[0].Key)

	var streamed []parser.SourceRef
	err = provider.(interface {
		DiscoverEach(context.Context, func(parser.SourceRef) error) error
	}).DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		streamed = append(streamed, source)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, streamed, 2)
	assert.Equal(t, rawID, streamed[0].Key)
	ranker := provider.(parser.ReconciliationSourceRanker)
	assert.Equal(t, int64(1), ranker.ReconciliationSourceRank(streamed[0]).Class)
	assert.Equal(t, int64(2), ranker.ReconciliationSourceRank(streamed[1]).Class)
	legacySource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: legacy})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawID, legacySource.Key)
	assert.Equal(t, int64(1), ranker.ReconciliationSourceRank(legacySource).Class)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rawID})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, current, found.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: found})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	assert.Equal(t, time.Date(2026, 8, 24, 12, 34, 56, 0, time.UTC),
		outcome.Results[0].Result.Messages[0].Timestamp)
}

func TestKiroProviderRejectsCurrentSymlinkEscapeOnLookupAndChange(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	rawID := "sess_0123456789abcdef"
	outsidePath := filepath.Join(outside, "messages.jsonl")
	testkit.WriteSourceFile(t, outsidePath, `{"payload":{"type":"user","content":"outside"}}`+"\n")
	path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	if err := os.Symlink(outsidePath, path); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	_, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: path})
	require.NoError(t, err)
	assert.False(t, ok)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: path, WatchRoot: root, EventKind: "write"})
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestKiroProviderFindSourceRanksAllRepresentationsAndRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	legacy := filepath.Join(root, rawID+".jsonl")
	current := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, legacy, kiroProviderJSONLFixture("legacy"))
	testkit.WriteSourceFile(t, current, `{"payload":{"type":"user","content":"current"}}`+"\n")
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: rawID, StoredFilePath: legacy,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, current, found.DisplayPath,
		"a non-pinned stored hint must use the same representation ranking as discovery")
	pinned, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: rawID, StoredFilePath: legacy, PreferStoredSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, legacy, pinned.DisplayPath)
}

func TestKiroProviderChangedCurrentEventIncludesSQLiteDuplicate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	current := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, current, `{"payload":{"type":"user","content":"current"}}`+"\n")
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(t, db, "/home/user/code/kiro-app", rawID,
		readKiroFixture(t, "standard_payload.json"), 1779012000000, 1779012030000)
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: current, WatchRoot: root, EventKind: "write",
	})
	require.NoError(t, err)
	got := make([]string, len(changed))
	for i, source := range changed {
		got[i] = source.DisplayPath
	}
	assert.Equal(t, []string{KiroSQLiteVirtualPath(dbPath, rawID)}, got)
	assert.Equal(t, int64(3), provider.(parser.ReconciliationSourceRanker).
		ReconciliationSourceRank(changed[0]).Class)
}

func TestKiroProviderChangedCurrentEventScansOnlyAffectedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetID := "sess_0123456789abcdef"
	target := filepath.Join(root, "workspace", targetID, "messages.jsonl")
	testkit.WriteSourceFile(t, target, `{"payload":{"type":"user","content":"target"}}`+"\n")
	for i := range 128 {
		id := fmt.Sprintf("sess_%016x", i)
		path := filepath.Join(root, "workspace", id, "messages.jsonl")
		testkit.WriteSourceFile(t, path, `{"payload":{"type":"user","content":"decoy"}}`+"\n")
	}
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	kiro := provider.(*kiroProvider)
	var readDirs []string
	kiro.sources.readDir = func(path string) ([]os.DirEntry, error) {
		readDirs = append(readDirs, path)
		return os.ReadDir(path)
	}

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: target, WatchRoot: root, EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, target, changed[0].DisplayPath)
	assert.Equal(t, []string{root}, readDirs,
		"a non-database event should inspect only the root directory")
}

func TestKiroProviderChangedCurrentEventIgnoresUnrelatedLegacyDamage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	current := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, current, `{"payload":{"type":"user","content":"current"}}`+"\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "broken.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "broken.json"), "{")
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: current, WatchRoot: root, EventKind: "write",
	})
	require.NoError(t, err,
		"an unrelated malformed legacy sidecar must not fail a current-session event")
	require.Len(t, changed, 1)
	assert.Equal(t, current, changed[0].DisplayPath)
}

func TestKiroProviderChangedLegacyEventPreservesMetadataIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "storage-name.jsonl")
	testkit.WriteSourceFile(t, path, kiroProviderJSONLFixture("legacy"))
	testkit.WriteSourceFile(t, filepath.Join(root, "storage-name.json"),
		kiroProviderMetaFixture("mapped-session", "/home/user/code/legacy"))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: path, WatchRoot: root, EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, path, changed[0].DisplayPath)
}

func TestKiroProviderLegacySidecarEventAndFingerprint(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "storage-name.jsonl")
	sidecar := filepath.Join(root, "storage-name.json")
	testkit.WriteSourceFile(t, path, kiroProviderJSONLFixture("legacy"))
	testkit.WriteSourceFile(t, sidecar, kiroProviderMetaFixture("mapped-session", "/home/user/code/legacy"))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: sidecar, WatchRoot: root, EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, path, changed[0].DisplayPath)
	before, err := provider.Fingerprint(t.Context(), changed[0])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sidecar, []byte(
		strings.Replace(
			kiroProviderMetaFixture("mapped-session", "/home/user/code/legacy"),
			`"title":"mapped-session"`, `"title":"mapped-sessioX"`, 1,
		),
	), 0o644))
	transcriptInfo, err := os.Stat(path)
	require.NoError(t, err)
	earlier := transcriptInfo.ModTime().Add(-time.Minute)
	require.NoError(t, os.Chtimes(sidecar, earlier, earlier))
	after, err := provider.Fingerprint(t.Context(), changed[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestKiroProviderLegacyMetadataDecodeFailureIsRetryable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "storage-name.jsonl")
	testkit.WriteSourceFile(t, path, kiroProviderJSONLFixture("legacy"))
	testkit.WriteSourceFile(t, filepath.Join(root, "storage-name.json"), "{")
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	_, err := provider.Discover(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode Kiro legacy metadata")
}

func TestKiroProviderChangedCurrentEventRanksMetadataMappedLegacy(t *testing.T) {
	t.Parallel()
	currentRoot := t.TempDir()
	legacyRoot := t.TempDir()
	rawID := "sess_0123456789abcdef"
	current := filepath.Join(currentRoot, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, current, `{"payload":{"type":"user","content":"current"}}`+"\n")
	legacy := filepath.Join(legacyRoot, "storage-name.jsonl")
	testkit.WriteSourceFile(t, legacy, kiroProviderJSONLFixture("legacy"))
	testkit.WriteSourceFile(t, filepath.Join(legacyRoot, "storage-name.json"),
		kiroProviderMetaFixture(rawID, "/home/user/code/legacy"))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{
		Roots: []string{currentRoot, legacyRoot},
	})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: current, WatchRoot: currentRoot, EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, current, changed[0].DisplayPath)
}

func TestKiroProviderDiscoveryFailsOnCurrentRootReadError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	provider.(*kiroProvider).sources.readDir = func(string) ([]os.DirEntry, error) {
		return nil, errors.New("current root is unreadable")
	}
	_, err := provider.Discover(t.Context())
	assert.Error(t, err)
}

func TestKiroProviderDiscoveryFailsOnCurrentWorkspaceReadError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o755))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	provider.(*kiroProvider).sources.readDir = func(path string) ([]os.DirEntry, error) {
		if parser.SamePath(path, root) {
			return os.ReadDir(path)
		}
		return nil, errors.New("current workspace is unreadable")
	}
	_, err := provider.Discover(t.Context())
	assert.Error(t, err)
}

func TestKiroProviderCurrentSidecarRequiresRegularContainedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "sess_0123456789abcdef"
	current := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, current, `{"payload":{"type":"user","content":"hello"}}`+"\n")
	sidecar := filepath.Join(filepath.Dir(current), "session.json")
	require.NoError(t, os.Mkdir(sidecar, 0o755))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: sidecar, WatchRoot: root, EventKind: "write",
	})
	require.NoError(t, err)
	assert.Empty(t, changed, "a directory named session.json is not metadata")
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Empty(t, outcome.Results[0].Result.Session.SessionName)
}

func TestKiroProviderRejectsSQLiteSymlinkEscape(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	outsideDB := filepath.Join(outside, kiroSQLiteDBName)
	_, db := newKiroProviderSQLiteDBAt(t, outside)
	require.NoError(t, db.Close())
	dbPath := filepath.Join(root, kiroSQLiteDBName)
	if err := os.Symlink(outsideDB, dbPath); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, sources)

	virtual := KiroSQLiteVirtualPath(dbPath, "sqlite-session")
	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtual,
		RawSessionID:   "sqlite-session",
	})
	require.NoError(t, err)
	assert.False(t, ok)
	_, err = OpenKiroSQLiteStore(dbPath)
	assert.Error(t, err, "a symlinked database must not be opened")
}

func TestKiroIDEProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	oldWSHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oldFileHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	oldPath := filepath.Join(root, oldWSHash, oldFileHash+".chat")
	testkit.WriteSourceFile(t, oldPath, kiroIDEProviderOldFixture("Old IDE question"))
	newPath := filepath.Join(root, "workspace-sessions", "encoded-workspace", "new-session.json")
	testkit.WriteSourceFile(t, newPath, kiroIDEProviderNewFixture("New IDE question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "workspace-sessions", "encoded-workspace", "sessions.json"), "[]\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "default", "ignored.chat"), kiroIDEProviderOldFixture("Ignored"))

	provider, ok := newTestProvider(parser.AgentKiroIDE, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, "*.chat")
	assert.Contains(t, plan.Roots[0].IncludeGlobs, "*.json")

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, oldPath, discovered[0].DisplayPath)
	assert.Equal(t, newPath, discovered[1].DisplayPath)

	foundOld, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: oldWSHash + ":" + oldFileHash,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, oldPath, foundOld.DisplayPath)

	foundNew, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~kiro-ide:new-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, newPath, foundNew.DisplayPath)
}

func TestKiroIDEProviderParsesOldAndNewSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	oldWSHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oldFileHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	oldPath := filepath.Join(root, oldWSHash, oldFileHash+".chat")
	testkit.WriteSourceFile(t, oldPath, kiroIDEProviderOldFixture("Old IDE question"))
	newPath := filepath.Join(root, "workspace-sessions", "encoded-workspace", "new-session.json")
	testkit.WriteSourceFile(t, newPath, kiroIDEProviderNewFixture("New IDE question"))

	provider, ok := newTestProvider(parser.AgentKiroIDE, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	oldOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.True(t, oldOutcome.ResultSetComplete)
	require.Len(t, oldOutcome.Results, 1)
	assert.Equal(t, "kiro-ide:"+oldWSHash+":"+oldFileHash, oldOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "devbox", oldOutcome.Results[0].Result.Session.Machine)

	newOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[1],
		Fingerprint: parser.SourceFingerprint{Hash: "new-hash"},
	})
	require.NoError(t, err)
	require.True(t, newOutcome.ResultSetComplete)
	require.Len(t, newOutcome.Results, 1)
	assert.Equal(t, "kiro-ide:new-session", newOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "new-hash", newOutcome.Results[0].Result.Session.File.Hash)
}

func TestKiroIDEProviderFingerprintsSessionContent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "workspace-sessions", "encoded-workspace", "new-session.json")
	testkit.WriteSourceFile(t, path, kiroIDEProviderNewFixture("New IDE question"))

	provider, ok := newTestProvider(parser.AgentKiroIDE, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "new-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	testkit.WriteSourceFile(t, path, kiroIDEProviderNewFixture("Changed IDE question"))
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func newKiroProviderSQLiteDBAt(t *testing.T, root string) (string, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(root, kiroSQLiteDBName)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open kiro provider sqlite db")
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), kiroSQLiteSchema)
	require.NoError(t, err, "create kiro sqlite schema")
	return dbPath, db
}

func kiroProviderJSONLFixture(question string) string {
	return `{"kind":"Prompt","data":{"content":[{"kind":"text","data":"` + question + `"}]}}` + "\n" +
		`{"kind":"AssistantMessage","data":{"content":[{"kind":"text","data":"Kiro answer"}]}}` + "\n"
}

func kiroProviderMetaFixture(sessionID, cwd string) string {
	return `{"session_id":"` + sessionID + `","cwd":"` + cwd + `","title":"` + sessionID + `","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:01:00Z"}` + "\n"
}

func kiroIDEProviderOldFixture(question string) string {
	return `{"executionId":"exec-old","actionId":"act-old","chat":[{"role":"human","content":"` + question + `"},{"role":"bot","content":"Old IDE answer"}],"metadata":{"modelId":"claude-sonnet-4-6","startTime":1779012000000,"endTime":1779012030000}}` + "\n"
}

func kiroIDEProviderNewFixture(question string) string {
	return `{"sessionId":"new-session","title":"New title","workspaceDirectory":"/home/user/dev/new-app","history":[{"message":{"role":"user","content":"` + question + `","id":"m1"}},{"message":{"role":"assistant","content":"New IDE answer","id":"m2"}}]}` + "\n"
}

func TestKiroProviderIgnoresBareShmSibling(t *testing.T) {
	t.Parallel()
	// The provider's own read connection rewrites the -shm index, so neither
	// a bare -shm event nor the -shm mtime may move the physical database
	// source, or every scan would schedule the next one.
	root := t.TempDir()
	dbPath, db := newKiroProviderSQLiteDBAt(t, root)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)

	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-shm", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, sources)
	require.Equal(t, dbPath, sources[0].DisplayPath)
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

// TestKiroProviderDiscoveryKeepsLaterFailureAfterPermissionDenial covers a
// permission-denied root (an unreadable database file or an untraversable
// root directory) next to a malformed database in another root: sync degrades
// permission-only errors to warnings, so the malformed database must survive
// in the returned error in either root order instead of being dropped.
func TestKiroProviderDiscoveryKeepsLaterFailureAfterPermissionDenial(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	for _, tc := range []struct {
		name        string
		deny        func(t *testing.T, root string) string
		deniedFirst bool
	}{
		{"unreadable database first", denyKiroDB, true},
		{"unreadable database last", denyKiroDB, false},
		{"untraversable root first", denyKiroRootDir, true},
		{"untraversable root last", denyKiroRootDir, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deniedRoot := t.TempDir()
			denied := tc.deny(t, deniedRoot)
			require.NoError(t, os.Chmod(denied, 0o000))
			t.Cleanup(func() { _ = os.Chmod(denied, 0o700) })
			corruptRoot := t.TempDir()
			testkit.WriteSourceFile(t, filepath.Join(corruptRoot, kiroSQLiteDBName), "not a sqlite database")
			roots := []string{corruptRoot, deniedRoot}
			if tc.deniedFirst {
				roots = []string{deniedRoot, corruptRoot}
			}
			provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: roots})
			require.True(t, ok)

			streamErr := provider.(interface {
				DiscoverEach(context.Context, func(parser.SourceRef) error) error
			}).DiscoverEach(t.Context(), func(parser.SourceRef) error { return nil })
			_, planErr := provider.Discover(t.Context())
			for name, err := range map[string]error{"DiscoverEach": streamErr, "Discover": planErr} {
				require.Error(t, err, name)
				_, permErr, otherErr := parser.SplitDiscoveryPermissionErrors(err)
				require.Error(t, permErr, name)
				require.Error(t, otherErr, "%s: malformed database must not be hidden behind the permission error", name)
			}
		})
	}
}

func denyKiroDB(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, kiroSQLiteDBName)
	testkit.WriteSourceFile(t, path, "unreadable")
	return path
}

func denyKiroRootDir(t *testing.T, root string) string {
	t.Helper()
	testkit.WriteSourceFile(t, filepath.Join(root, kiroSQLiteDBName), "unreachable")
	return root
}
