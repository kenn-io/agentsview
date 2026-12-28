package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestProcessFileProviderForgeVirtualSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncfixture.WriteForgeDB(t, root)
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentForge: {root},
		},
		Machine: "devbox",
	})

	files := requireClassifyProviderChangedPath(t, engine, dbPath)
	require.Len(t, files, 1)
	assert.Equal(t, dbPath+"#conv-001", files[0].Path)
	assert.Equal(t, parser.AgentForge, files[0].Agent)
	assert.False(t, files[0].ForceParse)

	res := engine.files.Process(t.Context(), files[0])

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.True(t, res.ForceReplace)
	assert.NotZero(t, res.Mtime)
	assert.Equal(t, "forge:conv-001", res.Results[0].Session.ID)
	assert.Equal(t, parser.AgentForge, res.Results[0].Session.Agent)
	assert.Equal(t, "devbox", res.Results[0].Session.Machine)
	assert.Len(t, res.Results[0].Messages, 2)
}

func TestProviderChangedPathUsesSourceMachine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncfixture.WriteForgeDB(t, root)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentForge: {root},
		},
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentForge: {root: "archivebox"},
		},
		Machine: "localbox",
	})

	files, err := engine.classifyProviderChangedPath(t.Context(), dbPath)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "archivebox", files[0].Machine)

	res := engine.files.Process(t.Context(), files[0])

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "archivebox", res.Results[0].Session.Machine)
	assert.Equal(t, "forge:conv-001", res.Results[0].Session.ID)

	engine.SyncPathsContext(t.Context(), []string{dbPath})
	sess, err := database.GetSessionFull(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "archivebox", sess.Machine)
}

func TestProviderPeriodicSyncUsesSourceMachine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteForgeDB(t, root)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentForge: {root},
		},
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentForge: {root: "archivebox"},
		},
		Machine: "localbox",
	})

	stats := engine.SyncAll(t.Context(), nil)

	assert.False(t, stats.Aborted)
	sess, err := database.GetSessionFull(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "archivebox", sess.Machine)
}

func TestProviderPeriodicSyncPreservesFreshDBBackedSourceMachine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteForgeDB(t, root)
	database := openTestDB(t)
	newEngine := func(machine string) *Engine {
		return NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentForge: {root},
			},
			SourceMachines: map[parser.AgentType]map[string]string{
				parser.AgentForge: {root: machine},
			},
			Machine: "localbox",
		})
	}

	first := newEngine("oldbox").SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Synced)
	second := newEngine("newbox").SyncAll(t.Context(), nil)
	require.Zero(t, second.Synced)

	sess, err := database.GetSessionFull(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "oldbox", sess.Machine)
	assert.Equal(t, 2, sess.MessageCount)
}

func TestProviderPeriodicSyncPreservesTrashedDBBackedSourceMachine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteForgeDB(t, root)
	database := openTestDB(t)
	newEngine := func(machine string) *Engine {
		return NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentForge: {root},
			},
			SourceMachines: map[parser.AgentType]map[string]string{
				parser.AgentForge: {root: machine},
			},
			Machine: "localbox",
		})
	}

	require.Equal(t, 1, newEngine("oldbox").SyncAll(t.Context(), nil).Synced)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "forge:conv-001"))
	require.Zero(t, newEngine("newbox").SyncAll(t.Context(), nil).Synced)

	active, err := database.GetSession(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	assert.Nil(t, active)
	trashed, err := database.GetSessionFull(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, trashed)
	assert.Equal(t, "oldbox", trashed.Machine)
	assert.NotNil(t, trashed.DeletedAt)
	assert.Nil(t, trashed.DeletionCause)
	assert.Zero(t, newEngine("newbox").SyncAll(t.Context(), nil).Synced)
}

func TestProviderResyncPreservesTrashedDBBackedSourceMachine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteForgeDB(t, root)
	database := openTestDB(t)
	newEngine := func(machine string) *Engine {
		return NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentForge: {root},
			},
			SourceMachines: map[parser.AgentType]map[string]string{
				parser.AgentForge: {root: machine},
			},
			Machine: "localbox",
		})
	}

	require.Equal(t, 1, newEngine("oldbox").SyncAll(t.Context(), nil).Synced)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "forge:conv-001"))
	stats := newEngine("newbox").ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)

	trashed, err := database.GetSessionFull(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, trashed)
	assert.Equal(t, "oldbox", trashed.Machine)
	assert.NotNil(t, trashed.DeletedAt)
}

func TestProcessFileProviderPiebaldMemoizesStableFailuresByDBIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	fingerprint.Key = virtualPath
	provider := newPiebaldProcessFixtureProvider(
		syncfixture.PiebaldSource(virtualPath),
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: syncfixture.FixtureResult(
					"piebald:42", parser.AgentPiebald, "project",
					virtualPath, fingerprint,
				),
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
			ForceReplace:      true,
		},
	)
	stableErr := errors.New("stable Piebald parse failure")
	provider.ParseErr = stableErr
	engine := newPiebaldProcessFixtureEngine(t, root, provider)
	file := parser.DiscoveredFile{Path: virtualPath, Agent: parser.AgentPiebald}

	first := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, first.Err, stableErr)
	assert.False(t, first.CachedFailure)
	assert.Equal(t, []string{"find-source", "fingerprint", "parse"}, provider.Calls)

	second := engine.files.Process(t.Context(), file)
	require.NoError(t, second.Err)
	assert.True(t, second.Skip)
	assert.True(t, second.CachedFailure)
	assert.Equal(t,
		[]string{"find-source", "fingerprint", "parse", "find-source"},
		provider.Calls,
	)
	assert.Empty(t, engine.SnapshotSkipCache())
	firstStats := collectProcessFixtureResult(t, engine, file, first)
	secondStats := collectProcessFixtureResult(t, engine, file, second)
	assert.Equal(t, 1, firstStats.Failed)
	assert.Zero(t, secondStats.Failed)
	assert.Equal(t, 1, secondStats.Skipped)
	assert.Equal(t, firstStats.Synced, secondStats.Synced)

	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(
		dbPath, info.ModTime().Add(time.Second), info.ModTime().Add(time.Second),
	))
	changed := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, changed.Err, stableErr)
	assert.False(t, changed.CachedFailure)
	assert.Equal(t, 2, countProcessFixtureCalls(provider.Calls, "parse"))
	require.Len(t, provider.ParseRequests, 2)
	assert.True(t, provider.ParseRequests[1].ForceParse)

	info, err = os.Stat(dbPath)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(
		dbPath, info.ModTime().Add(time.Second), info.ModTime().Add(time.Second),
	))
	provider.FingerprintErr = errors.New("fingerprint unavailable")
	fingerprintFailure := engine.files.Process(t.Context(), file)
	require.Error(t, fingerprintFailure.Err)
	assert.False(t, fingerprintFailure.CachedFailure)
	assert.Equal(t, 2, countProcessFixtureCalls(provider.Calls, "parse"))

	provider.FingerprintErr = nil
	provider.ParseErr = context.Canceled
	interrupted := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, interrupted.Err, context.Canceled)
	assert.False(t, interrupted.CachedFailure)
	assert.Equal(t, 3, countProcessFixtureCalls(provider.Calls, "parse"))
	assert.True(t, provider.ParseRequests[2].ForceParse)

	provider.ParseErr = nil
	retried := engine.files.Process(t.Context(), file)
	require.NoError(t, retried.Err)
	assert.False(t, retried.CachedFailure)
	assert.Equal(t, 4, countProcessFixtureCalls(provider.Calls, "parse"))
	assert.True(t, provider.ParseRequests[3].ForceParse)
	assert.Empty(t, engine.files.PiebaldFailureMemo)
}

