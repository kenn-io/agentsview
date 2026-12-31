package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func startBackupTestDaemon(t *testing.T) (dataDir string, database *archivedb.DB) {
	t.Helper()
	dataDir = clitest.DataDir(t)
	path := clitest.SessionsDBPath(dataDir)
	coretest.EnsureAt(t, path)
	database, err := archivedb.Wrap(db.Open(t.Context(), path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	runtimetest.RegisterTestRuntime(t, dataDir, clitest.StartPlanUsageTestDaemon(t, dataDir, database), false)
	return dataDir, database
}

func saveBackupTestSession(t *testing.T, database *archivedb.DB, id, content string) {
	t.Helper()
	coretest.InsertSession(t, database.DB, id, "project")
	coretest.InsertMessages(t, database.DB, db.Message{SessionID: id, Role: "user", Content: content, ContentLength: len(content)})
}

func runBackup(t *testing.T, args ...string) string {
	t.Helper()
	out, err := clitest.ExecuteCommand(newRootCommand(), append([]string{"backup"}, args...)...)
	require.NoError(t, err, out)
	return out
}

func TestBackupOfARunningArchiveRestoresEachSnapshot(t *testing.T) {
	dataDir, database := startBackupTestDaemon(t)
	for i := range 200 {
		saveBackupTestSession(t, database, fmt.Sprintf("first-%d", i), fmt.Sprintf("question %d", i))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dataDir, "assets"), 0o700))
	clitest.WriteTestFile(t, filepath.Join(dataDir, "assets", "image.png"), []byte("image"))
	clitest.WriteTestFile(t, filepath.Join(dataDir, "config.toml"), []byte("auth_token = \"secret\"\n"))
	repository := filepath.Join(t.TempDir(), "repository")

	runBackup(t, "create", repository)
	saveBackupTestSession(t, database, "second", "saved after the first backup")
	runBackup(t, "create", repository)

	snapshots := clitest.DecodeCLIJSON[[]backupSnapshot](t, runBackup(t, "list", repository, "--json"))
	require.Len(t, snapshots, 2)
	assert.Equal(t, int64(200), snapshots[0].Stats.Sessions)
	assert.Equal(t, int64(201), snapshots[1].Stats.Sessions)
	assert.Less(t, snapshots[1].BytesAdded, snapshots[0].BytesAdded/2, "the second snapshot must store only changes")
	assert.Contains(t, runBackup(t, "verify", repository), "is intact")

	for i, want := range []bool{false, true} {
		target := filepath.Join(t.TempDir(), "restored")
		runBackup(t, "restore", repository, target, "--snapshot", snapshots[i].ID, "--integrity-check")
		restored, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(target)))
		require.NoError(t, err)
		session, err := restored.GetSession(t.Context(), "second")
		require.NoError(t, err)
		assert.Equal(t, want, session != nil)
		messages, err := restored.GetMessages(t.Context(), "first-7", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, "question 7", messages[0].Content)
		require.NoError(t, restored.Close())
		assert.FileExists(t, filepath.Join(target, "assets", "image.png"))
		assert.NoFileExists(t, filepath.Join(target, "config.toml"), "credentials must not reach the backup")
	}
}

func TestBackupWithoutADaemonReleasesTheWriteLock(t *testing.T) {
	dataDir := clitest.DataDir(t)
	clitest.SeedSessionArchiveRows(t, dataDir, clitest.SessionSeed{ID: "one", Project: "project"})
	runBackup(t, "create", filepath.Join(t.TempDir(), "repository"))
	runtimetest.RequireWriteOwnerLockReleased(t, dataDir, "the backup must release the write lock")
}

func TestBackupRefusesARepositoryInsideTheDataDirectory(t *testing.T) {
	dataDir := clitest.DataDir(t)
	clitest.SeedSessionArchiveRows(t, dataDir)
	_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "create", filepath.Join(dataDir, "backups"))
	require.ErrorContains(t, err, "outside the AgentsView data directory")
	assert.NoDirExists(t, filepath.Join(dataDir, "backups"))
}

func TestBackupForgetKeepsTheRemainingSnapshotRestorable(t *testing.T) {
	_, database := startBackupTestDaemon(t)
	saveBackupTestSession(t, database, "one", "first")
	repository := filepath.Join(t.TempDir(), "repository")
	runBackup(t, "create", repository)
	saveBackupTestSession(t, database, "two", "second")
	runBackup(t, "create", repository)
	snapshots := clitest.DecodeCLIJSON[[]backupSnapshot](t, runBackup(t, "list", repository, "--json"))
	require.Len(t, snapshots, 2)

	_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "forget", repository, snapshots[0].ID)
	require.Error(t, err, "the second snapshot still needs the first")
	runBackup(t, "forget", repository, snapshots[1].ID)
	runBackup(t, "restore", repository, filepath.Join(t.TempDir(), "restored"))
}

func TestDaemonResumesSavingWhenABackupClientDisappears(t *testing.T) {
	dataDir, database := startBackupTestDaemon(t)
	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	require.NoError(t, err)
	require.Equal(t, dataDir, cfg.DataDir)
	ctx, disconnect := context.WithCancel(t.Context())
	_, err = freezeArchive(ctx, cfg)
	require.NoError(t, err)

	saved := make(chan error, 1)
	go func() {
		saved <- database.UpsertSession(t.Context(), db.Session{ID: "after", Project: "p", Machine: "m", Agent: "claude"})
	}()
	disconnect()
	require.NoError(t, <-saved)
}
