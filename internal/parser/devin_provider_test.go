package parser

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertDevinErrorRedacted(t *testing.T, err error, secretFragments ...string) {
	t.Helper()
	require.Error(t, err)
	for _, fragment := range secretFragments {
		assert.NotContains(t, err.Error(), fragment)
	}
}

func TestDevinExcludedDatabaseDiscoveryAndLookup(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "cli", devinDBFilename)
	writeSourceFile(t, dbPath, "corrupt")
	writeSourceFile(t, dbPath+"-wal", "corrupt")
	ctx := WithSourcePathExcluded(t.Context(), func(_ AgentType, _, path string) bool { return path == dbPath+"-wal" })
	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, dbPath, sources[0].DisplayPath)
	virtual := VirtualSourcePath(dbPath, "session-123")
	sources, err = provider.SourcesForChangedPath(ctx, ChangedPathRequest{Path: dbPath, StoredSourcePaths: []string{virtual}})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, virtual, sources[0].DisplayPath)
	_, ok, err = provider.FindSource(ctx, FindSourceRequest{StoredFilePath: virtual, RawSessionID: "session-123", RequireFreshSource: true})
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestDevinLookupSearchesIncludedRootsBeforeExcludedDatabase(t *testing.T) {
	excludedRoot := t.TempDir()
	excludedDB := filepath.Join(excludedRoot, "cli", devinDBFilename)
	writeSourceFile(t, excludedDB, "not sqlite")
	includedDB, _ := newDevinSessionFixture(t, devinSessionRow{ID: "session-123", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))}, "{}")
	includedRoot := filepath.Dir(filepath.Dir(includedDB))
	ctx := WithSourcePathExcluded(t.Context(), func(_ AgentType, _, path string) bool { return path == excludedDB })
	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{excludedRoot, includedRoot}})
	require.True(t, ok)
	source, found, err := provider.FindSource(ctx, FindSourceRequest{RawSessionID: "session-123"})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, VirtualSourcePath(includedDB, "session-123"), source.DisplayPath)
	assert.NotZero(t, source.DiscoveryMTimeNS)
	storedPath := VirtualSourcePath(excludedDB, "session-123")
	source, found, err = provider.FindSource(ctx, FindSourceRequest{RawSessionID: "session-123", StoredFilePath: storedPath, RequireFreshSource: true})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, storedPath, source.DisplayPath)
}

