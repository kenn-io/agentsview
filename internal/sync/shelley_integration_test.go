package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	stdlibsync "sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

var (
	shelleyMainTemplateOnce  stdlibsync.Once
	shelleyMainTemplateBytes []byte
	errShelleyMainTemplate   error
)

func createShelleyMainDB(t *testing.T, dir string) string {
	t.Helper()

	shelleyMainTemplateOnce.Do(func() {
		templateDir := t.TempDir()

		dbPath := syncenv.CreateShelleyDB(t, templateDir)
		syncenv.SeedShelleyConvo(t, dbPath, "cMAIN1", "main", "/home/u/dev/app",
			"claude-sonnet-4-6", "", true,
			"2026-06-15T10:00:00Z", "2026-06-15T10:00:06Z", syncenv.MainConvoMsgs())
		shelleyMainTemplateBytes, errShelleyMainTemplate = os.ReadFile(dbPath)
	})
	require.NoError(t, errShelleyMainTemplate, "build Shelley main fixture")

	dbPath := filepath.Join(dir, "shelley.db")
	require.NoError(t, os.MkdirAll(dir, 0o755), "create Shelley fixture dir")
	require.NoError(t, os.WriteFile(dbPath, shelleyMainTemplateBytes, 0o600),
		"copy Shelley main fixture")
	return dbPath
}

func newShelleyEngine(t *testing.T, dirs ...string) (*sync.Engine, *archivedb.DB) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentShelley: dirs,
		},
		Machine: "local",
	})
	return engine, database
}

func TestSyncSingleSessionShelleyUsesVirtualSourcePath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := createShelleyMainDB(t, dir)

	engine, database := newShelleyEngine(t, dir)

	assert.Equal(t, dbPath+"#cMAIN1",
		engine.FindSourceFile(t.Context(), "shelley:cMAIN1"), "virtual source path")
	require.NoError(t, engine.SyncSingleSession("shelley:cMAIN1"))

	sess, err := database.GetSession(t.Context(), "shelley:cMAIN1")
	require.NoError(t, err)
	require.NotNil(t, sess, "session present")
	// The user prompt and the agent reply remain; the tool-result-only
	// carrier message is paired into the tool call and dropped.
	assert.Equal(t, 2, sess.MessageCount, "message count")
	assert.Equal(t, "app", sess.Project, "project")
	assert.Equal(t, dbPath+"#cMAIN1",
		database.GetSessionFilePath(t.Context(), "shelley:cMAIN1"), "stored file path")
}

func TestSyncSingleSessionShelleyForceRewritesUnchangedSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := createShelleyMainDB(t, dir)

	engine, database := newShelleyEngine(t, dir)
	require.NoError(t, engine.SyncSingleSession("shelley:cMAIN1"))
	sess, err := database.GetSession(t.Context(), "shelley:cMAIN1")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Equal(t, 2, sess.MessageCount)

	sess.MessageCount = 0
	require.NoError(t, database.UpsertSession(t.Context(), *sess))

	require.NoError(t, engine.SyncSingleSession("shelley:cMAIN1"))

	sess, err = database.GetSession(t.Context(), "shelley:cMAIN1")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, dbPath+"#cMAIN1",
		database.GetSessionFilePath(t.Context(), "shelley:cMAIN1"), "stored file path")
}

func TestSyncPathsShelleyRetriesAfterJournalRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := createShelleyMainDB(t, dir)
	engine, database := newShelleyEngine(t, dir)

	// The writer started a journal after committing the conversation but
	// stopped before writing any pages. Recovery only removes the journal.
	committed := time.Now().Add(-time.Minute)
	require.NoError(t, os.Chtimes(path, committed, committed))
	require.NoError(t, os.WriteFile(path+"-journal", []byte{0xd9, 0xd5, 0x05, 0xf9}, 0o600))
	// A coarse filesystem can give both files the same timestamp.
	require.NoError(t, os.Chtimes(path+"-journal", committed, committed))
	engine.SyncPaths([]string{path})
	failures, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	require.Len(t, failures, 1)

	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "SELECT * FROM conversations")
	require.NoError(t, conn.Close())
	require.NoError(t, err)
	require.NoFileExists(t, path+"-journal")

	engine.SyncPaths([]string{path})
	session, err := database.GetSession(t.Context(), "shelley:cMAIN1")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 2, session.MessageCount)
}