func TestProcessFileProviderPiebaldFailureMemoTracksWALButIgnoresSHM(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "app.db")
	database := syncfixture.OpenPiebaldDB(t, dbPath)
	syncfixture.SeedPiebaldChat(t, database)
	_, err := database.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), "PRAGMA wal_autocheckpoint=1000000")
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), "UPDATE chats SET title = 'WAL seed' WHERE id = 42")
	require.NoError(t, err)

	virtualPath := dbPath + "#42"
	provider := newPiebaldProcessFixtureProvider(
		syncfixture.PiebaldSource(virtualPath),
		parser.SourceFingerprint{Key: virtualPath, MTimeNS: 1},
		parser.ParseOutcome{},
	)
	provider.ParseErr = errors.New("stable WAL failure")
	engine := newPiebaldProcessFixtureEngine(t, root, provider)
	file := parser.DiscoveredFile{Path: virtualPath, Agent: parser.AgentPiebald}

	first := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, first.Err, provider.ParseErr)

	dbBefore, err := os.Stat(dbPath)
	require.NoError(t, err)
	walBefore, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), "UPDATE chats SET title = 'WAL update' WHERE id = 42")
	require.NoError(t, err)
	dbAfter, err := os.Stat(dbPath)
	require.NoError(t, err)
	walAfter, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	assert.Equal(t, dbBefore.Size(), dbAfter.Size())
	assert.Equal(t, dbBefore.ModTime(), dbAfter.ModTime())
	assert.Greater(t, walAfter.Size(), walBefore.Size())

	second := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, second.Err, provider.ParseErr)
	assert.False(t, second.CachedFailure)
	assert.Equal(t, 2, countProcessFixtureCalls(provider.Calls, "parse"))

	shmPath := dbPath + "-shm"
	shmBefore, err := os.Stat(shmPath)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(
		shmPath, shmBefore.ModTime().Add(time.Second), shmBefore.ModTime().Add(time.Second),
	))
	third := engine.files.Process(t.Context(), file)
	require.NoError(t, third.Err)
	assert.True(t, third.Skip)
	assert.True(t, third.CachedFailure)
	assert.Equal(t, 2, countProcessFixtureCalls(provider.Calls, "parse"))
}

func TestProcessFileProviderPiebaldFailureMemoRetainsRetryAfterStatFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	fingerprint.Key = virtualPath
	provider := newPiebaldProcessFixtureProvider(
		syncfixture.PiebaldSource(virtualPath), fingerprint,
		parser.ParseOutcome{},
	)
	provider.ParseErr = errors.New("stable parse failure")
	engine := newPiebaldProcessFixtureEngine(t, root, provider)
	filePath := virtualPath
	fileSize := fingerprint.Size
	fileMtime := fingerprint.MTimeNS
	require.NoError(t, engine.writer.DB.UpsertSession(t.Context(), db.Session{
		ID:          "piebald:42",
		Agent:       string(parser.AgentPiebald),
		Project:     "fixture-project",
		Machine:     "devbox",
		FilePath:    &filePath,
		FileSize:    &fileSize,
		FileMtime:   &fileMtime,
		DataVersion: db.CurrentDataVersion(),
	}))
	file := parser.DiscoveredFile{Path: virtualPath, Agent: parser.AgentPiebald}

	first := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, first.Err, provider.ParseErr)
	assert.False(t, first.CachedFailure)

	engine.writer.Stat = func(string) (os.FileInfo, error) {
		return nil, errors.New("stat unavailable")
	}
	second := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, second.Err, provider.ParseErr)
	assert.False(t, second.CachedFailure)
	assert.True(t, engine.files.PiebaldFailureMemo[virtualPath].RetryNeeded)
	assert.Equal(t, 2, countProcessFixtureCalls(provider.Calls, "parse"))

	engine.writer.Stat = os.Stat
	provider.ParseErr = nil
	third := engine.files.Process(t.Context(), file)
	require.NoError(t, third.Err)
	assert.False(t, third.CachedFailure)
	assert.True(t, provider.ParseRequests[2].ForceParse)
	assert.Empty(t, engine.files.PiebaldFailureMemo)
}

