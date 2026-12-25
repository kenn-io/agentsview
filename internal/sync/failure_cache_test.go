package sync

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProviderParseFailureIsCachedUntilSourceChanges(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "sticky-failure"

	_, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	assert.True(t, first.cacheFailure)
	engine.failures.Record(first.failureCacheKey, first.failureIdentity)

	second := engine.processFile(t.Context(), file)
	require.NoError(t, second.err)
	assert.True(t, second.skip)
	assert.True(t, second.cachedFailure)
	assert.Equal(t, int32(1), provider.parseCalls.Load())

	updated := info.ModTime().Add(time.Second)
	require.NoError(t, os.Chtimes(path, updated, updated))
	provider.fingerprint.MTimeNS = updated.UnixNano()
	third := engine.processFile(t.Context(), file)
	require.Error(t, third.err)
	assert.False(t, third.cachedFailure)
	assert.Equal(t, int32(2), provider.parseCalls.Load())

	engine.failures.Record(third.failureCacheKey, third.failureIdentity)
	file.ForceParse = true
	forced := engine.processFile(t.Context(), file)
	require.Error(t, forced.err)
	assert.False(t, forced.cachedFailure)
	assert.Equal(t, int32(3), provider.parseCalls.Load())
}

func TestAiderParseFailureDoesNotUseMtimeFailureCache(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = parser.AgentAider

	_, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	assert.False(t, first.cacheFailure)
	if first.cacheFailure {
		engine.failures.Record(first.failureCacheKey, first.failureIdentity)
	}

	mtime := info.ModTime()
	provider.parseErr = nil
	require.NoError(t, os.WriteFile(path, []byte("rewritten"), 0o600))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	second := engine.processFile(t.Context(), file)
	require.NoError(t, second.err)
	assert.False(t, second.cachedFailure)
	assert.Equal(t, int32(2), provider.parseCalls.Load())
}

func TestChangedPathSyncPersistsProviderFailure(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "changed-path-failure"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")

	require.Error(t, engine.SyncPathsContext(t.Context(), []string{path}))
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Equal(t, db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
		persisted[providerAgentSkipCacheKey(path, agent)])
}

func TestFailedReconciliationPersistsProviderFailure(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "reconcile-failure"

	database, engine, provider, root, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")

	require.Error(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	assert.Equal(t, int32(1), provider.parseCalls.Load())
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Equal(t, db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
		persisted[providerAgentSkipCacheKey(path, agent)])
}

func TestSyncSingleSessionPersistsProviderFailure(t *testing.T) {
	t.Parallel()
	const sessionID = "single-session-failure"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, parser.AgentClaude, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{}
		},
	)
	provider.allowFindSource = true
	seedActiveBaselineSource(t, database, parser.AgentClaude, sessionID, path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")

	require.Error(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Equal(t, db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
		persisted[providerAgentSkipCacheKey(path, parser.AgentClaude)])
}

func TestCanceledSyncSingleSessionDoesNotPersistProviderFailure(t *testing.T) {
	t.Parallel()
	const sessionID = "single-session-canceled-failure"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, parser.AgentClaude, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{}
		},
	)
	provider.allowFindSource = true
	seedActiveBaselineSource(t, database, parser.AgentClaude, sessionID, path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")

	ctx, cancel := context.WithCancel(t.Context())
	provider.parseCancel = cancel
	require.Error(t, engine.SyncSingleSessionContext(ctx, sessionID))
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)
	assert.False(t, engine.failures.Check(
		providerAgentSkipCacheKey(path, parser.AgentClaude),
		db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
	), "a canceled pass must not record a failure")
}

func TestMissingSourceFailureIsCachedUntilSourceAppears(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "missing-failure"

	_, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{ResultSetComplete: true}
		},
	)
	require.NoError(t, os.Remove(path))
	provider.fingerprintErr = os.ErrNotExist
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	assert.True(t, first.failureIdentity.Missing)
	engine.failures.Record(first.failureCacheKey, first.failureIdentity)

	second := engine.processFile(t.Context(), file)
	require.NoError(t, second.err)
	assert.True(t, second.skip)
	assert.True(t, second.cachedFailure)
	assert.Equal(t, int32(0), provider.parseCalls.Load())

	file.ForceParse = true
	forced := engine.processFile(t.Context(), file)
	require.Error(t, forced.err)
	assert.False(t, forced.cachedFailure)
	file.ForceParse = false

	require.NoError(t, os.WriteFile(path, []byte("source"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprintErr = nil
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	third := engine.processFile(t.Context(), file)
	require.NoError(t, third.err)
	assert.False(t, third.cachedFailure)
	assert.Equal(t, int32(1), provider.parseCalls.Load())
}

func TestPersistedSourceFailureSuppressesParseAfterRestart(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "persisted-failure"

	database, engine, provider, root, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("persistent malformed source")
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	engine.failures.Record(first.failureCacheKey, first.failureIdentity)
	engine.flushFailureCache(t.Context())

	restarted := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(restarted.Close)

	second := restarted.processFile(t.Context(), file)
	require.NoError(t, second.err)
	assert.True(t, second.skip)
	assert.True(t, second.cachedFailure)
	assert.Equal(t, int32(1), provider.parseCalls.Load())
}

func TestTransientProviderFailureDoesNotUseFailureCache(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "transient-failure"

	_, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("temporary scan failure")
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	assert.False(t, first.cacheFailure)
	second := engine.processFile(t.Context(), file)
	require.Error(t, second.err)
	assert.False(t, second.cachedFailure)
	assert.Equal(t, int32(2), provider.parseCalls.Load())
}

func TestCompositeProviderFailureBypassesFailureCache(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "composite-failure"

	_, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	provider.Caps.Source.CompositeFingerprint = parser.CapabilitySupported
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	assert.False(t, first.cacheFailure)
	second := engine.processFile(t.Context(), file)
	require.Error(t, second.err)
	assert.False(t, second.cachedFailure)
	assert.Equal(t, int32(2), provider.parseCalls.Load())
}

func TestFailureCacheBypassesStaleDataVersion(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "stale-failure"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	seedActiveBaselineSource(t, database, agent, "stale-failure", path)
	require.NoError(t, database.SetSessionDataVersion(
		t.Context(), "stale-failure", db.CurrentDataVersion()-1,
	))
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")
	file := parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	}

	first := engine.processFile(t.Context(), file)
	require.Error(t, first.err)
	require.True(t, first.cacheFailure)
	engine.failures.Record(first.failureCacheKey, first.failureIdentity)

	second := engine.processFile(t.Context(), file)
	require.Error(t, second.err)
	assert.False(t, second.cachedFailure)
	assert.Equal(t, int32(2), provider.parseCalls.Load())
}

func TestSourceParseFailureCacheableClassifiesTransientErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "malformed", err: errors.New("malformed source"), want: true},
		{name: "permission", err: errors.New("permission denied"), want: false},
		{name: "scan", err: errors.New("temporary scan failure"), want: false},
		{name: "locked", err: errors.New("database is locked"), want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, sourceParseFailureCacheable(test.err))
		})
	}
}

