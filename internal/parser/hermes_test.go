package parser

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
)

// newHermesTestProvider builds a concrete hermesProvider for the given roots so
// package tests can exercise the folded parse, discovery, and source-lookup
// behavior directly through provider methods.
func newHermesTestProvider(t *testing.T, roots ...string) *hermesProvider {
	t.Helper()
	provider, ok := NewProvider(AgentHermes, ProviderConfig{
		Roots:   roots,
		Machine: "local",
	})
	require.True(t, ok)
	hp, ok := provider.(*hermesProvider)
	require.True(t, ok)
	return hp
}

// parseHermesTestSession parses a Hermes transcript at path through the
// provider-owned parse method, replacing the removed package-level
// ParseHermesSession entrypoint.
func parseHermesTestSession(
	t *testing.T, path, project, machine string,
) (*ParsedSession, []ParsedMessage, error) {
	t.Helper()
	return newHermesTestProvider(t).parseSession(path, project, machine)
}

// parseHermesTestArchive parses a Hermes archive root through the provider-owned
// archive method, replacing the removed package-level ParseHermesArchive
// entrypoint.
func parseHermesTestArchive(
	t *testing.T, root, project, machine string,
) ([]ParseResult, error) {
	t.Helper()
	return newHermesTestProvider(t).parseArchive(t.Context(), root, project, machine)
}

// discoverHermesTestSessions discovers Hermes sources under root through the
// provider source set, replacing the removed package-level
// DiscoverHermesSessions entrypoint.
func discoverHermesTestSessions(t *testing.T, root string) []DiscoveredFile {
	t.Helper()
	sources, err := newHermesTestProvider(t, root).Discover(t.Context())
	require.NoError(t, err)
	var files []DiscoveredFile
	for _, source := range sources {
		files = append(files, DiscoveredFile{Path: source.DisplayPath, Agent: source.Provider})
	}
	return files
}

// findHermesTestSourceFile resolves a Hermes session ID to a transcript path
// through the provider source set, replacing the removed package-level
// FindHermesSourceFile entrypoint.
func findHermesTestSourceFile(t *testing.T, sessionsDir, sessionID string) string {
	t.Helper()
	return findHermesSourceFile(sessionsDir, sessionID)
}

func runHermesJSONLTest(
	t *testing.T, filename, content string,
) (*ParsedSession, []ParsedMessage) {
	t.Helper()
	if filename == "" {
		filename = "20260403_153620_5a3e2ff1.jsonl"
	}
	path := createTestFile(t, filename, content)
	sess, msgs, err := parseHermesTestSession(
		t, path, "", "local",
	)
	require.NoError(t, err)
	return sess, msgs
}

func runHermesJSONTest(
	t *testing.T, filename, content string,
) (*ParsedSession, []ParsedMessage) {
	t.Helper()
	if filename == "" {
		filename = "session_20260403_153620_5a3e2ff1.json"
	}
	path := createTestFile(t, filename, content)
	sess, msgs, err := parseHermesTestSession(
		t, path, "", "local",
	)
	require.NoError(t, err)
	return sess, msgs
}

func createHermesStateDB(t *testing.T, root string) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
	require.NoError(t, err)
	// Close the setup handle when this helper returns rather than at test
	// cleanup. Tests delete state.db mid-run to exercise deletion handling, and
	// Windows refuses to remove a file still held open by this process.
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			user_id TEXT,
			model TEXT,
			model_config TEXT,
			system_prompt TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			end_reason TEXT,
			message_count INTEGER DEFAULT 0,
			tool_call_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			billing_provider TEXT,
			billing_base_url TEXT,
			billing_mode TEXT,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			pricing_version TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			tool_name TEXT,
			timestamp REAL NOT NULL,
			token_count INTEGER,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT
		);
		INSERT INTO sessions (
			id, source, model, parent_session_id, started_at, ended_at,
			message_count, input_tokens, output_tokens, cache_read_tokens,
			cache_write_tokens, reasoning_tokens, estimated_cost_usd,
			cost_status, cost_source, title, api_call_count
		) VALUES (
			'child', 'discord', 'gpt-5.4', 'parent',
			1778767200.0, 1778767800.0, 1, 300, 70, 20, 5, 9,
			0.123, 'estimated', 'hermes', 'Child Session', 4
		);
		INSERT INTO messages (
			session_id, role, content, timestamp
		) VALUES (
			'child', 'user', 'state db only has one message', 1778767210.0
		);
	`)
	require.NoError(t, err)
}

// hermesTestSessionRow and hermesTestMessageRow describe one row each for a
// standalone state.db fixture built by createHermesTestStateDB. Proof rows
// for the open-session EndedAt back-fill need session and message shapes
// (a NULL ended_at, out-of-order inserts, dozens of sessions) that the
// shared createHermesStateDB fixture cannot represent without changing the
// "child" session's asserted shape, so those rows build their own archive
// through this helper instead.
type hermesTestSessionRow struct {
	id              string
	parentSessionID string
	startedAt       float64
	endedAt         float64
}

type hermesTestMessageRow struct {
	sessionID string
	role      string
	content   string
	timestamp float64
}

func createHermesTestStateDB(
	t *testing.T, root string,
	sessions []hermesTestSessionRow, messages []hermesTestMessageRow,
) {
	t.Helper()

	db, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			user_id TEXT,
			model TEXT,
			model_config TEXT,
			system_prompt TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			end_reason TEXT,
			message_count INTEGER DEFAULT 0,
			tool_call_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			billing_provider TEXT,
			billing_base_url TEXT,
			billing_mode TEXT,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			pricing_version TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			tool_name TEXT,
			timestamp REAL NOT NULL,
			token_count INTEGER,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT
		);
	`)
	require.NoError(t, err)
	for _, s := range sessions {
		var parent any
		if s.parentSessionID != "" {
			parent = s.parentSessionID
		}
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO sessions (
				id, source, model, parent_session_id, started_at, ended_at,
				message_count, input_tokens, output_tokens, cache_read_tokens,
				cache_write_tokens, reasoning_tokens, estimated_cost_usd,
				cost_status, cost_source, title, api_call_count
			) VALUES (?, 'cli', 'gpt-5.4', ?, ?, NULLIF(?, 0), 0, 0, 0, 0, 0, 0, 0, 'estimated', 'hermes', ?, 0)`,
			s.id, parent, s.startedAt, s.endedAt, s.id,
		)
		require.NoError(t, err)
	}
	for _, m := range messages {
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO messages (session_id, role, content, timestamp)
			VALUES (?, ?, ?, ?)`,
			m.sessionID, m.role, m.content, m.timestamp,
		)
		require.NoError(t, err)
	}
}

// TestParseHermesArchiveOpenStateSessionEndsAtLatestMessage is proof row 1
// (reproduction) and row 6b (P6 preservation, continuation stamps). Fixture
// values come from fixtures/agentsview-1675-reported-output.md: started_at
// 2026-09-08T14:39:23Z, ended_at NULL, message rows after it. The three
// "open1" message rows are inserted out of chronological order to prove the
// newest-is-last guarantee comes from readHermesStateMessages' own
// ORDER BY timestamp ASC, not from insertion order.
func TestParseHermesArchiveOpenStateSessionEndsAtLatestMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
	createHermesTestStateDB(t, root,
		[]hermesTestSessionRow{
			{id: "open1", startedAt: 1788878363.0},
			{id: "open1-cont", parentSessionID: "open1", startedAt: 1788878363.0},
		},
		[]hermesTestMessageRow{
			{sessionID: "open1", role: "user", content: "third message, newest", timestamp: 1788886800.0},
			{sessionID: "open1", role: "user", content: "first message", timestamp: 1788879600.0},
			{sessionID: "open1", role: "assistant", content: "second message", timestamp: 1788883200.0},
			{sessionID: "open1-cont", role: "user", content: "continuation message", timestamp: 1788879600.0},
		},
	)

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, 2)

	var open, cont *ParseResult
	for i := range results {
		switch results[i].Session.ID {
		case "hermes:open1":
			open = &results[i]
		case "hermes:open1-cont":
			cont = &results[i]
		}
	}
	require.NotNil(t, open)
	require.NotNil(t, cont)

	startedAt := time.Date(2026, 9, 8, 14, 39, 23, 0, time.UTC)
	newest := time.Date(2026, 9, 8, 17, 0, 0, 0, time.UTC)
	assert.Equal(t, startedAt, open.Session.StartedAt)
	// Base symptom: EndedAt.IsZero() is true, so the archive publishes a NULL
	// ended_at and every last-activity reader falls back to started_at. Head:
	// EndedAt equals the newest message time.
	require.False(t, open.Session.EndedAt.IsZero(),
		"want EndedAt back-filled from the newest message, got the zero time (base symptom)")
	assert.Equal(t, newest, open.Session.EndedAt)
	assert.True(t, open.Session.EndedAt.After(open.Session.StartedAt))

	// Row 6b: a continuation session gets the same back-fill without losing
	// the lineage stamps applyHermesStateMetadata assigns before the new
	// branch runs.
	assert.Equal(t, "hermes:open1", cont.Session.ParentSessionID)
	assert.Equal(t, RelContinuation, cont.Session.RelationshipType)
	assert.Equal(t, "hermes-state-db", cont.Session.SourceVersion)
	assert.False(t, cont.Session.EndedAt.IsZero())
}

func TestParseHermesArchiveReconcilesTranscriptAndStateEndedAt(t *testing.T) {
	for _, tt := range []struct {
		name        string
		messageTime float64
		endedAt     float64
		wantEndedAt string
	}{
		{"open session with newer transcript", 1778749200, 0, "2026-05-14T12:00:00Z"},
		{"open session with newer state message", 1778763600, 0, "2026-05-14T13:00:00Z"},
		{"closed session with newer transcript", 1778749200, 1778753400, "2026-05-14T12:00:00Z"},
		{"closed session with newer state message", 1778763600, 1778760600, "2026-05-14T13:00:00Z"},
		{"closed session with newer recorded end", 1778763600, 1778767200, "2026-05-14T14:00:00Z"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
			createHermesTestStateDB(t, root,
				[]hermesTestSessionRow{{id: "trans1", startedAt: 1778745600.0, endedAt: tt.endedAt}},
				[]hermesTestMessageRow{
					{sessionID: "trans1", role: "user", content: "state db message", timestamp: tt.messageTime},
				},
			)
			require.NoError(t, os.WriteFile(
				filepath.Join(sessionsDir, "session_trans1.json"),
				[]byte(`{
			"platform":"discord",
			"session_start":"2026-05-14T10:00:00Z",
			"last_updated":"2026-05-14T12:00:00Z",
			"messages":[
				{"role":"user","content":"hello from transcript","timestamp":"2026-05-14T10:01:00Z"},
				{"role":"assistant","content":"reply from transcript, newest","timestamp":"2026-05-14T11:00:00Z"}
			]
		}`),
				0o644,
			))

			results, err := parseHermesTestArchive(t, root, "", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)

			res := results[0]
			assert.Equal(t, "hermes:trans1", res.Session.ID)
			assert.Equal(t, "hermes-state-db", res.Session.SourceVersion)
			require.Len(t, res.Messages, 2)
			assert.Equal(t, "hello from transcript", res.Messages[0].Content)
			assert.Equal(t, tt.wantEndedAt, res.Session.EndedAt.Format(time.RFC3339Nano))
		})
	}
}

// TestHermesParseStateMemberMatchesContainerPathForOpenSession is proof row
// 7 (parity): the member parse path (parseStateMember, used by streaming
// discovery) must back-fill EndedAt the same way the container path
// (parseArchive) does for the same open session. The two message rows are
// inserted newest-first (rowid order would otherwise put "newest" last, the
// same order as chronological order, and silently pass even without the
// ORDER BY): readHermesStateMessagesForSession's own
// ORDER BY timestamp ASC, id ASC (internal/parser/hermes.go:774) is what
// must put "newest" last, not insertion order, so the member path's
// last-element read is genuinely gated the same way row 1 gates the
// container path's readHermesStateMessages ordering.
func TestHermesParseStateMemberMatchesContainerPathForOpenSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
	createHermesTestStateDB(t, root,
		[]hermesTestSessionRow{{id: "open-member", startedAt: 1788878363.0}},
		[]hermesTestMessageRow{
			{sessionID: "open-member", role: "assistant", content: "newest", timestamp: 1788883200.0},
			{sessionID: "open-member", role: "user", content: "first", timestamp: 1788879600.0},
		},
	)
	stateDB := filepath.Join(root, "state.db")

	containerResults, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, containerResults, 1)
	container := containerResults[0]
	require.False(t, container.Session.EndedAt.IsZero())

	provider := newHermesTestProvider(t, root)
	outcome, err := provider.parseStateMember(
		t.Context(),
		hermesSource{
			Root:      root,
			Path:      VirtualSourcePath(stateDB, "open-member"),
			StateDB:   stateDB,
			SessionID: "open-member",
		},
		"", "local", SourceFingerprint{},
	)
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	member := outcome.Results[0].Result

	assert.False(t, member.Session.EndedAt.IsZero())
	assert.True(t, container.Session.EndedAt.Equal(member.Session.EndedAt))
}

