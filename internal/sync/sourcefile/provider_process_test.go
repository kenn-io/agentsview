package sourcefile

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/piebald"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestProcessFileProviderSkipsStoredFreshSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncfixture.WriteForgeDB(t, root)
	virtualPath := dbPath + "#conv-001"
	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentForge: {root},
		},
		Machine: "devbox",
	})

	first := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentForge,
	})
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)
	written, _, failed, _ := processor.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{{
			Sess:         first.Results[0].Session,
			Msgs:         first.Results[0].Messages,
			UsageEvents:  first.Results[0].UsageEvents,
			ForceReplace: first.ForceReplace,
		}},
		sessionwrite.ModeDefault,
		false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	require.Empty(t, processor.Writer.SkipCache)

	second := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentForge,
	})

	require.NoError(t, second.Err)
	assert.True(t, second.Skip)
	assert.True(t, second.CacheSkip)
	assert.Equal(t, first.Mtime, second.Mtime)
	assert.Empty(t, second.Results)
}

func TestProcessFileProviderPiebaldVirtualSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "app.db")
	piebaldDB := syncfixture.OpenPiebaldDB(t, dbPath)
	syncfixture.SeedPiebaldChat(t, piebaldDB)
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPiebald: {root},
		},
		Machine: "devbox",
	})

	res := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  dbPath + "#42",
		Agent: parser.AgentPiebald,
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.True(t, res.ForceReplace)
	assert.NotZero(t, res.Mtime)
	assert.Equal(t, "piebald:42", res.Results[0].Session.ID)
	assert.Equal(t, parser.AgentPiebald, res.Results[0].Session.Agent)
	assert.Equal(t, "devbox", res.Results[0].Session.Machine)
	assert.Len(t, res.Results[0].Messages, 2)
}

// TestProcessFileProviderPiebaldSkipsStoredFreshSource verifies
// that a provider-authoritative Piebald chat whose stored fingerprint already
// matches is not reparsed on a repeat Process. Piebald keeps every chat in
// one app.db, but the provider fingerprint's mtime is the chat's own updated_at
// timestamp (see ListPiebaldSessionMeta), so an untouched chat has a stable
// per-session signal and skips on the DB-stored-fingerprint check. This mirrors
// the legacy syncPiebald/piebaldPendingSessionIDs skip and the Forge
// SkipsStoredFreshSource behavior; the in-memory skip cache stays empty.
func TestProcessFileProviderPiebaldSkipsStoredFreshSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "app.db")
	piebaldDB := syncfixture.OpenPiebaldDB(t, dbPath)
	syncfixture.SeedPiebaldChat(t, piebaldDB)
	virtualPath := dbPath + "#42"
	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPiebald: {root},
		},
		Machine: "devbox",
	})

	first := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentPiebald,
	})
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)
	written, _, failed, _ := processor.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{{
			Sess:         first.Results[0].Session,
			Msgs:         first.Results[0].Messages,
			UsageEvents:  first.Results[0].UsageEvents,
			ForceReplace: first.ForceReplace,
		}},
		sessionwrite.ModeDefault,
		false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	require.Empty(t, processor.Writer.SkipCache)

	second := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentPiebald,
	})

	require.NoError(t, second.Err)
	assert.True(t, second.Skip)
	assert.Equal(t, first.Mtime, second.Mtime)
	assert.Empty(t, second.Results)
}

func TestPrunePiebaldFailuresAfterAuthoritativeDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	otherRoot := t.TempDir()
	firstDB, _ := syncfixture.WriteProviderSource(t, root, "app.db")
	otherDB, _ := syncfixture.WriteProviderSource(t, otherRoot, "app.db")
	firstKey := parser.VirtualSourcePath(firstDB, "42")
	secondKey := parser.VirtualSourcePath(firstDB, "43")
	otherKey := parser.VirtualSourcePath(otherDB, "42")
	processor := &Processor{
		Writer: &sessionwrite.Writer{},

		PiebaldFailureMemo: map[string]PiebaldFailureMemoEntry{
			firstKey:  {},
			secondKey: {},
			otherKey:  {},
		},
	}

	processor.PrunePiebaldFailures(
		[]string{root}, map[string]struct{}{firstKey: {}},
	)

	assert.Contains(t, processor.PiebaldFailureMemo, firstKey)
	assert.NotContains(t, processor.PiebaldFailureMemo, secondKey)
	assert.Contains(t, processor.PiebaldFailureMemo, otherKey)
}