func TestProcessFileProviderPiebaldFailureMemoIsSourceScoped(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
	firstPath := dbPath + "#42"
	fingerprint.Key = firstPath
	provider := newPiebaldProcessFixtureProvider(
		syncfixture.PiebaldSource(firstPath), fingerprint,
		parser.ParseOutcome{},
	)
	provider.ParseErr = errors.New("member parse failure")
	engine := newPiebaldProcessFixtureEngine(t, root, provider)

	first := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path: firstPath, Agent: parser.AgentPiebald,
	})
	require.Error(t, first.Err)

	siblingPath := dbPath + "#43"
	siblingSource := syncfixture.PiebaldSource(siblingPath)
	sibling := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path: siblingPath, Agent: parser.AgentPiebald,
		ProviderSource: &siblingSource,
	})
	require.Error(t, sibling.Err)
	assert.False(t, sibling.CachedFailure)

	otherRoot := t.TempDir()
	otherDB, otherFingerprint := syncfixture.WriteProviderSource(t, otherRoot, "app.db")
	otherPath := otherDB + "#42"
	otherFingerprint.Key = otherPath
	otherSource := syncfixture.PiebaldSource(otherPath)
	provider.SourceFingerprint = otherFingerprint
	other := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:           otherPath,
		Agent:          parser.AgentPiebald,
		ProviderSource: &otherSource,
	})
	require.Error(t, other.Err)
	assert.False(t, other.CachedFailure)
	assert.Equal(t, 3, countProcessFixtureCalls(provider.Calls, "parse"))
}

func TestProcessFileProviderPiebaldForcePathsBypassFailureMemo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	fingerprint.Key = virtualPath
	provider := newPiebaldProcessFixtureProvider(
		syncfixture.PiebaldSource(virtualPath), fingerprint,
		parser.ParseOutcome{},
	)
	provider.ParseErr = errors.New("forced Piebald parse failure")
	engine := newPiebaldProcessFixtureEngine(t, root, provider)
	file := parser.DiscoveredFile{Path: virtualPath, Agent: parser.AgentPiebald}

	first := engine.files.Process(t.Context(), file)
	require.Error(t, first.Err)

	forceParse := file
	forceParse.ForceParse = true
	forced := engine.files.Process(t.Context(), forceParse)
	require.Error(t, forced.Err)
	assert.False(t, forced.CachedFailure)

	forceFullParse := file
	forceFullParse.ForceFullParse = true
	forcedFull := engine.files.Process(t.Context(), forceFullParse)
	require.Error(t, forcedFull.Err)
	assert.False(t, forcedFull.CachedFailure)
	require.Len(t, provider.ParseRequests, 3)
	assert.True(t, provider.ParseRequests[1].ForceParse)
	assert.True(t, provider.ParseRequests[2].ForceParse)

	provider.ParseErr = nil
	forcedSuccess := engine.files.Process(t.Context(), forceParse)
	require.NoError(t, forcedSuccess.Err)
	assert.Empty(t, engine.files.PiebaldFailureMemo)

	provider.ParseErr = errors.New("forced Piebald parse failure")
	repeated := engine.files.Process(t.Context(), file)
	require.Error(t, repeated.Err)
	assert.False(t, repeated.CachedFailure)

	repeated = engine.files.Process(t.Context(), file)
	require.NoError(t, repeated.Err)
	assert.True(t, repeated.Skip)
	assert.True(t, repeated.CachedFailure)
	assert.Equal(t, 5, countProcessFixtureCalls(provider.Calls, "parse"))

	provider.ParseErr = os.ErrPermission
	forcedTransient := engine.files.Process(t.Context(), forceParse)
	require.ErrorIs(t, forcedTransient.Err, os.ErrPermission)
	retried := engine.files.Process(t.Context(), file)
	require.ErrorIs(t, retried.Err, os.ErrPermission)
	retried = engine.files.Process(t.Context(), file)
	require.ErrorIs(t, retried.Err, os.ErrPermission)
	assert.Equal(t, 8, countProcessFixtureCalls(provider.Calls, "parse"))
}

func TestPiebaldFailureInvalidationRetriesUnchangedSource(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"reset", "bare-path", "process-key"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
			path := dbPath + "#42"
			fingerprint.Key = path
			provider := newPiebaldProcessFixtureProvider(
				syncfixture.PiebaldSource(path), fingerprint, parser.ParseOutcome{},
			)
			provider.ParseErr = errors.New("stable Piebald failure")
			engine := newPiebaldProcessFixtureEngine(t, root, provider)
			file := parser.DiscoveredFile{Path: path, Agent: parser.AgentPiebald}
			require.Error(t, engine.files.Process(t.Context(), file).Err)
			require.True(t, engine.files.Process(t.Context(), file).Skip)
			switch mode {
			case "reset":
				engine.ResetFailureCache(t.Context())
			case "bare-path":
				engine.files.ClearSkipInMemory(path)
			case "process-key":
				engine.files.ClearSkipInMemory(sessionwrite.ProviderAgentSkipCacheKey(path, parser.AgentPiebald) + sessionwrite.SourceHashSkipMarker + "hash")
			}
			require.Error(t, engine.files.Process(t.Context(), file).Err)
			assert.Equal(t, 2, countProcessFixtureCalls(provider.Calls, "parse"))
		})
	}
}

func TestPiebaldForcedTransientFailureAfterRestartRetainsRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "app.db")
	sourceDB := syncfixture.OpenPiebaldDB(t, path)
	syncfixture.SeedPiebaldChat(t, sourceDB)
	virtualPath := path + "#42"
	provider := newPiebaldProcessFixtureProvider(
		syncfixture.PiebaldSource(virtualPath),
		parser.SourceFingerprint{Key: virtualPath, MTimeNS: 1},
		parser.ParseOutcome{ResultSetComplete: true},
	)
	provider.ParseErr = errors.New("malformed Piebald source")
	engine := newPiebaldProcessFixtureEngine(t, root, provider)
	file := parser.DiscoveredFile{Path: virtualPath, Agent: parser.AgentPiebald}
	first := engine.files.Process(t.Context(), file)
	require.True(t, first.CacheFailure)
	require.Equal(t, 1, collectProcessFixtureResult(t, engine, file, first).Failed)
	engine.files.FlushFailureCache(t.Context())
	restarted := NewEngine(t.Context(), engine.writer.DB, EngineConfig{
		AgentDirs:         map[parser.AgentType][]string{parser.AgentPiebald: {root}},
		Machine:           "devbox",
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
	})
	t.Cleanup(restarted.Close)
	provider.ParseErr = sqlite3.Error{Code: sqlite3.ErrBusy}
	forced := file
	forced.ForceParse = true
	require.Error(t, restarted.files.Process(t.Context(), forced).Err)
	provider.ParseErr = nil
	require.NoError(t, restarted.files.Process(t.Context(), file).Err)
	require.Len(t, provider.ParseRequests, 3)
	assert.True(t, provider.ParseRequests[2].ForceParse, "retry intent must survive the transient forced attempt")
}

