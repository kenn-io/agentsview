package parser

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	t3Orchestrator = "11111111-1111-4111-8111-111111111111"
	t3CodexChild   = "2222222a-2222-4222-8222-22222222222a"
	t3AgyChild     = "33333333-3333-4333-8333-333333333333"
	t3ResumedOne   = "44444444-4444-4444-8444-444444444444"
	t3ResumedTwo   = "55555555-5555-4555-8555-555555555555"
	t3NativeChild  = "66666666-6666-4666-8666-666666666666"
)

// t3Fixture builds a synthetic T3 state database with only the columns the
// reader selects.
type t3Fixture struct {
	t  *testing.T
	db *sql.DB
}

func newT3Fixture(t *testing.T) (string, *t3Fixture) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "statev2.sqlite")
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = store.ExecContext(t.Context(), `
		CREATE TABLE orchestration_v2_projection_subagents (
			subagent_id TEXT PRIMARY KEY, thread_id TEXT, run_id TEXT,
			child_thread_id TEXT, origin TEXT NOT NULL, started_at TEXT);
		CREATE TABLE orchestration_v2_projection_runs (
			run_id TEXT PRIMARY KEY, provider_thread_id TEXT);
		CREATE TABLE orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT NOT NULL)`)
	require.NoError(t, err)
	return path, &t3Fixture{t: t, db: store}
}

func (f *t3Fixture) providerThread(id, thread, driver, nativeID string) {
	f.t.Helper()
	payload := `{}`
	if nativeID != "" {
		payload = `{"nativeThreadRef":{"driver":"` + driver + `","nativeId":"` + nativeID + `"}}`
	}
	_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, ?)`, id, thread, payload)
	require.NoError(f.t, err)
}

func (f *t3Fixture) delegate(id, origin, child string) {
	f.t.Helper()
	var childThread any
	if child != "" {
		childThread = child
	}
	_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'parent', 'run1', ?, ?, ?)`,
		id, childThread, origin, "2026-01-01T00:00:00Z")
	require.NoError(f.t, err)
}

func TestReadT3Delegations(t *testing.T) {
	path, f := newT3Fixture(t)
	_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('run1', 'pt-parent')`)
	require.NoError(t, err)
	f.providerThread("pt-parent", "parent", "claudeAgent", t3Orchestrator)
	f.providerThread("pt-codex", "child-codex", "codex", t3CodexChild)
	f.providerThread("pt-agy", "child-agy", "antigravity", t3AgyChild)
	f.providerThread("pt-resume-1", "child-resumed", "claudeAgent", t3ResumedOne)
	f.providerThread("pt-resume-2", "child-resumed", "claudeAgent", t3ResumedTwo)
	f.providerThread("pt-native", "child-native", "claudeAgent", t3NativeChild)
	f.providerThread("pt-pending", "child-pending", "", "")
	f.delegate("a", "app_owned", "child-codex")
	f.delegate("b", "app_owned", "child-agy")
	f.delegate("c", "app_owned", "child-resumed")
	f.delegate("e", "provider_native", "child-native")
	f.delegate("f", "app_owned", "")
	f.delegate("g", "app_owned", "child-pending")

	got, err := ReadT3Delegations(t.Context(), path)
	require.NoError(t, err)
	assert.ElementsMatch(t, []T3Delegation{
		{Parent: t3Orchestrator, Child: "codex:" + t3CodexChild},
		{Parent: t3Orchestrator, Child: "antigravity-cli:" + t3AgyChild},
		{Parent: t3Orchestrator, Child: t3ResumedOne},
		{Parent: t3Orchestrator, Child: t3ResumedTwo},
	}, got)
}

// TestReadT3DelegationsEarliestParent: a child delegated by two runs belongs
// to the earlier one, whatever order the rows were inserted in.
func TestReadT3DelegationsEarliestParent(t *testing.T) {
	const (
		a = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		b = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		x = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
		y = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	)
	path, f := newT3Fixture(t)
	_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('ra', 'pt-a'), ('rb', 'pt-b')`)
	require.NoError(t, err)
	f.providerThread("pt-a", "ta", "claudeAgent", a)
	f.providerThread("pt-b", "tb", "claudeAgent", b)
	f.providerThread("pt-x", "tx", "claudeAgent", x)
	f.providerThread("pt-y", "ty", "claudeAgent", y)
	for _, r := range [][4]string{
		{"s3", "ra", "tx", "2026-01-03T00:00:00Z"}, // A -> X, latest
		{"s2", "rb", "tx", "2026-01-02T00:00:00Z"}, // B -> X
		{"s1", "ra", "ty", "2026-01-01T00:00:00Z"}, // A -> Y
	} {
		_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'p', ?, ?, 'app_owned', ?)`,
			r[0], r[1], r[2], r[3])
		require.NoError(t, err)
	}
	got, err := ReadT3Delegations(t.Context(), path)
	require.NoError(t, err)
	assert.Equal(t, []T3Delegation{{Parent: a, Child: y}, {Parent: b, Child: x}}, got)
}

// TestReadT3DelegationsUnreadableEarliestParent: when the earliest delegating
// run's parent session is unreadable, the child stays unlinked rather than
// going to a later delegating run.
func TestReadT3DelegationsUnreadableEarliestParent(t *testing.T) {
	const (
		b = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		x = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	)
	path, f := newT3Fixture(t)
	_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('ra', 'pt-a'), ('rb', 'pt-b')`)
	require.NoError(t, err)
	f.providerThread("pt-a", "ta", "", "")
	f.providerThread("pt-b", "tb", "claudeAgent", b)
	f.providerThread("pt-x", "tx", "claudeAgent", x)
	for _, r := range [][4]string{
		{"s1", "ra", "tx", "2026-01-01T00:00:00Z"}, // earliest, parent unreadable
		{"s2", "rb", "tx", "2026-01-02T00:00:00Z"},
	} {
		_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'p', ?, ?, 'app_owned', ?)`,
			r[0], r[1], r[2], r[3])
		require.NoError(t, err)
	}
	got, err := ReadT3Delegations(t.Context(), path)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestReadT3DelegationsAbsentEarliestParent: an earliest delegating run whose
// parent provider-thread row is missing or holds invalid JSON still claims the
// child, so a later readable delegation does not take it.
func TestReadT3DelegationsAbsentEarliestParent(t *testing.T) {
	const (
		b = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		x = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	)
	for name, setup := range map[string]func(f *t3Fixture){
		"missing row": func(f *t3Fixture) {},
		"invalid json": func(f *t3Fixture) {
			_, err := f.db.ExecContext(f.t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('pt-a', 'ta', 'not json')`)
			require.NoError(f.t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path, f := newT3Fixture(t)
			_, err := f.db.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('ra', 'pt-a'), ('rb', 'pt-b')`)
			require.NoError(t, err)
			setup(f)
			f.providerThread("pt-b", "tb", "claudeAgent", b)
			f.providerThread("pt-x", "tx", "claudeAgent", x)
			for _, r := range [][4]string{
				{"s1", "ra", "tx", "2026-01-01T00:00:00Z"},
				{"s2", "rb", "tx", "2026-01-02T00:00:00Z"},
			} {
				_, err := f.db.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'p', ?, ?, 'app_owned', ?)`,
					r[0], r[1], r[2], r[3])
				require.NoError(t, err)
			}
			got, err := ReadT3Delegations(t.Context(), path)
			require.NoError(t, err)
			assert.Empty(t, got)
		})
	}
}