// A resync is how a parser upgrade reaches sources that never produced a
// session row, so it must retry sources that failed under the old parser.
func TestResyncRetriesCachedSourceFailure(t *testing.T) {
	t.Parallel()
	engine, database, provider, _, path := newResyncFailureEngine(t)
	info, err := os.Stat(path)
	require.NoError(t, err)
	engine.failures.Record(
		providerAgentSkipCacheKey(path, provider.Def.Type),
		db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
	)
	engine.flushFailureCache(t.Context())
	parsed := provider.parseCalls.Load()

	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assert.Equal(t, parsed+1, provider.parseCalls.Load())
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)
}

// After a worker resync is discarded, the parent still holds the old failure
// cache. Resetting it before the incremental catch-up retries sources that
// failed under the previous parser, matching in-process resync abort.
func TestResetFailureCacheRetriesCachedSourceFailure(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "reset-failure"

	database, engine, provider, root, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{ResultSetComplete: true}
		},
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	engine.failures.Record(
		providerAgentSkipCacheKey(path, agent),
		db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
	)
	engine.flushFailureCache(t.Context())

	engine.ResetFailureCache(t.Context())

	retried := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	})
	require.NoError(t, retried.err)
	assert.Equal(t, int32(1), provider.parseCalls.Load())
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)

	restarted := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(restarted.Close)
	afterRestart := restarted.processFile(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	})
	require.NoError(t, afterRestart.err)
	assert.False(t, afterRestart.cachedFailure)
	assert.Equal(t, int32(2), provider.parseCalls.Load())
}

func TestWatcherOverflowRetriesCachedSourceFailure(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "overflow-failure"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{ResultSetComplete: true}
		},
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	engine.failures.Record(
		providerAgentSkipCacheKey(path, agent),
		db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
	)
	engine.flushFailureCache(t.Context())

	engine.clearWatcherOverflowCaches(t.Context())

	retried := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: agent,
		ProviderSource: provider.source, ProviderProcess: true,
	})
	require.NoError(t, retried.err)
	assert.Equal(t, int32(1), provider.parseCalls.Load())
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)
}

func TestSuccessfulSingleSessionRefreshForgetsFailureDurably(t *testing.T) {
	t.Parallel()
	const sessionID = "single-session-recovered"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, parser.AgentClaude, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{ResultSetComplete: true}
		},
	)
	provider.allowFindSource = true
	seedActiveBaselineSource(t, database, parser.AgentClaude, sessionID, path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	provider.parseErr = errors.New("malformed source")
	require.Error(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	require.Len(t, persisted, 1)

	provider.parseErr = nil
	require.NoError(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
	persisted, err = database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)
}

// An epoch mtime is a real value, so an absent marker must not match it.
func TestClaudeRowlessFreshnessRequiresMarkerForEpochMtime(t *testing.T) {
	t.Parallel()
	_, engine, _, _, path := newChangedPathOutcomeEngine(
		t, parser.AgentClaude, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{}
		},
	)
	assert.False(t, engine.claudeRowlessFreshnessMarked(path, path, "hash", 0))
}

func TestFailureCacheRealProviders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent                parser.AgentType
		path, first, changed string
	}{
		{parser.AgentGemini, "tmp/project/chats/session-broken.json", `{"messages": invalid}`, `{"messages": broken!}`},
		{parser.AgentCline, "data/sessions/session-1/session-1.json", `[]`, `42`},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.first), 0o600))
			database := openTestDB(t)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local"}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Error(t, engine.SyncPathsContext(t.Context(), []string{path}))
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			restarted := NewEngine(t.Context(), database, cfg)
			t.Cleanup(restarted.Close)
			require.NoError(t, restarted.SyncPathsContext(t.Context(), []string{path}))
			info, err := os.Stat(path)
			require.NoError(t, err)
			// A different malformed payload at the same mtime must be attempted again.
			require.NoError(t, os.WriteFile(path, []byte(tc.changed), 0o600))
			require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
			require.Error(t, restarted.SyncPathsContext(t.Context(), []string{path}))
			require.NoError(t, restarted.SyncPathsContext(t.Context(), []string{path}))
		})
	}
}

func TestSingleSessionTransientFailureForgetsCachedFailure(t *testing.T) {
	t.Parallel()
	database, engine, provider, _, path := newChangedPathOutcomeEngine(t, parser.AgentClaude,
		func(string) parser.ParseOutcome { return parser.ParseOutcome{} })
	provider.allowFindSource = true
	seedActiveBaselineSource(t, database, parser.AgentClaude, "refresh-failure", path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{Key: path, MTimeNS: info.ModTime().UnixNano()}
	provider.parseErr = errors.New("malformed source")
	require.Error(t, engine.SyncSingleSessionContext(t.Context(), "refresh-failure"))
	provider.parseErr = errors.New("temporary read failure")
	require.Error(t, engine.SyncSingleSessionContext(t.Context(), "refresh-failure"))
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)
}

func TestChangedPathTombstoneForgetsCachedFailure(t *testing.T) {
	t.Parallel()
	database, engine, provider, _, path := newChangedPathOutcomeEngine(t, parser.AgentClaude,
		func(string) parser.ParseOutcome { return parser.ParseOutcome{} })
	seedActiveBaselineSource(t, database, parser.AgentClaude, "deleted-failure", path)
	require.NoError(t, database.BaselineActiveSessionSourcePaths(t.Context(), "local", []db.SessionSourcePath{{Agent: string(parser.AgentClaude), FilePath: path}}))
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{Key: path, MTimeNS: info.ModTime().UnixNano()}
	provider.parseErr = errors.New("malformed source")
	require.Error(t, engine.SyncPathsContext(t.Context(), []string{path}))
	require.NoError(t, os.Remove(path))
	provider.source = nil
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, persisted)
	session, err := database.GetSessionFull(t.Context(), "deleted-failure")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt)
}

