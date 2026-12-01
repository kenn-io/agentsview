package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const crushSyncTestSchema = `
	CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		parent_session_id TEXT,
		title TEXT NOT NULL,
		message_count INTEGER NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cost REAL NOT NULL DEFAULT 0.0,
		updated_at INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		summary_message_id TEXT,
		todos TEXT
	);
	CREATE TABLE messages (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		role TEXT NOT NULL,
		parts TEXT NOT NULL DEFAULT '[]',
		model TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		finished_at INTEGER,
		provider TEXT,
		is_summary_message INTEGER DEFAULT 0 NOT NULL
	);
	CREATE INDEX idx_messages_session_id ON messages (session_id);
`

func TestSyncCrushReparsesWhenRegistryProjectPathChanges(t *testing.T) {
	t.Parallel()
	dataDir, _, _ := writeSyncCrushDB(t)
	oldProjectDir := filepath.Join(t.TempDir(), "old-project")
	newProjectDir := filepath.Join(t.TempDir(), "new-project")
	require.NoError(t, os.MkdirAll(oldProjectDir, 0o755))
	require.NoError(t, os.MkdirAll(newProjectDir, 0o755))

	registryDir := t.TempDir()
	registryPath := filepath.Join(registryDir, parser.CrushProjectsFileName)
	registry := `{"projects":[{"path":"` + filepath.ToSlash(oldProjectDir) +
		`","data_dir":"` + filepath.ToSlash(dataDir) + `"}]}`
	require.NoError(t, os.WriteFile(registryPath, []byte(registry), 0o600))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCrush: {registryDir},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	session, err := database.GetSession(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, oldProjectDir, session.Cwd)
	assert.Equal(t, "old_project", session.Project)

	registry = `{"projects":[{"path":"` + filepath.ToSlash(newProjectDir) +
		`","data_dir":"` + filepath.ToSlash(dataDir) + `"}]}`
	require.NoError(t, os.WriteFile(registryPath, []byte(registry), 0o600))
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	session, err = database.GetSession(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, newProjectDir, session.Cwd)
	assert.Equal(t, "new_project", session.Project)
}