func TestReadT3DelegationsMissingEarliestRun(t *testing.T) {
	const (
		b = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		x = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	)
	path, f := newT3Fixture(t)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('rb', 'pt-b')`)
	require.NoError(t, err)
	f.providerThread("pt-b", "tb", "claudeAgent", b)
	f.providerThread("pt-x", "tx", "claudeAgent", x)
	for _, r := range [][3]string{
		{"s1", "ra-missing", "2026-01-01T00:00:00Z"},
		{"s2", "rb", "2026-01-02T00:00:00Z"},
	} {
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'p', ?, 'tx', 'app_owned', ?)`,
			r[0], r[1], r[2])
		require.NoError(t, err)
	}
	got, err := ReadT3Delegations(t.Context(), path)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestReadT3DelegationsAbsent(t *testing.T) {
	dir := t.TempDir()
	got, err := ReadT3Delegations(t.Context(), filepath.Join(dir, "none.sqlite"))
	require.NoError(t, err)
	assert.Nil(t, got)

	empty := filepath.Join(dir, "empty.sqlite")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	got, err = ReadT3Delegations(t.Context(), empty)
	require.NoError(t, err)
	assert.Nil(t, got)

	store, err := sql.Open("sqlite3", filepath.Join(dir, "old.sqlite"))
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `CREATE TABLE unrelated (id TEXT)`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	got, err = ReadT3Delegations(t.Context(), filepath.Join(dir, "old.sqlite"))
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestT3SessionID(t *testing.T) {
	const upper = "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA"
	const lower = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	dir := t.TempDir()
	withID := filepath.Join(dir, "a.jsonl")
	noID := filepath.Join(dir, "stem-1.jsonl")
	require.NoError(t, os.WriteFile(withID, []byte(`{"type":"session","id":"hdr-1","cwd":"/x"}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(noID, []byte(`{"type":"session","cwd":"/x"}`+"\n"), 0o600))
	for _, tc := range []struct {
		name, driver, id, want string
		ok                     bool
	}{
		{"claude", "claudeAgent", lower, lower, true},
		{"codex lowercases", "codex", upper, "codex:" + lower, true},
		{"antigravity", "antigravity", lower, "antigravity-cli:" + lower, true},
		{"opencode keeps case", "opencode", "ses_2a1B9xyz", "opencode:ses_2a1B9xyz", true},
		{"opencode malformed", "opencode", "a/b", "", false},
		{"cursor", "cursor", lower, "cursor:" + lower, true},
		{"cursor malformed", "cursor", "x", "", false},
		{"grok", "grok", lower, "grok:" + lower, true},
		{"grok malformed", "grok", "x", "", false},
		{"muse", "muse", "run-1", "muse:run-1", true},
		{"muse malformed", "muse", "a/b", "", false},
		{"pi unreadable", "pi", "/nonexistent/s.jsonl", "", false},
		{"acpRegistry skipped", "acpRegistry", lower, "", false},
		{"openaiCompatible skipped", "openaiCompatible", lower, "", false},
		{"unknown driver", "other", lower, "", false},
		{"not a uuid", "codex", "thread-1", "", false},
		{"suffix after uuid", "claudeAgent", lower + "x", "", false},
		{"empty", "claudeAgent", "", "", false},
		{"pi header id", "pi", withID, "pi:hdr-1", true},
		{"pi stem fallback", "pi", noID, "pi:stem-1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := T3SessionID(t.Context(), tc.driver, tc.id)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