func TestDevinProviderDiscoverFindParse(t *testing.T) {
	const sessionID = "session-123"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{
		ID:               sessionID,
		Title:            "DB title wins",
		WorkingDirectory: "/Users/alice/code/my-app",
		Model:            "db-model",
		CreatedAt:        new(int64(1704103199)),
		LastActivityAt:   new(int64(1704103265)),
	}, `{
		"agent":{"model_name":"devin-1"},
		"steps":[
			{"step_id":"step-1","source":"user","timestamp":"2024-01-01T10:00:01Z","message":"Fix the login bug"},
			{"step_id":"step-2","source":"agent","timestamp":"2024-01-01T10:00:05Z","message":[{"type":"text","text":"Inspecting files."}]}
		]
	}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	virtualPath := VirtualSourcePath(dbPath, sessionID)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 2)
	assert.Equal(t, filepath.Join(root, "cli"), plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.ElementsMatch(t, []string{devinDBFilename, devinDBFilename + "-*"},
		plan.Roots[0].IncludeGlobs,
	)
	assert.Equal(t, filepath.Join(root, "cli", "transcripts"), plan.Roots[1].Path)
	assert.False(t, plan.Roots[1].Recursive)
	assert.Equal(t, []string{"*.json"}, plan.Roots[1].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, virtualPath, discovered[0].Key)
	assert.Equal(t, virtualPath, discovered[0].DisplayPath)
	assert.Equal(t, virtualPath, discovered[0].FingerprintKey)
	assert.Equal(t, int64(1704103265_000_000_000), discovered[0].DiscoveryMTimeNS)

	changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:      filepath.Join(root, "cli", "transcripts", sessionID+".json"),
		EventKind: "write",
		WatchRoot: filepath.Join(root, "cli", "transcripts"),
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, virtualPath, changed[0].DisplayPath)

	fullIDSource, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		FullSessionID: "host~devin:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, fullIDSource.DisplayPath)

	storedSource, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, storedSource.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), storedSource)
	require.NoError(t, err)
	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.NotZero(t, fingerprint.MTimeNS)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: storedSource})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "devin:"+sessionID, result.Result.Session.ID)
	assert.Equal(t, virtualPath, result.Result.Session.File.Path)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Len(t, result.Result.Messages, 2)
}

func TestDevinProviderDBEventsFanOutAndPreserveTombstones(t *testing.T) {
	const liveSessionID = "session-live"
	fixture := newDevinTestFixture(t,
		devinSessionRow{ID: liveSessionID, Title: "Live", WorkingDirectory: "/tmp/live", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))},
		devinSessionRow{ID: "session-deleted", Title: "Deleted", WorkingDirectory: "/tmp/deleted", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103264))},
	)
	fixture.writeTranscript(t, liveSessionID, `{"steps":[]}`)
	root := fixture.Root
	liveVirtualPath := fixture.sessionVirtualPath(liveSessionID)
	deletedVirtualPath := fixture.sessionVirtualPath("session-deleted")
	dbPath := fixture.DBPath
	execDevinTestSQL(t, dbPath, `DELETE FROM sessions WHERE id = 'session-deleted'`)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, changedPath := range []string{dbPath, dbPath + "-wal"} {
		changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
			Path:              changedPath,
			EventKind:         "write",
			WatchRoot:         filepath.Join(root, "cli"),
			StoredSourcePaths: []string{deletedVirtualPath},
		})
		require.NoError(t, err)
		require.Len(t, changed, 2, changedPath)
		assert.ElementsMatch(t,
			[]string{liveVirtualPath, deletedVirtualPath},
			[]string{changed[0].DisplayPath, changed[1].DisplayPath},
		)
	}
}

func TestDevinProviderTranscriptEventsTargetLiveOrStoredSession(t *testing.T) {
	const liveSessionID = "session-live"
	fixture := newDevinTestFixture(t,
		devinSessionRow{ID: liveSessionID, Title: "Live", WorkingDirectory: "/tmp/live", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))},
		devinSessionRow{ID: "session-deleted", Title: "Deleted", WorkingDirectory: "/tmp/deleted", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103264))},
	)
	fixture.writeTranscript(t, liveSessionID, `{"steps":[]}`)
	root := fixture.Root
	liveVirtualPath := fixture.sessionVirtualPath(liveSessionID)
	deletedVirtualPath := fixture.sessionVirtualPath("session-deleted")
	dbPath := fixture.DBPath
	execDevinTestSQL(t, dbPath, `DELETE FROM sessions WHERE id = 'session-deleted'`)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	liveChanged, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:      filepath.Join(root, "cli", "transcripts", liveSessionID+".json"),
		EventKind: "write",
		WatchRoot: filepath.Join(root, "cli", "transcripts"),
	})
	require.NoError(t, err)
	require.Len(t, liveChanged, 1)
	assert.Equal(t, liveVirtualPath, liveChanged[0].DisplayPath)

	deletedChanged, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:              filepath.Join(root, "cli", "transcripts", "session-deleted.json"),
		EventKind:         "write",
		WatchRoot:         filepath.Join(root, "cli", "transcripts"),
		StoredSourcePaths: []string{deletedVirtualPath},
	})
	require.NoError(t, err)
	require.Len(t, deletedChanged, 1)
	assert.Equal(t, deletedVirtualPath, deletedChanged[0].DisplayPath)
}

func TestDevinProviderRejectsUnrelatedChangedPaths(t *testing.T) {
	const sessionID = "session-123"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Title", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, req := range []ChangedPathRequest{
		{
			Path:      filepath.Join(root, "cli", "sessions.db-backup"),
			EventKind: "write",
			WatchRoot: filepath.Join(root, "cli"),
		},
		{
			// The provider's own read connection rewrites the -shm index.
			Path:      filepath.Join(root, "cli", devinDBFilename+"-shm"),
			EventKind: "write",
			WatchRoot: filepath.Join(root, "cli"),
		},
		{
			Path:      filepath.Join(root, "cli", "transcripts", sessionID+".txt"),
			EventKind: "write",
			WatchRoot: filepath.Join(root, "cli", "transcripts"),
		},
		{
			Path:      filepath.Join(root, "cli", "nested", devinDBFilename),
			EventKind: "write",
			WatchRoot: filepath.Join(root, "cli"),
		},
		{
			Path:      filepath.Join(root, "other", "sessions.db"),
			EventKind: "write",
			WatchRoot: filepath.Join(root, "other"),
		},
	} {
		changed, err := provider.SourcesForChangedPath(t.Context(), req)
		require.NoError(t, err)
		assert.Empty(t, changed, "%+v", req)
	}
}

func TestDevinProviderMissingTranscriptUsesMessageNodeFallback(t *testing.T) {
	const sessionID = "session-db-only"
	fixture := newDevinTestFixture(t,
		devinSessionRow{ID: sessionID, Title: "DB only session", WorkingDirectory: "/tmp/db-only-project", Model: "db-only-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209))},
	)
	root := fixture.Root
	fixture.insertMessageNodes(t,
		devinSyntheticMessageNodeRow{SessionID: sessionID, NodeID: 1, ChatMessage: `{"role":"user","content":"fallback user"}`, CreatedAt: 1704103201},
		devinSyntheticMessageNodeRow{SessionID: sessionID, NodeID: 2, ChatMessage: `{"role":"assistant","content":"fallback assistant"}`, CreatedAt: 1704103205},
	)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	assert.Empty(t, outcome.SourceErrors)
	assert.Equal(t, "devin:"+sessionID, outcome.Results[0].Result.Session.ID)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
	assert.Equal(t, "fallback user", outcome.Results[0].Result.Messages[0].Content)
}

func TestDevinProviderSkipsEmptyMessageNodeFallback(t *testing.T) {
	const sessionID = "session-db-only-empty"
	tests := []struct {
		name        string
		chatMessage string
	}{
		{name: "no nodes"},
		{name: "content-free node", chatMessage: `{"role":"assistant","content":""}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newDevinTestFixture(t, devinSessionRow{ID: sessionID})
			if tc.chatMessage != "" {
				fixture.insertMessageNodes(t, devinSyntheticMessageNodeRow{
					SessionID: sessionID, NodeID: 1, ChatMessage: tc.chatMessage, CreatedAt: 1_704_103_201,
				})
			}
			provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{fixture.Root}})
			require.True(t, ok)
			source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
			require.NoError(t, err)
			require.True(t, ok)

			outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			assert.True(t, outcome.ResultSetComplete)
			assert.False(t, outcome.ForceReplace)
			assert.Equal(t, SkipNoSession, outcome.SkipReason)
			assert.Empty(t, outcome.Results)
			assert.Empty(t, outcome.SourceErrors)
		})
	}
}