func TestParseDiffPiebaldFailureBypassesMemo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	fingerprint.Key = virtualPath
	source := syncfixture.PiebaldSource(virtualPath)
	provider := newPiebaldProcessFixtureProvider(
		source, fingerprint, parser.ParseOutcome{},
	)
	provider.Discovered = []parser.SourceRef{source}
	provider.ParseErr = errors.New("report-only Piebald parse failure")
	database := openTestDB(t)
	engine := NewDiffEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPiebald: {root},
		},
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.FixtureFactory{Provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentPiebald: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	key, _, ok := sourcefile.PiebaldFailureSourcePaths(source)
	require.True(t, ok)
	identity, err := engine.files.CapturePiebaldFailureIdentity(dbPath)
	require.NoError(t, err)
	engine.files.PiebaldFailureMemo[key] = sourcefile.PiebaldFailureMemoEntry{
		Identity: identity,
		Err:      errors.New("warm failure"),
	}

	report, err := engine.ParseDiff(t.Context(), ParseDiffOptions{
		Agents: []parser.AgentType{parser.AgentPiebald},
	})
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.Equal(t, 1, report.Totals.ParseErrors)
	assert.Len(t, engine.files.PiebaldFailureMemo, 1)
	require.Len(t, provider.ParseRequests, 1)
	warm := engine.files.PiebaldFailureMemo[key]
	provider.ParseErr = nil
	provider.Outcome = parser.ParseOutcome{ResultSetComplete: true}
	report, err = engine.ParseDiff(t.Context(), ParseDiffOptions{
		Agents: []parser.AgentType{parser.AgentPiebald},
	})
	require.NoError(t, err)
	assert.Zero(t, report.Totals.ParseErrors)
	assert.Equal(t, warm, engine.files.PiebaldFailureMemo[key])
	require.Len(t, provider.ParseRequests, 2)
}

func TestPiebaldFailureMemoClearsOnCacheInvalidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, _ := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	source := syncfixture.PiebaldSource(virtualPath)
	engine := newPiebaldProcessFixtureEngine(t, root, &syncfixture.FixtureProvider{})
	key, _, ok := sourcefile.PiebaldFailureSourcePaths(source)
	require.True(t, ok)
	identity, err := engine.files.CapturePiebaldFailureIdentity(dbPath)
	require.NoError(t, err)
	engine.files.PiebaldFailureMemo[key] = sourcefile.PiebaldFailureMemoEntry{
		Identity: identity,
		Err:      errors.New("stale failure"),
	}

	engine.clearWatcherOverflowCaches(t.Context())
	assert.Empty(t, engine.files.PiebaldFailureMemo)

	engine.files.PiebaldFailureMemo[key] = sourcefile.PiebaldFailureMemoEntry{
		Identity: identity,
		Err:      errors.New("stale failure"),
	}
	require.NoError(t, engine.ResetCachesAfterSwap(t.Context()))
	assert.Empty(t, engine.files.PiebaldFailureMemo)
}

func countProcessFixtureCalls(calls []string, want string) int {
	count := 0
	for _, call := range calls {
		if call == want {
			count++
		}
	}
	return count
}

func collectProcessFixtureResult(
	t *testing.T, engine *Engine, file parser.DiscoveredFile, result sourcefile.Result,
) SyncStats {
	t.Helper()
	results := make(chan syncJob, 1)
	results <- syncJob{
		Result:        result,
		agent:         file.Agent,
		path:          file.Path,
		containerPath: result.SqliteContainerResultPath,
	}
	close(results)
	return engine.collectAndBatch(
		t.Context(), results, 1, 1, nil, sessionwrite.ModeDefault,
	)
}

func TestProcessFileProviderZCodeVirtualSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := writeProcessProviderZCodeDB(t, filepath.Join(root, ".zcode", "cli"))
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZCode: {filepath.Join(root, ".zcode", "cli")},
		},
		Machine: "devbox",
	})

	files := requireClassifyProviderChangedPath(t, engine, dbPath)
	require.Len(t, files, 1)
	assert.Equal(t, dbPath+"#session-001", files[0].Path)
	assert.Equal(t, parser.AgentZCode, files[0].Agent)
	assert.False(t, files[0].ForceParse)

	res := engine.files.Process(t.Context(), files[0])

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.True(t, res.ForceReplace)
	assert.NotZero(t, res.Mtime)
	assert.Equal(t, "zcode:session-001", res.Results[0].Session.ID)
	assert.Equal(t, parser.AgentZCode, res.Results[0].Session.Agent)
	assert.Equal(t, "devbox", res.Results[0].Session.Machine)
	require.Len(t, res.Results[0].Messages, 3)
	assert.Equal(t, parser.RoleAssistant, res.Results[0].Messages[1].Role)
	assert.True(t, res.Results[0].Messages[1].HasToolUse)
	require.Len(t, res.Results[0].Messages[1].ToolCalls, 1)
	assert.Equal(t, "call-read", res.Results[0].Messages[1].ToolCalls[0].ToolUseID)
	require.Len(t, res.Results[0].UsageEvents, 1)
	assert.Equal(t, 1, res.Results[0].UsageEvents[0].InputTokens)
	assert.Equal(t, 2, res.Results[0].UsageEvents[0].OutputTokens)
}