// TestParseHermesArchiveBackfillsEndedAtAcrossManyOpenSessions is proof row
// 8 (cardinality, P4): 25 open sessions, each with its own distinct newest
// message time, all parsed in one archive pass. It is the behavioral half
// of row 8; the supporting signature-fact half (no added conn.Query,
// QueryRow or Exec) is a git diff read, recorded in the proof report.
func TestParseHermesArchiveBackfillsEndedAtAcrossManyOpenSessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))

	const n = 25
	const baseStart = 1788878363.0 // 2026-09-08T14:39:23Z
	var sessions []hermesTestSessionRow
	var messages []hermesTestMessageRow
	wantNewest := make(map[string]time.Time, n)
	for i := range n {
		id := fmt.Sprintf("open-%02d", i)
		sessions = append(sessions, hermesTestSessionRow{id: id, startedAt: baseStart})
		newestUnix := baseStart + float64(i+1)*3600
		messages = append(messages,
			hermesTestMessageRow{sessionID: id, role: "user", content: "first", timestamp: baseStart + 60},
			hermesTestMessageRow{sessionID: id, role: "assistant", content: "newest", timestamp: newestUnix},
		)
		wantNewest[id] = hermesUnixTime(newestUnix)
	}
	createHermesTestStateDB(t, root, sessions, messages)

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, n)

	for _, res := range results {
		rawID := strings.TrimPrefix(res.Session.ID, "hermes:")
		want, ok := wantNewest[rawID]
		require.True(t, ok, "unexpected session id %s", res.Session.ID)
		assert.False(t, res.Session.EndedAt.IsZero())
		assert.Equal(t, want, res.Session.EndedAt)
	}
}

func TestParseHermesArchive_StateDBMetadataUsageAndTranscriptChoice(
	t *testing.T,
) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "session_child.json"),
		[]byte(`{
			"platform":"discord",
			"session_start":"2026-05-14T10:00:00Z",
			"last_updated":"2026-05-14T10:20:00Z",
			"messages":[
				{"role":"user","content":"hello from transcript","timestamp":"2026-05-14T10:01:00Z"},
				{"role":"assistant","content":"reply from transcript","timestamp":"2026-05-14T10:02:00Z"}
			]
		}`),
		0o644,
	))

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)

	res := results[0]
	assert.Equal(t, "hermes:child", res.Session.ID)
	assert.Equal(t, "hermes:parent", res.Session.ParentSessionID)
	assert.Equal(t, RelContinuation, res.Session.RelationshipType)
	assert.Equal(t, "Child Session", res.Session.SessionName)
	assert.Equal(t, "hermes-discord", res.Session.Project)
	assert.Equal(t, "child", res.Session.SourceSessionID)
	assert.Equal(t, "hermes-state-db", res.Session.SourceVersion)
	require.Len(t, res.Messages, 2)
	assert.Equal(t, "hello from transcript", res.Messages[0].Content)
	require.Len(t, res.UsageEvents, 1)
	assert.Equal(t, "gpt-5.4", res.UsageEvents[0].Model)
	assert.Equal(t, 300, res.UsageEvents[0].InputTokens)
	assert.Equal(t, 70, res.UsageEvents[0].OutputTokens)
	assert.Equal(t, 20, res.UsageEvents[0].CacheReadInputTokens)
	assert.Equal(t, 5, res.UsageEvents[0].CacheCreationInputTokens)
	assert.Equal(t, 9, res.UsageEvents[0].ReasoningTokens)
}

func TestParseHermesArchive_FallsBackToTranscriptsWhenStateDBUnreadable(
	t *testing.T,
) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "state.db"),
		[]byte("not sqlite"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "session_child.json"),
		[]byte(`{
			"platform":"discord",
			"session_start":"2026-05-14T10:00:00Z",
			"last_updated":"2026-05-14T10:20:00Z",
			"messages":[
				{"role":"user","content":"hello from transcript","timestamp":"2026-05-14T10:01:00Z"},
				{"role":"assistant","content":"reply from transcript","timestamp":"2026-05-14T10:02:00Z"}
			]
		}`),
		0o644,
	))

	results, err := parseHermesTestArchive(t, root, "override-project", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)

	res := results[0]
	assert.Equal(t, "hermes:child", res.Session.ID)
	assert.Equal(t, "override-project", res.Session.Project)
	assert.Equal(t, "hello from transcript", res.Session.FirstMessage)
	assert.Len(t, res.Messages, 2)
	assert.Empty(t, res.UsageEvents)
}