func TestPrunePiebaldFailuresDoesNotCrossNestedRoots(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o755))
	childDB, _ := syncfixture.WriteProviderSource(t, child, "app.db")
	childKey := parser.VirtualSourcePath(childDB, "42")
	processor := &Processor{
		Writer: &sessionwrite.Writer{},

		PiebaldFailureMemo: map[string]PiebaldFailureMemoEntry{childKey: {}},
	}

	processor.PrunePiebaldFailures([]string{parent}, map[string]struct{}{})

	assert.Contains(t, processor.PiebaldFailureMemo, childKey)
}

func TestPiebaldAuthoritativeRootsSkipUnverifiedStats(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing")
	blocked := filepath.Join(t.TempDir(), "blocked")
	present := filepath.Join(t.TempDir(), "present")
	stats := map[string]error{
		filepath.Join(missing, piebald.PiebaldDBFilename): os.ErrNotExist,
		filepath.Join(blocked, piebald.PiebaldDBFilename): errors.New("permission denied"),
		filepath.Join(present, piebald.PiebaldDBFilename): nil,
	}
	stat := func(path string) (os.FileInfo, error) {
		return nil, stats[path]
	}

	assert.Equal(t,
		[]string{missing, present},
		PiebaldAuthoritativeRoots([]string{missing, blocked, present}, stat),
	)
}

func TestPiebaldTransientFailureClassesAreNotMemoized(t *testing.T) {
	root := t.TempDir()
	dbPath, _ := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	source := syncfixture.PiebaldSource(virtualPath)
	identity, err := (&Processor{Writer: &sessionwrite.Writer{Stat: os.Stat}}).CapturePiebaldFailureIdentity(dbPath)
	require.NoError(t, err)
	pre := PiebaldFailureLookup{
		key:        virtualPath,
		identity:   identity,
		identityOK: true,
	}
	processor := &Processor{
		Writer: &sessionwrite.Writer{
			Stat: os.Stat,
		},

		PiebaldFailureMemo: make(map[string]PiebaldFailureMemoEntry),
	}
	for name, parseErr := range map[string]error{
		"canceled":  context.Canceled,
		"deadline":  context.DeadlineExceeded,
		"busy":      sqlite3.Error{Code: sqlite3.ErrBusy},
		"locked":    sqlite3.Error{Code: sqlite3.ErrLocked},
		"interrupt": sqlite3.Error{Code: sqlite3.ErrInterrupt},
		"io":        sqlite3.Error{Code: sqlite3.ErrIoErr},
		"full":      sqlite3.Error{Code: sqlite3.ErrFull},
		"nomem":     sqlite3.Error{Code: sqlite3.ErrNomem},
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, piebaldFailureIsTransient(t.Context(), parseErr))
			processor.RememberPiebaldParseFailure(
				t.Context(), source, pre, parseErr,
			)
			assert.Empty(t, processor.PiebaldFailureMemo)
		})
	}
}

func TestProcessFileProviderWarpVirtualSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "warp.sqlite")
	warpDB := openProcessProviderWarpDB(t, dbPath)
	seedProcessProviderWarpConversation(t, warpDB)
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWarp: {root},
		},
		Machine: "devbox",
	})

	res := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  dbPath + "#conv-001",
		Agent: parser.AgentWarp,
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.True(t, res.ForceReplace)
	assert.NotZero(t, res.Mtime)
	assert.Equal(t, "warp:conv-001", res.Results[0].Session.ID)
	assert.Equal(t, parser.AgentWarp, res.Results[0].Session.Agent)
	assert.Equal(t, "devbox", res.Results[0].Session.Machine)
	assert.NotEmpty(t, res.Results[0].Messages)
}

func TestProcessFileUsesProviderDBBackedFamily(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{
		parser.AgentCrush,
		parser.AgentForge,
		parser.AgentGoose,
		parser.AgentPiebald,
		parser.AgentWarp,
		parser.AgentZCode,
	} {
		assert.True(t, ProcessFileUsesProvider(agent), agent)
	}
	assert.False(t, ProcessFileUsesProvider(parser.AgentClaude))
}