func TestSyncPathsShelleyDeletedPhysicalDBPreservesSessions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := createShelleyMainDB(t, dir)

	engine, database := newShelleyEngine(t, dir)
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	require.NoError(t, os.Remove(dbPath))

	engine.SyncPaths([]string{dbPath})

	// The SQLite store is a persistent archive: removing the backing DB file
	// must not delete the already-synced session.
	sess, err := database.GetSession(t.Context(), "shelley:cMAIN1")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "shelley:cMAIN1", sess.ID)
}

func deleteShelleyConvo(t *testing.T, path, id string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "DELETE FROM messages WHERE conversation_id = ?; DELETE FROM conversations WHERE conversation_id = ?", id, id)
	require.NoError(t, conn.Close())
	require.NoError(t, err)
}

func TestShelleyEmptyDBPreservesSessions(t *testing.T) {
	t.Parallel()
	for _, reset := range []string{"cleared", "recreated"} {
		for _, method := range []string{"SyncAll", "SyncPaths", "ResyncAll"} {
			t.Run(reset+"/"+method, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				path := createShelleyMainDB(t, dir)
				syncenv.SeedShelleyConvo(t, path, "cGONE1", "gone", "/home/u/dev/app",
					"claude-sonnet-4-6", "", true,
					"2026-06-15T10:00:00Z", "2026-06-15T10:00:06Z", syncenv.MainConvoMsgs())
				// A rebuild needs at least one live session to swap archives.
				liveDir := t.TempDir()
				livePath := syncenv.CreateShelleyDB(t, liveDir)
				syncenv.SeedShelleyConvo(t, livePath, "cLIVE", "live", "/home/u/dev/app",
					"claude-sonnet-4-6", "", true,
					"2026-06-15T10:00:00Z", "2026-06-15T10:00:06Z", syncenv.MainConvoMsgs())
				engine, database := newShelleyEngine(t, dir, liveDir)
				require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)

				assertArchived := func(id string) *db.Session {
					t.Helper()
					sess, err := database.GetSessionFull(t.Context(), id)
					require.NoError(t, err)
					require.NotNil(t, sess)
					syncenv.AssertSessionMessageCount(t, database, id, 2)
					return sess
				}
				deleteShelleyConvo(t, path, "cGONE1")
				require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
				assertArchived("shelley:cGONE1")

				if reset == "recreated" {
					require.NoError(t, os.Remove(path))
					syncenv.CreateShelleyDB(t, dir)
				} else {
					deleteShelleyConvo(t, path, "cMAIN1")
				}

				switch method {
				case "SyncAll":
					require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
				case "SyncPaths":
					engine.SyncPaths([]string{path})
				case "ResyncAll":
					require.False(t, engine.ResyncAll(t.Context(), nil).Aborted)
				}
				main := assertArchived("shelley:cMAIN1")
				gone := assertArchived("shelley:cGONE1")
				if method != "ResyncAll" {
					syncfixture.AssertSourceMissingState(t, main)
					syncfixture.AssertSourceMissingState(t, gone)
				}
			})
		}
	}
}

// TestSourceMtimeShelleyResolvesVirtualPath guards the live per-session
// watcher: SourceMtime must resolve a shelley.db#<id> virtual path to the
// conversation's updated_at, not fall through to os.Stat (which fails on a
// virtual path and returns 0, which the watcher reads as "source gone").
func TestSourceMtimeShelleyResolvesVirtualPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	createShelleyMainDB(t, dir)

	engine, _ := newShelleyEngine(t, dir)
	assert.Positive(t, engine.SourceMtime(t.Context(), "shelley:cMAIN1"),
		"SourceMtime must resolve the virtual path, not return 0")
}