func TestWriteHermesSessionJSONL_UsesMatchingProfileStateDB(t *testing.T) {
	t.Parallel()
	defaultRoot := t.TempDir()
	defaultSessions := filepath.Join(defaultRoot, "sessions")
	require.NoError(t, os.MkdirAll(defaultSessions, 0o755))
	createHermesStateDB(t, defaultRoot)

	defaultDB, err := sql.Open("sqlite3", filepath.Join(defaultRoot, "state.db"))
	require.NoError(t, err)
	defer func() { _ = defaultDB.Close() }()
	_, err = defaultDB.ExecContext(t.Context(), `
		DELETE FROM messages;
		DELETE FROM sessions;
		INSERT INTO sessions (
			id, source, model, started_at, ended_at, message_count, title
		) VALUES (
			'default-only', 'default', 'gpt-default',
			1778767200.0, 1778767800.0, 1, 'Default Session'
		);
		INSERT INTO messages (
			session_id, role, content, timestamp
		) VALUES (
			'default-only', 'user', 'wrong root message', 1778767210.0
		);
	`)
	require.NoError(t, err)

	profileRoot := t.TempDir()
	profileSessions := filepath.Join(profileRoot, "sessions")
	require.NoError(t, os.MkdirAll(profileSessions, 0o755))
	createHermesStateDB(t, profileRoot)

	profileDB, err := sql.Open("sqlite3", filepath.Join(profileRoot, "state.db"))
	require.NoError(t, err)
	defer func() { _ = profileDB.Close() }()
	_, err = profileDB.ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, source, model, started_at, ended_at, message_count, title
		) VALUES (
			'sibling', 'profile', 'gpt-sibling',
			1778767200.0, 1778767800.0, 1, 'Sibling Session'
		);
		INSERT INTO messages (
			session_id, role, content, timestamp
		) VALUES (
			'sibling', 'user', 'sibling message', 1778767211.0
		);
	`)
	require.NoError(t, err)

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		filepath.Join(profileRoot, "state.db"),
		[]string{defaultSessions, profileSessions},
		"child",
	))

	out := buf.String()
	assert.NotContains(t, out, "SQLite format 3")
	assert.Contains(t, out, `"role":"session_meta"`)
	assert.Contains(t, out, "state db only has one message")
	assert.NotContains(t, out, "wrong root message")
	assert.NotContains(t, out, "sibling message")

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		assert.True(t, jsontext.Value(line).IsValid(), "emitted line must be valid JSON")
	}
}

func TestWriteHermesSessionJSONL_TranscriptSourceCopiesFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	body := strings.Join([]string{
		`{"role":"session_meta","model":"gpt-4","timestamp":"2026-04-03T15:27:00Z"}`,
		`{"role":"user","content":"hello from transcript","timestamp":"2026-04-03T15:28:00Z"}`,
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "child.jsonl"),
		[]byte(body),
		0o644,
	))

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf, filepath.Join(root, "state.db"), []string{sessionsDir}, "child",
	))
	assert.Equal(t, body, buf.String())
}

func TestWriteHermesSessionJSONL_FallsBackWhenStoredStateDBMissesSession(t *testing.T) {
	t.Parallel()
	defaultRoot := t.TempDir()
	defaultSessions := filepath.Join(defaultRoot, "sessions")
	require.NoError(t, os.MkdirAll(defaultSessions, 0o755))
	createHermesStateDB(t, defaultRoot)

	profileRoot := t.TempDir()
	profileSessions := filepath.Join(profileRoot, "sessions")
	require.NoError(t, os.MkdirAll(profileSessions, 0o755))
	createHermesStateDB(t, profileRoot)

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		filepath.Join(defaultRoot, "state.db"),
		[]string{defaultSessions, profileSessions},
		"child",
	))
	assert.Contains(t, buf.String(), "state db only has one message")
}

func TestWriteHermesSessionJSONL_FallsBackToStateMemberWhenStoredSourceMissing(
	t *testing.T,
) {
	missingRoot := t.TempDir()
	fallbackRoot := t.TempDir()
	fallbackSessions := filepath.Join(fallbackRoot, "sessions")
	require.NoError(t, os.MkdirAll(fallbackSessions, 0o755))
	createHermesStateDB(t, fallbackRoot)

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		VirtualSourcePath(filepath.Join(missingRoot, "state.db"), "child"),
		[]string{fallbackSessions},
		"child",
	))

	out := buf.String()
	assert.Contains(t, out, `"role":"session_meta"`)
	assert.Contains(t, out, "state db only has one message")
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
	}
}

func TestWriteHermesSessionJSONL_PreservesHashInTranscriptPath(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "state.db#profile")
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	body := strings.Join([]string{
		`{"role":"session_meta","model":"gpt-4","timestamp":"2026-04-03T15:27:00Z"}`,
		`{"role":"user","content":"hash path transcript","timestamp":"2026-04-03T15:28:00Z"}`,
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "child.jsonl"),
		[]byte(body),
		0o644,
	))

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		VirtualSourcePath(filepath.Join(t.TempDir(), "state.db"), "child"),
		[]string{sessionsDir},
		"child",
	))
	assert.Equal(t, body, buf.String())
}

func TestWriteHermesSessionJSONL_FallsBackToTranscriptWhenStateDBMissesSessionInSameRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	dbPath := filepath.Join(root, "state.db")

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = 'child'`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = 'child'`)
	require.NoError(t, err)

	body := strings.Join([]string{
		`{"role":"session_meta","model":"gpt-4","timestamp":"2026-05-14T10:00:00Z"}`,
		`{"role":"user","content":"fallback transcript prompt","timestamp":"2026-05-14T10:01:00Z"}`,
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "child.jsonl"),
		[]byte(body),
		0o644,
	))

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		dbPath,
		[]string{sessionsDir},
		"child",
	))
	assert.Equal(t, body, buf.String())
}

func TestWriteHermesSessionJSONL_FallsBackWhenStoredStateDBUnreadable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "state.db"),
		[]byte("not a sqlite database"),
		0o644,
	))
	body := strings.Join([]string{
		`{"role":"session_meta","model":"gpt-4","timestamp":"2026-05-14T10:00:00Z"}`,
		`{"role":"user","content":"fallback unreadable transcript","timestamp":"2026-05-14T10:01:00Z"}`,
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "child.jsonl"),
		[]byte(body),
		0o644,
	))

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		filepath.Join(root, "state.db"),
		[]string{sessionsDir},
		"child",
	))
	assert.Equal(t, body, buf.String())
}

func TestWriteHermesSessionJSONL_PrioritizesAdjacentTranscriptBeforeRoots(t *testing.T) {
	for _, tt := range []struct {
		name        string
		prepareRoot func(t *testing.T, root string)
	}{
		{
			name: "missing stored state db",
		},
		{
			name: "unreadable stored state db",
			prepareRoot: func(t *testing.T, root string) {
				t.Helper()
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "state.db"),
					[]byte("not a sqlite database"),
					0o644,
				))
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			storedRoot := t.TempDir()
			storedSessions := filepath.Join(storedRoot, "sessions")
			require.NoError(t, os.MkdirAll(storedSessions, 0o755))
			if tt.prepareRoot != nil {
				tt.prepareRoot(t, storedRoot)
			}
			body := strings.Join([]string{
				`{"role":"session_meta","model":"gpt-4","timestamp":"2026-05-14T10:00:00Z"}`,
				`{"role":"user","content":"adjacent stored transcript","timestamp":"2026-05-14T10:01:00Z"}`,
				"",
			}, "\n")
			require.NoError(t, os.WriteFile(
				filepath.Join(storedSessions, "child.jsonl"),
				[]byte(body),
				0o644,
			))

			otherRoot := t.TempDir()
			otherSessions := filepath.Join(otherRoot, "sessions")
			require.NoError(t, os.MkdirAll(otherSessions, 0o755))
			createHermesStateDB(t, otherRoot)

			var buf strings.Builder
			require.NoError(t, WriteHermesSessionJSONL(t.Context(),
				&buf,
				filepath.Join(storedRoot, "state.db"),
				[]string{otherSessions, storedSessions},
				"child",
			))
			assert.Equal(t, body, buf.String())
		})
	}
}

func TestWriteHermesSessionJSONL_PrefersTranscriptWhenQualityWins(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	body := strings.Join([]string{
		`{"role":"session_meta","model":"gpt-4","timestamp":"2026-05-14T10:00:00Z"}`,
		`{"role":"user","content":"transcript prompt","timestamp":"2026-05-14T10:01:00Z"}`,
		`{"role":"assistant","content":"transcript answer","timestamp":"2026-05-14T10:02:00Z"}`,
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "child.jsonl"),
		[]byte(body),
		0o644,
	))

	var buf strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(),
		&buf,
		filepath.Join(root, "state.db"),
		[]string{sessionsDir},
		"child",
	))
	assert.Equal(t, body, buf.String())
}

func TestParseHermesArchive_UsesStateMessagesWhenJSONLIsLowerQuality(
	t *testing.T,
) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "child.jsonl"),
		[]byte(strings.Join([]string{
			`{"role":"session_meta","platform":"discord","timestamp":"2026-05-14T10:00:00Z"}`,
			`{"role":"user","content":"x","timestamp":"2026-05-14T10:01:00Z"}`,
		}, "\n")),
		0o644,
	))

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)

	res := results[0]
	require.Len(t, res.Messages, 1)
	assert.Equal(t, "state db only has one message", res.Messages[0].Content)
	assert.Equal(t, "hermes-state-db", res.Session.SourceVersion)
}

func TestParseHermesArchiveIncludesTranscriptsMissingFromStateDB(
	t *testing.T,
) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	createHermesStateDB(t, root)
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "session_extra.json"),
		[]byte(`{
			"platform":"linux",
			"session_start":"2026-05-14T11:00:00Z",
			"messages":[
				{"role":"user","content":"extra transcript","timestamp":"2026-05-14T11:01:00Z"}
			]
		}`),
		0o644,
	))

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, 2)

	ids := []string{results[0].Session.ID, results[1].Session.ID}
	assert.Contains(t, ids, "hermes:child")
	assert.Contains(t, ids, "hermes:extra")
}

func TestHermesCronTranscriptProjects(t *testing.T) {
	for _, format := range []string{"json", "jsonl"} {
		for _, tc := range []struct {
			id, source, project, group string
			keepStored                 bool
		}{
			{"cron_job-1_20261007_120000", "cron", "hermes-cron", "job-1", false},
			{"child", "cron", "hermes-cron", "", true},
			{"cron_job-1_20261007_120000", "cli", "hermes-cli", "", false},
		} {
			t.Run(format+"/"+tc.id+"/"+tc.source, func(t *testing.T) {
				name := "session_" + tc.id + ".json"
				body := fmt.Sprintf(`{"platform":%q,"messages":[{"role":"user","content":"hello"}]}`, tc.source)
				if format == "jsonl" {
					name = tc.id + ".jsonl"
					body = fmt.Sprintf("{\"role\":\"session_meta\",\"platform\":%q}\n{\"role\":\"user\",\"content\":\"hello\"}\n", tc.source)
				}
				path := createTestFile(t, name, body)
				sess, _, err := parseHermesTestSession(t, path, "", "local")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, tc.project, sess.Project)
				assert.Equal(t, tc.group, sess.GroupKey)
				assert.Equal(t, tc.keepStored, sess.KeepStoredGroupKey)
				assert.Empty(t, sess.ParentSessionID)
			})
		}
	}
}

// TestBuildHermesStateResultKeepsUsageOnlySessions is proof row 3's P2 half:
// a usage-only session (messages nil, usage events present) has no message
// rows at all, so there is nothing to back-fill from and EndedAt stays the
// zero time. It does not exercise P5: ok is true here because the usage
// event alone satisfies buildHermesStateResult's "has something to publish"
// check. TestBuildHermesStateResultReturnsFalseWhenNoMessagesAndNoUsage
// below is proof row 3's P5 half. This test is not P7's proof: stateMessages
// is nil here, so the new branch's len(stateMessages) > 0 guard never lets
// it run, and this test cannot tell a passing branch from no branch at all.
// TestBuildHermesStateResultKeepsUsageEventPinnedToStartedAtWhenEndedAtBackfills
// below, where the branch genuinely fires, is P7's proof.
func TestBuildHermesStateResultKeepsUsageOnlySessions(t *testing.T) {
	t.Parallel()
	res, ok := buildHermesStateResult(
		hermesStateSession{
			id:          "usage-only",
			source:      "cli",
			model:       "gpt-5.4",
			startedAt:   time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
			inputTokens: 10,
		},
		nil, t.TempDir(), "state.db", "", "local",
	)
	require.True(t, ok)
	assert.Equal(t, "hermes:usage-only", res.Session.ID)
	assert.Empty(t, res.Messages)
	require.Len(t, res.UsageEvents, 1)
	assert.Equal(t, 10, res.UsageEvents[0].InputTokens)
	assert.True(t, res.Session.EndedAt.IsZero())
}

// TestBuildHermesStateResultReturnsFalseWhenNoMessagesAndNoUsage is proof
// row 3's P5 half: internal/parser/hermes.go:946-948 returns ok == false
// only when there are no converted messages AND no usage events. This
// session has no model (hermesSummaryUsageEvents' own model == "" guard returns
// nil) and no state messages, so both halves of the early return's
// condition are hit at once, unlike the usage-only case above.
func TestBuildHermesStateResultReturnsFalseWhenNoMessagesAndNoUsage(t *testing.T) {
	t.Parallel()
	res, ok := buildHermesStateResult(
		hermesStateSession{
			id:        "empty",
			source:    "cli",
			startedAt: time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
		},
		nil, t.TempDir(), "state.db", "", "local",
	)
	require.False(t, ok)
	assert.Equal(t, ParseResult{}, res)
}

func TestBuildHermesStateResultReconcilesRecordedEndedAt(t *testing.T) {
	t.Run("ended_at later than every message", func(t *testing.T) {
		res, ok := buildHermesStateResult(
			hermesStateSession{
				id:        "closed-later",
				startedAt: time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
				endedAt:   time.Date(2026, 5, 14, 13, 0, 0, 0, time.UTC),
			},
			[]hermesStateMessage{
				{role: "user", content: "hi", timestamp: time.Date(2026, 5, 14, 12, 30, 0, 0, time.UTC)},
			},
			t.TempDir(), "state.db", "", "local",
		)
		require.True(t, ok)
		assert.Equal(t, time.Date(2026, 5, 14, 13, 0, 0, 0, time.UTC), res.Session.EndedAt)
	})

	t.Run("ended_at earlier than the newest message", func(t *testing.T) {
		res, ok := buildHermesStateResult(
			hermesStateSession{
				id:        "closed-earlier",
				startedAt: time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
				endedAt:   time.Date(2026, 5, 14, 12, 10, 0, 0, time.UTC),
			},
			[]hermesStateMessage{
				{role: "user", content: "hi", timestamp: time.Date(2026, 5, 14, 12, 30, 0, 0, time.UTC)},
			},
			t.TempDir(), "state.db", "", "local",
		)
		require.True(t, ok)
		assert.Equal(t, time.Date(2026, 5, 14, 12, 30, 0, 0, time.UTC), res.Session.EndedAt)
	})
}

// TestBuildHermesStateResultKeepsEndedAtZeroWhenMessageTimestampsAreNonPositive
// is proof row 4 (P2): every message timestamp came from a raw value
// hermesUnixTime maps to the zero time (0 or negative), so there is no
// usable timestamp to back-fill from and EndedAt stays zero rather than
// becoming a spurious 1970-ish date.
func TestBuildHermesStateResultKeepsEndedAtZeroWhenMessageTimestampsAreNonPositive(t *testing.T) {
	t.Parallel()
	res, ok := buildHermesStateResult(
		hermesStateSession{
			id:        "raw-nonpositive",
			startedAt: time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
		},
		[]hermesStateMessage{
			{role: "user", content: "a", timestamp: hermesUnixTime(0)},
			{role: "assistant", content: "b", timestamp: hermesUnixTime(-5)},
		},
		t.TempDir(), "state.db", "", "local",
	)
	require.True(t, ok)
	assert.True(t, res.Session.EndedAt.IsZero())
}

// TestBuildHermesStateResultKeepsEndedAtZeroWhenNewestMessagePrecedesStartedAt
// is proof row 5 (P2): EndedAt stays zero whenever no message timestamp is
// strictly after StartedAt, so writing one would sort the session lower
// than it sits today through cursorActivityExpr. The second subtest is the
// equality boundary "strictly" actually depends on: a newest message whose
// timestamp equals StartedAt exactly, where After is false (equal is not
// after) and EndedAt correctly stays zero, using a whole-second timestamp
// so the float64 round trip is exact.
func TestBuildHermesStateResultKeepsEndedAtZeroWhenNewestMessagePrecedesStartedAt(t *testing.T) {
	t.Run("newest message strictly before started_at", func(t *testing.T) {
		res, ok := buildHermesStateResult(
			hermesStateSession{
				id:        "precedes-start",
				startedAt: time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
			},
			[]hermesStateMessage{
				{role: "user", content: "a", timestamp: time.Date(2026, 5, 14, 11, 0, 0, 0, time.UTC)},
				{role: "assistant", content: "b", timestamp: time.Date(2026, 5, 14, 11, 30, 0, 0, time.UTC)},
			},
			t.TempDir(), "state.db", "", "local",
		)
		require.True(t, ok)
		assert.True(t, res.Session.EndedAt.IsZero())
	})

	t.Run("newest message equals started_at exactly", func(t *testing.T) {
		startedAt := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
		res, ok := buildHermesStateResult(
			hermesStateSession{
				id:        "equals-start",
				startedAt: startedAt,
			},
			[]hermesStateMessage{
				{role: "user", content: "a", timestamp: startedAt},
			},
			t.TempDir(), "state.db", "", "local",
		)
		require.True(t, ok)
		assert.True(t, res.Session.EndedAt.IsZero())
	})
}

func TestBuildHermesStateResultPopulatesSessionAggregateTokens(t *testing.T) {
	t.Parallel()
	res, ok := buildHermesStateResult(
		hermesStateSession{
			id:              "agg",
			source:          "cli",
			model:           "gpt-5.5",
			startedAt:       time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC),
			inputTokens:     300,
			outputTokens:    70,
			cacheReadTokens: 20,
		},
		nil, t.TempDir(), "state.db", "", "local",
	)
	require.True(t, ok)
	// Session-aggregate columns (session list / detail / stats portfolio)
	// must reflect Hermes's own authoritative accounting, not stay at 0.
	assert.True(t, res.Session.HasTotalOutputTokens)
	assert.Equal(t, 70, res.Session.TotalOutputTokens)
	assert.True(t, res.Session.HasPeakContextTokens)
	assert.Equal(t, 320, res.Session.PeakContextTokens)
}

func TestHermesSummaryUsageEvents_UnknownCostStatusLeavesCostUnpriced(t *testing.T) {
	t.Parallel()
	// estimated_cost_usd is a literal 0 with cost_status "unknown":
	// Hermes does not actually know the cost, so the event must leave
	// Cost nil and let agentsview price it from the catalog rather
	// than asserting a false known $0.
	events := hermesSummaryUsageEvents(hermesStateSession{
		model:         "gpt-5.5",
		inputTokens:   100,
		outputTokens:  50,
		estimatedCost: sql.NullFloat64{Float64: 0, Valid: true},
		costStatus:    "unknown",
	}, "hermes:unknown-cost")
	require.Len(t, events, 1)
	assert.Nil(t, events[0].Cost)
}

func TestHermesSummaryUsageEvents_IncludedCostStatusIsKnownZero(t *testing.T) {
	t.Parallel()
	// cost_status "included" backed by a real cost_source means the
	// usage is genuinely covered/free, so a known $0 is correct even
	// when no estimated cost is recorded.
	events := hermesSummaryUsageEvents(hermesStateSession{
		model:        "openrouter/owl-alpha",
		inputTokens:  100,
		outputTokens: 50,
		costStatus:   "included",
		costSource:   "provider_models_api",
	}, "hermes:included-cost")
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Cost)
	assert.Equal(t, money.Money{}, *events[0].Cost)
}

func TestHermesSummaryUsageEvents_IncludedWithoutCostSourceLeavesCostUnpriced(t *testing.T) {
	t.Parallel()
	// Hermes marks models it does not price (e.g. gpt-5.5) cost_status
	// "included" with cost_source "none". That is a default placeholder,
	// not a confident free-usage signal, so the event must leave Cost
	// nil and let agentsview price it from the catalog instead of
	// reporting a false $0.
	for _, src := range []string{"none", ""} {
		events := hermesSummaryUsageEvents(hermesStateSession{
			model:         "gpt-5.5",
			inputTokens:   100,
			outputTokens:  50,
			estimatedCost: sql.NullFloat64{Float64: 0, Valid: true},
			costStatus:    "included",
			costSource:    src,
		}, "hermes:included-no-source")
		require.Len(t, events, 1)
		assert.Nilf(t, events[0].Cost,
			"cost_source %q must not produce a confident $0", src)
	}
}

func TestHermesSummaryUsageEvents_ActualCostTakesPrecedence(t *testing.T) {
	t.Parallel()
	events := hermesSummaryUsageEvents(hermesStateSession{
		model:         "gpt-5.5",
		inputTokens:   100,
		actualCost:    sql.NullFloat64{Float64: 1.23, Valid: true},
		estimatedCost: sql.NullFloat64{Float64: 0, Valid: true},
		costStatus:    "unknown",
	}, "hermes:actual-cost")
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Cost)
	assert.Equal(t, money.Money{Microdollars: 1_230_000}, *events[0].Cost)
}

func TestHermesSummaryUsageEvents_InvalidCostPreservesTokenUsage(t *testing.T) {
	t.Parallel()
	events := hermesSummaryUsageEvents(hermesStateSession{
		model:       "gpt-5.5",
		inputTokens: 123,
		actualCost:  sql.NullFloat64{Float64: -0.01, Valid: true},
	}, "hermes:invalid-cost")

	require.Len(t, events, 1)
	assert.Equal(t, 123, events[0].InputTokens)
	assert.Nil(t, events[0].Cost)
}

func TestHermesSummaryUsageEvents_PositiveEstimateUsedWhenStatusEmpty(t *testing.T) {
	t.Parallel()
	events := hermesSummaryUsageEvents(hermesStateSession{
		model:         "gpt-5.5",
		inputTokens:   100,
		estimatedCost: sql.NullFloat64{Float64: 0.5, Valid: true},
		costStatus:    "",
	}, "hermes:estimate-cost")
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Cost)
	assert.Equal(t, money.Money{Microdollars: 500_000}, *events[0].Cost)
}

// TestBuildHermesStateResultKeepsUsageEventPinnedToStartedAtWhenEndedAtBackfills
// is proof row 3's P7 half, moved here from the usage-only nil-slice test
// (TestBuildHermesStateResultKeepsUsageOnlySessions), whose nil stateMessages
// never satisfy the new branch's len(stateMessages) > 0 guard and so cannot
// prove anything about it. This session's one message (12:00:01) is after
// its startedAt (12:00:00), so the branch actually fires: Session.EndedAt is
// back-filled to the message time. hermesSummaryUsageEvents
// runs and consumes ss before that branch runs, and the branch only ever
// writes sess.EndedAt, never ss, so the usage event's own OccurredAt
// (internal/parser/hermes.go:1121, timeString(ss.endedAt, ss.startedAt))
// must stay pinned to startedAt rather than follow the back-filled
// Session.EndedAt. inputTokens is set (the prior version of this test had
// none) so hermesSummaryUsageEvents actually returns an event to assert on;
// outputTokens is still 0, so TotalOutputTokens/HasTotalOutputTokens stay
// unset, and PeakContextTokens now reflects the input tokens.
func TestBuildHermesStateResultKeepsUsageEventPinnedToStartedAtWhenEndedAtBackfills(t *testing.T) {
	t.Parallel()
	startedAt := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	newestMessage := time.Date(2026, 5, 14, 12, 0, 1, 0, time.UTC)
	res, ok := buildHermesStateResult(
		hermesStateSession{
			id:          "ended-at-backfill-usage",
			source:      "cli",
			model:       "gpt-5.5",
			startedAt:   startedAt,
			inputTokens: 100,
		},
		[]hermesStateMessage{{
			role:      "user",
			content:   "hi",
			timestamp: newestMessage,
		}},
		t.TempDir(), "state.db", "", "local",
	)
	require.True(t, ok)
	require.False(t, res.Session.EndedAt.IsZero())
	assert.Equal(t, newestMessage, res.Session.EndedAt)

	assert.False(t, res.Session.HasTotalOutputTokens)
	assert.Zero(t, res.Session.TotalOutputTokens)
	assert.True(t, res.Session.HasPeakContextTokens)
	assert.Equal(t, 100, res.Session.PeakContextTokens)

	require.Len(t, res.UsageEvents, 1)
	assert.Equal(t, 100, res.UsageEvents[0].InputTokens)
	assert.Equal(t, startedAt.Format(time.RFC3339Nano), res.UsageEvents[0].OccurredAt)
}

func TestCountHermesUsersSkipsToolResultOnlyMessages(t *testing.T) {
	t.Parallel()
	got := countHermesUsers([]ParsedMessage{
		{Role: RoleUser, Content: "real prompt"},
		{Role: RoleUser, ToolResults: []ParsedToolResult{{ToolUseID: "tc1"}}},
		{Role: RoleUser, Content: "system", IsSystem: true},
	})
	assert.Equal(t, 1, got)
}

func TestDiscoverHermesSessionsFindsTranscriptOnlyRoot(
	t *testing.T,
) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	path := filepath.Join(sessionsDir, "session_child.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"messages":[]}`), 0o644))

	files := discoverHermesTestSessions(t, root)
	require.Len(t, files, 1)
	assert.Equal(t, path, files[0].Path)
}