func TestProcessFileClaudeCachedSourceWithoutStoredSessionSkipsParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "noninteractive.jsonl")
	fingerprint.Hash = "unchanged-content"
	source := syncfixture.FixtureSource(sourcePath)
	source.Provider = parser.AgentClaude
	provider := syncfixture.NewFixtureProvider(
		source,
		fingerprint,
		parser.ParseOutcome{ResultSetComplete: true},
	)
	provider.Def.Type = parser.AgentClaude
	provider.Def.IDPrefix = "claude:"
	provider.Caps.Sync = parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey:           true,
		FingerprintHashRequiredForFreshness: true,
		SkipCacheFreshWithoutStoredRow:      true,
	}
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine:           "devbox",
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	processor.Writer.CacheSkip(ProviderProcessCacheKey(
		parser.DiscoveredFile{Path: sourcePath, Agent: parser.AgentClaude},
		source, fingerprint, provider.Capabilities().Sync,
	), fingerprint.MTimeNS)

	res := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentClaude,
	})

	require.NoError(t, res.Err)
	assert.True(t, res.Skip)
	assert.Equal(t, []string{"find-source", "fingerprint"}, provider.Calls)
	assert.Empty(t, provider.ParseRequests)
}

func TestProcessFileRowlessCachedSourceChangedHashReparses(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sourcePath, fingerprint := syncfixture.WriteProviderSource(
				t, root, "became-interactive.jsonl",
			)
			fingerprint.Hash = "new-valid-content"
			source := syncfixture.FixtureSource(sourcePath)
			source.Provider = agent
			provider := syncfixture.NewFixtureProvider(
				source,
				fingerprint,
				parser.ParseOutcome{
					Results: []parser.ParseResultOutcome{{
						Result: syncfixture.FixtureResult(
							string(agent)+":valid", agent, "fixture-project",
							sourcePath, fingerprint,
						),
						DataVersion: parser.DataVersionCurrent,
					}},
					ResultSetComplete: true,
				},
			)
			provider.Def.Type = agent
			provider.Def.IDPrefix = string(agent) + ":"
			provider.Caps.Sync = parser.ProviderSyncSemantics{
				FingerprintHashInCacheKey:           true,
				FingerprintHashRequiredForFreshness: true,
				SkipCacheFreshWithoutStoredRow:      true,
			}
			processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "devbox",
				ProviderFactories: []parser.ProviderFactory{
					syncfixture.FixtureFactory{Provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					agent: parser.ProviderMigrationProviderAuthoritative,
				},
			})
			oldFingerprint := fingerprint
			oldFingerprint.Hash = "old-ignored-content"
			oldKey := ProviderProcessCacheKey(
				parser.DiscoveredFile{Path: sourcePath, Agent: agent},
				source, oldFingerprint, provider.Capabilities().Sync,
			)
			processor.Writer.CacheSkip(oldKey, fingerprint.MTimeNS)

			res := processor.Process(t.Context(), parser.DiscoveredFile{
				Path: sourcePath, Agent: agent,
			})

			require.NoError(t, res.Err)
			assert.False(t, res.Skip)
			assert.Equal(t, []string{"find-source", "fingerprint", "parse"}, provider.Calls)
			require.Len(t, provider.ParseRequests, 1)
		})
	}
}

func TestProcessFileClaudeCachedStoredSessionChangedHashReparses(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "stored.jsonl")
	fingerprint.Hash = "new-content"
	source := syncfixture.FixtureSource(sourcePath)
	source.Provider = parser.AgentClaude
	provider := syncfixture.NewFixtureProvider(
		source,
		fingerprint,
		parser.ParseOutcome{ResultSetComplete: true},
	)
	provider.Def.Type = parser.AgentClaude
	provider.Def.IDPrefix = "claude:"
	provider.Caps.Sync = parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey:           true,
		FingerprintHashRequiredForFreshness: true,
		SkipCacheFreshWithoutStoredRow:      true,
	}
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine:           "devbox",
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	stored := syncfixture.FixtureResult(
		"claude:stored",
		parser.AgentClaude,
		"fixture-project",
		sourcePath,
		fingerprint,
	)
	stored.Session.File.Hash = "old-content"
	written, _, failed, _ := processor.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{{Sess: stored.Session, Msgs: stored.Messages}},
		sessionwrite.ModeDefault,
		false,
	)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	processor.Writer.CacheSkip(source.FingerprintKey, fingerprint.MTimeNS)

	res := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentClaude,
	})

	require.NoError(t, res.Err)
	assert.False(t, res.Skip)
	assert.Equal(t, []string{"find-source", "fingerprint", "parse"}, provider.Calls)
	require.Len(t, provider.ParseRequests, 1)
}