func TestFailureCacheClearAcceptsPathAndProcessKey(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, suffix string }{
		{"bare", ""},
		{"hashed", "?agent=clear-failure?source_hash=abc"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, engine, provider, _, path := newChangedPathOutcomeEngine(t, "clear-failure",
				func(string) parser.ParseOutcome { return parser.ParseOutcome{} })
			info, err := os.Stat(path)
			require.NoError(t, err)
			provider.fingerprint = parser.SourceFingerprint{Key: path, MTimeNS: info.ModTime().UnixNano()}
			provider.parseErr = errors.New("malformed source")
			first := engine.processFile(t.Context(), parser.DiscoveredFile{Path: path, Agent: "clear-failure", ProviderSource: provider.source, ProviderProcess: true})
			require.Error(t, first.err)
			require.True(t, first.cacheFailure)
			engine.failures.Record(first.failureCacheKey, first.failureIdentity)
			engine.clearSkipInMemory(path + test.suffix)
			second := engine.processFile(t.Context(), parser.DiscoveredFile{Path: path, Agent: "clear-failure", ProviderSource: provider.source, ProviderProcess: true})
			require.Error(t, second.err)
			assert.Equal(t, int32(2), provider.parseCalls.Load())
		})
	}
}

func TestFailureCacheKeepsPreParseIdentity(t *testing.T) {
	t.Parallel()
	_, engine, provider, _, path := newChangedPathOutcomeEngine(t, "append-failure",
		func(string) parser.ParseOutcome { return parser.ParseOutcome{} })
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{Key: path, MTimeNS: info.ModTime().UnixNano()}
	provider.parseErr = errors.New("malformed source")
	started, release := make(chan struct{}, 1), make(chan struct{})
	provider.parseStarted, provider.parseRelease = started, release
	result := make(chan processResult, 1)
	file := parser.DiscoveredFile{Path: path, Agent: "append-failure", ProviderSource: provider.source, ProviderProcess: true}
	go func() { result <- engine.processFile(t.Context(), file) }()
	<-started
	updated := info.ModTime().Add(time.Second)
	require.NoError(t, os.Chtimes(path, updated, updated))
	close(release)
	first := <-result
	require.Error(t, first.err)
	engine.failures.Record(first.failureCacheKey, first.failureIdentity)
	provider.fingerprint.MTimeNS = updated.UnixNano()
	second := engine.processFile(t.Context(), file)
	require.Error(t, second.err)
	assert.Equal(t, int32(2), provider.parseCalls.Load())
}

func TestFailureClassifierIgnoresSourcePath(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path, message string
		want          bool
	}{
		{"/code/api/orders/session.json", "malformed source", true},
		{"/code/decode/session.json", "failed", false},
		{"/code/parse/session.json", "permission denied", false},
	} {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, sourceParseFailureCacheable(fmt.Errorf("%s: %s", test.path, test.message), test.path))
		})
	}
}

// Schema repair must invalidate a cached failure even without a chat timestamp change.
func TestFailureCachePiebaldSchemaRepair(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"changed-path", "full-sync"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "app.db")
			sourceDB, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sourceDB.Close()) })
			_, err = sourceDB.ExecContext(t.Context(), `
    PRAGMA journal_mode=WAL;
    CREATE TABLE chats (id INTEGER PRIMARY KEY, title TEXT, created_at TEXT,
     updated_at TEXT, is_deleted INTEGER, message_count INTEGER,
     branch_name TEXT, project_id INTEGER);
    CREATE TABLE projects (id INTEGER PRIMARY KEY, directory TEXT, name TEXT);
    INSERT INTO chats VALUES (42, 'broken', '2026-01-01', '2026-01-01', 0, 1, '', NULL);
   `)
			require.NoError(t, err)
			database := openTestDB(t)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPiebald: {root}}, Machine: "local"}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			run := func(e *Engine) bool {
				if mode == "full-sync" {
					stats := e.SyncAll(t.Context(), nil)
					return stats.ProcessingComplete()
				}
				return e.SyncPathsContext(t.Context(), []string{path}) == nil
			}
			require.False(t, run(engine))
			require.True(t, run(engine), "unchanged schema failure must stop failing the pass")
			replay := engine.SyncAllForceParseAfterCache(t.Context(), nil)
			require.True(t, replay.ProcessingComplete(), "remote replay must keep cached failures suppressed")
			restarted := NewEngine(t.Context(), database, cfg)
			t.Cleanup(restarted.Close)
			require.True(t, run(restarted), "failure must survive restart")
			// Repair only the schema; the chat timestamp remains unchanged. The next
			// attempted parse reaches the still-missing messages table and must fail.
			_, err = sourceDB.ExecContext(t.Context(), `ALTER TABLE chats ADD COLUMN worktree_path TEXT`)
			require.NoError(t, err)
			require.False(t, run(restarted), "a WAL-only schema repair must invalidate the cached failure")
		})
	}
}

