package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func resolveRawSessionIDTest(t *testing.T, database *db.DB, dirs map[parser.AgentType][]string, input string) (string, bool) {
	t.Helper()
	id, known, err := resolveRawSessionID(t.Context(), database, dirs, input)
	require.NoError(t, err)
	return id, known
}

// newTestDB opens a fresh SQLite DB for a single test.
func newTestDB(t *testing.T) *db.DB {
	t.Helper()
	return dbtest.OpenTestDB(t)
}

// upsertSession inserts a session with minimal required fields.
func upsertSession(
	t *testing.T, d *db.DB, id, agent, startedAt string,
) {
	t.Helper()
	s := db.Session{
		ID:           id,
		Project:      "test-project",
		Machine:      "local",
		Agent:        agent,
		MessageCount: 1,
	}
	if startedAt != "" {
		s.StartedAt = &startedAt
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "upsert %s", id)
}

func TestResolveSessionID_PrefixedInput_NoEvidence_UnchangedNotKnown(t *testing.T) {
	d := newTestDB(t)

	// A prefixed input with no DB row and no disk evidence is
	// returned unchanged so downstream lookup/error messages
	// use what the caller typed, but known=false so the caller
	// skips the on-demand sync that would only warn about a
	// missing source file.
	input := "codex:019d5490-fe31-7e62-838c-8ba4193f245d"
	got, known := resolveRawSessionIDTest(t, d, nil, input)
	assert.Equal(t, input, got)
	assert.False(t, known, "known should be false (no evidence)")
}

func TestResolveSessionID_HostPrefixedInput_ReturnedUnchanged(t *testing.T) {
	d := newTestDB(t)

	// Host-prefixed IDs are unambiguously canonical remote IDs;
	// resolution short-circuits without touching DB or disk.
	input := "other-host~codex:abc-123"
	got, known := resolveRawSessionIDTest(t, d, nil, input)
	assert.Equal(t, input, got)
	assert.True(t, known, "known should be true (host-prefixed)")
}

func TestResolveSessionID_BareClaudeUUID_ExactMatch(t *testing.T) {
	d := newTestDB(t)

	// Claude sessions have no prefix; the bare UUID is the
	// canonical ID stored in sessions.id.
	id := "11111111-1111-1111-1111-111111111111"
	upsertSession(t, d, id, "claude", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, id)
	assert.Equal(t, id, got)
	assert.True(t, known, "known should be true (DB match)")
}

func TestResolveSessionID_BareCodexUUID_ResolvesToPrefixed(t *testing.T) {
	d := newTestDB(t)

	bare := "019d5490-fe31-7e62-838c-8ba4193f245d"
	stored := "codex:" + bare
	upsertSession(t, d, stored, "codex", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, bare)
	assert.Equal(t, stored, got)
	assert.True(t, known, "known should be true (DB match)")
}

func TestResolveSessionID_Ambiguous_Rejects(t *testing.T) {
	d := newTestDB(t)

	bare := "22222222-2222-2222-2222-222222222222"
	// Older codex session.
	upsertSession(t, d, "codex:"+bare, "codex", "2026-04-16T10:00:00Z")
	// Newer amp session with same raw UUID.
	upsertSession(t, d, "amp:"+bare, "amp", "2026-04-17T10:00:00Z")

	got, known, err := resolveRawSessionID(t.Context(), d, nil, bare)
	assert.Empty(t, got)
	assert.False(t, known)
	require.ErrorIs(t, err, errAmbiguousSessionID)
	require.ErrorContains(t, err, "codex:"+bare)
	require.ErrorContains(t, err, "amp:"+bare)
}

func TestResolveSessionID_AmbiguousNonUUIDMostRecentWins(t *testing.T) {
	d := newTestDB(t)
	upsertSession(t, d, "codex:example", "codex", "2026-04-16T10:00:00Z")
	upsertSession(t, d, "amp:example", "amp", "2026-04-17T10:00:00Z")
	stderr := captureStderr(t, func() {
		got, known := resolveRawSessionIDTest(t, d, nil, "example")
		assert.Equal(t, "amp:example", got)
		assert.True(t, known)
	})
	assert.Contains(t, stderr, "using most recent (amp:example)")
}