func TestProcessFileProviderDevinSameSizeSameMtimeTranscriptRewriteReparses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		seedCache bool
		freshSync bool
	}{
		{name: "skip cache", seedCache: true},
		{name: "db freshness", freshSync: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath, transcriptPath := syncfixture.WriteDevinFixture(
				t,
				root,
				"session-same-mtime",
				"Initial reply",
				1700000000,
				1700000005,
			)
			virtualPath := parser.VirtualSourcePath(dbPath, "session-same-mtime")
			database := dbtest.OpenTestDB(t)
			processor := newTestProcessor(t, database, testConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentDevin: {root},
				},
				Machine: "devbox",
			})

			first := processor.Process(t.Context(), parser.DiscoveredFile{
				Path:  virtualPath,
				Agent: parser.AgentDevin,
			})
			require.NoError(t, first.Err)
			require.Len(t, first.Results, 1)
			require.Len(t, first.Results[0].Messages, 2)
			assert.Equal(t, "Initial reply", first.Results[0].Messages[1].Content)
			initialMtime := first.Results[0].Session.File.Mtime
			initialHash := first.Results[0].Session.File.Hash
			require.NotZero(t, initialMtime)
			require.NotEmpty(t, initialHash)

			written, _, failed, _ := processor.Writer.WriteBatch(
				[]sessionwrite.PendingWrite{{
					Sess:         first.Results[0].Session,
					Msgs:         first.Results[0].Messages,
					UsageEvents:  first.Results[0].UsageEvents,
					ForceReplace: first.ForceReplace,
				}},
				sessionwrite.ModeDefault,
				false,
			)
			require.Equal(t, 0, failed)
			require.Equal(t, 1, written)

			infoBefore, err := os.Stat(transcriptPath)
			require.NoError(t, err)
			syncfixture.WriteDevinTranscript(t, transcriptPath, "Changed reply")
			initialTime := time.Unix(0, initialMtime)
			require.NoError(t, os.Chtimes(transcriptPath, initialTime, initialTime))
			infoAfter, err := os.Stat(transcriptPath)
			require.NoError(t, err)
			require.Equal(t, infoBefore.Size(), infoAfter.Size(),
				"test must keep size stable so hash is the only freshness signal")

			if tt.seedCache {
				processor.Writer.CacheSkip(virtualPath, initialMtime)
			}
			if tt.freshSync {
				processor = newTestProcessor(t, database, testConfig{
					AgentDirs: map[parser.AgentType][]string{
						parser.AgentDevin: {root},
					},
					Machine: "devbox",
				})
			}

			second := processor.Process(t.Context(), parser.DiscoveredFile{
				Path:  virtualPath,
				Agent: parser.AgentDevin,
			})
			require.NoError(t, second.Err)
			assert.False(t, second.Skip)
			require.Len(t, second.Results, 1)
			require.Len(t, second.Results[0].Messages, 2)
			assert.Equal(t, "Changed reply", second.Results[0].Messages[1].Content)
			assert.NotEqual(t, initialHash, second.Results[0].Session.File.Hash)
		})
	}
}

