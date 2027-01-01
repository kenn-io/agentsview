package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"

	"go.kenn.io/agentsview/internal/archivebackup"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/server"
)

func backupTestDataDir(t *testing.T) string {
	t.Helper()
	dataDir := clitest.DataDir(t)
	clitest.WriteTestFile(t, filepath.Join(dataDir, "telemetry-install-id"), []byte(strings.Repeat("a", 32)))
	return dataDir
}

func startBackupTestDaemon(t *testing.T) (dataDir string, database *archivedb.DB) {
	t.Helper()
	dataDir = backupTestDataDir(t)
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

// createBackup runs in its own process, as it does for users. SQLite's locks
// belong to a process, so the test daemon and the backup must not share one.
func createBackup(t *testing.T, repository string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "backup", "create", repository)
	cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_REAL_CLI=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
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

	createBackup(t, repository)
	saveBackupTestSession(t, database, "second", "saved after the first backup")
	createBackup(t, repository)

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
		assert.FileExists(t, filepath.Join(target, "telemetry-install-id"))
		assert.NoFileExists(t, filepath.Join(target, "config.toml"), "credentials must not reach the backup")
	}
}

// schemaAndSearchHits describes an archive whose search indexes are ready.
func schemaAndSearchHits(t *testing.T, database *archivedb.DB) []string {
	t.Helper()
	require.NoError(t, database.RepairMessageFTS(t.Context()))
	rows, err := database.Reader().QueryContext(t.Context(), `
		SELECT type || ' ' || name || ' ' || COALESCE(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'
		UNION ALL SELECT 'state ' || key || ' ' || CAST(value AS TEXT) FROM stats WHERE key LIKE '%index%' OR key LIKE '%search%'
		UNION ALL SELECT 'word ' || count(*) FROM messages_fts WHERE messages_fts MATCH 'pelican'
		UNION ALL SELECT 'part ' || count(*) FROM message_trigram_fts WHERE message_trigram_fts MATCH 'eli'
		UNION ALL SELECT 'title ' || count(*) FROM session_name_trigram_fts WHERE session_name_trigram_fts MATCH 'ero'
		UNION ALL SELECT 'tool ' || count(*) FROM tool_result_trigram_fts WHERE tool_result_trigram_fts MATCH 'ami'
		ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestBackupLeavesOutSearchIndexesThatTheRestoredArchiveRebuilds(t *testing.T) {
	_, database := startBackupTestDaemon(t)
	coretest.InsertSession(t, database.DB, "birds", "project", func(s *db.Session) { s.FirstMessage = new("about herons") })
	for i := range 300 {
		coretest.InsertMessages(t, database.DB, db.Message{
			SessionID: "birds", Ordinal: i, Role: "assistant", Content: fmt.Sprintf("a pelican, seen %d times", i),
			ToolCalls: []db.ToolCall{{SessionID: "birds", ToolName: "Read", Category: "Read", ToolUseID: strconv.Itoa(i), ResultContent: "flamingo"}},
		})
	}
	want := schemaAndSearchHits(t, database)
	require.Contains(t, want, "word 300")
	require.Contains(t, want, "part 300")
	require.Contains(t, want, "title 1")
	require.Contains(t, want, "tool 300")
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)

	manifests, err := archivebackup.List(repository)
	require.NoError(t, err)
	assert.Contains(t, manifests[0].OmittedTables, "messages_fts_data")
	assert.Contains(t, manifests[0].OmittedTables, "tool_result_trigram_fts_data")
	target := filepath.Join(t.TempDir(), "restored")
	runBackup(t, "restore", repository, target, "--integrity-check")
	restored, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(target)))
	require.NoError(t, err)
	defer restored.Close()
	assert.Equal(t, want, schemaAndSearchHits(t, restored))
}

func TestRestoreKeepsWhatAgentsViewCannotRebuild(t *testing.T) {
	dataDir, database := startBackupTestDaemon(t)
	saveBackupTestSession(t, database, "one", "a pelican")
	for _, statement := range []string{
		// SQLite stores no sizes for message_trigram_fts, so this name is free.
		"CREATE TABLE message_trigram_fts_docsize (note TEXT)",
		"PRAGMA writable_schema = ON",
		"UPDATE sqlite_master SET sql = replace(sql, 'columnsize=0', 'columnsize = 0') WHERE name = 'message_trigram_fts'",
		"PRAGMA writable_schema = RESET",
		"INSERT INTO message_trigram_fts_docsize VALUES ('mine')",
		"CREATE VIRTUAL TABLE my_fts USING fts5(note, content='')",
		"INSERT INTO my_fts(rowid, note) VALUES (1, 'heron')",
		"CREATE TRIGGER my_trigger AFTER INSERT ON message_trigram_fts_docsize BEGIN SELECT 'messages_fts'; END",
		`INSERT INTO image_text_cache(image_hash, processor, provider, model, revision, text, succeeded)
			VALUES ('image', 'test', 'test', 'model', '1', 'text in a screenshot', 1)`,
	} {
		_, err := database.Writer().ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	clitest.WriteTestFile(t, filepath.Join(dataDir, "config.toml"), []byte("[image_text]\nenabled = true\nlocal = true\n"))
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)
	target := filepath.Join(t.TempDir(), "restored")
	runBackup(t, "restore", repository, target, "--integrity-check")

	t.Setenv("AGENTSVIEW_DATA_DIR", target)
	// This archive has no search indexes yet, so there is nothing to leave out.
	second := filepath.Join(t.TempDir(), "backup of the restored archive")
	createBackup(t, second)
	exact := filepath.Join(t.TempDir(), "exact")
	runBackup(t, "restore", second, exact, "--integrity-check")
	original, err := os.ReadFile(clitest.SessionsDBPath(target))
	require.NoError(t, err)
	copied, err := os.ReadFile(clitest.SessionsDBPath(exact))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(original, copied), "an archive without search indexes must come back unchanged")
	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	require.NoError(t, err)
	require.Equal(t, target, cfg.DataDir)
	restored, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(target)))
	require.NoError(t, err)
	defer restored.Close()
	runtime, err := newImageTextRuntime(cfg, restored)
	require.NoError(t, err)
	idle := server.NewIdleTracker(time.Hour, func() {})
	require.NoError(t, runtime.job(idle).Run(t.Context()))
	var note, text string
	var hits, triggers int
	require.NoError(t, restored.Reader().QueryRowContext(t.Context(), `SELECT
		(SELECT note FROM message_trigram_fts_docsize), (SELECT text FROM image_text_cache),
		(SELECT count(*) FROM my_fts WHERE my_fts MATCH 'heron'),
		(SELECT count(*) FROM sqlite_master WHERE name = 'my_trigger')`).Scan(&note, &text, &hits, &triggers))
	assert.Equal(t, "mine", note)
	assert.Equal(t, "text in a screenshot", text)
	assert.Equal(t, 1, hits)
	assert.Equal(t, 1, triggers)
}

func TestBackupWithoutADaemonReleasesTheWriteLock(t *testing.T) {
	dataDir := backupTestDataDir(t)
	clitest.SeedSessionArchiveRows(t, dataDir, clitest.SessionSeed{ID: "one", Project: "project"})
	createBackup(t, filepath.Join(t.TempDir(), "repository"))
	runtimetest.RequireWriteOwnerLockReleased(t, dataDir, "the backup must release the write lock")
}

func TestBackupRefusesARepositoryInsideTheDataDirectory(t *testing.T) {
	dataDir := backupTestDataDir(t)
	clitest.SeedSessionArchiveRows(t, dataDir)
	_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "create", filepath.Join(dataDir, "backups"))
	require.ErrorContains(t, err, "outside the AgentsView data directory")
	assert.NoDirExists(t, filepath.Join(dataDir, "backups"))
}

func TestBackupForgetKeepsTheRemainingSnapshotRestorable(t *testing.T) {
	_, database := startBackupTestDaemon(t)
	saveBackupTestSession(t, database, "one", "first")
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)
	saveBackupTestSession(t, database, "two", "second")
	createBackup(t, repository)
	snapshots := clitest.DecodeCLIJSON[[]backupSnapshot](t, runBackup(t, "list", repository, "--json"))
	require.Len(t, snapshots, 2)

	_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "forget", repository, snapshots[0].ID)
	require.Error(t, err, "the second snapshot still needs the first")
	runBackup(t, "forget", repository, snapshots[1].ID)
	assert.Contains(t, runBackup(t, "forget", repository), "Deleted 0 snapshot(s)", "must finish an interrupted run")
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

// removeNewestPacks loses the storage that the newest snapshot added.
func removeNewestPacks(t *testing.T, repository string, before []string) {
	t.Helper()
	removed := 0
	for _, pack := range backupPacks(t, repository) {
		if !slices.Contains(before, pack) {
			require.NoError(t, os.Remove(pack))
			removed++
		}
	}
	require.Positive(t, removed)
}

func backupPacks(t *testing.T, repository string) []string {
	t.Helper()
	packs, err := filepath.Glob(filepath.Join(repository, "packs", "*", "*.avpack"))
	require.NoError(t, err)
	return packs
}

func TestBackupProtectsTheLastWorkingSnapshotOfADamagedRepository(t *testing.T) {
	_, database := startBackupTestDaemon(t)
	saveBackupTestSession(t, database, "one", "first")
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)
	packs := backupPacks(t, repository)
	saveBackupTestSession(t, database, "two", "second")
	createBackup(t, repository)
	snapshots := clitest.DecodeCLIJSON[[]backupSnapshot](t, runBackup(t, "list", repository, "--json"))
	removeNewestPacks(t, repository, packs)

	_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "create", repository)
	require.ErrorContains(t, err, "is damaged", "a new snapshot would share the missing storage")
	_, err = clitest.ExecuteCommand(newRootCommand(), "backup", "forget", repository, snapshots[0].ID)
	require.ErrorContains(t, err, "nothing was deleted")
	runBackup(t, "restore", repository, filepath.Join(t.TempDir(), "restored"), "--snapshot", snapshots[0].ID)
}

func TestBackupRefusesARepositoryOfAnotherApplication(t *testing.T) {
	backupTestDataDir(t)
	foreign := filepath.Join(t.TempDir(), "foreign")
	_, err := backup.Init(foreign)
	require.NoError(t, err)
	for _, args := range [][]string{{"create", foreign}, {"list", foreign}, {"forget", foreign, "snapshot"}} {
		_, err := clitest.ExecuteCommand(newRootCommand(), append([]string{"backup"}, args...)...)
		require.ErrorContains(t, err, "not a repository that agentsview backup created", args[0])
	}
}

func TestRestoreLeavesAnArchiveThatAppearedMeanwhile(t *testing.T) {
	_, database := startBackupTestDaemon(t)
	saveBackupTestSession(t, database, "one", "first")
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)
	target := filepath.Join(t.TempDir(), "restored")
	created := false
	_, err := archivebackup.Restore(t.Context(), repository, "", target, false, func(backup.ProgressEvent) {
		if !created {
			created = true
			require.NoError(t, os.Mkdir(target, 0o700))
			clitest.WriteTestFile(t, filepath.Join(target, "sessions.db"), []byte("someone else's archive"))
		}
	})
	require.Error(t, err)
	content, err := os.ReadFile(filepath.Join(target, "sessions.db"))
	require.NoError(t, err)
	assert.Equal(t, "someone else's archive", string(content))
	entries, err := os.ReadDir(filepath.Dir(target))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the partial restore must be removed")
}

func TestRestoreRefusesASnapshotOfANewerArchive(t *testing.T) {
	dataDir, database := startBackupTestDaemon(t)
	repository := filepath.Join(t.TempDir(), "repository")
	_, err := database.Writer().ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", db.CurrentDataVersion()+1))
	require.NoError(t, err)
	_, err = archivebackup.Create(t.Context(), repository, archivebackup.CreateOptions{
		DataDir: dataDir, DBPath: database.Path(), Freeze: database.FreezeForBackup,
	})
	require.NoError(t, err)
	target := filepath.Join(t.TempDir(), "restored")
	_, err = clitest.ExecuteCommand(newRootCommand(), "backup", "restore", repository, target)
	require.ErrorContains(t, err, "newer AgentsView")
	assert.NoDirExists(t, target)
}

func TestBackupRestoresAnArchiveWithAPendingUsageBackfill(t *testing.T) {
	dataDir, database := startBackupTestDaemon(t)
	pending := db.CurrentDataVersion() + db.UsageCounterFillVersionBase
	_, err := database.Writer().ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", pending))
	require.NoError(t, err)
	repository := filepath.Join(t.TempDir(), "repository")
	_, err = archivebackup.Create(t.Context(), repository, archivebackup.CreateOptions{
		DataDir: dataDir, DBPath: database.Path(), Freeze: database.FreezeForBackup,
	})
	require.NoError(t, err)
	runBackup(t, "restore", repository, filepath.Join(t.TempDir(), "restored"))
}

func TestRestoreRefusesADirectoryInsideTheRepository(t *testing.T) {
	startBackupTestDaemon(t)
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)
	staging := filepath.Join(repository, "staging")
	targets := map[string]string{"direct": filepath.Join(staging, "restored"), "relative": "restored"}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(staging, link); err != nil {
		t.Logf("not testing a symlink: %v", err)
	} else {
		targets["symlink"] = filepath.Join(link, "restored")
	}
	t.Chdir(staging)
	for name, target := range targets {
		_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "restore", repository, target)
		require.ErrorContains(t, err, "outside the backup repository", name)
	}
}

func TestBackupRefusesToReuseStorageThatOnlyAnOlderSnapshotLost(t *testing.T) {
	dataDir, database := startBackupTestDaemon(t)
	saveBackupTestSession(t, database, "one", "first")
	repository := filepath.Join(t.TempDir(), "repository")
	createBackup(t, repository)
	packs := backupPacks(t, repository)
	image := filepath.Join(dataDir, "assets", "image.png")
	require.NoError(t, os.MkdirAll(filepath.Dir(image), 0o700))
	clitest.WriteTestFile(t, image, []byte("image"))
	createBackup(t, repository)
	withImage := backupPacks(t, repository)
	require.NoError(t, os.Remove(image))
	createBackup(t, repository)
	clitest.WriteTestFile(t, image, []byte("image"))
	for _, damage := range []func(string) error{func(pack string) error { return os.Truncate(pack, 0) }, os.Remove} {
		for _, pack := range withImage {
			if !slices.Contains(packs, pack) {
				require.NoError(t, damage(pack))
			}
		}
		_, err := clitest.ExecuteCommand(newRootCommand(), "backup", "create", repository)
		require.ErrorContains(t, err, "the repository is damaged")
	}
}