func TestAbortedContributorKeepsSourceFailures(t *testing.T) {
	t.Parallel()
	parent, database, _ := newResyncSplitEngine(t)
	_, _, provider, contributorRoot, path := newChangedPathOutcomeEngine(t, "contributor-failure",
		func(string) parser.ParseOutcome { return parser.ParseOutcome{} })
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{Key: path, MTimeNS: info.ModTime().UnixNano()}
	provider.allowDiscover = true
	provider.parseErr = errors.New("malformed source")
	cfg := EngineConfig{
		AgentDirs: map[parser.AgentType][]string{provider.Def.Type: {contributorRoot}}, Machine: "remote",
		ProviderFactories:      []parser.ProviderFactory{directStreamingFactory{provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{provider.Def.Type: parser.ProviderMigrationProviderAuthoritative},
	}
	stats, err := parent.ResyncAllWithOptions(t.Context(), nil, RebuildOptions{
		Contributors: []RebuildContributor{{Name: "remote", Config: cfg}},
	})
	require.NoError(t, err)
	require.True(t, stats.Aborted)
	persisted, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	require.Contains(t, persisted, providerAgentSkipCacheKey(path, provider.Def.Type))
	restarted := NewEngine(t.Context(), database, cfg)
	t.Cleanup(restarted.Close)
	parsed := provider.parseCalls.Load()
	next := restarted.SyncAll(t.Context(), nil)
	require.True(t, next.ProcessingComplete())
	assert.Equal(t, parsed, provider.parseCalls.Load())
}

func TestFailureClassifierIgnoresCompanionPath(t *testing.T) {
	t.Parallel()
	var value struct{}
	err := json.Unmarshal([]byte(`{"broken":?}`), &value)
	require.Error(t, err)
	assert.True(t, sourceParseFailureCacheable(
		fmt.Errorf("decode metadata /data/incomplete/session.json: %w", err),
		"/data/incomplete/session.jsonl",
	))
}

func TestFailureCacheMissingGrokSummary(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "project", "session-1", "summary.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	files := requireClassifyProviderChangedPath(t, engine, path)
	require.Len(t, files, 1)
	// A queued source can disappear after discovery and before its worker runs.
	require.NoError(t, os.Remove(path))
	run := func() SyncStats {
		return engine.collectAndBatch(t.Context(), engine.startWorkers(t.Context(), files),
			len(files), len(files), nil, syncWriteDefault)
	}
	first := run()
	require.Equal(t, 1, first.Failed)
	cached := run()
	require.True(t, cached.ProcessingComplete())
	require.Equal(t, 1, cached.Skipped)
	require.NoError(t, os.WriteFile(path, []byte(`{"broken":?}`), 0o600))
	recreated := run()
	require.Equal(t, 1, recreated.Failed, "creating the summary must invalidate the missing-file entry")
	cached = run()
	require.True(t, cached.ProcessingComplete())
}

func TestCachedOpenCodeFailureDoesNotVerifyContainer(t *testing.T) {
	t.Parallel()
	schema, err := os.ReadFile("../parser/testdata/opencode_v2/beta.sql")
	require.NoError(t, err)
	root := t.TempDir()
	source, err := sql.Open("sqlite3", filepath.Join(root, "opencode.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	_, err = source.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	archive := openTestDB(t)
	cfg := EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
		Machine:   "local", DisableFilesystemProjectDiscovery: true,
	}
	first := NewEngine(t.Context(), archive, cfg)
	initial := first.SyncAll(t.Context(), nil)
	first.Close()
	require.True(t, initial.ProcessingComplete())
	const sessionID = "ses_f78f36bd6ffeTXo4UWv9dIETyI"
	_, err = source.ExecContext(t.Context(),
		`UPDATE session_message SET data = '!', time_updated = 1900000000000 WHERE session_id = ? AND type = 'user'`, sessionID)
	require.NoError(t, err)
	// Clear recent verification so the corrupt child exercises failure caching.
	require.NoError(t, archive.DeleteSyncStateByPrefix(t.Context(), sqliteContainerSyncStatePrefix))
	engine := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(engine.Close)
	failed := engine.SyncAll(t.Context(), nil)
	require.False(t, failed.ProcessingComplete())
	cached := engine.SyncAll(t.Context(), nil)
	require.True(t, cached.ProcessingComplete())
	// Repair child data without changing the session or message timestamps.
	_, err = source.ExecContext(t.Context(),
		`UPDATE session_message SET data = '{"text":"repaired prompt"}' WHERE session_id = ? AND type = 'user'`, sessionID)
	require.NoError(t, err)
	repaired := engine.SyncAll(t.Context(), nil)
	require.True(t, repaired.ProcessingComplete())
	messages, err := archive.GetAllMessages(t.Context(), "opencode:"+sessionID)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "repaired prompt", messages[0].Content,
		"a cached failure must not authorize watermark-only discovery after repair")
}

type vanishedSourceFactory struct {
	parser.ProviderFactory
	t           *testing.T
	path, stage string
}

type claudeSyncProvider interface {
	parser.Provider
	parser.ParseSourceSizer
	parser.StreamingDiscoverer
	parser.ScopedStreamingDiscoverer
	parser.MultiFileStatHasher
}

// faultProvider keeps provider-specific optional interfaces while sharing the
// discovery, fingerprint, and parse fault hooks used by recovery tests.
type faultHooks struct {
	discover    func() error
	fingerprint func(parser.SourceRef) error
	parse       func(parser.ParseRequest) error
}

type faultProvider struct {
	parser.Provider
	hooks faultHooks
}

func (p faultProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	if p.hooks.discover != nil {
		if err := p.hooks.discover(); err != nil {
			return nil, err
		}
	}
	return p.Provider.Discover(ctx)
}

func (p faultProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	if p.hooks.discover != nil {
		if err := p.hooks.discover(); err != nil {
			return err
		}
	}
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, yield)
}

func (p faultProvider) Fingerprint(ctx context.Context, source parser.SourceRef) (parser.SourceFingerprint, error) {
	if p.hooks.fingerprint != nil {
		if err := p.hooks.fingerprint(source); err != nil {
			return parser.SourceFingerprint{}, err
		}
	}
	return p.Provider.Fingerprint(ctx, source)
}

func (p faultProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if p.hooks.parse != nil {
		if err := p.hooks.parse(req); err != nil {
			return parser.ParseOutcome{}, err
		}
	}
	return p.Provider.Parse(ctx, req)
}

type faultClaudeProvider struct {
	faultProvider
	parser.ParseSourceSizer
	parser.ScopedStreamingDiscoverer
	parser.MultiFileStatHasher
}

func withSourceFaults(provider parser.Provider, hooks faultHooks) parser.Provider {
	base := faultProvider{Provider: provider, hooks: hooks}
	if claude, ok := provider.(claudeSyncProvider); ok {
		return faultClaudeProvider{base, claude, claude, claude}
	}
	return base
}

func (f vanishedSourceFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	provider := f.ProviderFactory.NewProvider(cfg)
	if _, ok := provider.(claudeSyncProvider); !assert.True(f.t, ok, "claude provider lacks a sync interface: %T", provider) {
		return provider
	}
	return withSourceFaults(provider, faultHooks{
		fingerprint: func(source parser.SourceRef) error {
			if f.stage == "unreadable" && source.DisplayPath == f.path {
				return os.ErrPermission
			}
			if f.stage == "fingerprint" && source.DisplayPath == f.path {
				return os.Remove(f.path)
			}
			return nil
		},
		parse: func(req parser.ParseRequest) error {
			if f.stage == "companion" && req.Source.DisplayPath == f.path {
				return &os.PathError{Op: "open", Path: filepath.Join(filepath.Dir(f.path), "missing-companion"), Err: os.ErrNotExist}
			}
			return nil
		},
	})
}

func TestReconcileVanishedSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, entry                       string
		duplicate, filtered, cleanupFails bool
		pendingUpgrade                    bool
		badStage                          string
	}{
		{name: "startup/sole", entry: "startup"},
		{name: "watch/sole", entry: "watch"},
		{name: "watch/duplicate beside unreadable", entry: "watch", duplicate: true, badStage: "unreadable"},
		{name: "sync/sole", entry: "sync"},
		{name: "sync/pending upgrade", entry: "sync", pendingUpgrade: true},
		{name: "sync/pending upgrade beside unreadable", entry: "sync", pendingUpgrade: true, badStage: "unreadable"},
		{name: "startup sync/duplicate", entry: "startup sync", duplicate: true},
		{name: "startup sync/companion", entry: "companion"},
		{name: "startup sync/accepted", entry: "startup sync"},
		{name: "startup sync/filtered", entry: "startup sync", filtered: true},
		{name: "startup sync/cleanup failure", entry: "startup sync", filtered: true, cleanupFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.entry == "companion" {
				path := writeClaudeProjectSession(t, root, filepath.Join("project-a", "parent-a", "subagents"), "agent-session")
				factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
				require.True(t, ok)
				cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{vanishedSourceFactory{factory, t, path, "companion"}}}
				engine := NewEngine(t.Context(), openTestDB(t), cfg)
				t.Cleanup(engine.Close)
				stats := engine.SyncAll(WithStartupReconciliation(t.Context()), nil)
				assert.Equal(t, 1, stats.Failed)
				assert.Zero(t, stats.Skipped)
				assert.False(t, stats.ProcessingComplete())
				return
			}
			path := writeClaudeProjectSession(t, root, "project-a", "session")
			writeClaudeProjectSession(t, root, "project-c", "unrelated")
			if tc.duplicate {
				survivor := writeClaudeProjectSession(t, root, "project-b", "session")
				contents, err := os.ReadFile(survivor)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(survivor, []byte(strings.ReplaceAll(string(contents), "hi session", "yo session")), 0o644))
				require.NoError(t, os.Chtimes(path, time.Unix(200, 0), time.Unix(200, 0)))
				require.NoError(t, os.Chtimes(survivor, time.Unix(100, 0), time.Unix(100, 0)))
			}
			factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
			require.True(t, ok)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{factory}}
			database := openTestDB(t)
			initial := NewEngine(t.Context(), database, cfg)
			initialStats := initial.SyncAll(t.Context(), nil)
			require.True(t, initialStats.ProcessingComplete())
			initial.Close()
			if tc.filtered {
				cfg.IncludeCwdPrefixes = []string{"/allowed"}
			}
			if tc.cleanupFails {
				require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_baseline_cleanup BEFORE DELETE ON local_session_source_baselines WHEN OLD.session_id = 'session' BEGIN SELECT RAISE(FAIL, 'baseline cleanup failed'); END`)
					return err
				}))
			}
			if tc.duplicate {
				messages, err := database.GetAllMessages(t.Context(), "session")
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				require.Equal(t, "hi session", messages[0].Content)
			}
			require.NoError(t, os.Chtimes(path, time.Unix(300, 0), time.Unix(300, 0)))
			cfg.ProviderFactories[0] = vanishedSourceFactory{factory, t, path, "fingerprint"}
			var bad string
			if tc.badStage != "" {
				bad = writeClaudeProjectSession(t, root, "project-d", "bad")
				cfg.ProviderFactories[0] = vanishedSourceFactory{cfg.ProviderFactories[0], t, bad, tc.badStage}
			}
			if tc.pendingUpgrade {
				require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`, db.CurrentDataVersion())
					return err
				}))
			}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			switch tc.entry {
			case "startup":
				require.NoError(t, engine.ReconcileStartupWatchRoots(t.Context(), []string{root}, false))
			case "watch":
				stats, _, err := engine.ReconcileWatchRootsWithStats(t.Context(), []string{root}, false, nil)
				if bad == "" {
					require.NoError(t, err)
					assert.Zero(t, stats.Failed)
					break
				}
				require.Error(t, err)
				assert.Equal(t, []string{bad}, stats.fileRetryPaths)
				assert.Equal(t, 1, stats.Failed, "%+v", stats)
			default:
				ctx := t.Context()
				if tc.entry == "startup sync" {
					ctx = WithStartupReconciliation(ctx)
				}
				stats := engine.SyncAll(ctx, nil)
				if tc.entry == "sync" && !tc.pendingUpgrade {
					assert.Positive(t, stats.Failed, "%+v", stats)
				} else if tc.cleanupFails {
					assert.False(t, stats.ProcessingComplete())
					assert.Zero(t, stats.Failed)
					assert.Positive(t, stats.providerFailures)
				} else if bad != "" {
					assert.True(t, stats.OnlyFileFailures(), "%+v", stats)
					assert.False(t, stats.Aborted, "%+v", stats)
				} else {
					require.Zero(t, stats.Failed, "%+v", stats)
					require.True(t, stats.ProcessingComplete())
				}
			}
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
			session, err := database.GetSessionFull(t.Context(), "session")
			require.NoError(t, err)
			require.NotNil(t, session)
			if tc.pendingUpgrade {
				pending, err := database.ScopedUpgradePending(t.Context())
				require.NoError(t, err)
				assert.False(t, pending)
			}
			if (tc.entry == "sync" && !tc.pendingUpgrade) || tc.filtered {
				assert.Nil(t, session.SourceMissingAt)
			} else if tc.duplicate {
				assert.Nil(t, session.SourceMissingAt)
				messages, err := database.GetAllMessages(t.Context(), "session")
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				assert.Equal(t, "yo session", messages[0].Content)
			} else {
				assertSourceMissingState(t, session)
				messages, err := database.GetAllMessages(t.Context(), "session")
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				assert.Equal(t, "hi session", messages[0].Content)
			}
			unrelated, err := database.GetSessionFull(t.Context(), "unrelated")
			require.NoError(t, err)
			require.NotNil(t, unrelated)
			assert.Nil(t, unrelated.SourceMissingAt)
		})
	}
}