func TestProcessFileProviderDevinRepeatedHashRewriteIgnoresStaleHashedCache(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, transcriptPath := syncfixture.WriteDevinFixture(
		t,
		root,
		"session-repeated-hash",
		"Initial reply",
		1700000000,
		1700000005,
	)
	virtualPath := parser.VirtualSourcePath(dbPath, "session-repeated-hash")
	file := parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentDevin,
	}
	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDevin: {root},
		},
		Machine: "devbox",
	})

	first := processor.Process(t.Context(), file)
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)
	require.Len(t, first.Results[0].Messages, 2)
	assert.Equal(t, "Initial reply", first.Results[0].Messages[1].Content)
	initialMtime := first.Results[0].Session.File.Mtime
	initialHash := first.Results[0].Session.File.Hash
	require.NotZero(t, initialMtime)
	require.NotEmpty(t, initialHash)
	require.Contains(t, first.CacheKey, "?source_hash="+initialHash)
	writeProcessProviderDevinResult(t, processor, first)

	processor.Writer.CacheSkip(first.CacheKey, initialMtime)

	syncfixture.WriteDevinTranscript(t, transcriptPath, "Changed reply")
	initialTime := time.Unix(0, initialMtime)
	require.NoError(t, os.Chtimes(transcriptPath, initialTime, initialTime))
	second := processor.Process(t.Context(), file)
	require.NoError(t, second.Err)
	assert.False(t, second.Skip)
	require.Len(t, second.Results, 1)
	require.Len(t, second.Results[0].Messages, 2)
	assert.Equal(t, "Changed reply", second.Results[0].Messages[1].Content)
	changedHash := second.Results[0].Session.File.Hash
	require.NotEmpty(t, changedHash)
	require.NotEqual(t, initialHash, changedHash)
	require.Contains(t, second.CacheKey, "?source_hash="+changedHash)
	writeProcessProviderDevinResult(t, processor, second)
	processor.ClearSkip(t.Context(), second.CacheKey)

	syncfixture.WriteDevinTranscript(t, transcriptPath, "Initial reply")
	require.NoError(t, os.Chtimes(transcriptPath, initialTime, initialTime))

	third := processor.Process(t.Context(), file)
	require.NoError(t, third.Err)
	assert.False(t, third.Skip)
	require.Len(t, third.Results, 1)
	require.Len(t, third.Results[0].Messages, 2)
	assert.Equal(t, "Initial reply", third.Results[0].Messages[1].Content)
	assert.Equal(t, initialHash, third.Results[0].Session.File.Hash)
}

func writeProcessProviderDevinResult(
	t *testing.T,
	processor *Processor,
	result Result,
) {
	t.Helper()

	require.Len(t, result.Results, 1)
	written, _, failed, _ := processor.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{{
			Sess:         result.Results[0].Session,
			Msgs:         result.Results[0].Messages,
			UsageEvents:  result.Results[0].UsageEvents,
			ForceReplace: result.ForceReplace,
		}},
		sessionwrite.ModeDefault,
		false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
}

func openProcessProviderWarpDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	_, err = database.ExecContext(t.Context(), `
		CREATE TABLE agent_conversations (
			id INTEGER PRIMARY KEY NOT NULL,
			conversation_id TEXT NOT NULL,
			conversation_data TEXT NOT NULL,
			last_modified_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE UNIQUE INDEX ux_agent_conversations_conversation_id
			ON agent_conversations (conversation_id);

		CREATE TABLE ai_queries (
			id INTEGER PRIMARY KEY NOT NULL,
			exchange_id TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			start_ts DATETIME NOT NULL,
			input TEXT NOT NULL,
			working_directory TEXT,
			output_status TEXT NOT NULL,
			model_id TEXT NOT NULL DEFAULT '',
			planning_model_id TEXT NOT NULL DEFAULT '',
			coding_model_id TEXT NOT NULL DEFAULT ''
		);
		CREATE UNIQUE INDEX ux_ai_queries_exchange_id
			ON ai_queries(exchange_id);
	`)
	require.NoError(t, err)
	return database
}

func seedProcessProviderWarpConversation(t *testing.T, database *sql.DB) {
	t.Helper()
	syncfixture.MustExec(t, database,
		`INSERT INTO agent_conversations
			(conversation_id, conversation_data, last_modified_at)
		 VALUES (?, ?, ?)`,
		"conv-001",
		`{
			"conversation_usage_metadata":{
				"token_usage":[
					{"model_id":"Claude Opus 4","warp_tokens":1000,"byok_tokens":0}
				]
			}
		}`,
		"2026-04-07 10:00:00",
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO ai_queries
			(exchange_id, conversation_id, start_ts, input, working_directory,
			 output_status, model_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"ex-001",
		"conv-001",
		"2026-04-07 09:50:00.000000",
		`[{"Query":{"text":"Use the provider parser.","context":[]}}]`,
		"/repo/app",
		`"Completed"`,
		"auto-genius",
	)
}