func TestReconcileProviderRootsCrushDBFileRootPreservesDeletedSourceSession(t *testing.T) {
	t.Parallel()
	_, dbPath, sourceDB := writeSyncCrushDB(t)
	database := openTestDB(t)
	// Configure the database-file root that normalizeCrushRoots accepts and
	// ResolveReconciliationScopes must map onto the data directory.
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCrush: {dbPath},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	_, err := sourceDB.ExecContext(t.Context(), `
		DELETE FROM messages WHERE session_id = 'sess-001';
		DELETE FROM sessions WHERE id = 'sess-001';
	`)
	require.NoError(t, err)
	require.NoError(t, sourceDB.Close())

	// Reconcile with the original crush.db request root: the provider must
	// expand it to the data directory so virtual members are in scope.
	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentCrush, []string{dbPath},
	))

	active, err := database.GetSession(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	assert.NotNil(t, active)
	archived, err := database.GetSessionFull(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Nil(t, archived.SourceMissingAt,
		"source deletion must not hide a session from the persistent archive")
}

func writeSyncCrushDB(t *testing.T) (string, string, *sql.DB) {
	t.Helper()

	projectDir := t.TempDir()
	dataDir := filepath.Join(projectDir, ".crush")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	dbPath := filepath.Join(dataDir, parser.CrushDBName)
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, err = database.ExecContext(t.Context(), crushSyncTestSchema)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, title, created_at, updated_at,
			prompt_tokens, completion_tokens, cost
		) VALUES (
			'sess-001', 'Auth review', 1789093626, 1789093746, 100, 20, 0.0125
		)
	`)
	require.NoError(t, err)
	insertSyncCrushMessage(t, database, "msg-user", "user", `[
		{"type":"text","data":{"text":"Inspect the auth flow."}}
	]`, 1_789_093_626, "")
	insertSyncCrushMessage(t, database, "msg-assistant", "assistant", `[
		{"type":"text","data":{"text":"I will inspect the file."}}
	]`, 1_789_093_629, "glm-5.3-flash")
	return dataDir, dbPath, database
}

func insertSyncCrushMessage(
	t *testing.T, database *sql.DB, id, role, parts string, created int64, model string,
) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO messages (
			id, session_id, role, parts, model, created_at, updated_at
		) VALUES (?, 'sess-001', ?, ?, ?, ?, ?)
	`, id, role, parts, model, created, created)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		UPDATE sessions SET message_count = (
			SELECT COUNT(*) FROM messages WHERE session_id = 'sess-001'
		) WHERE id = 'sess-001'
	`)
	require.NoError(t, err)
}

func TestCrushRepairInput(t *testing.T) {
	const build = `{\"command\":\"build\"}`
	for _, tc := range []struct {
		name, first, second, retry string
		repairs                    int
	}{
		{"damaged", "{broken", "{different", `"content":"ok"`, 0},
		{"same", build, build, `"content":"ok"`, 1},
		{"is_error false", build, build, `"content":"ok","is_error":false`, 1},
		{"is_error quoted text", build, build, `"content":"permission denied","is_error":true`, 0},
		{"is_error empty", build, build, `"content":"","is_error":true`, 0},
		{"is_error null", build, build, `"content":null,"is_error":true`, 0},
		{"is_error missing content", build, build, `"is_error":true`, 0},
		{"non-error null content", build, build, `"content":null`, 0},
		{"non-error missing content", build, build, `"is_error":false`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path, source := writeSyncCrushDB(t)
			const start int64 = 1789093630
			insertSyncCrushMessage(t, source, "call-1", "assistant", `[{"type":"tool_call","data":{"id":"a","name":"bash","input":"`+tc.first+`"}}]`, start, "")
			insertSyncCrushMessage(t, source, "result-1", "tool", `[{"type":"tool_result","data":{"tool_call_id":"a","content":"command not found"}}]`, start+1, "")
			insertSyncCrushMessage(t, source, "call-2", "assistant", `[{"type":"tool_call","data":{"id":"b","name":"bash","input":"`+tc.second+`"}}]`, start+2, "")
			insertSyncCrushMessage(t, source, "result-2", "tool", `[{"type":"tool_result","data":{"tool_call_id":"b",`+tc.retry+`}}]`, start+3, "")
			archive := openTestDB(t)
			engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {path}}, Machine: "local"})
			t.Cleanup(engine.Close)
			engine.frictionEnabled = true
			runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
			_, err := engine.BackfillFriction(t.Context())
			require.NoError(t, err)
			result, err := archive.LookupFrictionErrors(t.Context(), db.FrictionLookupQuery{Text: "command not found"})
			require.NoError(t, err)
			require.Len(t, result.Patterns, 1)
			assert.Len(t, result.Repairs, tc.repairs)
		})
	}
	const viewArgs = `{\"file_path\":\"auth.go\"}`
	for _, tc := range []struct {
		name, firstResult, secondResult string
		wantFirstStatus                 string
		wantSecondStatus                string
		wantRepaired                    bool
	}{
		{"failed null content repaired", `"content":null,"is_error":true`, `"content":"ok"`, "errored", "", true},
		{"failed missing content repaired", `"is_error":true`, `"content":"ok"`, "errored", "", true},
		{"failed null content not repaired by missing content", `"content":null,"is_error":true`, `"is_error":false`, "errored", "unknown", false},
		{"failed missing content not repaired by null content", `"is_error":true`, `"content":null`, "errored", "unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			_, path, source := writeSyncCrushDB(t)
			const start int64 = 1789093630
			insertSyncCrushMessage(t, source, "call-1", "assistant", `[{"type":"tool_call","data":{"id":"a","name":"view","input":"`+viewArgs+`"}}]`, start, "")
			insertSyncCrushMessage(t, source, "result-1", "tool", `[{"type":"tool_result","data":{"tool_call_id":"a",`+tc.firstResult+`}}]`, start+1, "")
			insertSyncCrushMessage(t, source, "call-2", "assistant", `[{"type":"tool_call","data":{"id":"b","name":"view","input":"`+viewArgs+`"}}]`, start+2, "")
			insertSyncCrushMessage(t, source, "result-2", "tool", `[{"type":"tool_result","data":{"tool_call_id":"b",`+tc.secondResult+`}}]`, start+3, "")
			archive := openTestDB(t)
			engine := NewEngine(ctx, archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {path}}, Machine: "local"})
			t.Cleanup(engine.Close)
			engine.frictionEnabled = true
			runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
			_, err := engine.BackfillFriction(ctx)
			require.NoError(t, err)

			var firstStatus, secondStatus string
			require.NoError(t, archive.Reader().QueryRow(ctx,
				`SELECT status FROM tool_result_events WHERE session_id = 'crush:sess-001' AND tool_use_id = 'crush:a'`,
			).Scan(&firstStatus))
			require.NoError(t, archive.Reader().QueryRow(ctx,
				`SELECT status FROM tool_result_events WHERE session_id = 'crush:sess-001' AND tool_use_id = 'crush:b'`,
			).Scan(&secondStatus))
			assert.Equal(t, tc.wantFirstStatus, firstStatus)
			assert.Equal(t, tc.wantSecondStatus, secondStatus)

			findings, err := archive.SessionFrictionFindings(ctx, "crush:sess-001")
			require.NoError(t, err)
			var errors []db.FrictionFinding
			for _, f := range findings {
				if f.Kind == "error" {
					errors = append(errors, f)
				}
			}
			require.Len(t, errors, 1)
			require.NotNil(t, errors[0].MessageOrdinal)
			if tc.wantRepaired {
				require.NotNil(t, errors[0].RepairOrdinal)
				assert.Greater(t, *errors[0].RepairOrdinal, *errors[0].MessageOrdinal)
			} else {
				assert.Nil(t, errors[0].RepairOrdinal)
			}
		})
	}
}
