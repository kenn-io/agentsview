package remotesync

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

const loginMarker = "synthetic-login-must-stay-local"

func writeSessionStore(t *testing.T, path, schema string) *sql.DB {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
		PRAGMA wal_autocheckpoint=0;
		CREATE TABLE account (token TEXT);
		CREATE TABLE credential (value TEXT);
		CREATE TABLE auth_kv (key TEXT, value TEXT);
		CREATE TABLE unrelated (value TEXT);
		INSERT INTO account VALUES ('synthetic-login-must-stay-local');
		INSERT INTO credential SELECT token FROM account;
		INSERT INTO auth_kv SELECT 'login', token FROM account;
		INSERT INTO unrelated SELECT token FROM account;`+schema)
	require.NoError(t, err)
	return db
}

const openCodeStore = `
	CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT);
	CREATE TABLE session (id TEXT PRIMARY KEY, project_id TEXT, parent_id TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
	CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);
	CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);
	CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT);
	INSERT INTO kv SELECT 'login', token FROM account;
	INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"pending"}');
	INSERT INTO project VALUES ('p', '/work/example');
	INSERT INTO session VALUES ('ses_example','p',NULL,'Example',1779012000000,1779012000000);
	INSERT INTO message VALUES ('msg_example','ses_example',1779012000000,1779012000000,'{"role":"user"}');
	INSERT INTO part VALUES ('prt_example','msg_example','ses_example',1779012000000,1779012000000,'{"type":"text","text":"Read the project"}');`

func TestRemoteSyncKeepsLoginsOnSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{}}
	var inputs, private []string
	var stores []*sql.DB
	addRoot := func(agent parser.AgentType) string {
		dir := filepath.Join(root, "."+string(agent))
		cfg.AgentDirs[agent] = []string{dir}
		return dir
	}
	for _, tc := range []struct {
		agent parser.AgentType
		name  string
	}{
		{parser.AgentOpenCode, "opencode-dev.db"},
		{parser.AgentKilo, "kilo.db"},
		{parser.AgentMiMoCode, "mimocode.db"},
		{parser.AgentIcodemate, "icodemate.db"},
	} {
		dir := addRoot(tc.agent)
		path := filepath.Join(dir, tc.name)
		stores = append(stores, writeSessionStore(t, path, openCodeStore))
		inputs = append(inputs, path)
		private = append(private, filepath.Join(dir, "auth.json"), filepath.Join(dir, "storage", "auth.json"))
	}
	kiroPath := filepath.Join(addRoot(parser.AgentKiro), "data.sqlite3")
	kiro := writeSessionStore(t, kiroPath, `
		CREATE TABLE conversations_v2 (key TEXT, conversation_id TEXT, value TEXT, created_at INTEGER, updated_at INTEGER);
		INSERT INTO conversations_v2 VALUES ('/work/example','example',
		'{"conversation_id":"example","history":[{"user":{"content":{"Prompt":{"prompt":"Summarize the change"}},"timestamp":"2026-05-17T10:00:00Z"}}]}',
		1779012000000,1779012000000);`)
	stores = append(stores, kiro)
	inputs = append(inputs, kiroPath)
	copilot := addRoot(parser.AgentCopilot)
	claw := addRoot(parser.AgentOpenClaw)
	private = append(private, filepath.Join(copilot, "config.json"), filepath.Join(copilot, "session-state", "sample", "oauth_tokens.json"),
		filepath.Join(claw, "main", "agent", "auth-profiles.json"), filepath.Join(claw, "main", "agent", "auth.json"), filepath.Join(claw, "main", "sessions", ".env"))
	for _, file := range private {
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		require.NoError(t, os.WriteFile(file, []byte(`{"token":"`+loginMarker+`"}`), 0o600))
	}
	for file, data := range map[string]string{
		filepath.Join(copilot, "session-state", "sample", "events.jsonl"): `{"type":"session.start","data":{"sessionId":"sample"},"timestamp":"2026-05-17T10:00:00Z"}
{"type":"user.message","data":{"content":"Check the build"},"timestamp":"2026-05-17T10:00:01Z"}`,
		filepath.Join(claw, "main", "sessions", "example.jsonl"): `{"type":"session","version":3,"id":"example","timestamp":"2026-05-17T10:00:00Z"}
{"type":"message","id":"m1","timestamp":"2026-05-17T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Read the changes"}]}}`,
	} {
		require.NoError(t, os.WriteFile(file, []byte(data+"\n"), 0o600))
		inputs = append(inputs, file)
	}
	remote := newMirrorTestRemote(t)
	var err error
	remote.targets, err = ResolveTargets(ctx, cfg)
	require.NoError(t, err)
	manifest, err := ServeManifest(ctx, cfg, remote.targets)
	require.NoError(t, err)
	var paths []string
	for _, entry := range manifest.Files {
		paths = append(paths, entry.Path)
	}
	require.ElementsMatch(t, inputs, paths)
	for _, file := range append(private, kiroPath+"-wal", kiroPath+"-shm", inputs[0]+"-journal") {
		_, err := PlanArchive(ctx, cfg, ArchiveRequest{TargetSet: remote.targets, DeltaFiles: []string{file}})
		require.ErrorIs(t, err, ErrFileNotAllowed, file)
	}
	for _, files := range [][]string{nil, inputs} {
		plan, err := PlanArchive(ctx, cfg, ArchiveRequest{TargetSet: remote.targets, DeltaFiles: files})
		require.NoError(t, err)
		var archive bytes.Buffer
		require.NoError(t, plan.Write(ctx, &archive))
		assert.False(t, bytes.Contains(archive.Bytes(), []byte(loginMarker)))
		entries := archiveEntries(t, archive.Bytes())
		for _, input := range inputs {
			assert.NotEmpty(t, entries[archiveNameForTest(t, input)], input)
		}
		for _, file := range private {
			_, exists := entries[archiveNameForTest(t, file)]
			assert.False(t, exists, file)
		}
	}

	remote.serveArchive = func(w http.ResponseWriter, r *http.Request) {
		var req ArchiveRequest
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
			return
		}
		plan, err := PlanArchive(r.Context(), cfg, req)
		if assert.NoError(t, err) {
			w.Header().Set("Content-Type", "application/x-tar")
			assert.NoError(t, plan.Write(r.Context(), w))
		}
	}
	database, sync := newMirrorSync(t, remote, t.TempDir())
	mirror := MirrorDir(sync.DataDir, sync.Host)
	// Simulate a previous collector that cached a login and a valid unfiltered
	// SQLite backup with the exact current logical size and modification time.
	writeMirrorFile(t, mirror, private[0], loginMarker, time.Unix(1, 0))
	for _, entry := range manifest.Files {
		if entry.Path == kiroPath {
			cached := remappedRemotePath(mirror, kiroPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o700))
			require.NoError(t, writeSQLiteSnapshot(ctx, cached, kiroPath))
			mtime := time.Unix(0, entry.MtimeNS)
			require.NoError(t, os.Chtimes(cached, mtime, mtime))
			info, err := os.Stat(cached)
			require.NoError(t, err)
			require.Equal(t, entry.Size, info.Size())
			raw, err := os.ReadFile(cached)
			require.NoError(t, err)
			require.True(t, bytes.Contains(raw, []byte(loginMarker)))
		}
	}
	stats, err := sync.Run(ctx)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	for id, want := range map[string]string{
		"opencode:ses_example": "Read the project", "kilo:ses_example": "Read the project",
		"mimocode:ses_example": "Read the project", "icodemate:ses_example": "Read the project",
		"kiro:example": "Summarize the change", "copilot:sample": "Check the build", "openclaw:main:example": "Read the changes",
	} {
		messages, err := database.GetAllMessages(ctx, "devbox~"+id)
		require.NoError(t, err)
		if assert.NotEmpty(t, messages, id) {
			assert.Equal(t, want, messages[0].Content, id)
		}
	}
	for _, file := range private {
		assert.NoFileExists(t, remappedRemotePath(mirror, file))
	}
	for i, store := range stores {
		path := remappedRemotePath(mirror, inputs[i])
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.False(t, bytes.Contains(body, []byte(loginMarker)))
		assert.NoFileExists(t, path+"-wal")
		assert.NoFileExists(t, path+"-shm")
		snapshot, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
		var tables string
		require.NoError(t, snapshot.QueryRowContext(ctx, `SELECT group_concat(name) FROM
			(SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name)`).Scan(&tables))
		if store == kiro {
			assert.Equal(t, "conversations_v2", tables)
		} else {
			assert.Equal(t, "kv,message,part,project,session", tables)
			var keys string
			require.NoError(t, snapshot.QueryRowContext(ctx, "SELECT group_concat(key) FROM kv").Scan(&keys))
			assert.Equal(t, "migration.v1-v2", keys)
		}
		var login string
		require.NoError(t, store.QueryRowContext(ctx, "SELECT value FROM auth_kv").Scan(&login))
		assert.Equal(t, loginMarker, login)
	}
	idle, err := sync.Run(ctx)
	require.NoError(t, err)
	assert.Zero(t, idle.FilesProcessed)
	assert.Zero(t, idle.SessionsSynced)
}

func TestSessionDatabaseExports(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent              parser.AgentType
		rel, schema, query string
	}{
		{
			parser.AgentCopilot, "session-store.db", `
			CREATE TABLE sessions (id TEXT, token TEXT);
			INSERT INTO sessions SELECT 'sample', token FROM account;
			CREATE TABLE assistant_usage_events (session_id TEXT, model TEXT);
			INSERT INTO assistant_usage_events VALUES ('sample','example');`,
			"SELECT model FROM assistant_usage_events JOIN sessions ON sessions.id=session_id",
		},
		{parser.AgentOpenClaw, "main/agent/openclaw-agent.sqlite", `
			CREATE TABLE transcript_events (session_id TEXT, event_json TEXT);
			INSERT INTO transcript_events VALUES ('sample','example');`, "SELECT event_json FROM transcript_events"},
		{parser.AgentHermes, "state.db", `
			CREATE TABLE messages (session_id TEXT, content TEXT);
			INSERT INTO messages VALUES ('sample','example');`, "SELECT content FROM messages"},
		{parser.AgentZed, "threads/threads.db", `
			CREATE TABLE threads (id TEXT, summary TEXT);
			INSERT INTO threads VALUES ('sample','example');`, "SELECT summary FROM threads"},
		{parser.AgentAntigravity, "conversations/sample.db", `
			CREATE TABLE steps (idx INTEGER, step_payload TEXT);
			INSERT INTO steps VALUES (0,'example');`, "SELECT step_payload FROM steps"},
		{parser.AgentAntigravityCLI, "conversation_summaries.db", `
			CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT);
			INSERT INTO conversation_summaries VALUES ('sample','example');`, "SELECT title FROM conversation_summaries"},
		{parser.AgentCodeBuddy, "codebuddy.db", `
			CREATE TABLE conversations (id TEXT, title TEXT);
			INSERT INTO conversations VALUES ('sample','example');`, "SELECT title FROM conversations"},
		{parser.AgentShelley, "shelley.db", `
			CREATE TABLE messages (conversation_id TEXT, user_data TEXT);
			INSERT INTO messages VALUES ('sample','example');`, "SELECT user_data FROM messages"},
		{
			parser.AgentGrok, "sample/session.sqlite", `
			CREATE TABLE ItemTable (key TEXT, value TEXT);
			INSERT INTO ItemTable SELECT 'login',token FROM account;
			INSERT INTO ItemTable VALUES ('agentHost:sessionManifest','exam');
			CREATE TABLE cursorDiskKV (key TEXT, value TEXT);
			INSERT INTO cursorDiskKV SELECT 'agentKv:blob:login',token FROM account;
			INSERT INTO cursorDiskKV VALUES ('agentKv:blob:' || lower(hex(zeroblob(32))),'ple');`,
			"SELECT i.value || k.value FROM ItemTable i, cursorDiskKV k",
		},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, tc.rel)
			writeSessionStore(t, path, tc.schema)
			cfg := config.Config{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}}
			targets, err := ResolveTargets(t.Context(), cfg)
			require.NoError(t, err)
			m, err := BuildManifest(t.Context(), targets)
			require.NoError(t, err)
			require.Len(t, m.Files, 1)
			require.Equal(t, path, m.Files[0].Path)
			var archive bytes.Buffer
			require.NoError(t, WriteArchive(t.Context(), &archive, targets))
			assert.False(t, bytes.Contains(archive.Bytes(), []byte(loginMarker)))
			mirror := t.TempDir()
			_, err = ExtractTarStream(t.Context(), &archive, mirror)
			require.NoError(t, err)
			db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(remappedRemotePath(mirror, path)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			var got string
			require.NoError(t, db.QueryRowContext(t.Context(), tc.query).Scan(&got))
			assert.Equal(t, "example", got)
		})
	}
}

func TestRegisteredAgentsExcludeLoginFiles(t *testing.T) {
	t.Parallel()
	for _, def := range parser.Registry {
		t.Run(string(def.Type), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			var logins []string
			for _, name := range []string{
				"auth.json", "config.json", ".env", "oauth-token.json", "credentials.json", "tokens.jsonl",
				"project/auth.json", "session-state/config.json", "sessions/credentials.json", "cache/access_token.json",
			} {
				file := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
				require.NoError(t, os.WriteFile(file, []byte(loginMarker), 0o600))
				logins = append(logins, file)
			}
			cfg := config.Config{AgentDirs: map[parser.AgentType][]string{def.Type: {root}}}
			targets, err := ResolveTargets(t.Context(), cfg)
			require.NoError(t, err)
			m, err := BuildManifest(t.Context(), targets)
			require.NoError(t, err)
			assert.Empty(t, m.Files)
			for _, file := range logins {
				_, allowed := SelectAllowedFiles(targets, []string{file})
				assert.False(t, allowed, file)
			}
			var archive bytes.Buffer
			require.NoError(t, WriteArchive(t.Context(), &archive, targets))
			assert.False(t, bytes.Contains(archive.Bytes(), []byte(loginMarker)))
		})
	}
}