func TestShelleySyncAllAndResyncAllArchiveBehavior(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := createShelleyMainDB(t, dir)
	syncenv.SeedShelleyConvo(t, dbPath, "cAUX1", "aux", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:01:00Z", "2026-06-15T10:01:10Z", []syncenv.ShelleyMsg{
			{
				Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"second"}]}`,
				UsageDat: "", Created: "2026-06-15T10:01:00Z",
			},
			{
				Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"ok"}]}`,
				UsageDat: "", Created: "2026-06-15T10:01:10Z",
			},
		})
	syncenv.SeedShelleyConvo(t, dbPath, "cGONE1", "gone", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T09:00:00Z", "2026-06-15T09:00:10Z", []syncenv.ShelleyMsg{
			{
				Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"old work"}]}`,
				UsageDat: "", Created: "2026-06-15T09:00:00Z",
			},
			{
				Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"old reply"}]}`,
				UsageDat: "", Created: "2026-06-15T09:00:10Z",
			},
		})

	engine, database := newShelleyEngine(t, dir)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "sync aborted: %+v", stats)
	assert.Equal(t, 3, stats.Synced, "synced count")

	syncenv.AssertSessionMessageCount(t, database, "shelley:cMAIN1", 2)
	syncenv.AssertSessionMessageCount(t, database, "shelley:cAUX1", 2)
	syncenv.AssertSessionMessageCount(t, database, "shelley:cGONE1", 2)
	assertToolCallCount(t, database, "shelley:cMAIN1", 1)
	assertMessageContent(t, database, "shelley:cAUX1", "second", "ok")

	// The tool result from the dropped carrier message is paired into
	// the tool call's result_content.
	var resultContent string
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COALESCE(result_content, '') FROM tool_calls WHERE session_id = ?`,
		"shelley:cMAIN1",
	).Scan(&resultContent), "query tool result content")
	assert.Contains(t, resultContent, "file1", "tool result preserved on tool call")

	// Remove cGONE1 from the source DB entirely, then verify a full resync
	// rebuilds present conversations and preserves the removed conversation
	// from the old archive.
	deleteShelleyConvo(t, dbPath, "cGONE1")

	stats = engine.ResyncAll(t.Context(), nil)
	assert.False(t, stats.Aborted, "resync aborted: %+v", stats)
	assert.NotZero(t, stats.Synced, "resync should re-parse fresh")

	syncenv.AssertSessionMessageCount(t, database, "shelley:cMAIN1", 2)
	syncenv.AssertSessionMessageCount(t, database, "shelley:cAUX1", 2)
	gone, err := database.GetSession(t.Context(), "shelley:cGONE1")
	require.NoError(t, err)
	require.NotNil(t, gone, "removed conversation should survive resync")
	assert.Equal(t, 2, gone.MessageCount, "preserved message count")
}

func TestSyncShelleyRemotePathRewriterSkip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := createShelleyMainDB(t, dir)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentShelley: {dir},
		},
		Machine:  "host",
		IDPrefix: "host~",
		PathRewriter: func(path string) string {
			return "host:" + path
		},
	})

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync should write the session")

	const sessionID = "host~shelley:cMAIN1"
	storedPath := "host:" + dbPath + "#cMAIN1"
	assert.Equal(t, storedPath,
		database.GetSessionFilePath(t.Context(), sessionID), "stored remote path")
	before, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull before second sync")
	require.NotNil(t, before, "session before second sync")
	require.NotNil(t, before.LocalModifiedAt,
		"local_modified_at before second sync")
	_, storedMtime, ok := database.GetFileInfoByPath(t.Context(), storedPath)
	require.True(t, ok, "remote virtual path should be indexed")
	assert.NotZero(t, storedMtime, "stored mtime")

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	assert.Equal(t, 0, stats.Synced,
		"unchanged remote Shelley conversation should be skipped")

	after, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull after second sync")
	require.NotNil(t, after, "session after second sync")
	require.NotNil(t, after.LocalModifiedAt,
		"local_modified_at after second sync")
	assert.Equal(t, *before.LocalModifiedAt, *after.LocalModifiedAt,
		"skip lookup must use the rewritten virtual path")
}

// TestSyncShelleyForceReplaceOnInPlaceUpdate verifies that when a
// message's content changes in place (Shelley rewrites rows and bumps
// updated_at), a re-sync fully replaces the session's messages rather
// than appending duplicates.
func TestSyncShelleyForceReplaceOnInPlaceUpdate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := syncenv.CreateShelleyDB(t, dir)
	syncenv.SeedShelleyConvo(t, dbPath, "cMAIN1", "main", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", "2026-06-15T10:00:10Z", []syncenv.ShelleyMsg{
			{
				Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"q"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:00Z",
			},
			{
				Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"first answer"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:10Z",
			},
		})

	engine, database := newShelleyEngine(t, dir)
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	assertMessageContent(t, database, "shelley:cMAIN1", "q", "first answer")

	// Rewrite the agent message in place and bump updated_at so the
	// per-session skip detects the change.
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`UPDATE messages SET llm_data = ? WHERE conversation_id = 'cMAIN1' AND sequence_id = 2`,
		`{"Role":1,"Content":[{"Type":2,"Text":"second answer"}]}`,
	)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`UPDATE conversations SET updated_at = '2026-06-15T10:05:00Z' WHERE conversation_id = 'cMAIN1'`,
	)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	// Replaced, not appended: still two messages, new content.
	syncenv.AssertSessionMessageCount(t, database, "shelley:cMAIN1", 2)
	assertMessageContent(t, database, "shelley:cMAIN1", "q", "second answer")
}

// TestSyncShelleyStoresRealTimestamp guards against a synthetic future
// file_mtime. A Shelley row whose stored mtime drifted past its updated_at
// second would inflate the trigger-maintained sync_marker, making it a
// perpetual replica push candidate, and the parse-diff engine's bounded
// ListSessionsModifiedBetween would treat it as future. The stored
// file_mtime must equal the conversation's real updated_at instant.
func TestSyncShelleyStoresRealTimestamp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := syncenv.CreateShelleyDB(t, dir)
	const updatedAt = "2026-06-15T10:00:05Z"
	syncenv.SeedShelleyConvo(t, dbPath, "cMAIN1", "main", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", updatedAt, syncenv.MainConvoMsgs())

	engine, database := newShelleyEngine(t, dir)
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)

	want, err := time.Parse(time.RFC3339, updatedAt)
	require.NoError(t, err)
	_, mtime, ok := database.GetSessionFileInfo(t.Context(), "shelley:cMAIN1")
	require.True(t, ok, "session file info present")
	assert.Equal(t, want.UnixNano(), mtime,
		"stored file_mtime is the real updated_at, not a synthetic offset")
}

// TestSyncShelleySameSecondInPlaceRewrite covers the gap that
// updated_at + MAX(sequence_id) alone cannot close: a message rewritten
// in place where updated_at stays in the same wall-clock second and no
// new row is appended (sequence_id unchanged). The content fingerprint
// detects it, so a re-sync replaces the stored transcript instead of
// skipping it as unchanged.
func TestSyncShelleySameSecondInPlaceRewrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := syncenv.CreateShelleyDB(t, dir)
	syncenv.SeedShelleyConvo(t, dbPath, "cMAIN1", "main", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", "2026-06-15T10:00:10Z", []syncenv.ShelleyMsg{
			{
				Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"q"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:00Z",
			},
			{
				Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"partial"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:10Z",
			},
		})

	engine, database := newShelleyEngine(t, dir)
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	assertMessageContent(t, database, "shelley:cMAIN1", "q", "partial")
	before, err := database.GetSessionFull(
		t.Context(), "shelley:cMAIN1",
	)
	require.NoError(t, err, "GetSessionFull before rewrite")
	require.NotNil(t, before, "session before rewrite")
	require.NotNil(t, before.FileMtime, "file_mtime before rewrite")
	require.NotNil(t, before.FileHash, "file_hash before rewrite")
	require.NotNil(t, before.LocalModifiedAt,
		"local_modified_at before rewrite")

	// Rewrite the agent message in place. Crucially, updated_at is left
	// untouched (same second) and sequence_id is unchanged, so only the
	// content fingerprint differs.
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`UPDATE messages SET llm_data = ? WHERE conversation_id = 'cMAIN1' AND sequence_id = 2`,
		`{"Role":1,"Content":[{"Type":2,"Text":"the full streamed answer"}]}`,
	)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	// Detected via the content fingerprint: replaced, not skipped.
	syncenv.AssertSessionMessageCount(t, database, "shelley:cMAIN1", 2)
	assertMessageContent(
		t, database, "shelley:cMAIN1", "q", "the full streamed answer",
	)
	after, err := database.GetSessionFull(
		t.Context(), "shelley:cMAIN1",
	)
	require.NoError(t, err, "GetSessionFull after rewrite")
	require.NotNil(t, after, "session after rewrite")
	require.NotNil(t, after.FileMtime, "file_mtime after rewrite")
	require.NotNil(t, after.FileHash, "file_hash after rewrite")
	require.NotNil(t, after.LocalModifiedAt,
		"local_modified_at after rewrite")
	assert.Equal(t, *before.FileMtime, *after.FileMtime,
		"same-second rewrite keeps the real Shelley updated_at timestamp")
	assert.NotEqual(t, *before.FileHash, *after.FileHash,
		"same-count same-second rewrite changes the content fingerprint")
	assert.Greater(t, *after.LocalModifiedAt, *before.LocalModifiedAt,
		"successful rewrite must bump local_modified_at for push windows")

	candidates, err := database.ListSessionsModifiedBetween(
		t.Context(),
		*before.LocalModifiedAt,
		time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano),
		nil,
		nil,
	)
	require.NoError(t, err, "ListSessionsModifiedBetween after rewrite")
	assert.Contains(t, sync.SessionIDs(candidates), "shelley:cMAIN1",
		"local_modified_at must select the rewritten session for pushes")
}

// TestSyncShelleySameSecondMetadataRewrite covers conversation fields the
// parser reads outside the message payloads. A same-second slug/cwd edit
// must change the stored fingerprint so the bulk skip re-parses the
// conversation and refreshes session metadata.
func TestSyncShelleySameSecondMetadataRewrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := syncenv.CreateShelleyDB(t, dir)
	syncenv.SeedShelleyConvo(t, dbPath, "cMAIN1", "main", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", "2026-06-15T10:00:10Z", []syncenv.ShelleyMsg{
			{
				Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"q"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:00Z",
			},
			{
				Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"answer"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:10Z",
			},
		})

	engine, database := newShelleyEngine(t, dir)
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	before, err := database.GetSessionFull(
		t.Context(), "shelley:cMAIN1",
	)
	require.NoError(t, err, "GetSessionFull before metadata rewrite")
	require.NotNil(t, before, "session before metadata rewrite")
	require.NotNil(t, before.SessionName, "session_name before rewrite")
	require.NotNil(t, before.FileMtime, "file_mtime before rewrite")
	require.NotNil(t, before.FileHash, "file_hash before rewrite")
	assert.Equal(t, "main", *before.SessionName)
	assert.Equal(t, "app", before.Project)

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`UPDATE conversations
		    SET slug = 'renamed',
		        cwd = '/home/u/dev/renamed-app'
		  WHERE conversation_id = 'cMAIN1'`,
	)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	after, err := database.GetSessionFull(
		t.Context(), "shelley:cMAIN1",
	)
	require.NoError(t, err, "GetSessionFull after metadata rewrite")
	require.NotNil(t, after, "session after metadata rewrite")
	require.NotNil(t, after.SessionName, "session_name after rewrite")
	require.NotNil(t, after.FileMtime, "file_mtime after rewrite")
	require.NotNil(t, after.FileHash, "file_hash after rewrite")
	assert.Equal(t, *before.FileMtime, *after.FileMtime,
		"same-second metadata rewrite keeps the real updated_at timestamp")
	assert.NotEqual(t, *before.FileHash, *after.FileHash,
		"metadata rewrite must change the Shelley fingerprint")
	assert.Equal(t, "renamed", *after.SessionName)
	assert.Equal(t, "renamed_app", after.Project)
}

// TestSyncShelleyLengthPreservingRewrite is the case a byte-length signal
// cannot catch: a same-second in-place edit that changes content while
// keeping the exact byte length (and sequence_id and updated_at). Only a
// real content digest detects it, so the re-sync must replace the stored
// transcript rather than skip it.
func TestSyncShelleyLengthPreservingRewrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := syncenv.CreateShelleyDB(t, dir)
	syncenv.SeedShelleyConvo(t, dbPath, "cMAIN1", "main", "/home/u/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", "2026-06-15T10:00:10Z", []syncenv.ShelleyMsg{
			{
				Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"q"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:00Z",
			},
			{
				Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"answer aaaa"}]}`,
				UsageDat: "", Created: "2026-06-15T10:00:10Z",
			},
		})

	engine, database := newShelleyEngine(t, dir)
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	assertMessageContent(t, database, "shelley:cMAIN1", "q", "answer aaaa")

	// Same byte length, different content. updated_at and sequence_id are
	// untouched, so a byte-length signal would skip this as unchanged.
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`UPDATE messages SET llm_data = ? WHERE conversation_id = 'cMAIN1' AND sequence_id = 2`,
		`{"Role":1,"Content":[{"Type":2,"Text":"answer bbbb"}]}`,
	)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	syncenv.AssertSessionMessageCount(t, database, "shelley:cMAIN1", 2)
	assertMessageContent(t, database, "shelley:cMAIN1", "q", "answer bbbb")
}