type faultClaudeFactory struct {
	parser.ProviderFactory
	hooks faultHooks
}

func (f faultClaudeFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return withSourceFaults(f.ProviderFactory.NewProvider(cfg), f.hooks)
}

func TestReconcileVanishedSourceRetryMergesFileFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		fixFirst, breakSecond bool
	}{
		{name: "another file fails in retry", breakSecond: true},
		{name: "first file fixed before retry", fixFirst: true, breakSecond: true},
		{name: "only failure fixed before retry", fixFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			vanishing := writeClaudeProjectSession(t, root, "project-a", "vanishing")
			second := filepath.Join(root, "project-b", "second.jsonl")
			factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
			require.True(t, ok)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{factory}}
			database := openTestDB(t)
			initial := NewEngine(t.Context(), database, cfg)
			initialStats := initial.SyncAll(t.Context(), nil)
			require.True(t, initialStats.ProcessingComplete())
			initial.Close()
			first := writeClaudeProjectSession(t, root, "project-c", "first")
			valid, err := os.ReadFile(first)
			require.NoError(t, err)
			require.NoError(t, os.Chtimes(vanishing, time.Unix(300, 0), time.Unix(300, 0)))
			var mu gosync.Mutex
			reads := make(map[string]int)
			cfg.ProviderFactories[0] = faultClaudeFactory{factory, faultHooks{
				fingerprint: func(source parser.SourceRef) error {
					mu.Lock()
					defer mu.Unlock()
					reads[source.DisplayPath]++
					switch {
					case source.DisplayPath == vanishing:
						// Arrives after the first scan has listed its files.
						if tc.breakSecond {
							writeClaudeProjectSession(t, root, "project-b", "second")
						}
						return os.Remove(vanishing)
					case source.DisplayPath == first && tc.fixFirst && reads[first] == 2:
						return os.WriteFile(first, append(valid, '\n'), 0o644)
					}
					return nil
				},
				parse: func(req parser.ParseRequest) error {
					mu.Lock()
					defer mu.Unlock()
					if req.Source.DisplayPath == second || req.Source.DisplayPath == first && (!tc.fixFirst || reads[first] == 1) {
						return errors.New("malformed transcript")
					}
					return nil
				},
			}}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)

			stats, _, err := engine.ReconcileWatchRootsWithStats(t.Context(), []string{root}, false, nil)

			var failed []string
			if !tc.fixFirst {
				failed = append(failed, first)
			}
			if tc.breakSecond {
				failed = append(failed, second)
			}
			assert.Equal(t, len(failed), stats.Failed, "%+v", stats)
			assert.ElementsMatch(t, failed, stats.fileRetryPaths)
			if len(failed) == 0 {
				require.NoError(t, err)
				return
			}
			var incomplete *incompleteReconciliationError
			require.ErrorAs(t, err, &incomplete)
			assert.True(t, incomplete.ReconciliationRetryFileOnly())
			assert.ElementsMatch(t, failed, incomplete.ReconciliationRetryPaths())
		})
	}
}