func TestParseHermesSession_CompactionBoundaryIsSystem(t *testing.T) {
	t.Parallel()
	sess, msgs := runHermesJSONTest(t, "", `{
		"platform":"darwin",
		"session_start":"2026-05-14T10:00:00Z",
		"last_updated":"2026-05-14T10:02:00Z",
		"messages":[
			{"role":"user","content":"[CONTEXT COMPACTION - REFERENCE ONLY]\nold context","timestamp":"2026-05-14T10:01:00Z"},
			{"role":"user","content":"real prompt","timestamp":"2026-05-14T10:02:00Z"}
		]
	}`)

	require.Len(t, msgs, 2)
	assert.True(t, msgs[0].IsSystem)
	assert.True(t, msgs[0].IsCompactBoundary)
	assert.Equal(t, "system", msgs[0].SourceType)
	assert.Equal(t, "compact_boundary", msgs[0].SourceSubtype)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "real prompt", sess.FirstMessage)
}

// --- JSONL format tests ---

func TestParseHermesSession_JSONL_Basic(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta","platform":"linux","model":"gpt-4","timestamp":"2026-04-03T15:27:00.000000"}`,
		`{"role":"user","content":"Fix the tests","timestamp":"2026-04-03T15:27:21.014566"}`,
		`{"role":"assistant","content":"I will fix them now.","timestamp":"2026-04-03T15:27:25.123456"}`,
	}, "\n")

	sess, msgs := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)

	assertSessionMeta(t, sess,
		"hermes:20260403_153620_5a3e2ff1",
		"hermes-linux", AgentHermes,
	)
	assert.Equal(t, "Fix the tests", sess.FirstMessage)
	assertMessageCount(t, sess.MessageCount, 2)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "local", sess.Machine)

	require.Len(t, msgs, 2)
	assertMessage(t, msgs[0], RoleUser, "Fix the tests")
	assertMessage(t, msgs[1], RoleAssistant, "I will fix them now.")
	assert.Equal(t, 0, msgs[0].Ordinal)
	assert.Equal(t, 1, msgs[1].Ordinal)
}

func TestParseHermesSession_JSONL_ToolCalls(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta","platform":"darwin","timestamp":"2026-04-03T15:00:00.000000"}`,
		`{"role":"user","content":"Read main.go","timestamp":"2026-04-03T15:00:01.000000"}`,
		`{"role":"assistant","content":"","reasoning":"Let me read it.","finish_reason":"tool_calls","tool_calls":[{"id":"tc1","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}],"timestamp":"2026-04-03T15:00:02.000000"}`,
		`{"role":"tool","content":"package main\n","tool_call_id":"tc1","timestamp":"2026-04-03T15:00:03.000000"}`,
	}, "\n")

	sess, msgs := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)

	assertMessageCount(t, sess.MessageCount, 3)
	assert.Equal(t, 1, sess.UserMessageCount)

	// Assistant message with reasoning and tool call.
	assert.True(t, msgs[1].HasThinking)
	assert.True(t, msgs[1].HasToolUse)
	assert.Contains(t, msgs[1].Content, "[Thinking]")
	assert.Contains(t, msgs[1].Content, "Let me read it.")
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "read_file", msgs[1].ToolCalls[0].ToolName)
	assert.Equal(t, "Read", msgs[1].ToolCalls[0].Category)
	assert.Equal(t, "tc1", msgs[1].ToolCalls[0].ToolUseID)

	// Tool result message.
	assert.Equal(t, RoleUser, msgs[2].Role)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "tc1", msgs[2].ToolResults[0].ToolUseID)
	assert.Equal(t, "package main\n",
		DecodeContent(msgs[2].ToolResults[0].ContentRaw),
	)
}

func TestParseHermesSkillViewSetsSkillName(t *testing.T) {
	const skillName = "debugging"
	const skillToolCall = `{"id":"skill-1","function":{"name":"skill_view","arguments":"{\"name\":\"debugging\"}"}}`

	t.Run("JSONL transcript", func(t *testing.T) {
		content := strings.Join([]string{
			`{"role":"session_meta","timestamp":"2026-04-03T15:00:00.000000"}`,
			`{"role":"user","content":"[SYSTEM: The user has invoked the \"review\" skill.]\n\nThe user has provided the following instruction alongside the skill invocation: Debug this","timestamp":"2026-04-03T15:00:01.000000"}`,
			`{"role":"assistant","content":"","tool_calls":[` + skillToolCall + `],"timestamp":"2026-04-03T15:00:02.000000"}`,
		}, "\n")

		_, msgs := runHermesJSONLTest(t, "", content)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Debug this", msgs[0].Content)
		assert.Equal(t, []SkillInvocation{{SkillName: "review"}}, msgs[0].DirectSkills)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, skillName, msgs[1].ToolCalls[0].SkillName)
	})

	t.Run("JSON transcript", func(t *testing.T) {
		content := `{
			"messages": [
				{"role":"user","content":"Debug this","timestamp":"2026-04-03T15:00:01.000000"},
				{"role":"assistant","content":"","tool_calls":[` + skillToolCall + `],"timestamp":"2026-04-03T15:00:02.000000"}
			]
		}`

		_, msgs := runHermesJSONTest(t, "", content)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, skillName, msgs[1].ToolCalls[0].SkillName)
	})

	t.Run("state database", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
		createHermesStateDB(t, root)

		db, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO messages (
				session_id, role, content, tool_calls, timestamp
			) VALUES (
				'child', 'assistant', '', ?, 1778767211.0
			)`, `[`+skillToolCall+`]`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		results, err := parseHermesTestArchive(t, root, "", "local")
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Len(t, results[0].Messages, 2)
		require.Len(t, results[0].Messages[1].ToolCalls, 1)
		assert.Equal(t, skillName, results[0].Messages[1].ToolCalls[0].SkillName)
	})
}

func TestParseHermesSkillViewInputEncodings(t *testing.T) {
	testCases := []struct {
		name     string
		toolCall string
	}{
		{
			name:     "nested string arguments",
			toolCall: `{"id":"skill-1","function":{"name":"skill_view","arguments":"{\"name\":\"debugging\"}"}}`,
		},
		{
			name:     "nested object arguments",
			toolCall: `{"id":"skill-1","function":{"name":"skill_view","arguments":{"name":"debugging"}}}`,
		},
		{
			name:     "top-level string arguments",
			toolCall: `{"id":"skill-1","name":"skill_view","arguments":"{\"name\":\"debugging\"}"}`,
		},
		{
			name:     "top-level object arguments",
			toolCall: `{"id":"skill-1","name":"skill_view","arguments":{"name":"debugging"}}`,
		},
		{
			name:     "top-level string input",
			toolCall: `{"id":"skill-1","name":"skill_view","input":"{\"name\":\"debugging\"}"}`,
		},
		{
			name:     "top-level object input",
			toolCall: `{"id":"skill-1","name":"skill_view","input":{"name":"debugging"}}`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			content := strings.Join([]string{
				`{"role":"session_meta","timestamp":"2026-04-03T15:00:00.000000"}`,
				`{"role":"user","content":"Debug this","timestamp":"2026-04-03T15:00:01.000000"}`,
				`{"role":"assistant","content":"","tool_calls":[` + testCase.toolCall + `],"timestamp":"2026-04-03T15:00:02.000000"}`,
			}, "\n")

			_, msgs := runHermesJSONLTest(t, "", content)
			require.Len(t, msgs, 2)
			require.Len(t, msgs[1].ToolCalls, 1)
			assert.JSONEq(t, `{"name":"debugging"}`, msgs[1].ToolCalls[0].InputJSON)
			assert.Equal(t, "debugging", msgs[1].ToolCalls[0].SkillName)
		})
	}
}

func TestParseHermesSession_JSONL_MultipleToolCalls(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta","timestamp":"2026-04-03T15:00:00.000000"}`,
		`{"role":"user","content":"Check both files","timestamp":"2026-04-03T15:00:01.000000"}`,
		`{"role":"assistant","content":"Reading both.","tool_calls":[{"id":"tc1","function":{"name":"read_file","arguments":"{}"}},{"id":"tc2","function":{"name":"search_files","arguments":"{}"}}],"timestamp":"2026-04-03T15:00:02.000000"}`,
	}, "\n")

	_, msgs := runHermesJSONLTest(t, "", content)
	require.Len(t, msgs[1].ToolCalls, 2)
	assert.Equal(t, "read_file", msgs[1].ToolCalls[0].ToolName)
	assert.Equal(t, "Read", msgs[1].ToolCalls[0].Category)
	assert.Equal(t, "search_files", msgs[1].ToolCalls[1].ToolName)
	assert.Equal(t, "Grep", msgs[1].ToolCalls[1].Category)
}