func TestResolveSessionID_NotInDB_FoundOnDisk(t *testing.T) {
	d := newTestDB(t)

	// Create a codex session file on disk: the probe path
	// should resolve a bare raw UUID to the prefixed form.
	codexDir := filepath.Join(t.TempDir(), "codex-sessions")
	bare := "33333333-3333-3333-3333-333333333333"
	dayDir := filepath.Join(codexDir, "2026", "04", "17")
	require.NoError(t, os.MkdirAll(dayDir, 0o755), "mkdir")
	fname := "rollout-2026-04-17T10-00-00-" + bare + ".jsonl"
	fpath := filepath.Join(dayDir, fname)
	require.NoError(t, os.WriteFile(fpath, []byte("{}\n"), 0o644), "write")

	agentDirs := map[parser.AgentType][]string{
		parser.AgentCodex: {codexDir},
	}
	got, known := resolveRawSessionIDTest(t, d, agentDirs, bare)
	assert.Equal(t, "codex:"+bare, got, "disk probe")
	assert.True(t, known, "disk probe found match")
}

func TestResolveSessionID_DiskProviderAmbiguity(t *testing.T) {
	isolateAmbiguousUsageCLI(t)
	d := newTestDB(t)
	root := t.TempDir()
	const raw = "33333333-3333-4333-8333-333333333333"
	codex := filepath.Join(root, "codex", "2026", "04", "17")
	pi := filepath.Join(root, "pi")
	claude := filepath.Join(root, "claude")
	for _, dir := range []string{codex, pi, claude} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(codex, "rollout-2026-04-17T10-00-00-"+raw+".jsonl"), []byte("{}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(pi, raw+".jsonl"), []byte("{}\n"), 0o600))
	dirs := map[parser.AgentType][]string{parser.AgentCodex: {filepath.Join(root, "codex"), filepath.Join(root, "codex")}, parser.AgentPi: {pi}}
	got, known, err := resolveRawSessionID(t.Context(), d, dirs, raw)
	require.ErrorIs(t, err, errAmbiguousSessionID)
	require.ErrorContains(t, err, "codex:"+raw)
	require.ErrorContains(t, err, "pi:"+raw)
	assert.Empty(t, got)
	assert.False(t, known)

	delete(dirs, parser.AgentPi)
	got, known, err = resolveRawSessionID(t.Context(), d, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, "codex:"+raw, got)
	assert.True(t, known)

	require.NoError(t, os.MkdirAll(filepath.Join(claude, "project"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(claude, "project", raw+".jsonl"), []byte("{}\n"), 0o600))
	dirs[parser.AgentClaude] = []string{claude}
	dirs[parser.AgentPi] = []string{pi}
	got, known, err = resolveRawSessionID(t.Context(), d, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, raw, got)
	assert.True(t, known)
}

func TestResolveSessionID_MixedArchiveAndDisk(t *testing.T) {
	isolateAmbiguousUsageCLI(t)
	d := newTestDB(t)
	const raw = "33333333-3333-4333-8333-333333333333"
	root := t.TempDir()
	pi := filepath.Join(root, "pi")
	codex := filepath.Join(root, "codex", "2026", "04", "17")
	claude := filepath.Join(root, "claude", "project")
	for _, dir := range []string{pi, codex, claude} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(pi, raw+".jsonl"), []byte("{}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(claude, raw+".jsonl"), []byte("{}\n"), 0o600))
	upsertSession(t, d, "codex:"+raw, "codex", "2026-04-17T10:00:00Z")
	upsertSession(t, d, "host~codex:"+raw, "codex", "2026-04-16T10:00:00Z")

	dirs := map[parser.AgentType][]string{parser.AgentCodex: {filepath.Join(root, "codex")}, parser.AgentPi: {pi}}
	got, known, err := resolveRawSessionID(t.Context(), d, dirs, raw)
	require.ErrorIs(t, err, errAmbiguousSessionID)
	require.ErrorContains(t, err, "codex:"+raw)
	require.ErrorContains(t, err, "pi:"+raw)
	assert.Empty(t, got)
	assert.False(t, known)

	delete(dirs, parser.AgentPi)
	got, known, err = resolveRawSessionID(t.Context(), d, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, "codex:"+raw, got)
	assert.True(t, known)

	dirs[parser.AgentClaude] = []string{filepath.Dir(claude)}
	got, known, err = resolveRawSessionID(t.Context(), d, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, raw, got)
	assert.True(t, known)

	upsertSession(t, d, raw, "claude", "2026-04-15T10:00:00Z")
	dirs[parser.AgentPi] = []string{pi}
	got, known, err = resolveRawSessionID(t.Context(), d, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, raw, got)
	assert.True(t, known)

	archive := newTestDB(t)
	upsertSession(t, archive, "codex:"+raw, "codex", "2026-04-17T10:00:00Z")
	require.NoError(t, archive.EnableArchiveOnly(t.Context()))
	got, known, err = resolveRawSessionID(t.Context(), archive, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, "codex:"+raw, got)
	assert.True(t, known)
}

func TestResolveSessionID_ArchiveAmbiguityWithExactDisk(t *testing.T) {
	isolateAmbiguousUsageCLI(t)
	d := newTestDB(t)
	const raw = "44444444-4444-4444-8444-444444444444"
	upsertSession(t, d, "codex:"+raw, "codex", "2026-04-17T10:00:00Z")
	upsertSession(t, d, "pi:"+raw, "pi", "2026-04-16T10:00:00Z")
	claude := filepath.Join(t.TempDir(), "project")
	require.NoError(t, os.MkdirAll(claude, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(claude, raw+".jsonl"), []byte("{}\n"), 0o600))
	dirs := map[parser.AgentType][]string{parser.AgentClaude: {filepath.Dir(claude)}}
	got, known, err := resolveRawSessionID(t.Context(), d, dirs, raw)
	require.NoError(t, err)
	assert.Equal(t, raw, got)
	assert.True(t, known)

	for _, sources := range []map[parser.AgentType][]string{nil, dirs} {
		if sources != nil {
			require.NoError(t, d.EnableArchiveOnly(t.Context()))
		}
		_, _, err = resolveRawSessionID(t.Context(), d, sources, raw)
		require.ErrorIs(t, err, errAmbiguousSessionID)
	}
}

func TestResolveSessionID_HiddenDiskCandidates(t *testing.T) {
	for _, deletion := range []string{"trash", "permanent"} {
		t.Run(deletion, func(t *testing.T) {
			isolateAmbiguousUsageCLI(t)
			d := newTestDB(t)
			const raw = "55555555-5555-4555-8555-555555555555"
			pi := filepath.Join(t.TempDir(), "pi")
			require.NoError(t, os.MkdirAll(pi, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(pi, raw+".jsonl"), []byte("{}\n"), 0o600))
			upsertSession(t, d, "codex:"+raw, "codex", "2026-04-17T10:00:00Z")
			upsertSession(t, d, "pi:"+raw, "pi", "2026-04-16T10:00:00Z")
			if deletion == "trash" {
				require.NoError(t, d.SoftDeleteSession(t.Context(), "pi:"+raw))
			} else {
				require.NoError(t, d.DeleteSession(t.Context(), "pi:"+raw))
			}
			claude := filepath.Join(t.TempDir(), "project")
			require.NoError(t, os.MkdirAll(claude, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(claude, raw+".jsonl"), []byte("{}\n"), 0o600))
			upsertSession(t, d, raw, "claude", "2026-04-15T10:00:00Z")
			if deletion == "trash" {
				require.NoError(t, d.SoftDeleteSession(t.Context(), raw))
			} else {
				require.NoError(t, d.DeleteSession(t.Context(), raw))
			}
			dirs := map[parser.AgentType][]string{parser.AgentPi: {pi}, parser.AgentClaude: {filepath.Dir(claude)}}
			got, known, err := resolveRawSessionID(t.Context(), d, dirs, raw)
			require.NoError(t, err)
			assert.Equal(t, "codex:"+raw, got)
			assert.True(t, known)
			got, known, err = resolveRawSessionID(t.Context(), d, dirs, "pi:"+raw)
			require.NoError(t, err)
			assert.Equal(t, "pi:"+raw, got)
			assert.False(t, known)
		})
	}
}

func TestResolveSessionID_ArchiveOnlyUsesDatabase(t *testing.T) {
	d := newTestDB(t)
	root := t.TempDir()
	const bare = "33333333-3333-3333-3333-333333333333"
	chats := filepath.Join(root, "tmp", "project", "chats")
	require.NoError(t, os.MkdirAll(chats, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chats, "session-33333333.json"),
		[]byte(`{"sessionId":"`+bare+`"}`), 0o600))
	dirs := map[parser.AgentType][]string{parser.AgentGemini: {root}}

	// The real provider can locate the receiving host's source before the
	// archive-only boundary applies, including its in-file session ID check.
	got, known := resolveRawSessionIDTest(t, d, dirs, bare)
	require.True(t, known)
	require.Equal(t, "gemini:"+bare, got)
	require.NoError(t, d.EnableArchiveOnly(t.Context()))
	for _, input := range []string{bare, "gemini:" + bare} {
		got, known = resolveRawSessionIDTest(t, d, dirs, input)
		assert.Equal(t, input, got)
		assert.False(t, known, "local files must not resolve %s", input)
	}

	upsertSession(t, d, "gemini:"+bare, "gemini", "2026-04-17T10:00:00Z")
	got, known = resolveRawSessionIDTest(t, d, dirs, bare)
	assert.Equal(t, "gemini:"+bare, got)
	assert.True(t, known, "stored sessions still resolve")
}

func TestResolveSessionID_NotFoundAnywhere_PassThrough(t *testing.T) {
	d := newTestDB(t)

	bare := "44444444-4444-4444-4444-444444444444"
	got, known := resolveRawSessionIDTest(t, d, nil, bare)
	assert.Equal(t, bare, got, "pass-through")
	assert.False(t, known, "known should be false (nothing found)")
}

func TestResolveSessionID_BareClaudeAndPrefixedSameUUID_ClaudeExactWins(t *testing.T) {
	d := newTestDB(t)

	// Edge: a bare Claude UUID that ALSO exists as a prefixed
	// session (e.g. codex:<same-uuid>). The Claude row is an
	// exact match and should win over the suffix match.
	bare := "55555555-5555-5555-5555-555555555555"
	upsertSession(t, d, bare, "claude", "2026-04-16T10:00:00Z")
	upsertSession(t, d, "codex:"+bare, "codex", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, bare)
	assert.Equal(t, bare, got, "exact claude match")
	assert.True(t, known)
}

func TestResolveSessionID_ExactMatchWinsOverNewerCollisions(t *testing.T) {
	d := newTestDB(t)

	// Bare Claude session is the exact match but older than
	// multiple prefixed sessions sharing the same suffix. The
	// exact row must always win, even if a LIMIT on the suffix
	// query would exclude it by recency.
	bare := "88888888-8888-8888-8888-888888888888"
	upsertSession(t, d, bare, "claude", "2026-04-10T10:00:00Z")
	upsertSession(t, d, "codex:"+bare, "codex",
		"2026-04-15T10:00:00Z")
	upsertSession(t, d, "amp:"+bare, "amp",
		"2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, bare)
	assert.Equal(t, bare, got,
		"exact match must beat newer suffix collisions")
	assert.True(t, known)
}

func TestResolveSessionID_KimiRawID_ResolvesToPrefixed(t *testing.T) {
	d := newTestDB(t)

	// Kimi raw IDs have the shape "<project-hash>:<session-uuid>".
	// The stored canonical form prepends "kimi:".
	raw := "proj-hash-abc:66666666-6666-6666-6666-666666666666"
	stored := "kimi:" + raw
	upsertSession(t, d, stored, "kimi", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, raw)
	assert.Equal(t, stored, got, "kimi raw ID resolves")
	assert.True(t, known)
}

func TestResolveSessionID_OpenClawRawID_ResolvesToPrefixed(t *testing.T) {
	d := newTestDB(t)

	// OpenClaw raw IDs have the shape "<agentId>:<sessionId>".
	raw := "main:abc-123"
	stored := "openclaw:" + raw
	upsertSession(t, d, stored, "openclaw", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, raw)
	assert.Equal(t, stored, got, "openclaw raw ID resolves")
	assert.True(t, known)
}

func TestResolveSessionID_CanonicalKimiID_ResolvesWhenInDB(t *testing.T) {
	d := newTestDB(t)

	// A canonical Kimi ID already in the DB resolves via the
	// exact-match branch. A canonical ID with no DB row and no
	// disk evidence falls through to known=false so no
	// misleading sync warning is emitted.
	input := "kimi:proj-abc:77777777-7777-7777-7777-777777777777"
	upsertSession(t, d, input, "kimi", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, input)
	assert.Equal(t, input, got, "exact DB match")
	assert.True(t, known, "exact DB match")
}

func TestResolveSessionID_CanonicalCodexID_OnDiskNotInDB(t *testing.T) {
	d := newTestDB(t)

	// Canonical "codex:<uuid>" not yet synced but present on
	// disk must resolve via the canonical disk probe, which strips
	// the prefix before asking the agent source lookup.
	codexDir := filepath.Join(t.TempDir(), "codex-sessions")
	uuid := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	dayDir := filepath.Join(codexDir, "2026", "04", "17")
	require.NoError(t, os.MkdirAll(dayDir, 0o755), "mkdir")
	fname := "rollout-2026-04-17T10-00-00-" + uuid + ".jsonl"
	require.NoError(t, os.WriteFile(
		filepath.Join(dayDir, fname), []byte("{}\n"), 0o644,
	), "write")

	agentDirs := map[parser.AgentType][]string{
		parser.AgentCodex: {codexDir},
	}
	input := "codex:" + uuid
	got, known := resolveRawSessionIDTest(t, d, agentDirs, input)
	assert.Equal(t, input, got, "canonical on disk")
	assert.True(t, known, "canonical disk probe")
}

func TestResolveSessionID_ProviderAuthoritativeCursorOnDiskNotInDB(t *testing.T) {
	d := newTestDB(t)

	cursorDir := t.TempDir()
	rawID := "provider-cursor"
	transcriptPath := filepath.Join(
		cursorDir,
		"Users-fiona-Documents-demo",
		"agent-transcripts",
		rawID+".jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(transcriptPath), 0o755))
	require.NoError(t, os.WriteFile(
		transcriptPath,
		[]byte(`{"role":"user","content":"hi"}`+"\n"),
		0o644,
	))

	agentDirs := map[parser.AgentType][]string{
		parser.AgentCursor: {cursorDir},
	}
	got, known := resolveRawSessionIDTest(t, d, agentDirs, rawID)
	assert.Equal(t, "cursor:"+rawID, got,
		"provider FindSource should resolve unsynced raw cursor IDs")
	assert.True(t, known, "provider disk probe")

	got, known = resolveRawSessionIDTest(t, d, agentDirs, "cursor:"+rawID)
	assert.Equal(t, "cursor:"+rawID, got,
		"canonical provider ID should resolve via provider FindSource")
	assert.True(t, known, "canonical provider disk probe")
}

func TestResolveSessionID_DevinCanonicalID_OnDiskNotInDB(t *testing.T) {
	d := newTestDB(t)

	root := t.TempDir()
	cliDir := filepath.Join(root, "cli")
	transcriptsDir := filepath.Join(cliDir, "transcripts")
	require.NoError(t, os.MkdirAll(transcriptsDir, 0o755))
	dbPath := filepath.Join(cliDir, "sessions.db")
	devinDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, devinDB.Close()) })
	_, err = devinDB.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			title TEXT,
			working_directory TEXT,
			model TEXT,
			created_at INTEGER,
			last_activity_at INTEGER,
			main_chain_id INTEGER,
			hidden INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO sessions
			(id, title, working_directory, model, created_at, last_activity_at, hidden)
		VALUES
			('session-123', 'Devin session', '/cwd/devin', 'devin-1', 1700000000000, 1700000001000, 0);
	`)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(
		filepath.Join(transcriptsDir, "session-123.json"),
		[]byte(`{"messages":[]}`+"\n"),
		0o644,
	))

	agentDirs := map[parser.AgentType][]string{
		parser.AgentDevin: {root},
	}
	got, known := resolveRawSessionIDTest(t, d, agentDirs, "devin:session-123")
	assert.Equal(t, "devin:session-123", got)
	assert.True(t, known,
		"provider-backed Devin IDs should resolve via FindSource even though FileBased is false")
}

func TestResolveSessionID_GooseOnDiskNotInDB(t *testing.T) {
	d := newTestDB(t)

	root := t.TempDir()
	sessionsDir := filepath.Join(root, "data", "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	dbPath := filepath.Join(sessionsDir, parser.GooseDBName)
	gooseDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gooseDB.Close()) })
	_, err = gooseDB.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			working_dir TEXT NOT NULL,
			created_at TIMESTAMP,
			updated_at TIMESTAMP
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY,
			message_id TEXT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content_json TEXT NOT NULL,
			created_timestamp INTEGER NOT NULL,
			timestamp TIMESTAMP,
			tokens INTEGER,
			metadata_json TEXT
		);
		INSERT INTO sessions (id, working_dir, created_at, updated_at)
		VALUES ('session-123', '/cwd/goose', '2026-08-03 10:00:00', '2026-08-03 10:01:00');
	`)
	require.NoError(t, err)

	agentDirs := map[parser.AgentType][]string{
		parser.AgentGoose: {root},
	}
	got, known := resolveRawSessionIDTest(t, d, agentDirs, "session-123")
	assert.Equal(t, "goose:session-123", got)
	assert.True(t, known,
		"provider-backed Goose raw IDs should resolve before archive sync")

	got, known = resolveRawSessionIDTest(t, d, agentDirs, "goose:session-123")
	assert.Equal(t, "goose:session-123", got)
	assert.True(t, known,
		"provider-backed Goose canonical IDs should resolve before archive sync")
}