func TestReconcileVanishedSourceKeepsSurvivingCopyRecoverable(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{"watch", "startup sync"} {
		for _, accept := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/accept=%t", entry, accept), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				var copies []string
				for i, project := range []string{"project-a", "project-b", "project-c"} {
					path := writeClaudeProjectSession(t, root, project, "session")
					modified := time.Unix(int64(300-100*i), 0)
					require.NoError(t, os.Chtimes(path, modified, modified))
					copies = append(copies, path)
				}
				factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
				require.True(t, ok)
				cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{faultClaudeFactory{factory, faultHooks{
					fingerprint: func(source parser.SourceRef) error {
						if source.DisplayPath == copies[0] || source.DisplayPath == copies[1] {
							return os.Remove(source.DisplayPath)
						}
						return nil
					},
				}}}}
				database := openTestDB(t)
				engine := NewEngine(t.Context(), database, cfg)
				t.Cleanup(engine.Close)
				var queued []WatchBatch
				engine.onRebuildDeferred = func(batch WatchBatch) bool {
					queued = append(queued, batch)
					return accept
				}

				var complete bool
				if entry == "watch" {
					_, _, err := engine.ReconcileWatchRootsWithStats(t.Context(), []string{root}, false, nil)
					complete = err == nil
				} else {
					stats := engine.SyncAll(WithStartupReconciliation(t.Context()), nil)
					complete = stats.ProcessingComplete()
				}

				for _, path := range copies[:2] {
					require.NoFileExists(t, path)
				}
				require.FileExists(t, copies[2])
				session, err := database.GetSessionFull(t.Context(), "session")
				require.NoError(t, err)
				if session != nil || !complete {
					return
				}
				assert.True(t, accept, "completed without the surviving copy or an accepted retry")
				assert.True(t, slices.ContainsFunc(queued, func(batch WatchBatch) bool { return batch.FullSync }),
					"completed without the surviving copy or a queued full sync: %+v", queued)
			})
		}
	}
}

func TestResyncLostRescanQueuesFullSync(t *testing.T) {
	t.Parallel()
	for _, accept := range []bool{true, false} {
		t.Run(fmt.Sprintf("accept=%t", accept), func(t *testing.T) {
			t.Parallel()
			fixture := newStartupRebuildFixture(t, parser.AgentClaude)
			var copies []string
			for i, project := range []string{"project-a", "project-b", "project-c"} {
				path := writeClaudeProjectSession(t, fixture.root, project, "session")
				modified := time.Unix(int64(300-100*i), 0)
				require.NoError(t, os.Chtimes(path, modified, modified))
				copies = append(copies, path)
			}
			writeClaudeProjectSession(t, fixture.root, "project-d", "other")
			factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
			require.True(t, ok)
			vanishing := &rebuildVanishingFactory{ProviderFactory: factory, first: copies[0], second: copies[1]}
			fixture.config.ProviderFactories = []parser.ProviderFactory{vanishing}
			var queued []WatchBatch
			fixture.config.OnRebuildDeferred = func(batch WatchBatch) bool {
				queued = append(queued, batch)
				return accept
			}
			engine := fixture.start(t)

			stats := engine.ResyncAll(WithStartupReconciliation(t.Context()), nil)

			require.Equal(t, int32(2), vanishing.passes.Load())
			require.NoFileExists(t, copies[1])
			require.FileExists(t, copies[2])
			assert.True(t, stats.ArchiveRebuilt, "%+v", stats)
			assert.Equal(t, !accept, stats.Aborted, "%+v", stats)
			assert.Equal(t, []WatchBatch{{FullSync: true}}, queued)
		})
	}
}

type rebuildVanishingFactory struct {
	parser.ProviderFactory
	first, second string
	unreadable    string
	mutate        string
	failFirstPass bool
	passes        atomic.Int32
	restore       []byte
}

func (f *rebuildVanishingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return withSourceFaults(f.ProviderFactory.NewProvider(cfg), faultHooks{
		discover: func() error {
			pass := f.passes.Add(1)
			if pass == 2 && f.restore != nil {
				if err := os.WriteFile(f.first, f.restore, 0o644); err != nil {
					return err
				}
			}
			for _, path := range []string{f.second, f.unreadable, f.mutate} {
				if pass != 2 || path == "" {
					continue
				}
				file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				_, writeErr := file.WriteString("\n")
				if err := errors.Join(writeErr, file.Close()); err != nil {
					return err
				}
			}
			return nil
		},
		fingerprint: func(source parser.SourceRef) error {
			pass := f.passes.Load()
			if (pass == 2 || f.failFirstPass) && source.DisplayPath == f.unreadable {
				return os.ErrPermission
			}
			if (pass == 1 && source.DisplayPath == f.first) || (pass == 2 && source.DisplayPath == f.second) {
				return os.Remove(source.DisplayPath)
			}
			return nil
		},
	})
}

type startupRebuildFixture struct {
	root     string
	database *db.DB
	config   EngineConfig
}

func newStartupRebuildFixture(t *testing.T, agent parser.AgentType) startupRebuildFixture {
	t.Helper()
	root := t.TempDir()
	return startupRebuildFixture{
		root: root, database: openTestDB(t),
		config: EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local"},
	}
}

func (f startupRebuildFixture) start(t *testing.T) *Engine {
	t.Helper()
	engine := NewEngine(t.Context(), f.database, f.config)
	t.Cleanup(engine.Close)
	return engine
}

