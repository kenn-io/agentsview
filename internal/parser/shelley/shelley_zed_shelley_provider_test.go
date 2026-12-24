package shelley

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestShelleyProviderSourceMethods(t *testing.T) {
	fixture := shelleyProviderReadFixture(t)
	root := fixture.Root
	dbPath := fixture.DBPath
	virtualPath := ShelleyVirtualPath(dbPath, "cMAIN1")

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{shelleyDBName, shelleyDBName + "-*"}, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentShelley, discovered[0].Provider)
	assert.Equal(t, dbPath, discovered[0].DisplayPath)
	assert.Equal(t, dbPath, discovered[0].FingerprintKey)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~shelley:cMAIN1",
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
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, dbPath, changed[0].DisplayPath)
}

func TestShelleyProviderParsePhysicalAndVirtualSources(t *testing.T) {
	fixture := shelleyProviderReadFixture(t)
	root := fixture.Root
	dbPath := fixture.DBPath

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{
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
	assert.Equal(t, "shelley:cAUX1", allOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "shelley:cMAIN1", allOutcome.Results[1].Result.Session.ID)

	virtualSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: ShelleyVirtualPath(dbPath, "cMAIN1"),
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
	assert.Equal(t, "shelley:cMAIN1", oneOutcome.Results[0].Result.Session.ID)
	assert.Equal(t, "devbox", oneOutcome.Results[0].Result.Session.Machine)
	assert.Len(t, oneOutcome.Results[0].Result.Messages, 5)
}

func TestShelleyProviderFingerprintChangesForSameSecondRewrite(t *testing.T) {
	t.Parallel()
	root, _, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "cMAIN1",
	})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	_, err = db.ExecContext(t.Context(),
		`UPDATE messages
		    SET llm_data = ?
		  WHERE conversation_id = ? AND sequence_id = ?`,
		`{"Role":1,"Content":[{"Type":2,"Text":"Changed content."}]}`,
		"cMAIN1",
		4,
	)
	require.NoError(t, err)
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, before.MTimeNS, after.MTimeNS)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestShelleyProviderFingerprintIncludesWALSiblings(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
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

func TestShelleyProviderClassifiesDeletedVirtualPath(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)
	virtualPath := ShelleyVirtualPath(dbPath, "cMAIN1")
	// Close the setup handle before deleting; Windows will not unlink a file
	// this process still holds open.
	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: virtualPath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, virtualPath, changed[0].DisplayPath)
}

func TestShelleyProviderClassifiesDeletedPhysicalDB(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)
	// Close the setup handle before deleting; Windows will not unlink a file
	// this process still holds open.
	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath))

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath, EventKind: "remove", WatchRoot: root},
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

// TestShelleyProviderChangedPathTombstonesDeletedConversation verifies the
// changed-path classifier emits a tombstone for a stored Shelley conversation
// deleted from a still-present database, and that the tombstone's fingerprint
// no longer errors (it previously aborted before Parse and stranded the stale
// session). The surviving conversation is left to the whole-DB fan-out; a
// vanished database emits no tombstone.
func TestShelleyProviderChangedPathTombstonesDeletedConversation(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db) // cMAIN1 survives
	seedShelleyConversation(
		t, db, "cDEL1", "Doomed conversation",
		"/home/user/dev/myapp", "claude-sonnet-4-6", "", true,
		"2026-06-15T11:00:00Z", "2026-06-15T11:05:00Z",
	)
	seedShelleyMessage(t, db, "cDEL1", 1, 1, "user",
		`{"Role":0,"Content":[{"Type":2,"Text":"hi"}]}`, "", "",
		"2026-06-15T11:00:00Z")

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	survivingPath := ShelleyVirtualPath(dbPath, "cMAIN1")
	deletedPath := ShelleyVirtualPath(dbPath, "cDEL1")

	_, err := db.ExecContext(t.Context(), `DELETE FROM messages WHERE conversation_id = ?`, "cDEL1")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM conversations WHERE conversation_id = ?`, "cDEL1")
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
		"whole-DB source plus a tombstone for the deleted conversation only")

	var tombstone parser.SourceRef
	for _, src := range changed {
		if src.DisplayPath == deletedPath {
			tombstone = src
		}
	}
	require.NotEmpty(t, tombstone.DisplayPath, "deleted-conversation tombstone source")

	// The fingerprint of a deleted-but-present-DB member must not error, or the
	// engine aborts before Parse and the stale session is never dropped.
	fingerprint, err := provider.Fingerprint(t.Context(), tombstone)
	require.NoError(t, err, "missing-member fingerprint must not error")
	assert.Equal(t, tombstone.FingerprintKey, fingerprint.Key)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      tombstone,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace,
		"a conversation deleted from a present DB is force-replaced out of the archive")
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)

	// A vanished database file emits no tombstone (stored sessions preserved).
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

func TestShelleyProviderStoredVirtualPathFreshness(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)
	virtualPath := ShelleyVirtualPath(dbPath, "cMAIN1")

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtualPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)

	_, err = db.ExecContext(t.Context(), `DELETE FROM messages WHERE conversation_id = ?`, "cMAIN1")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM conversations WHERE conversation_id = ?`, "cMAIN1")
	require.NoError(t, err)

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

func TestShelleyProviderRejectsInvalidStoredVirtualPaths(t *testing.T) {
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, path := range []string{
		dbPath + "#",
		filepath.Join(root, "shelley-debug.db") + "#cMAIN1",
		filepath.Join(root, "nested", shelleyDBName) + "#cMAIN1",
	} {
		_, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
			StoredFilePath:     path,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.False(t, ok, "stored path %q", path)
	}
}

func TestShelleyProviderIgnoresUnrelatedSidecarBasename(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "nested", shelleyDBName+"-wal"),
			EventKind: "remove",
			WatchRoot: filepath.Join(root, "nested"),
		},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestShelleyProviderIgnoresBareShmSiblingEvents(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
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

func TestShelleyProviderFingerprintIgnoresShmSibling(t *testing.T) {
	t.Parallel()
	root, dbPath, db := newShelleyTestDB(t)
	seedShelleyMainConversation(t, db)

	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{root}})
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