func TestDevinProviderMessageNodeScanErrors(t *testing.T) {
	const sessionID = "private-session-id"
	const sentinel = "/private/SYNTHETIC-SECRET-SENTINEL"
	fixture := newDevinTestFixture(t, devinSessionRow{ID: sessionID})
	execDevinTestSQL(t, fixture.DBPath, `
		INSERT INTO message_nodes(session_id, node_id, chat_message, created_at)
		VALUES ('private-session-id', 1, '{}', '`+sentinel+`')`)
	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{fixture.Root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	for _, tc := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"fingerprint", func(ctx context.Context) error {
			_, err := provider.Fingerprint(ctx, source)
			return err
		}},
		{"parse", func(ctx context.Context) error {
			_, err := provider.Parse(ctx, ParseRequest{Source: source})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(t.Context())
			assertDevinErrorRedacted(t, err, sentinel, fixture.DBPath, sessionID)
			require.ErrorContains(t, err, "scanning devin message_nodes")
		})
	}
}

func TestDevinMessageNodeQueryCancellation(t *testing.T) {
	fixture := newDevinTestFixture(t, devinSessionRow{ID: "session"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := listDevinMessageNodes(ctx, fixture.DBPath, "session")
	require.ErrorIs(t, err, context.Canceled)
}

func TestDevinProviderCompositeFingerprintStableAndRedacted(t *testing.T) {
	const sessionID = "session-fingerprint"
	dbPath, transcriptPath := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Stable title", WorkingDirectory: "/Users/alice/.config/devin/project", Model: "db-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209)), MetadataJSON: `{"token_hint":"redacted"}`}, `{"token":"secret-token-123","steps":[{"step_id":"step-1","source":"user","message":"hello"}]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	virtualPath := VirtualSourcePath(dbPath, sessionID)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	first, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	second, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, first, second)
	assert.Equal(t, virtualPath, first.Key)
	assert.NotZero(t, first.MTimeNS)
	assert.NotEmpty(t, first.Hash)
	assert.NotContains(t, first.Hash, "secret-token-123")
	assert.NotContains(t, first.Hash, "/Users/alice/.config/devin/project")
	assert.NotContains(t, first.Key, transcriptPath)
}

func TestDevinProviderFingerprintChangesWhenTranscriptChangesWithoutDBMetadataChange(t *testing.T) {
	const sessionID = "session-transcript-change"
	dbPath, transcriptPath := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Transcript change", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209))}, `{"steps":[{"step_id":"step-1","source":"user","message":"alpha"}]}`)
	root := filepath.Dir(filepath.Dir(dbPath))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	transcriptInfo, err := os.Stat(transcriptPath)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(transcriptPath, []byte(`{"steps":[{"step_id":"step-1","source":"user","message":"omega"}]}`), 0o644))
	require.NoError(t, os.Chtimes(transcriptPath, transcriptInfo.ModTime(), transcriptInfo.ModTime()))

	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, before.Key, after.Key)
	assert.Equal(t, before.MTimeNS, after.MTimeNS)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestDevinProviderFingerprintChangesWhenLastActivityChanges(t *testing.T) {
	const sessionID = "session-last-activity"
	dbPath, transcriptPath := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "DB change", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	// Keep filesystem timestamps older than the session activity so the
	// fingerprint change measures metadata, independent of filesystem timing.
	fileTime := time.Unix(1704103200, 0)
	require.NoError(t, os.Chtimes(dbPath, fileTime, fileTime))
	require.NoError(t, os.Chtimes(transcriptPath, fileTime, fileTime))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	execDevinTestSQL(t, dbPath, `UPDATE sessions SET last_activity_at = 1704103215 WHERE id = 'session-last-activity'`)
	require.NoError(t, os.Chtimes(dbPath, fileTime, fileTime))

	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, before.Key, after.Key)
	assert.Equal(t, int64(1704103209000000000), before.MTimeNS)
	assert.Equal(t, int64(1704103215000000000), after.MTimeNS)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestDevinProviderFingerprintChangesWhenWorkingDirectoryChanges(t *testing.T) {
	const sessionID = "session-cwd-change"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "CWD change", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	execDevinTestSQL(t, dbPath, `UPDATE sessions SET working_directory = '/tmp/renamed-app' WHERE id = 'session-cwd-change'`)

	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, before.Key, after.Key)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestDevinProviderFingerprintWithoutTranscriptUsesDBFreshnessOnly(t *testing.T) {
	const sessionID = "session-missing-transcript"
	dbPath, transcriptPath := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "DB only session", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	virtualPath := VirtualSourcePath(dbPath, sessionID)
	require.NoError(t, os.Remove(transcriptPath))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.NotZero(t, fingerprint.MTimeNS)
	assert.Zero(t, fingerprint.Size)
	assert.NotEmpty(t, fingerprint.Hash)
	assert.NotContains(t, fingerprint.Hash, transcriptPath)
}

func TestDevinProviderFingerprintWithoutTranscriptChangesWhenMessageNodesChange(t *testing.T) {
	const sessionID = "session-message-node-change"
	fixture := newDevinTestFixture(t,
		devinSessionRow{ID: sessionID, Title: "DB messages", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103200)), LastActivityAt: new(int64(1704103209))},
	)
	fixture.insertMessageNodes(t,
		devinSyntheticMessageNodeRow{SessionID: sessionID, NodeID: 1, ChatMessage: `{"role":"user","content":"alpha"}`, CreatedAt: 1704103201},
	)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{fixture.Root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	execDevinTestSQL(t, fixture.DBPath, `UPDATE message_nodes SET chat_message = '{"role":"user","content":"omega"}' WHERE session_id = 'session-message-node-change'`)

	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, before.Key, after.Key)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestDevinProviderFingerprintWithoutTranscriptChangesWhenMainChainChanges(t *testing.T) {
	const sessionID = "session-main-chain-change"
	fixture := newDevinTestFixture(t,
		devinSessionRow{
			ID:               sessionID,
			Title:            "DB messages",
			WorkingDirectory: "/tmp/app",
			Model:            "db-model",
			CreatedAt:        new(int64(1704103200)),
			LastActivityAt:   new(int64(1704103209)),
			MainChainID:      new(int64(2)),
		},
	)
	fixture.insertMessageNodes(t,
		devinSyntheticMessageNodeRow{SessionID: sessionID, NodeID: 1, ChatMessage: `{"role":"user","content":"question"}`, CreatedAt: 1704103201},
		devinSyntheticMessageNodeRow{SessionID: sessionID, NodeID: 2, ParentNodeID: new(int64(1)), ChatMessage: `{"role":"assistant","content":"first branch"}`, CreatedAt: 1704103205},
		devinSyntheticMessageNodeRow{SessionID: sessionID, NodeID: 3, ParentNodeID: new(int64(1)), ChatMessage: `{"role":"assistant","content":"second branch"}`, CreatedAt: 1704103205},
	)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{fixture.Root}})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	execDevinTestSQL(t, fixture.DBPath,
		`UPDATE sessions SET main_chain_id = 3 WHERE id = 'session-main-chain-change'`)
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	assert.Equal(t, before.Key, after.Key)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestDevinProviderRejectsInvalidStoredVirtualPaths(t *testing.T) {
	const sessionID = "session-123"
	fixture := newDevinTestFixture(t,
		devinSessionRow{ID: sessionID, Title: "Title", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))},
		devinSessionRow{ID: "session-999", Title: "Other", WorkingDirectory: "/tmp/other", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))},
	)
	fixture.writeTranscript(t, sessionID, `{"steps":[]}`)
	root := fixture.Root
	virtualPath := fixture.sessionVirtualPath(sessionID)
	otherPath := fixture.sessionVirtualPath("session-999")
	dbPath := fixture.DBPath

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, path := range []string{
		dbPath + "#",
		filepath.Join(root, "cli", "other.db") + "#" + sessionID,
		filepath.Join(root, devinDBFilename) + "#" + sessionID,
		filepath.Join(root, "cli", "nested", devinDBFilename) + "#" + sessionID,
	} {
		_, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
			StoredFilePath:     path,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.False(t, ok, "stored path %q", path)
	}

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		RawSessionID:       sessionID,
		StoredFilePath:     otherPath,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, source.DisplayPath)
}

func TestDevinProviderDedupesDuplicateRoots(t *testing.T) {
	const sessionID = "session-123"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Title", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root, root, filepath.Join(root, ".")}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
}

func TestDevinProviderDeletedRowFingerprintsTombstoneAndSkips(t *testing.T) {
	const sessionID = "session-123"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Title", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	virtualPath := VirtualSourcePath(dbPath, sessionID)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, source.DisplayPath)
	execDevinTestSQL(t, dbPath, `DELETE FROM sessions WHERE id = 'session-123'`)

	changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:              dbPath,
		EventKind:         "write",
		WatchRoot:         filepath.Join(root, "cli"),
		StoredSourcePaths: []string{virtualPath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), changed[0])
	require.NoError(t, err)
	assert.Equal(t, SourceFingerprint{Key: virtualPath}, fingerprint)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: changed[0]})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestDevinProviderHiddenRowFingerprintsTombstoneAndSkips(t *testing.T) {
	const sessionID = "session-hidden"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Title", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265)), Hidden: false}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	virtualPath := VirtualSourcePath(dbPath, sessionID)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, source.DisplayPath)
	execDevinTestSQL(t, dbPath, `UPDATE sessions SET hidden = 1 WHERE id = 'session-hidden'`)

	changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:              dbPath,
		EventKind:         "write",
		WatchRoot:         filepath.Join(root, "cli"),
		StoredSourcePaths: []string{virtualPath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), changed[0])
	require.NoError(t, err)
	assert.Equal(t, SourceFingerprint{Key: virtualPath}, fingerprint)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: changed[0]})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestDevinProviderCorruptTranscriptReturnsProviderError(t *testing.T) {
	const sessionID = "session-corrupt"
	dbPath, transcriptPath := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Corrupt transcript", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	require.NoError(t, os.WriteFile(transcriptPath, []byte(`{"secret":"token-123","steps":[`), 0o644))

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	assert.Empty(t, outcome.Results)
	assert.Empty(t, outcome.SourceErrors)
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid devin transcript")
	assert.NotContains(t, err.Error(), transcriptPath)
	assert.NotContains(t, err.Error(), sessionID)
	assert.NotContains(t, err.Error(), "token-123")
}

func TestDevinProviderIgnoresCredentialPathsAndRedactsSecretBearingErrors(t *testing.T) {
	const (
		sessionID      = "session-privacy"
		secretSentinel = "oauth-token-SYNTHETIC-SECRET-SENTINEL"
	)
	fixture := newDevinTestFixture(t,
		devinSessionRow{ID: sessionID, Title: "Privacy", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))},
	)
	transcriptPath := fixture.writeTranscript(t, sessionID, `{"api_key":"oauth-token-SYNTHETIC-SECRET-SENTINEL","steps":[`)

	secretRoot := filepath.Join(t.TempDir(), secretSentinel, "config", "mcp", "oauth", "devin-root")
	require.NoError(t, os.MkdirAll(filepath.Dir(secretRoot), 0o755))
	require.NoError(t, os.Rename(fixture.Root, secretRoot))

	dbPath := filepath.Join(secretRoot, "cli", devinDBFilename)
	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{secretRoot}})
	require.True(t, ok)

	for _, req := range []ChangedPathRequest{
		{
			Path:      filepath.Join(secretRoot, "cli", "config.json"),
			EventKind: "write",
			WatchRoot: filepath.Join(secretRoot, "cli"),
		},
		{
			Path:      filepath.Join(secretRoot, "cli", "mcp", "oauth", "credentials.db"),
			EventKind: "write",
			WatchRoot: filepath.Join(secretRoot, "cli"),
		},
		{
			Path:      filepath.Join(secretRoot, "cli", "mcp", "oauth", "token-cache.json"),
			EventKind: "write",
			WatchRoot: filepath.Join(secretRoot, "cli"),
		},
	} {
		changed, err := provider.SourcesForChangedPath(t.Context(), req)
		require.NoError(t, err)
		assert.Empty(t, changed, "%+v", req)
	}

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sessionID})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, VirtualSourcePath(dbPath, sessionID), source.DisplayPath)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	assert.Empty(t, outcome.Results)
	assert.Empty(t, outcome.SourceErrors)
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid devin transcript")
	assertDevinErrorRedacted(t, err,
		secretSentinel,
		"mcp/oauth",
		"config",
		"api_key",
		transcriptPath,
	)
}

func TestDevinProviderMissingDBSkipsAndPreservesSessions(t *testing.T) {
	const sessionID = "session-123"
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: sessionID, Title: "Title", WorkingDirectory: "/tmp/app", Model: "db-model", CreatedAt: new(int64(1704103199)), LastActivityAt: new(int64(1704103265))}, `{"steps":[]}`)
	root := filepath.Dir(filepath.Dir(dbPath))
	virtualPath := VirtualSourcePath(dbPath, sessionID)

	provider, ok := NewProvider(AgentDevin, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{StoredFilePath: virtualPath})
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, os.Remove(dbPath))
	changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:              dbPath,
		EventKind:         "remove",
		WatchRoot:         filepath.Join(root, "cli"),
		StoredSourcePaths: []string{virtualPath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, SourceFingerprint{Key: virtualPath}, fingerprint)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: changed[0]})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.False(t, outcome.ForceReplace)
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}