func TestStartupRebuildRetry(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"persistent failures", "recovered failure", "changed healthy source", "successes across passes"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			fixture := newStartupRebuildFixture(t, parser.AgentGemini)
			root := fixture.root
			dir := filepath.Join(root, "tmp", "project", "chats")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			write := func(id, content string) string {
				path := filepath.Join(dir, "session-"+id+".json")
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				return path
			}
			valid := geminiRetrySession("healthy")
			vanished := write("vanished", valid)
			healthy := write("healthy", valid)
			badA := write("bad-a", "{")
			badB := write("bad-b", "{")
			if scenario == "successes across passes" {
				write("healthy-2", geminiRetrySession("healthy-2"))
				for _, id := range []string{"bad-c", "bad-d", "bad-e"} {
					write(id, "{")
				}
			}
			factory, ok := parser.ProviderFactoryByType(parser.AgentGemini)
			require.True(t, ok)
			var passes atomic.Int32
			retry := func() error {
				switch scenario {
				case "recovered failure":
					return os.WriteFile(badA, []byte(valid), 0o600)
				case "changed healthy source":
					return os.WriteFile(healthy, []byte(valid+" "), 0o600)
				case "successes across passes":
					return errors.Join(os.WriteFile(badA, []byte(geminiRetrySession("recovered-a")), 0o600), os.WriteFile(badB, []byte(geminiRetrySession("recovered-b")), 0o600))
				}
				return nil
			}
			fixture.config.ProviderFactories = []parser.ProviderFactory{vanishingGeminiFactory{ProviderFactory: factory, path: vanished, passes: &passes, retry: retry}}
			engine := fixture.start(t)
			stats := engine.ResyncAll(WithStartupReconciliation(t.Context()), nil)
			assert.Equal(t, int32(2), passes.Load())
			if scenario == "changed healthy source" {
				assert.Equal(t, 2, stats.Synced, "the changed source is parsed in both passes")
			}
			switch scenario {
			case "successes across passes":
				assert.False(t, stats.Aborted, "%+v", stats)
				assert.Equal(t, 3, stats.Failed)
				assert.True(t, stats.ArchiveRebuilt)
			case "recovered failure":
				assert.False(t, stats.Aborted, "%+v", stats)
				assert.Equal(t, 1, stats.Failed)
				assert.True(t, stats.ArchiveRebuilt)
			default:
				assert.True(t, stats.Aborted, "%+v", stats)
				assert.Equal(t, 2, stats.Failed)
				assert.False(t, stats.ArchiveRebuilt)
			}
		})
	}
	for _, name := range []string{"successful file count", "filtered sources", "second vanish", "vibe promotion", "failure during first pass", "returned source", "parser excluded", "changed parser excluded"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newStartupRebuildFixture(t, parser.AgentClaude)
			root := fixture.root
			firstID := "vanished"
			if name == "failure during first pass" {
				firstID = "duplicate"
			}
			first := writeClaudeProjectSession(t, root, "project-a", firstID)
			var second, unreadable, vibeDir, probe string
			factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
			require.True(t, ok)
			cfg := &fixture.config
			switch name {
			case "successful file count":
				unreadable = writeClaudeProjectSession(t, root, "project-b", "unreadable")
				writeClaudeProjectSession(t, root, "project-c", "readable")
			case "filtered sources":
				writeClaudeProjectSession(t, root, "project-b", "filtered")
			case "second vanish":
				second = writeClaudeProjectSession(t, root, "project-c", "second")
			case "failure during first pass":
				survivor := writeClaudeProjectSession(t, root, "project-b", "duplicate")
				contents, err := os.ReadFile(survivor)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(survivor, []byte(strings.ReplaceAll(string(contents), "hi duplicate", "yo duplicate")), 0o644))
				require.NoError(t, os.Chtimes(first, time.Unix(200, 0), time.Unix(200, 0)))
				require.NoError(t, os.Chtimes(survivor, time.Unix(100, 0), time.Unix(100, 0)))
				unreadable = writeClaudeProjectSession(t, root, "project-c", "unreadable")
				writeClaudeProjectSession(t, root, "project-d", "readable")
			case "vibe promotion":
				vibeRoot := t.TempDir()
				cfg.AgentDirs[parser.AgentVibe] = []string{vibeRoot}
				vibeDir = filepath.Join(vibeRoot, "session_20260616_083518_abc123")
				require.NoError(t, os.MkdirAll(vibeDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(vibeDir, "messages.jsonl"), []byte(`{"role":"user","content":"hello vibe"}`+"\n"), 0o644))
			}
			database := fixture.database
			initial := NewEngine(t.Context(), fixture.database, fixture.config)
			initialStats := initial.SyncAll(t.Context(), nil)
			require.True(t, initialStats.ProcessingComplete())
			initial.Close()
			if name == "parser excluded" || name == "changed parser excluded" {
				probe = filepath.Join(root, "project-b", "usage-probe.jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(probe), 0o755))
				usage := "<command-name>/usage</command-name>\n<command-message>usage</command-message>\n<command-args></command-args>"
				require.NoError(t, os.WriteFile(probe, []byte(testjsonl.ClaudeUserJSON(usage, "2026-09-01T10:00:00Z", "/work/project")+"\n"), 0o600))
			}
			vanishing := &rebuildVanishingFactory{ProviderFactory: factory, first: first, second: second, unreadable: unreadable, failFirstPass: name == "failure during first pass"}
			if name == "changed parser excluded" {
				vanishing.mutate = probe
			}
			if name == "returned source" {
				var err error
				vanishing.restore, err = os.ReadFile(first)
				require.NoError(t, err)
			}
			cfg.ProviderFactories = []parser.ProviderFactory{vanishing}
			if name == "filtered sources" {
				cfg.IncludeCwdPrefixes = []string{"/allowed"}
			}
			if name == "vibe promotion" {
				old, err := database.GetSession(t.Context(), "vibe:session_20260616_083518_abc123")
				require.NoError(t, err)
				require.NotNil(t, old)
				require.NoError(t, os.WriteFile(filepath.Join(vibeDir, "meta.json"), []byte(`{"session_id":"canonical","title":"Promoted"}`+"\n"), 0o644))
				vibeFactory, ok := parser.ProviderFactoryByType(parser.AgentVibe)
				require.True(t, ok)
				cfg.ProviderFactories = append(cfg.ProviderFactories, vibeFactory)
			}
			engine := fixture.start(t)
			stats := engine.ResyncAll(WithStartupReconciliation(t.Context()), nil)
			require.Equal(t, int32(2), vanishing.passes.Load())
			if name == "second vanish" {
				_, err := os.Stat(first)
				require.ErrorIs(t, err, os.ErrNotExist)
				_, err = os.Stat(second)
				require.ErrorIs(t, err, os.ErrNotExist)
				require.False(t, stats.Aborted, "%+v", stats)
				require.Zero(t, stats.Failed, "%+v", stats)
				assert.True(t, stats.ArchiveRebuilt)
				archived, err := database.GetSessionFull(t.Context(), "second")
				require.NoError(t, err)
				require.NotNil(t, archived)
				assertSourceMissingState(t, archived)
				return
			}
			require.False(t, stats.Aborted, "%+v", stats)
			switch name {
			case "successful file count":
				assert.Equal(t, 1, stats.Failed)
			case "failure during first pass":
				assert.Equal(t, 1, stats.Failed)
				session, err := database.GetSessionFull(t.Context(), "duplicate")
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Nil(t, session.SourceMissingAt)
				messages, err := database.GetAllMessages(t.Context(), "duplicate")
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				assert.Equal(t, "yo duplicate", messages[0].Content)
			case "filtered sources":
				for _, id := range []string{"vanished", "filtered"} {
					session, err := database.GetSessionFull(t.Context(), id)
					require.NoError(t, err)
					require.NotNil(t, session)
				}
			case "returned source":
				session, err := database.GetSessionFull(t.Context(), "vanished")
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Nil(t, session.SourceMissingAt)
			case "parser excluded", "changed parser excluded":
				assert.True(t, stats.ArchiveRebuilt)
				session, err := database.GetSessionFull(t.Context(), "vanished")
				require.NoError(t, err)
				require.NotNil(t, session)
				assertSourceMissingState(t, session)
			default:
				require.Zero(t, stats.Failed, "%+v", stats)
				canonical, err := database.GetSession(t.Context(), "vibe:canonical")
				require.NoError(t, err)
				require.NotNil(t, canonical)
				old, err := database.GetSession(t.Context(), "vibe:session_20260616_083518_abc123")
				require.NoError(t, err)
				assert.Nil(t, old, "the superseded directory ID must not be restored")
			}
		})
	}
}