func TestProcessFileProviderAuthoritativeUsesInjectedProvider(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "owned.jsonl")
	provider := syncfixture.NewFixtureProvider(
		parser.SourceRef{
			Provider:       parser.AgentCowork,
			Key:            "source-owned",
			DisplayPath:    sourcePath,
			FingerprintKey: sourcePath,
			ProjectHint:    "fixture-project",
		},
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: syncfixture.FixtureResult(
					"cowork:owned",
					parser.AgentCowork,
					"fixture-project",
					sourcePath,
					fingerprint,
				),
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
			ForceReplace:      true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentCowork,
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.False(t, res.Skip)
	assert.True(t, res.ForceReplace)
	assert.Equal(t, fingerprint.MTimeNS, res.Mtime)
	assert.Equal(t, []string{"find-source", "fingerprint", "parse"}, provider.Calls)
	require.Len(t, provider.FindRequests, 1)
	assert.True(t, provider.FindRequests[0].RequireFreshSource)
	assert.Equal(t, sourcePath, provider.FindRequests[0].StoredFilePath)
	assert.Equal(t, parser.AgentCowork, res.Results[0].Session.Agent)
	assert.Equal(t, "cowork:owned", res.Results[0].Session.ID)
	assert.Equal(t, "devbox", res.Results[0].Session.Machine)
	assert.Equal(t, "fixture-project", res.Results[0].Session.Project)
}

func TestProcessFileProviderAuthoritativeKeepsRetryStatePerResult(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "retry.jsonl")
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath),
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{
				{
					Result: syncfixture.FixtureResult(
						"cowork:current",
						parser.AgentCowork,
						"fixture-project",
						sourcePath,
						fingerprint,
					),
					DataVersion: parser.DataVersionCurrent,
				},
				{
					Result: syncfixture.FixtureResult(
						"cowork:retry",
						parser.AgentCowork,
						"fixture-project",
						sourcePath,
						fingerprint,
					),
					DataVersion: parser.DataVersionNeedsRetry,
				},
			},
			ResultSetComplete: true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentCowork,
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 2)
	assert.False(t, res.NeedsRetryForSession("cowork:current"))
	assert.True(t, res.NeedsRetryForSession("cowork:retry"))
	assert.False(t, res.SuppressesPresenceSweepForRetry())
}

func TestSyncSingleSessionKeepsRetryStatePerResult(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "retry.jsonl")
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath),
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{
				{
					Result: syncfixture.FixtureResult(
						"cowork:current",
						parser.AgentCowork,
						"fixture-project",
						sourcePath,
						fingerprint,
					),
					DataVersion: parser.DataVersionCurrent,
				},
				{
					Result: syncfixture.FixtureResult(
						"cowork:retry",
						parser.AgentCowork,
						"fixture-project",
						sourcePath,
						fingerprint,
					),
					DataVersion: parser.DataVersionNeedsRetry,
				},
			},
			ResultSetComplete: true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	_, _, err := engine.processAndWriteSessionFile(
		t.Context(),
		parser.DiscoveredFile{Path: sourcePath, Agent: parser.AgentCowork},
		"cowork:current",
	)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentDataVersion(),
		engine.writer.DB.GetSessionDataVersion(t.Context(), "cowork:current"),
		"a sibling retry must not leave the valid session stale")
	assert.Less(t, engine.writer.DB.GetSessionDataVersion(t.Context(), "cowork:retry"),
		db.CurrentDataVersion(),
		"the retrying session must remain stale")
}

func TestSyncSingleSessionPartialFullWritesQueueNewChild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		includeLater bool
		failureSQL   string
		wantError    string
	}{
		{
			name:         "later member fails",
			includeLater: true,
			failureSQL: `
				CREATE TRIGGER fail_later_member_write
				BEFORE INSERT ON sessions
				WHEN NEW.id = 'cowork:later'
				BEGIN
					SELECT RAISE(FAIL, 'injected later member write failure');
				END`,
			wantError: "injected later member write failure",
		},
		{
			name: "spawner completion fails after content commit",
			failureSQL: fmt.Sprintf(`
				CREATE TRIGGER fail_spawner_write_completion
				BEFORE UPDATE OF data_version ON sessions
				WHEN NEW.id = 'cowork:spawner' AND NEW.data_version = %d
				BEGIN
					SELECT RAISE(FAIL, 'injected spawner completion failure');
				END`, db.CurrentDataVersion()),
			wantError: "injected spawner completion failure",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sourcePath, fingerprint := syncfixture.WriteProviderSource(
				t, root, "partial-write.jsonl",
			)
			spawner := syncfixture.FixtureResult(
				"cowork:spawner", parser.AgentCowork, "fixture-project",
				sourcePath, fingerprint,
			)
			spawner.Messages[0] = parser.ParsedMessage{
				Ordinal: 0, Role: parser.RoleAssistant,
				Content: "spawn child", Timestamp: spawner.Session.StartedAt,
				HasToolUse: true,
				ToolCalls: []parser.ParsedToolCall{{
					ToolUseID: "spawn-child", ToolName: "Agent", Category: "Task",
					SubagentSessionID: "cowork:child",
				}},
			}
			results := []parser.ParseResultOutcome{{
				Result: spawner, DataVersion: parser.DataVersionCurrent,
			}}
			if tc.includeLater {
				results = append(results, parser.ParseResultOutcome{
					Result: syncfixture.FixtureResult(
						"cowork:later", parser.AgentCowork, "fixture-project",
						sourcePath, fingerprint,
					),
					DataVersion: parser.DataVersionCurrent,
				})
			}
			provider := syncfixture.NewFixtureProvider(
				syncfixture.FixtureSource(sourcePath), fingerprint,
				parser.ParseOutcome{
					Results: results, ResultSetComplete: true, ForceReplace: true,
				},
			)
			provider.Caps.Source.MultiSessionSource = parser.CapabilitySupported
			engine := newProcessFixtureEngine(t, root, provider)
			database := engine.writer.DB
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "cowork:spawner", Agent: string(parser.AgentCowork),
				Project: "fixture-project", Machine: "devbox", FilePath: &sourcePath,
			}))
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "cowork:child", Agent: string(parser.AgentCowork),
				Project: "fixture-project", Machine: "devbox",
			}))

			raw, err := sql.Open("sqlite3", database.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			_, err = raw.ExecContext(t.Context(), tc.failureSQL+`;
				CREATE TRIGGER fail_partial_parent_repair
				BEFORE UPDATE OF parent_session_id ON sessions
				WHEN NEW.id = 'cowork:child'
				BEGIN
					SELECT RAISE(FAIL, 'injected partial parent repair failure');
				END`)
			require.NoError(t, err)

			syncErr := engine.SyncSingleSession("cowork:spawner")

			require.ErrorContains(t, syncErr, tc.wantError)
			require.ErrorContains(t, syncErr, "injected partial parent repair failure",
				"committed message content must activate deferred repair")
			var edgeCount int
			require.NoError(t, database.Reader().QueryRow(t.Context(), `
				SELECT count(*) FROM tool_calls
				WHERE session_id = 'cowork:spawner'
				  AND subagent_session_id = 'cowork:child'`,
			).Scan(&edgeCount))
			assert.Equal(t, 1, edgeCount,
				"the partial write must commit its new spawn edge")
			var queuedRepairs int
			require.NoError(t, database.Reader().QueryRow(t.Context(), `
				SELECT count(*) FROM subagent_parent_repair_queue
				WHERE session_id = 'cowork:child'`,
			).Scan(&queuedRepairs))
			assert.Equal(t, 1, queuedRepairs,
				"the new child must remain durable after partial failure")
		})
	}
}