func TestParseHermesSession_JSONL_NoPlatform(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta","model":"gpt-4"}`,
		`{"role":"user","content":"hello","timestamp":"2026-04-03T15:00:00.000000"}`,
	}, "\n")

	sess, _ := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)
	assert.Equal(t, "hermes", sess.Project)
}

func TestParseHermesSession_JSONL_ExplicitProject(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta","platform":"darwin"}`,
		`{"role":"user","content":"hello","timestamp":"2026-04-03T15:00:00.000000"}`,
	}, "\n")

	path := createTestFile(
		t, "20260403_153620_abc.jsonl", content,
	)
	sess, _, err := parseHermesTestSession(
		t, path, "my-project", "local",
	)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "my-project", sess.Project)
}

func TestParseHermesSession_JSONL_EmptyMessages(t *testing.T) {
	t.Parallel()
	content := `{"role":"session_meta","platform":"linux"}`
	sess, msgs := runHermesJSONLTest(t, "", content)
	assert.Nil(t, sess)
	assert.Nil(t, msgs)
}

func TestParseHermesSession_JSONL_EmptyUserContent(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta"}`,
		`{"role":"user","content":"","timestamp":"2026-04-03T15:00:00.000000"}`,
		`{"role":"user","content":"   ","timestamp":"2026-04-03T15:00:01.000000"}`,
		`{"role":"user","content":"real message","timestamp":"2026-04-03T15:00:02.000000"}`,
	}, "\n")

	sess, msgs := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)
	assertMessageCount(t, sess.MessageCount, 1)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "real message", sess.FirstMessage)
	require.Len(t, msgs, 1)
}

func TestParseHermesSession_JSONL_EmptyAssistant(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta"}`,
		`{"role":"user","content":"hi","timestamp":"2026-04-03T15:00:00.000000"}`,
		`{"role":"assistant","content":"","timestamp":"2026-04-03T15:00:01.000000"}`,
	}, "\n")

	sess, msgs := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)
	// Empty assistant with no tool calls is skipped.
	assertMessageCount(t, sess.MessageCount, 1)
	require.Len(t, msgs, 1)
}

func TestParseHermesSession_JSONL_ToolResultNoID(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta"}`,
		`{"role":"user","content":"hi","timestamp":"2026-04-03T15:00:00.000000"}`,
		`{"role":"tool","content":"result","tool_call_id":"","timestamp":"2026-04-03T15:00:01.000000"}`,
	}, "\n")

	sess, msgs := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)
	// Tool result without ID is skipped.
	assertMessageCount(t, sess.MessageCount, 1)
	require.Len(t, msgs, 1)
}

func TestParseHermesSession_JSONL_InvalidJSON(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta"}`,
		`not valid json`,
		`{"role":"user","content":"hello","timestamp":"2026-04-03T15:00:00.000000"}`,
	}, "\n")

	sess, msgs := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)
	// Invalid line is skipped, valid messages are parsed.
	assertMessageCount(t, sess.MessageCount, 1)
	require.Len(t, msgs, 1)
}

func TestParseHermesSession_JSONL_Timestamps(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta","timestamp":"2026-04-03T10:00:00.000000"}`,
		`{"role":"user","content":"first","timestamp":"2026-04-03T10:00:05.000000"}`,
		`{"role":"assistant","content":"reply","timestamp":"2026-04-03T10:05:00.000000"}`,
	}, "\n")

	sess, _ := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)

	wantStart := time.Date(
		2026, 4, 3, 10, 0, 0, 0, time.Local, //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
	)
	wantEnd := time.Date(
		2026, 4, 3, 10, 5, 0, 0, time.Local, //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
	)
	assertTimestamp(t, sess.StartedAt, wantStart)
	assertTimestamp(t, sess.EndedAt, wantEnd)
}

func TestParseHermesSession_JSONL_FirstMessageTruncation(t *testing.T) {
	t.Parallel()
	longMsg := strings.Repeat("a", 400)
	content := strings.Join([]string{
		`{"role":"session_meta"}`,
		`{"role":"user","content":"` + longMsg + `","timestamp":"2026-04-03T15:00:00.000000"}`,
	}, "\n")

	sess, _ := runHermesJSONLTest(t, "", content)
	require.NotNil(t, sess)
	// truncate clips at 300 + 3 ellipsis = 303.
	assert.Len(t, sess.FirstMessage, 303)
}

func TestParseHermesSession_JSONL_Errors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, _, err := parseHermesTestSession(
			t, "/nonexistent/file.jsonl", "", "local",
		)
		assert.Error(t, err)
	})
}

// --- JSON format tests ---

func TestParseHermesSession_JSON_Basic(t *testing.T) {
	t.Parallel()
	content := `{
		"platform": "darwin",
		"session_start": "2026-04-03T15:00:00.000000",
		"last_updated": "2026-04-03T15:05:00.000000",
		"messages": [
			{"role": "user", "content": "Deploy the app", "timestamp": "2026-04-03T15:00:01.000000"},
			{"role": "assistant", "content": "Deploying now.", "timestamp": "2026-04-03T15:00:05.000000"}
		]
	}`

	sess, msgs := runHermesJSONTest(t, "", content)
	require.NotNil(t, sess)

	assertSessionMeta(t, sess,
		"hermes:20260403_153620_5a3e2ff1",
		"hermes-darwin", AgentHermes,
	)
	assert.Equal(t, "Deploy the app", sess.FirstMessage)
	assertMessageCount(t, sess.MessageCount, 2)
	assert.Equal(t, 1, sess.UserMessageCount)

	require.Len(t, msgs, 2)
	assertMessage(t, msgs[0], RoleUser, "Deploy the app")
	assertMessage(t, msgs[1], RoleAssistant, "Deploying now.")
}

func TestParseHermesSession_JSON_ToolCalls(t *testing.T) {
	t.Parallel()
	content := `{
		"session_start": "2026-04-03T15:00:00.000000",
		"messages": [
			{"role": "user", "content": "Edit the file", "timestamp": "2026-04-03T15:00:01.000000"},
			{
				"role": "assistant",
				"content": "Editing.",
				"reasoning": "I need to patch it.",
				"tool_calls": [
					{"id": "tc1", "function": {"name": "patch", "arguments": "{\"file\":\"main.go\"}"}}
				],
				"timestamp": "2026-04-03T15:00:02.000000"
			},
			{"role": "tool", "content": "patched", "tool_call_id": "tc1", "timestamp": "2026-04-03T15:00:03.000000"}
		]
	}`

	sess, msgs := runHermesJSONTest(t, "", content)
	require.NotNil(t, sess)
	assertMessageCount(t, sess.MessageCount, 3)

	assert.True(t, msgs[1].HasThinking)
	assert.True(t, msgs[1].HasToolUse)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "patch", msgs[1].ToolCalls[0].ToolName)
	assert.Equal(t, "Edit", msgs[1].ToolCalls[0].Category)

	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "tc1", msgs[2].ToolResults[0].ToolUseID)
}

func TestParseHermesSession_JSON_ReasoningDetails(t *testing.T) {
	t.Parallel()
	content := `{
		"messages": [
			{"role": "user", "content": "think hard", "timestamp": "2026-04-03T15:00:00.000000"},
			{"role": "assistant", "content": "done", "reasoning_details": "deep thought", "timestamp": "2026-04-03T15:00:01.000000"}
		]
	}`

	_, msgs := runHermesJSONTest(t, "", content)
	// reasoning_details is a fallback for reasoning.
	assert.True(t, msgs[1].HasThinking)
	assert.Contains(t, msgs[1].Content, "deep thought")
}

func TestParseHermesSession_JSON_EmptyMessages(t *testing.T) {
	t.Parallel()
	content := `{"platform":"linux","messages":[]}`
	sess, msgs := runHermesJSONTest(t, "", content)
	assert.Nil(t, sess)
	assert.Nil(t, msgs)
}

func TestParseHermesSession_JSON_NoPlatform(t *testing.T) {
	t.Parallel()
	content := `{
		"messages": [
			{"role": "user", "content": "hi", "timestamp": "2026-04-03T15:00:00.000000"}
		]
	}`
	sess, _ := runHermesJSONTest(t, "", content)
	require.NotNil(t, sess)
	assert.Equal(t, "hermes", sess.Project)
}

func TestParseHermesSession_JSON_MessageTimestampsExtendBounds(
	t *testing.T,
) {
	// Per-message timestamps can extend session bounds beyond
	// the envelope session_start/last_updated.
	content := `{
		"session_start": "2026-04-03T15:00:00.000000",
		"last_updated": "2026-04-03T15:05:00.000000",
		"messages": [
			{"role": "user", "content": "early", "timestamp": "2026-04-03T14:50:00.000000"},
			{"role": "assistant", "content": "late", "timestamp": "2026-04-03T15:10:00.000000"}
		]
	}`

	sess, _ := runHermesJSONTest(t, "", content)
	require.NotNil(t, sess)

	wantStart := time.Date(
		2026, 4, 3, 14, 50, 0, 0, time.Local, //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
	)
	wantEnd := time.Date(
		2026, 4, 3, 15, 10, 0, 0, time.Local, //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
	)
	assertTimestamp(t, sess.StartedAt, wantStart)
	assertTimestamp(t, sess.EndedAt, wantEnd)
}

func TestParseHermesSession_JSON_Errors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, _, err := parseHermesTestSession(
			t, "/nonexistent/file.json", "", "local",
		)
		assert.Error(t, err)
	})

	t.Run("not an object", func(t *testing.T) {
		path := createTestFile(
			t, "session_bad.json", `"just a string"`,
		)
		_, _, err := parseHermesTestSession(t, path, "", "local")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid JSON")
	})
}

// --- Routing test ---

func TestParseHermesSession_RoutesOnExtension(t *testing.T) {
	jsonlContent := strings.Join([]string{
		`{"role":"session_meta","platform":"linux"}`,
		`{"role":"user","content":"jsonl path","timestamp":"2026-04-03T15:00:00.000000"}`,
	}, "\n")
	jsonContent := `{
		"platform": "darwin",
		"messages": [
			{"role":"user","content":"json path","timestamp":"2026-04-03T15:00:00.000000"}
		]
	}`

	t.Run("jsonl", func(t *testing.T) {
		sess, _ := runHermesJSONLTest(
			t, "20260403_test.jsonl", jsonlContent,
		)
		require.NotNil(t, sess)
		assert.Equal(t, "hermes-linux", sess.Project)
	})

	t.Run("json", func(t *testing.T) {
		sess, _ := runHermesJSONTest(
			t, "session_test.json", jsonContent,
		)
		require.NotNil(t, sess)
		assert.Equal(t, "hermes-darwin", sess.Project)
	})
}

// --- HermesSessionID ---

func TestHermesSessionID(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"20260403_153620_5a3e2ff1.jsonl", "20260403_153620_5a3e2ff1"},
		{"20260403_153620_5a3e2ff1.json", "20260403_153620_5a3e2ff1"},
		{"session_20260403_abc.json", "20260403_abc"},
		{"session_20260403_abc.jsonl", "20260403_abc"},
		{"plain_name.jsonl", "plain_name"},
		{"no_ext", "no_ext"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HermesSessionID(tt.name)
			if got != tt.want {
				assert.Failf(t, "test failed",
					"HermesSessionID(%q) = %q, want %q",
					tt.name, got, tt.want,
				)
			}
		})
	}
}

// --- parseHermesTimestamp ---

func TestParseHermesTimestamp(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{
			"microseconds",
			"2026-04-03T15:27:21.014566",
			time.Date(
				2026, 4, 3, 15, 27, 21, 14566000,
				time.Local, //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
			),
		},
		{
			"no fractional seconds",
			"2026-04-03T15:27:21",
			time.Date(
				2026, 4, 3, 15, 27, 21, 0,
				time.Local, //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
			),
		},
		{
			"RFC3339 with timezone",
			"2026-04-03T15:27:21Z",
			time.Date(
				2026, 4, 3, 15, 27, 21, 0, time.UTC,
			),
		},
		{
			"RFC3339 with offset",
			"2026-04-03T15:27:21+05:30",
			time.Date(
				2026, 4, 3, 15, 27, 21, 0,
				time.FixedZone("", 5*3600+30*60),
			),
		},
		{
			"empty string",
			"",
			time.Time{},
		},
		{
			"garbage",
			"not-a-timestamp",
			time.Time{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseHermesTimestamp(tt.input)
			if tt.want.IsZero() {
				assertZeroTimestamp(t, got, "timestamp")
			} else {
				assertTimestamp(t, got, tt.want)
			}
		})
	}
}

// --- parseHermesSkillPrefix ---