type vanishingGeminiFactory struct {
	parser.ProviderFactory
	path, offlineDir string
	passes           *atomic.Int32
	retry            func() error
}

func (f vanishingGeminiFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return withSourceFaults(f.ProviderFactory.NewProvider(cfg), faultHooks{
		discover: func() error {
			if f.passes != nil && f.passes.Add(1) == 2 && f.retry != nil {
				return f.retry()
			}
			return nil
		},
		fingerprint: func(source parser.SourceRef) error {
			if source.DisplayPath != f.path {
				return nil
			}
			if f.offlineDir != "" {
				return os.Rename(f.offlineDir, f.offlineDir+"-away")
			}
			return os.Remove(f.path)
		},
	})
}

func TestStartupVanishedSourcePreservesUnavailableGeminiRoot(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"own root unavailable", "other root unavailable", "duplicate retry discovery failure"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			root, offline := t.TempDir(), t.TempDir()
			write := func(root, project, id string) string {
				path := filepath.Join(root, "tmp", project, "chats", "session-"+id+".json")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(geminiRetrySession(id)), 0o644))
				return path
			}
			duplicate := scenario == "duplicate retry discovery failure"
			var path, offlinePath string
			roots := []string{root, offline}
			if duplicate {
				path = write(root, "first", "duplicate")
				offlinePath = write(root, "second", "duplicate")
				require.NoError(t, os.Chtimes(path, time.Unix(200, 0), time.Unix(200, 0)))
				require.NoError(t, os.Chtimes(offlinePath, time.Unix(100, 0), time.Unix(100, 0)))
				roots = []string{root}
			} else {
				path = write(root, "project", "vanished")
				offlinePath = write(offline, "project", "offline")
			}
			factory, ok := parser.ProviderFactoryByType(parser.AgentGemini)
			require.True(t, ok)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: roots}, Machine: "local", ProviderFactories: []parser.ProviderFactory{factory}}
			database := openTestDB(t)
			initial := NewEngine(t.Context(), database, cfg)
			stats := initial.SyncAll(t.Context(), nil)
			require.True(t, stats.ProcessingComplete())
			initial.Close()
			vanishing := vanishingGeminiFactory{ProviderFactory: factory, path: path}
			var passes atomic.Int32
			sessionID := "gemini:offline"
			switch scenario {
			case "own root unavailable":
				vanishing.path = offlinePath
				vanishing.offlineDir = filepath.Join(offline, "tmp")
			case "other root unavailable":
				require.NoError(t, os.Rename(filepath.Join(offline, "tmp"), filepath.Join(offline, "tmp-away")))
			case "duplicate retry discovery failure":
				vanishing.passes = &passes
				vanishing.retry = func() error { return errors.New("discovery unavailable") }
				sessionID = "gemini:duplicate"
			}
			require.NoError(t, os.Chtimes(vanishing.path, time.Unix(300, 0), time.Unix(300, 0)))
			cfg.ProviderFactories[0] = vanishing
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			stats = engine.SyncAll(WithStartupReconciliation(t.Context()), nil)
			if duplicate {
				assert.False(t, stats.ProcessingComplete())
			}
			_, err := os.Stat(vanishing.path)
			require.ErrorIs(t, err, os.ErrNotExist)
			session, err := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Nil(t, session.SourceMissingAt)
		})
	}
}

func geminiRetrySession(id string) string {
	return `{"sessionId":"` + id + `","projectHash":"project","startTime":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:01:00Z","messages":[{"id":"m1","timestamp":"2026-01-01T00:00:00Z","type":"user","content":"hello"}]}`
}

func TestVanishedSourceReturnedBeforeMarking(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := writeClaudeProjectSession(t, root, "project", "returned")
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{factory}})
	t.Cleanup(engine.Close)
	initial := engine.SyncAll(t.Context(), nil)
	require.True(t, initial.ProcessingComplete())
	stats := SyncStats{vanishedSources: []db.SessionSourcePath{{Agent: string(parser.AgentClaude), FilePath: path}}}
	require.NoError(t, engine.markVanishedSourcesMissing(t.Context(), string(parser.AgentClaude), []string{root}, &stats))
	session, err := database.GetSessionFull(t.Context(), "returned")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)
}

func TestRebuildRefusalNamesFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "data/sessions/session-1/session-1.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("[]"), 0o600))
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Error(t, engine.SyncPathsContext(t.Context(), []string{path}))
	stats, err := engine.SyncThenRun(t.Context(), true, nil, func(bool) error { return nil })
	require.NoError(t, err)
	assert.Contains(t, stats.RebuildRefused, path)
}

func TestUnreadableClaudePathOnce(t *testing.T) {
	t.Parallel()
	if os.Geteuid() <= 0 {
		t.Skip("requires an unprivileged Unix reader")
	}
	root := t.TempDir()
	path := filepath.Join(root, "project", "example.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0))
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	err := engine.SyncPathsContext(t.Context(), []string{path})
	require.ErrorContains(t, err, "permission denied")
	assert.Equal(t, 1, strings.Count(err.Error(), path))
}