func TestSyncSingleSessionPartialFullWriteRepairsAttemptedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(
		t, root, "partial-parent-write.jsonl",
	)
	child := syncfixture.FixtureResult(
		"cowork:child", parser.AgentCowork, "fixture-project",
		sourcePath, fingerprint,
	)
	child.Session.ParentSessionID = "cowork:path-parent"
	child.Session.RelationshipType = parser.RelSubagent
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath), fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: child, DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
			ForceReplace:      true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)
	database := engine.writer.DB
	actualParent := "cowork:spawner"
	started := "2026-01-01T00:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: actualParent, Agent: string(parser.AgentCowork),
		Project: "fixture-project", Machine: "devbox", StartedAt: &started,
		MessageCount: 1,
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "cowork:child", Agent: string(parser.AgentCowork),
		Project: "fixture-project", Machine: "devbox",
		ParentSessionID: &actualParent, RelationshipType: string(parser.RelSubagent),
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: actualParent, Ordinal: 0, Role: string(parser.RoleAssistant),
		Content: "spawn child", HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "spawn-child", ToolName: "Agent",
			SubagentSessionID: "cowork:child",
		}},
	}}))

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER fail_child_write_completion
		BEFORE UPDATE OF data_version ON sessions
		WHEN NEW.id = 'cowork:child' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected child completion failure');
		END`, db.CurrentDataVersion()))
	require.NoError(t, err)

	syncErr := engine.SyncSingleSession("cowork:child")

	require.ErrorContains(t, syncErr, "injected child completion failure")
	stored, err := database.GetSession(t.Context(), "cowork:child")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.ParentSessionID)
	assert.Equal(t, actualParent, *stored.ParentSessionID,
		"deferred repair must reconcile the partially written session itself")
}

func TestProcessFileProviderAuthoritativeSuppressesUncleanSkipCache(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "unclean.jsonl")
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath),
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: syncfixture.FixtureResult(
					"cowork:unclean",
					parser.AgentCowork,
					"fixture-project",
					sourcePath,
					fingerprint,
				),
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: false,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentCowork,
	})

	require.NoError(t, res.Err)
	assert.True(t, res.CacheSkip)
	assert.True(t, res.NoCacheSkip)
	assert.True(t, res.SuppressPresenceSweep)
}

func TestProcessFileProviderAuthoritativeUsesSkipReasonCacheKey(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "skip.jsonl")
	source := syncfixture.FixtureSource(sourcePath)
	source.FingerprintKey = sourcePath + "#provider-key"
	provider := syncfixture.NewFixtureProvider(
		source,
		fingerprint,
		parser.ParseOutcome{
			SkipReason:        parser.SkipNonInteractive,
			ResultSetComplete: true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentCowork,
	})

	require.NoError(t, res.Err)
	assert.True(t, res.Skip)
	assert.True(t, res.CacheSkip)
	assert.False(t, res.NoCacheSkip)
	assert.Equal(t, sessionwrite.ProviderAgentSkipCacheKey(source.FingerprintKey, parser.AgentCowork),
		res.SkipCacheKey(sourcePath),
	)
}

func TestProcessFileProviderAuthoritativeForceParseAllowsStaleSourceLookup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "force.jsonl")
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath),
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: syncfixture.FixtureResult(
					"cowork:force",
					parser.AgentCowork,
					"fixture-project",
					sourcePath,
					fingerprint,
				),
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:       sourcePath,
		Agent:      parser.AgentCowork,
		ForceParse: true,
	})

	require.NoError(t, res.Err)
	require.Len(t, provider.FindRequests, 1)
	assert.False(t, provider.FindRequests[0].RequireFreshSource)
	require.Len(t, provider.ParseRequests, 1)
	assert.True(t, provider.ParseRequests[0].ForceParse)
}

func TestProcessFileProviderAuthoritativeNotFoundFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "missing.jsonl")
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath),
		fingerprint,
		parser.ParseOutcome{ResultSetComplete: true},
	)
	provider.FindFound = false
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentCowork,
	})

	require.Error(t, res.Err)
	require.ErrorContains(t, res.Err, "provider source not found")
	assert.Equal(t, []string{"find-source"}, provider.Calls)
}

func TestProcessFileProviderAuthoritativeStreamedValidationFailureCachesFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "mixed.jsonl")
	// A composite-fingerprint source needs a hash before its failure can cache.
	fingerprint.Hash = "mixed-hash"
	provider := syncfixture.NewFixtureProvider(
		syncfixture.FixtureSource(sourcePath),
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{
				{
					Result: syncfixture.FixtureResult(
						"cowork:valid",
						parser.AgentCowork,
						"fixture-project",
						sourcePath,
						fingerprint,
					),
					DataVersion: parser.DataVersionCurrent,
				},
				{
					Result: syncfixture.FixtureResult(
						"wrong:prefix",
						parser.AgentCowork,
						"fixture-project",
						sourcePath,
						fingerprint,
					),
					DataVersion: parser.DataVersionCurrent,
				},
			},
			ResultSetComplete: true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)

	res := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  sourcePath,
		Agent: parser.AgentCowork,
	})

	require.ErrorContains(t, res.Err, `"wrong:prefix" must use prefix "cowork:"`)
	assert.Empty(t, res.Results, "a validation failure mid-parse must publish nothing")
	assert.True(t, res.NoCacheSkip)
	// A validation failure is a stable source defect, so it caches even though its message is not a malformed-parse marker.
	assert.True(t, res.CacheFailure, "a streamed validation failure must take the validation branch")
	assert.Equal(t, sessionwrite.ProviderAgentSkipCacheKey(sourcePath, parser.AgentCowork), res.FailureCacheKey)
}

func TestSyncSingleSessionProviderAuthoritativeBypassesProviderSkipCache(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath, fingerprint := syncfixture.WriteProviderSource(t, root, "single.jsonl")
	source := syncfixture.FixtureSource(sourcePath)
	source.FingerprintKey = sourcePath + "#provider-key"
	provider := syncfixture.NewFixtureProvider(
		source,
		fingerprint,
		parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: syncfixture.FixtureResult(
					"cowork:single",
					parser.AgentCowork,
					"fixture-project",
					sourcePath,
					fingerprint,
				),
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	)
	engine := newProcessFixtureEngine(t, root, provider)
	engine.writer.CacheSkip(source.FingerprintKey, fingerprint.MTimeNS)

	require.NoError(t, engine.SyncSingleSession("cowork:single"))

	assert.Equal(t,
		[]string{
			"find-source",
			"find-source",
			"fingerprint",
			"parse",
		},
		provider.Calls,
	)
	require.Len(t, provider.FindRequests, 2)
	assert.Equal(t, "single", provider.FindRequests[0].RawSessionID)
	assert.False(t, provider.FindRequests[1].RequireFreshSource)
	require.Len(t, provider.ParseRequests, 1)
	assert.True(t, provider.ParseRequests[0].ForceParse)
	engine.writer.SkipMu.RLock()
	_, cached := engine.writer.SkipCache[source.FingerprintKey]
	engine.writer.SkipMu.RUnlock()
	assert.False(t, cached)
}

func TestCacheSkipRetainsOnlyLatestSourceHashKey(t *testing.T) {
	t.Parallel()
	engine := bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			SkipCache:        make(map[string]int64),
			SkipFingerprints: make(map[string]string),
		},
	})
	const (
		plain = "/archive/session.jsonl"
		base  = plain + "?source_hash="
	)
	engine.writer.CacheSkip(plain, 1)
	engine.writer.CacheSkip(base+"old", 1)
	engine.writer.CacheSkip(base+"new", 1)

	assert.Equal(t, map[string]int64{base + "new": 1}, engine.SnapshotSkipCache())
}

func TestNewEngineNormalizesLegacySourceHashSkipDuplicates(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	const (
		plain     = "/archive/session.jsonl"
		hashBase  = plain + "?source_hash="
		unrelated = "/archive/unrelated.jsonl"
	)
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{
		plain:            1,
		hashBase + "old": 2,
		hashBase + "new": 3,
		unrelated:        4,
	}))

	engine := NewEngine(t.Context(), database, EngineConfig{})
	t.Cleanup(engine.Close)

	assert.Equal(t, map[string]int64{unrelated: 4}, engine.SnapshotSkipCache(),
		"ambiguous legacy hashes must reparse once instead of choosing a stale key")
}

func TestProcessFileProviderDevinSkipsStoredFreshSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, transcriptPath := syncfixture.WriteDevinFixture(
		t,
		root,
		"session-001",
		"Initial reply",
		1700000000,
		1700000005,
	)
	virtualPath := parser.VirtualSourcePath(dbPath, "session-001")
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDevin: {root},
		},
		Machine: "devbox",
	})

	first := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentDevin,
	})
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)
	require.Equal(t, virtualPath, engine.FindSourceFile(t.Context(), "devin:session-001"))
	storedMtime := first.Results[0].Session.File.Mtime
	require.NotZero(t, storedMtime)
	assert.GreaterOrEqual(t, storedMtime, transcriptProcessProviderMtime(t, transcriptPath))

	written, _, failed, _ := engine.writer.WriteBatch(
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

	_, dbStoredMtime, ok := database.GetSessionFileInfo(t.Context(), "devin:session-001")
	require.True(t, ok)
	assert.Equal(t, storedMtime, dbStoredMtime)
	assert.Equal(t, storedMtime, engine.SourceMtime(t.Context(), "devin:session-001"))

	second := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentDevin,
	})

	require.NoError(t, second.Err)
	assert.True(t, second.Skip)
	assert.True(t, second.CacheSkip)
	assert.Equal(t, storedMtime, second.Mtime)
	assert.Empty(t, second.Results)
}

func TestProcessFileProviderDevinReparsesTranscriptOnlyChange(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, transcriptPath := syncfixture.WriteDevinFixture(
		t,
		root,
		"session-002",
		"Initial reply",
		1700000000,
		1700000005,
	)
	virtualPath := parser.VirtualSourcePath(dbPath, "session-002")
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDevin: {root},
		},
		Machine: "devbox",
	})

	first := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentDevin,
	})
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)
	written, _, failed, _ := engine.writer.WriteBatch(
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
	before := engine.SourceMtime(t.Context(), "devin:session-002")

	future := time.Now().Add(2 * time.Second)
	syncfixture.WriteDevinTranscript(t, transcriptPath, "Updated reply")
	require.NoError(t, os.Chtimes(transcriptPath, future, future))

	after := engine.SourceMtime(t.Context(), "devin:session-002")
	assert.Greater(t, after, before)

	second := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path:  virtualPath,
		Agent: parser.AgentDevin,
	})
	require.NoError(t, second.Err)
	assert.False(t, second.Skip)
	require.Len(t, second.Results, 1)
	assert.Greater(t, second.Results[0].Session.File.Mtime, first.Results[0].Session.File.Mtime)
	assert.Equal(t, "Updated reply", second.Results[0].Messages[1].Content)
}

func TestSyncAllProviderDevinMissingDBPreservesArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, _ := syncfixture.WriteDevinFixture(
		t,
		root,
		"session-003",
		"Archived reply",
		1700000000,
		1700000005,
	)
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDevin: {root},
		},
		Machine: "devbox",
	})

	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	assertProviderProcessMessageContent(
		t,
		database,
		"devin:session-003",
		"Ship it",
		"Archived reply",
	)

	require.NoError(t, os.Remove(dbPath))
	stats = engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, stats.Synced)
	assertProviderProcessMessageContent(
		t,
		database,
		"devin:session-003",
		"Ship it",
		"Archived reply",
	)
	assert.Empty(t, engine.FindSourceFile(t.Context(), "devin:session-003"))
	assert.Zero(t, engine.SourceMtime(t.Context(), "devin:session-003"))
}

func transcriptProcessProviderMtime(t *testing.T, transcriptPath string) int64 {
	t.Helper()
	info, err := os.Stat(transcriptPath)
	require.NoError(t, err)
	return info.ModTime().UnixNano()
}

func assertProviderProcessMessageContent(
	t *testing.T,
	database *db.DB,
	sessionID string,
	want ...string,
) {
	t.Helper()
	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, len(want))
	for i, content := range want {
		assert.Equal(t, content, msgs[i].Content)
	}
}

func newProcessFixtureEngine(
	t *testing.T,
	root string,
	provider *syncfixture.FixtureProvider,
) *Engine {
	t.Helper()
	return NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCowork: {root},
		},
		Machine:           "devbox",
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	})
}

func newPiebaldProcessFixtureProvider(
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	outcome parser.ParseOutcome,
) *syncfixture.FixtureProvider {
	provider := syncfixture.NewFixtureProvider(source, fingerprint, outcome)
	provider.Def.Type = parser.AgentPiebald
	provider.Def.DisplayName = "Piebald"
	provider.Def.IDPrefix = "piebald:"
	return provider
}

func newPiebaldProcessFixtureEngine(
	t *testing.T,
	root string,
	provider *syncfixture.FixtureProvider,
) *Engine {
	t.Helper()
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPiebald: {root},
		},
		Machine:           "devbox",
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentPiebald: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	return engine
}

func writeProcessProviderZCodeDB(t *testing.T, cliRoot string) string {
	t.Helper()
	dbDir := filepath.Join(cliRoot, "db")
	require.NoError(t, os.MkdirAll(dbDir, 0o755))
	dbPath := filepath.Join(dbDir, "db.sqlite")
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	syncfixture.MustExec(t, database, `
		CREATE TABLE session (
			id TEXT PRIMARY KEY NOT NULL,
			project_id TEXT,
			workspace_id TEXT,
			directory TEXT,
			title TEXT,
			time_created TEXT,
			time_updated TEXT
		);
		CREATE TABLE model_usage (
			session_id TEXT NOT NULL,
			turn_id TEXT,
			provider_id TEXT,
			model_id TEXT,
			status TEXT,
			input_tokens INTEGER,
			output_tokens INTEGER,
			reasoning_tokens INTEGER,
			cache_creation_input_tokens INTEGER,
			cache_read_input_tokens INTEGER,
			computed_total_tokens INTEGER,
			started_at TEXT,
			completed_at TEXT,
			duration_ms INTEGER,
			tool_call_count INTEGER
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY NOT NULL,
			session_id TEXT NOT NULL,
			time_created TEXT,
			data TEXT
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY NOT NULL,
			message_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			data TEXT
		);
	`)
	syncfixture.MustExec(t, database,
		`INSERT INTO session (
			id, project_id, workspace_id, directory, title,
			time_created, time_updated
		) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"session-001", "project-7", "workspace-19", "/Users/alice/code/acme-app",
		"Acme session", "2026-07-06T13:00:01Z", "2026-07-06T13:05:00Z",
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO model_usage (
			session_id, turn_id, provider_id, model_id, status,
			input_tokens, output_tokens, reasoning_tokens,
			cache_creation_input_tokens, cache_read_input_tokens,
			computed_total_tokens, started_at, completed_at,
			duration_ms, tool_call_count
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"session-001", "1", "builtin:bigmodel-coding-plan", "claude-sonnet-4-6", "done",
		int64(1), int64(2), int64(0), int64(0), int64(0), int64(3),
		"2026-07-06T13:00:02Z", "2026-07-06T13:00:03Z", int64(1000), int64(1),
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO message (
			id, session_id, time_created, data
		) VALUES (?, ?, ?, ?)`,
		"msg-1", "session-001", "2026-07-06T13:00:01Z", `{"role":"user"}`,
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO part (
			id, message_id, session_id, data
		) VALUES (?, ?, ?, ?)`,
		"part-1", "msg-1", "session-001", `{"type":"text","text":"Inspect the auth flow."}`,
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO message (
			id, session_id, time_created, data
		) VALUES (?, ?, ?, ?)`,
		"msg-2", "session-001", "2026-07-06T13:00:02Z",
		`{"role":"assistant","modelID":"claude-sonnet-4-6"}`,
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO part (
			id, message_id, session_id, data
		) VALUES (?, ?, ?, ?)`,
		"part-2", "msg-2", "session-001",
		`{"type":"tool_use","id":"call-read","name":"Read","input":{"file_path":"auth.go"}}`,
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO message (
			id, session_id, time_created, data
		) VALUES (?, ?, ?, ?)`,
		"msg-3", "session-001", "2026-07-06T13:00:03Z", `{"role":"user"}`,
	)
	syncfixture.MustExec(t, database,
		`INSERT INTO part (
			id, message_id, session_id, data
		) VALUES (?, ?, ?, ?)`,
		"part-3", "msg-3", "session-001",
		`{"type":"tool_result","tool_use_id":"call-read","content":"package auth"}`,
	)
	return dbPath
}