func TestStripHermesSkillPrefix(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			"no prefix",
			"Fix the bug in main.go",
			"Fix the bug in main.go",
		},
		{
			"skill with user instruction",
			`[SYSTEM: The user has invoked the "commit" skill. Please follow the instructions below.]` +
				"\n\n---\nname: commit\n---\ncommit stuff\n\n" +
				"The user has provided the following instruction alongside the skill invocation: Please commit my changes",
			"Please commit my changes",
		},
		{
			"skill without user instruction",
			`[SYSTEM: The user has invoked the "review" skill. Please follow the instructions.]` +
				"\n\n---\nname: review\n---\nreview stuff\n\n",
			"[Skill: review]",
		},
		{
			"skill with runtime note stripped",
			`[SYSTEM: The user has invoked the "debug" skill. Follow instructions.]` +
				"\n\nThe user has provided the following instruction alongside the skill invocation: Fix it" +
				"\n\n[Runtime note: some internal detail]",
			"Fix it",
		},
		{
			"empty user instruction falls back to skill name",
			`[SYSTEM: The user has invoked the "test" skill. Follow instructions.]` +
				"\n\nThe user has provided the following instruction alongside the skill invocation:   ",
			"[Skill: test]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := parseHermesSkillPrefix(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

// --- DiscoverHermesSessions ---

func TestDiscoverHermesSessions(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		wantFiles []string
	}{
		{
			name: "JSONL only",
			files: map[string]string{
				"20260403_153620_aaa.jsonl": "{}",
				"20260404_100000_bbb.jsonl": "{}",
			},
			wantFiles: []string{
				"20260403_153620_aaa.jsonl",
				"20260404_100000_bbb.jsonl",
			},
		},
		{
			name: "JSON only",
			files: map[string]string{
				"session_20260403_aaa.json": "{}",
			},
			wantFiles: []string{
				"session_20260403_aaa.json",
			},
		},
		{
			name: "JSONL takes priority over JSON",
			files: map[string]string{
				"20260403_153620_aaa.jsonl":        "{}",
				"session_20260403_153620_aaa.json": "{}",
			},
			wantFiles: []string{
				"20260403_153620_aaa.jsonl",
			},
		},
		{
			name: "non-session JSON ignored",
			files: map[string]string{
				"config.json":    "{}",
				"random.json":    "{}",
				"notes.txt":      "hi",
				"session_a.json": "{}",
			},
			wantFiles: []string{
				"session_a.json",
			},
		},
		{
			name: "directories ignored",
			files: map[string]string{
				"20260403_aaa.jsonl":  "{}",
				"subdir/nested.jsonl": "{}",
			},
			wantFiles: []string{
				"20260403_aaa.jsonl",
			},
		},
		{
			name:      "empty dir",
			files:     map[string]string{},
			wantFiles: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			setupFileSystem(t, dir, tt.files)
			files := discoverHermesTestSessions(t, dir)
			assertDiscoveredFiles(
				t, files, tt.wantFiles, AgentHermes,
			)
		})
	}

	t.Run("empty string dir", func(t *testing.T) {
		files := discoverHermesTestSessions(t, "")
		assert.Nil(t, files)
	})

	t.Run("nonexistent dir", func(t *testing.T) {
		files := discoverHermesTestSessions(
			t, filepath.Join(t.TempDir(), "nope"),
		)
		assert.Nil(t, files)
	})
}

// --- FindHermesSourceFile ---

func TestFindHermesSourceFile(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		sessionID string
		wantFile  string
	}{
		{
			name:      "finds JSONL",
			files:     map[string]string{"20260403_aaa.jsonl": "{}"},
			sessionID: "20260403_aaa",
			wantFile:  "20260403_aaa.jsonl",
		},
		{
			name:      "finds JSON",
			files:     map[string]string{"session_20260403_aaa.json": "{}"},
			sessionID: "20260403_aaa",
			wantFile:  "session_20260403_aaa.json",
		},
		{
			name: "prefers JSONL over JSON",
			files: map[string]string{
				"20260403_aaa.jsonl":        "{}",
				"session_20260403_aaa.json": "{}",
			},
			sessionID: "20260403_aaa",
			wantFile:  "20260403_aaa.jsonl",
		},
		{
			name:      "not found",
			files:     map[string]string{"20260403_aaa.jsonl": "{}"},
			sessionID: "nonexistent",
			wantFile:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			setupFileSystem(t, dir, tt.files)

			got := findHermesTestSourceFile(t, dir, tt.sessionID)
			want := ""
			if tt.wantFile != "" {
				want = filepath.Join(dir, tt.wantFile)
			}
			if got != want {
				assert.Failf(t, "test failed", "got %q, want %q", got, want)
			}
		})
	}

	t.Run("invalid session IDs", func(t *testing.T) {
		dir := t.TempDir()
		setupFileSystem(t, dir, map[string]string{
			"20260403_aaa.jsonl": "{}",
		})
		for _, id := range []string{"", "../etc/passwd", "a/b", "a b"} {
			got := findHermesTestSourceFile(t, dir, id)
			if got != "" {
				assert.Failf(t, "test failed",
					"FindHermesSourceFile(%q) = %q, want empty",
					id, got,
				)
			}
		}
	})
}

// --- Taxonomy ---

func TestHermesToolTaxonomy(t *testing.T) {
	tests := []struct {
		tool     string
		category string
	}{
		{"read_file", "Read"},
		{"write_file", "Write"},
		{"edit_file", "Edit"},
		{"search_files", "Grep"},
		{"run_command", "Bash"},
		{"execute_command", "Bash"},
		{"patch", "Edit"},
		{"terminal", "Bash"},
		{"execute_code", "Bash"},
		{"vision_analyze", "Read"},
		{"delegate_task", "Task"},
		{"browser_navigate", "Tool"},
		{"browser_click", "Tool"},
		// Augure Desktop v3's browser automation tool shares the Hermes
		// provider's taxonomy; it must bucket as a tool, not a shell.
		{"browser_exec", "Tool"},
		{"todo", "Tool"},
		{"memory", "Tool"},
		{"skill_view", "Tool"},
	}

	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			got := NormalizeToolCategory(tt.tool)
			if got != tt.category {
				assert.Failf(t, "test failed",
					"NormalizeToolCategory(%q) = %q, want %q",
					tt.tool, got, tt.category,
				)
			}
		})
	}
}

// --- Registry ---

// --- File info ---

func TestParseHermesSession_FileInfo(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"role":"session_meta"}`,
		`{"role":"user","content":"hi","timestamp":"2026-04-03T15:00:00.000000"}`,
	}, "\n")

	path := createTestFile(
		t, "20260403_test.jsonl", content,
	)
	info, err := os.Stat(path)
	require.NoError(t, err)

	sess, _, err := parseHermesTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)

	assert.Equal(t, path, sess.File.Path)
	assert.Equal(t, info.Size(), sess.File.Size)
	assert.Equal(t, info.ModTime().UnixNano(), sess.File.Mtime)
}

func TestHermesCronRecordedNames(t *testing.T) {
	for _, tc := range []struct{ title, want string }{
		{"Daily digest · Oct 07 12:00", "Daily digest"},
		{"Research · daily · Oct 08 12:00", "Research · daily"},
		{"Missing separator", ""},
		{" · Oct 08", ""},
		{"Daily digest · ", ""},
		{"job-a · Oct 08", ""},
		{"cron job-a · Oct 08", ""},
	} {
		t.Run(tc.title, func(t *testing.T) { assert.Equal(t, tc.want, HermesCronJobName("job-a", tc.title)) })
	}
}

// TestHermesStoredPathIsAggregateArchive pins the distinction between a
// bare state.db archive path and a "state.db#<id>" virtual member, even
// when a literal "#" appears elsewhere in the path (e.g. inside a profile
// directory's name) rather than as the virtual-path separator. A bare
// ParseVirtualSourcePath split only checks that something exists on both
// sides of the last "#" in the whole path, so a container like
// "/archive/profile#one/state.db" -- a real bare archive path that just
// happens to have "#one" in an ancestor directory's name -- misread as a
// virtual member and skipped the legacy-aggregate-path protection
// HermesStoredPathIsAggregateArchive exists to provide.
func TestHermesStoredPathIsAggregateArchive(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{
			name: "bare archive path",
			path: "/archive/state.db",
			want: true,
		},
		{
			name: "real virtual member path",
			path: "/archive/state.db#child",
			want: false,
		},
		{
			name: "bare archive path with an incidental # in an ancestor directory",
			path: "/archive/profile#one/state.db",
			want: true,
		},
		{
			name: "real virtual member path under a directory with an incidental #",
			path: "/archive/profile#one/state.db#child",
			want: false,
		},
		{
			name: "non-state.db path",
			path: "/archive/sessions/child.jsonl",
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, HermesStoredPathIsAggregateArchive(tc.path))
		})
	}
}

func TestHermesLedgerSummaryRemainder(t *testing.T) {
	for _, tc := range []struct {
		name, summary, rows string
		want                map[string][5]int
		costs               map[string]int64
	}{
		{
			"reported auxiliary gap", "input_tokens = 100, output_tokens = 30, cache_read_tokens = 10, cache_write_tokens = 2, reasoning_tokens = 2, estimated_cost_usd = 0.123",
			"('child', 'main', '', 100, 30, 10, 2, 2, 0.04, 0), ('child', 'review', 'background_review', 20, 10, 5, 3, 1, 0.02, 0)",
			map[string][5]int{"main": {100, 30, 10, 2, 2}, "review": {20, 10, 5, 3, 1}, "gpt-5.4": {}},
			map[string]int64{"main": 40000, "review": 20000, "gpt-5.4": 83000},
		},
		{
			"gateway summary and auxiliary", "input_tokens = 300, output_tokens = 70, cache_read_tokens = 20, cache_write_tokens = 5, reasoning_tokens = 9, estimated_cost_usd = 0.123",
			"('child', 'review', 'title_generation', 20, 5, 2, 1, 1, 0.02, 0)",
			map[string][5]int{"review": {20, 5, 2, 1, 1}, "gpt-5.4": {300, 70, 20, 5, 9}},
			map[string]int64{"review": 20000, "gpt-5.4": 123000},
		},
		// The ledger retains known charges when a gateway overwrites the summary with lower totals.
		{
			"clamp covered buckets", "input_tokens = 300, output_tokens = 70, cache_read_tokens = 20, cache_write_tokens = 5, reasoning_tokens = 9, estimated_cost_usd = 0.123",
			"('child', 'main', '', 400, 80, 30, 6, 10, 0.2, 0)",
			map[string][5]int{"main": {400, 80, 30, 6, 10}},
			map[string]int64{"main": 200000},
		},
		{
			"estimates and voice overlap", "input_tokens = 100, estimated_cost_usd = 3",
			"('child', 'a', '', 60, 0, 0, 0, 0, 1, 9), ('child', 'b', 'voice_chat', 40, 0, 0, 0, 0, 2, 8)",
			map[string][5]int{"a": {60}, "b": {40}},
			map[string]int64{"a": 1000000, "b": 2000000},
		},
		{
			"actuals", "input_tokens = 100, actual_cost_usd = 3",
			"('child', 'a', '', 60, 0, 0, 0, 0, 9, 1), ('child', 'b', '', 40, 0, 0, 0, 0, 8, 2)",
			map[string][5]int{"a": {60}, "b": {40}},
			map[string]int64{"a": 1000000, "b": 2000000},
		},
		{
			"gateway remainder", "input_tokens = 100, estimated_cost_usd = 3.5",
			"('child', 'a', '', 60, 0, 0, 0, 0, 1, 0), ('child', 'b', '', 40, 0, 0, 0, 0, 2, 0)",
			map[string][5]int{"a": {60}, "b": {40}, "gpt-5.4": {}},
			map[string]int64{"a": 1000000, "b": 2000000, "gpt-5.4": 500000},
		},
		{
			"gateway estimate cleared", "input_tokens = 100, estimated_cost_usd = 0",
			"('child', 'a', '', 60, 0, 0, 0, 0, 1, 0), ('child', 'b', '', 40, 0, 0, 0, 0, 2, 0)",
			map[string][5]int{"a": {60}, "b": {40}},
			map[string]int64{"a": 1000000, "b": 2000000},
		},
		{
			"unknown row with known summary", "input_tokens = 100, estimated_cost_usd = 3",
			"('child', 'a', '', 60, 0, 0, 0, 0, 0, 0), ('child', 'b', '', 40, 0, 0, 0, 0, 1, 0)",
			map[string][5]int{"a": {60}, "b": {40}, "gpt-5.4": {}},
			map[string]int64{"a": 0, "b": 1000000, "gpt-5.4": 2000000},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			createHermesStateDB(t, root)
			conn, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
			require.NoError(t, err)
			defer conn.Close()
			hermesfixture.CreateLedger(t, conn)
			_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET input_tokens = 0, output_tokens = 0, cache_read_tokens = 0, cache_write_tokens = 0, reasoning_tokens = 0, estimated_cost_usd = NULL, actual_cost_usd = NULL;
				UPDATE sessions SET `+tc.summary+`;
				INSERT INTO session_model_usage (session_id, model, task, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, estimated_cost_usd, actual_cost_usd) VALUES `+tc.rows+`;
				UPDATE session_model_usage SET billing_provider = 'openrouter', cost_status = 'estimated', cost_source = 'catalog'`)
			require.NoError(t, err)
			results, err := parseHermesTestArchive(t, root, "", "test")
			require.NoError(t, err)
			require.Len(t, results, 1)
			got := map[string][5]int{}
			costs := map[string]int64{}
			for _, event := range results[0].UsageEvents {
				got[event.Model] = [5]int{event.InputTokens, event.OutputTokens, event.CacheReadInputTokens, event.CacheCreationInputTokens, event.ReasoningTokens}
				require.NotNil(t, event.Cost)
				costs[event.Model] = event.Cost.Microdollars
				if event.Model != "gpt-5.4" {
					assert.Equal(t, "openrouter", event.ProviderID)
				}
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.costs, costs)
		})
	}
}