func TestResolveSessionID_RawOpenClawCollidesWithCodexPrefix(t *testing.T) {
	d := newTestDB(t)

	// OpenClaw permits arbitrary alphanumeric-dash-underscore
	// agent IDs, so a user may have one literally named "codex".
	// The raw OpenClaw ID "codex:abc-123" is stored as
	// "openclaw:codex:abc-123". Passing the raw form must not
	// be short-circuited as a canonical Codex ID — DB suffix
	// resolution must take precedence.
	raw := "codex:abc-123"
	stored := "openclaw:" + raw
	upsertSession(t, d, stored, "openclaw",
		"2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, raw)
	assert.Equal(t, stored, got,
		"raw openclaw must beat canonical-prefix short-circuit")
	assert.True(t, known)
}

func TestResolveSessionID_UnderscoreID_NoFalseMatch(t *testing.T) {
	d := newTestDB(t)

	// Underscore is a LIKE wildcard in SQLite. If the query
	// uses LIKE naively, a raw id "20260403_aaa" would match
	// rows whose id ends with ":20260403Xaaa" (X = any char).
	// Insert a decoy that would only match under naive LIKE
	// semantics, plus a true match, and assert the true match
	// wins.
	raw := "20260403_aaa"
	decoy := "codex:20260403Xaaa"
	actualID := "codex:" + raw
	upsertSession(t, d, decoy, "codex", "2026-04-16T10:00:00Z")
	upsertSession(t, d, actualID, "codex", "2026-04-17T10:00:00Z")

	got, known := resolveRawSessionIDTest(t, d, nil, raw)
	assert.Equal(t, actualID, got, "underscore is literal")
	assert.True(t, known)
}

func TestAgentHasDiskSourceLookupIncludesProviderAuthoritativeAgents(t *testing.T) {
	for _, agent := range []parser.AgentType{
		parser.AgentGptme,
		parser.AgentPi,
		parser.AgentOMP,
		parser.AgentWorkBuddy,
		parser.AgentCortex,
		parser.AgentKimi,
		parser.AgentQwenPaw,
		parser.AgentOpenHands,
		parser.AgentCursor,
		parser.AgentDevin,
		parser.AgentGoose,
		parser.AgentWarp,
		parser.AgentVibe,
		parser.AgentClaude,
		parser.AgentCowork,
		parser.AgentHermes,
	} {
		def, ok := parser.AgentByType(agent)
		require.True(t, ok, "agent %s", agent)
		assert.True(t, agentHasDiskSourceLookup(def),
			"token-use source probe must include %s", agent)
	}
}

func TestUsageExitCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  *sessionUsageOutput
		want int
	}{
		{"token data", &sessionUsageOutput{HasTokenData: true}, tokenUseExitOK},
		{"cost only", &sessionUsageOutput{HasCost: true}, tokenUseExitOK},
		{"nothing", &sessionUsageOutput{}, tokenUseExitNoTokenData},
		{
			"plan usage without figures",
			&sessionUsageOutput{Plan: &db.PlanUsageView{OutcomeKind: "left_out"}},
			tokenUseExitNoTokenData,
		},
		{"not found", nil, tokenUseExitNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, usageExitCode(tc.out))
		})
	}
}