func TestHermesLedgerMalformedNumberFallsBackPerSession(t *testing.T) {
	for _, tc := range []struct {
		name, task, update string
		readable           bool
	}{
		{"main tokens", "", "input_tokens = 'invalid'", false},
		{"voice cost", "voice_chat", "estimated_cost_usd = 'invalid'", false},
		{"auxiliary tokens", "background_review", "input_tokens = 'invalid'", false},
		{"nullable counters", "", "input_tokens = NULL, output_tokens = NULL, cache_read_tokens = NULL, cache_write_tokens = NULL, reasoning_tokens = NULL", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			createHermesStateDB(t, root)
			conn, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
			require.NoError(t, err)
			defer conn.Close()
			hermesfixture.CreateLedger(t, conn)
			_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions (id, source, model, started_at, input_tokens) VALUES ('sibling', 'cli', 'main', 1778767200, 10);
				INSERT INTO session_model_usage (session_id, model, task, input_tokens) VALUES
				('child', 'a-main', '', 60), ('child', 'z-valid', 'approval', 2), ('child', 'broken', ?, 3), ('sibling', 'review', 'background_review', 7)`, tc.task)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), "UPDATE session_model_usage SET "+tc.update+" WHERE model = 'broken'")
			require.NoError(t, err)
			results, err := parseHermesTestArchive(t, root, "", "test")
			require.NoError(t, err)
			require.Len(t, results, 2)
			for _, result := range results {
				got := map[string]int{}
				for _, event := range result.UsageEvents {
					got[event.Model] = event.InputTokens
				}
				if result.Session.ID == "hermes:child" {
					want := map[string]int{"a-main": 60, "z-valid": 2, "gpt-5.4": 240}
					if tc.readable {
						want["broken"] = 0
					}
					assert.Equal(t, want, got)
					require.NotEmpty(t, result.Messages)
				} else {
					assert.Equal(t, map[string]int{"review": 7, "main": 10}, got)
				}
			}
		})
	}
}

func TestHermesLedgerZeroCostSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createHermesStateDB(t, root)
	conn, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
	require.NoError(t, err)
	defer conn.Close()
	hermesfixture.CreateLedger(t, conn)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET estimated_cost_usd = NULL, actual_cost_usd = NULL;
		INSERT INTO session_model_usage (session_id, model, task, input_tokens, actual_cost_usd, cost_status, cost_source) VALUES
		('child', 'default-zero', 'approval', 1, 0, 'unknown', 'none'),
		('child', 'estimate-zero', 'approval', 1, 0, 'estimated', 'catalog'),
		('child', 'positive-actual', '', 60, 0.5, 'actual', 'provider')`)
	require.NoError(t, err)
	results, err := parseHermesTestArchive(t, root, "", "test")
	require.NoError(t, err)
	require.Len(t, results, 1)
	costs := map[string]*money.Money{}
	for _, event := range results[0].UsageEvents {
		costs[event.Model] = event.Cost
	}
	assert.Equal(t, map[string]*money.Money{"default-zero": nil, "estimate-zero": nil, "positive-actual": {Microdollars: 500000}, "gpt-5.4": nil}, costs)
}

func TestIsHermesCompactBoundary(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "ascii hyphen",
			text: "[CONTEXT COMPACTION - REFERENCE ONLY]\nsummary",
			want: true,
		},
		{
			name: "en dash",
			text: "[CONTEXT COMPACTION \u2013 REFERENCE ONLY]\nsummary",
			want: true,
		},
		{
			name: "em dash",
			text: "  [CONTEXT COMPACTION \u2014 REFERENCE ONLY]\nsummary",
			want: true,
		},
		{
			name: "regular user prompt",
			text: "please fix the compaction bug",
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isHermesCompactBoundary(tc.text))
		})
	}
}

func TestHermesCompactedStateDBExcludesArchivedOrdersByDisplayOrderAndFiltersRestatement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))

	db, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			user_id TEXT,
			model TEXT,
			model_config TEXT,
			system_prompt TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			end_reason TEXT,
			message_count INTEGER DEFAULT 0,
			tool_call_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			billing_provider TEXT,
			billing_base_url TEXT,
			billing_mode TEXT,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			pricing_version TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			tool_name TEXT,
			timestamp REAL NOT NULL,
			token_count INTEGER,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT,
			active INTEGER DEFAULT 1,
			display_order INTEGER,
			display_metadata TEXT
		);
		INSERT INTO sessions (id, source, model, started_at, ended_at)
		VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, NULL);

		INSERT INTO messages (session_id, role, content, timestamp, active, display_order, display_metadata) VALUES
			('compacted', 'user', 'archived pre-compaction prompt', 1778767201.0, 0, 1, NULL),
			('compacted', 'assistant', 'archived pre-compaction reply', 1778767202.0, 0, 2, NULL),
			('compacted', 'user', '[CONTEXT COMPACTION — REFERENCE ONLY] Summary of prior turns', 1778767205.0, 1, 3, NULL),
			('compacted', 'user', '[STILL IN PROGRESS — resuming task]', 1778767206.0, 1, 4, '{"compaction_inflight_task_restatement":true}'),
			('compacted', 'user', '[STILL IN PROGRESS — kind variant]', 1778767207.0, 1, 5, '{"display_kind":"compaction_inflight_task_restatement"}'),
			('compacted', 'assistant', 'final assistant reply', 1778767210.003, 1, 7, NULL),
			('compacted', 'user', 'user steer message', 1778767210.005, 1, 6, NULL);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	verifyResult := func(t *testing.T, sess ParsedSession, msgs []ParsedMessage) {
		t.Helper()
		require.Len(t, msgs, 3)

		assert.True(t, msgs[0].IsCompactBoundary)
		assert.True(t, msgs[0].IsSystem)
		assert.Equal(t, "compact_boundary", msgs[0].SourceSubtype)

		assert.Equal(t, RoleUser, msgs[1].Role)
		assert.Equal(t, "user steer message", msgs[1].Content)

		assert.Equal(t, RoleAssistant, msgs[2].Role)
		assert.Equal(t, "final assistant reply", msgs[2].Content)

		assert.Equal(t, 1, sess.UserMessageCount)
		assert.Equal(t, "user steer message", sess.FirstMessage)
		assert.Equal(t, hermesUnixTime(1778767210.003), sess.EndedAt)
	}

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	verifyResult(t, results[0].Session, results[0].Messages)

	provider := newHermesTestProvider(t, root)
	stateDB := filepath.Join(root, "state.db")
	outcome, err := provider.parseStateMember(
		t.Context(),
		hermesSource{
			Root:      root,
			StateDB:   stateDB,
			SessionID: "compacted",
			Path:      VirtualSourcePath(stateDB, "compacted"),
		},
		"",
		"local",
		SourceFingerprint{},
	)
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	verifyResult(t, outcome.Results[0].Result.Session, outcome.Results[0].Result.Messages)
}

func TestHermesCompactedStateDBBeatsUnfilteredCompanionTranscript(t *testing.T) {
	cases := []struct {
		name           string
		insertMsgsSQL  string
		wantResultCnt  int
		wantMessageCnt int
		wantContents   []string
	}{
		{
			name: "archived active=0 rows excluded despite fuller jsonl companion",
			insertMsgsSQL: `
				('compacted', 'user', 'archived turn', 1778767201.000, 0, NULL, NULL),
				('compacted', 'assistant', 'archived reply', 1778767202.000, 0, NULL, NULL),
				('compacted', 'user', 'visible prompt', 1778767203.000, 1, 1, NULL)
			`,
			wantResultCnt:  1,
			wantMessageCnt: 1,
			wantContents:   []string{"visible prompt"},
		},
		{
			name: "all rows archived does not fall back to companion jsonl",
			insertMsgsSQL: `
				('compacted', 'user', 'archived turn', 1778767201.000, 0, NULL, NULL),
				('compacted', 'assistant', 'archived reply', 1778767202.000, 0, NULL, NULL)
			`,
			wantResultCnt:  1,
			wantMessageCnt: 0,
		},
		{
			name: "hidden restatement excludes state row despite companion json",
			insertMsgsSQL: `
				('compacted', 'user', 'visible prompt', 1778767201.000, 1, NULL, NULL),
				('compacted', 'user', 'hidden restatement', 1778767202.000, 1, NULL, '{"compaction_inflight_task_restatement":true}')
			`,
			wantResultCnt:  1,
			wantMessageCnt: 1,
			wantContents:   []string{"visible prompt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

			// Write unfiltered companion files that have higher raw message count
			// (including extra tool calls) than the compacted active set in state.db.
			companionJSON := `{"messages":[` +
				`{"role":"user","content":"archived turn","timestamp":"2026-05-14T10:00:01Z"},` +
				`{"role":"assistant","content":"archived reply","tool_calls":[{"id":"t1","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}],"timestamp":"2026-05-14T10:00:02Z"},` +
				`{"role":"user","content":"hidden restatement","timestamp":"2026-05-14T10:00:03Z"},` +
				`{"role":"assistant","content":"stale reply","timestamp":"2026-05-14T10:00:04Z"}` +
				`]}`
			require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, "session_compacted.json"), []byte(companionJSON), 0o644))
			companionJSONL := strings.Join([]string{
				`{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00Z"}`,
				`{"role":"user","content":"archived turn","timestamp":"2026-05-14T10:00:01Z"}`,
				`{"role":"assistant","content":"archived reply","timestamp":"2026-05-14T10:00:02Z"}`,
				`{"role":"user","content":"hidden restatement","timestamp":"2026-05-14T10:00:03Z"}`,
			}, "\n")
			require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, "compacted.jsonl"), []byte(companionJSONL), 0o644))

			stateDB := filepath.Join(root, "state.db")
			conn, err := sql.Open("sqlite3", stateDB)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE sessions (
					id TEXT PRIMARY KEY,
					source TEXT NOT NULL,
					model TEXT,
					parent_session_id TEXT,
					started_at REAL NOT NULL,
					ended_at REAL,
					message_count INTEGER DEFAULT 0,
					input_tokens INTEGER DEFAULT 0,
					output_tokens INTEGER DEFAULT 0,
					cache_read_tokens INTEGER DEFAULT 0,
					cache_write_tokens INTEGER DEFAULT 0,
					reasoning_tokens INTEGER DEFAULT 0,
					estimated_cost_usd REAL,
					actual_cost_usd REAL,
					cost_status TEXT,
					cost_source TEXT,
					title TEXT,
					api_call_count INTEGER DEFAULT 0
				);
				CREATE TABLE messages (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					session_id TEXT NOT NULL,
					role TEXT NOT NULL,
					content TEXT,
					tool_call_id TEXT,
					tool_calls TEXT,
					timestamp REAL NOT NULL,
					finish_reason TEXT,
					reasoning TEXT,
					reasoning_content TEXT,
					reasoning_details TEXT,
					codex_reasoning_items TEXT,
					codex_message_items TEXT,
					active INTEGER DEFAULT 1,
					display_order INTEGER,
					display_metadata TEXT
				);
				INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
				VALUES ('compacted', 'cli', 'gpt-4', 1778767200.0, 1778767205.0, 2);
				INSERT INTO messages (session_id, role, content, timestamp, active, display_order, display_metadata) VALUES `+tc.insertMsgsSQL)
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			results, err := parseHermesTestArchive(t, root, "", "local")
			require.NoError(t, err)
			require.Len(t, results, tc.wantResultCnt)
			if tc.wantResultCnt > 0 {
				require.Len(t, results[0].Messages, tc.wantMessageCnt)
				for i, want := range tc.wantContents {
					assert.Equal(t, want, results[0].Messages[i].Content)
				}
			}

			provider := newHermesTestProvider(t, root)
			outcome, err := provider.parseStateMember(
				t.Context(),
				hermesSource{
					Root:      root,
					StateDB:   stateDB,
					SessionID: "compacted",
					Path:      VirtualSourcePath(stateDB, "compacted"),
				},
				"",
				"local",
				SourceFingerprint{},
			)
			require.NoError(t, err)
			require.Len(t, outcome.Results, tc.wantResultCnt)
			if tc.wantResultCnt > 0 {
				require.Len(t, outcome.Results[0].Result.Messages, tc.wantMessageCnt)
				for i, want := range tc.wantContents {
					assert.Equal(t, want, outcome.Results[0].Result.Messages[i].Content)
				}
			}
		})
	}
}

func TestHermesDisplayMetadataChangeUpdatesFingerprintAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
	createHermesStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")

	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `
		ALTER TABLE messages ADD COLUMN active INTEGER DEFAULT 1;
		ALTER TABLE messages ADD COLUMN display_order INTEGER;
		ALTER TABLE messages ADD COLUMN display_metadata TEXT;
		INSERT INTO messages (session_id, role, content, timestamp, active, display_order, display_metadata)
		VALUES ('child', 'user', 'inflight restatement', 1778767220.0, 1, 2, NULL);
	`)
	require.NoError(t, err)

	set := newHermesSourceSet(AgentHermes, []string{root})
	member := set.stateMemberSourceRef(root, stateDB, "child")
	src := member.Opaque.(hermesSource)
	src.FingerprintSingleMember = true

	fpBefore, err := hermesStateMemberFingerprint(t.Context(), member, src)
	require.NoError(t, err)

	provider := newHermesTestProvider(t, root)
	beforeOut, err := provider.parseStateMember(t.Context(), src, "", "local", fpBefore)
	require.NoError(t, err)
	require.Len(t, beforeOut.Results, 1)
	beforeCount := len(beforeOut.Results[0].Result.Messages)

	_, err = conn.ExecContext(t.Context(), `
		UPDATE messages
		SET display_metadata = '{"compaction_inflight_task_restatement":true}'
		WHERE session_id = 'child' AND timestamp = 1778767220.0
	`)
	require.NoError(t, err)

	fpAfter, err := hermesStateMemberFingerprint(t.Context(), member, src)
	require.NoError(t, err)
	assert.NotEqual(t, fpBefore.Hash, fpAfter.Hash)

	afterOut, err := provider.parseStateMember(t.Context(), src, "", "local", fpAfter)
	require.NoError(t, err)
	require.Len(t, afterOut.Results, 1)
	assert.Len(t, afterOut.Results[0].Result.Messages, beforeCount-1)
}

func TestHermesCompactedStateDBKeepsCompactedHidesRolledBackAndFiltersRestatement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

	stateDB := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			model TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			message_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			tool_name TEXT,
			timestamp REAL NOT NULL,
			token_count INTEGER,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT,
			active INTEGER NOT NULL DEFAULT 1,
			compacted INTEGER NOT NULL DEFAULT 0,
			display_order INTEGER,
			display_metadata TEXT
		);
		INSERT INTO sessions (
			id, source, model, started_at, ended_at, message_count,
			input_tokens, output_tokens, cache_read_tokens,
			cache_write_tokens, reasoning_tokens, estimated_cost_usd,
			cost_status, cost_source, title, api_call_count
		) VALUES (
			'compacted', 'cli', 'gpt-5.4', 1778767200.0, NULL, 3,
			500, 120, 40, 10, 5, 0.25, 'estimated', 'catalog', 'Compacted Session', 6
		);

		INSERT INTO messages (session_id, role, content, tool_call_id, tool_calls, timestamp, active, compacted, display_order, display_metadata) VALUES
			('compacted', 'user', 'initial pre-compaction prompt', NULL, NULL, 1778767201.0, 0, 1, 1, NULL),
			('compacted', 'assistant', 'pre-compaction reply', NULL, '[{"id":"tc1","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]', 1778767202.0, 0, 1, 2, NULL),
			('compacted', 'tool', 'package a', 'tc1', NULL, 1778767202.5, 0, 1, 3, NULL),
			('compacted', 'user', 'rolled back prompt', NULL, NULL, 1778767203.0, 0, 0, 4, NULL),
			('compacted', 'assistant', 'superseded duplicate copy', NULL, NULL, 1778767203.5, 0, 0, 5, NULL),
			('compacted', 'user', '[STILL IN PROGRESS — compacted scaffold]', NULL, NULL, 1778767204.0, 0, 1, 6, '{"display_kind":"compaction_inflight_task_restatement"}'),
			('compacted', 'user', '[CONTEXT COMPACTION — REFERENCE ONLY] Summary of prior turns', NULL, NULL, 1778767205.0, 1, 0, 7, NULL),
			('compacted', 'user', '[STILL IN PROGRESS — active scaffold]', NULL, NULL, 1778767206.0, 1, 0, 8, '{"compaction_inflight_task_restatement":true}'),
			('compacted', 'assistant', 'final assistant reply', NULL, NULL, 1778767210.003, 1, 0, 10, NULL),
			('compacted', 'user', 'post-compaction steer', NULL, NULL, 1778767210.005, 1, 0, 9, NULL);
	`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	verifyResult := func(t *testing.T, res ParseResult) {
		t.Helper()
		sess := res.Session
		msgs := res.Messages
		require.Len(t, msgs, 6)

		assert.Equal(t, RoleUser, msgs[0].Role)
		assert.Equal(t, "initial pre-compaction prompt", msgs[0].Content)

		assert.Equal(t, RoleAssistant, msgs[1].Role)
		assert.Equal(t, "pre-compaction reply", msgs[1].Content)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "read_file", msgs[1].ToolCalls[0].ToolName)

		assert.Equal(t, RoleUser, msgs[2].Role)
		require.Len(t, msgs[2].ToolResults, 1)
		assert.Equal(t, "tc1", msgs[2].ToolResults[0].ToolUseID)

		assert.True(t, msgs[3].IsCompactBoundary)
		assert.True(t, msgs[3].IsSystem)
		assert.Equal(t, "compact_boundary", msgs[3].SourceSubtype)

		assert.Equal(t, RoleUser, msgs[4].Role)
		assert.Equal(t, "post-compaction steer", msgs[4].Content)

		assert.Equal(t, RoleAssistant, msgs[5].Role)
		assert.Equal(t, "final assistant reply", msgs[5].Content)

		assert.Equal(t, 2, sess.UserMessageCount)
		assert.Equal(t, "initial pre-compaction prompt", sess.FirstMessage)
		assert.Equal(t, hermesUnixTime(1778767210.003), sess.EndedAt)
		assert.Equal(t, 120, sess.TotalOutputTokens)
		assert.Equal(t, 540, sess.PeakContextTokens)

		require.Len(t, res.UsageEvents, 1)
		assert.Equal(t, 500, res.UsageEvents[0].InputTokens)
		assert.Equal(t, 120, res.UsageEvents[0].OutputTokens)
		assert.Equal(t, 40, res.UsageEvents[0].CacheReadInputTokens)
		assert.Equal(t, 10, res.UsageEvents[0].CacheCreationInputTokens)
		assert.Equal(t, 5, res.UsageEvents[0].ReasoningTokens)
	}

	results, err := parseHermesTestArchive(t, root, "", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	verifyResult(t, results[0])

	provider := newHermesTestProvider(t, root)
	outcome, err := provider.parseStateMember(
		t.Context(),
		hermesSource{
			Root:      root,
			StateDB:   stateDB,
			SessionID: "compacted",
			Path:      VirtualSourcePath(stateDB, "compacted"),
		},
		"",
		"local",
		SourceFingerprint{},
	)
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	verifyResult(t, outcome.Results[0].Result)

	var exported strings.Builder
	require.NoError(t, WriteHermesSessionJSONL(t.Context(), &exported, stateDB, []string{sessionsDir}, "compacted"))
	out := exported.String()
	assert.Contains(t, out, "initial pre-compaction prompt")
	assert.Contains(t, out, "post-compaction steer")
	assert.NotContains(t, out, "rolled back prompt")
	assert.NotContains(t, out, "superseded duplicate copy")
}

func TestHermesCompactedStateDBWithCompactedColumnCompanionSuppression(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		insertSQL    string
		wantContents []string
	}{
		{
			name: "compacted kept and rolled-back stays hidden despite fuller companion",
			insertSQL: `
				('compacted', 'user', 'compacted turn', 1778767201.0, 0, 1, 1),
				('compacted', 'user', 'rolled back turn', 1778767202.0, 0, 0, 2),
				('compacted', 'user', 'null compacted hidden', 1778767202.5, 0, NULL, 3),
				('compacted', 'user', 'active turn', 1778767203.0, 1, 0, 4)
			`,
			wantContents: []string{"compacted turn", "active turn"},
		},
		{
			name: "all rows rolled back does not fall back to companion",
			insertSQL: `
				('compacted', 'user', 'rolled back turn', 1778767201.0, 0, 0, NULL),
				('compacted', 'assistant', 'rolled back reply', 1778767202.0, 0, 0, NULL)
			`,
			wantContents: nil,
		},
		{
			name: "compacted rows without display_order still suppress stale companion",
			insertSQL: `
				('compacted', 'user', 'compacted turn', 1778767201.0, 0, 1, NULL),
				('compacted', 'user', 'active turn', 1778767203.0, 1, 0, NULL)
			`,
			wantContents: []string{"compacted turn", "active turn"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

			companionJSONL := strings.Join([]string{
				`{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00Z"}`,
				`{"role":"user","content":"compacted turn","timestamp":"2026-05-14T10:00:01Z"}`,
				`{"role":"user","content":"rolled back turn","timestamp":"2026-05-14T10:00:02Z"}`,
				`{"role":"assistant","content":"stale companion extra","timestamp":"2026-05-14T10:00:04Z"}`,
				`{"role":"user","content":"active turn","timestamp":"2026-05-14T10:00:05Z"}`,
			}, "\n")
			require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, "compacted.jsonl"), []byte(companionJSONL), 0o644))

			stateDB := filepath.Join(root, "state.db")
			conn, err := sql.Open("sqlite3", stateDB)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE sessions (
					id TEXT PRIMARY KEY,
					source TEXT NOT NULL,
					model TEXT,
					parent_session_id TEXT,
					started_at REAL NOT NULL,
					ended_at REAL,
					message_count INTEGER DEFAULT 0,
					input_tokens INTEGER DEFAULT 0,
					output_tokens INTEGER DEFAULT 0,
					cache_read_tokens INTEGER DEFAULT 0,
					cache_write_tokens INTEGER DEFAULT 0,
					reasoning_tokens INTEGER DEFAULT 0,
					estimated_cost_usd REAL,
					actual_cost_usd REAL,
					cost_status TEXT,
					cost_source TEXT,
					title TEXT,
					api_call_count INTEGER DEFAULT 0
				);
				CREATE TABLE messages (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					session_id TEXT NOT NULL,
					role TEXT NOT NULL,
					content TEXT,
					tool_call_id TEXT,
					tool_calls TEXT,
					timestamp REAL NOT NULL,
					finish_reason TEXT,
					reasoning TEXT,
					reasoning_content TEXT,
					reasoning_details TEXT,
					codex_reasoning_items TEXT,
					codex_message_items TEXT,
					active INTEGER DEFAULT 1,
					compacted INTEGER DEFAULT 0,
					display_order INTEGER,
					display_metadata TEXT
				);
				INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
				VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, 1778767205.0, 2);
				INSERT INTO messages (session_id, role, content, timestamp, active, compacted, display_order) VALUES `+tc.insertSQL)
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			checkMsgs := func(t *testing.T, msgs []ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, len(tc.wantContents))
				for i, want := range tc.wantContents {
					assert.Equal(t, want, msgs[i].Content)
				}
			}

			results, err := parseHermesTestArchive(t, root, "", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)
			checkMsgs(t, results[0].Messages)

			provider := newHermesTestProvider(t, root)
			outcome, err := provider.parseStateMember(
				t.Context(),
				hermesSource{
					Root:      root,
					StateDB:   stateDB,
					SessionID: "compacted",
					Path:      VirtualSourcePath(stateDB, "compacted"),
				},
				"",
				"local",
				SourceFingerprint{},
			)
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			checkMsgs(t, outcome.Results[0].Result.Messages)
		})
	}
}

func TestHermesStateDBHasReadableSessionCompactedVisibility(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		insertSQL    string
		wantReadable bool
	}{
		{
			name: "malformed timestamp on visible compacted row makes session unreadable",
			insertSQL: `
				('child', 'user', 'compacted', 'not-a-timestamp', 0, 1, 1),
				('child', 'user', 'active', 1778767205.0, 1, 0, 2)
			`,
			wantReadable: false,
		},
		{
			name: "malformed display_order on visible compacted row makes session unreadable",
			insertSQL: `
				('child', 'user', 'compacted', 1778767201.0, 0, 1, 'bad-order'),
				('child', 'user', 'active', 1778767205.0, 1, 0, 2)
			`,
			wantReadable: false,
		},
		{
			name: "malformed timestamp on hidden rolled-back row keeps session readable",
			insertSQL: `
				('child', 'user', 'rolled back', 'not-a-timestamp', 0, 0, 1),
				('child', 'user', 'active', 1778767205.0, 1, 0, 2)
			`,
			wantReadable: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			createHermesStateDB(t, root)
			stateDB := filepath.Join(root, "state.db")
			conn, err := sql.Open("sqlite3", stateDB)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			_, err = conn.ExecContext(t.Context(), `
				ALTER TABLE messages ADD COLUMN active INTEGER DEFAULT 1;
				ALTER TABLE messages ADD COLUMN compacted INTEGER DEFAULT 0;
				ALTER TABLE messages ADD COLUMN display_order INTEGER;
				DELETE FROM messages WHERE session_id = 'child';
				INSERT INTO messages (session_id, role, content, timestamp, active, compacted, display_order) VALUES `+tc.insertSQL)
			require.NoError(t, err)

			readable, err := hermesStateDBHasReadableSession(t.Context(), conn, "child")
			require.NoError(t, err)
			assert.Equal(t, tc.wantReadable, readable)
		})
	}
}
