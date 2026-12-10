package t3code_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/t3code"
	"go.kenn.io/agentsview/internal/t3code/t3test"
)

const (
	thread    = "04d9fffc-1111-4222-8333-444455556666"
	native    = "ed025b1d-aaaa-4bbb-8ccc-ddddeeeeffff"
	delegated = "thread:delegated-task:command%3Amcp%3Aabc"
	subThread = "7c1e2f3a-0000-4000-8000-00000000c1d0"
)

func TestThreadID(t *testing.T) {
	link := "https://app.t3.codes/threads/56b46e7a-0000-0000-0000-000000000000/" + thread
	assert.Equal(t, thread, t3code.ThreadID(link))
	assert.Equal(t, thread, t3code.ThreadID("  "+thread+" "))
	assert.Equal(t, "https://example.com/other/a/b", t3code.ThreadID("https://example.com/other/a/b"))
	escaped := "https://t3.example/threads/inst/thread%3Adelegated-task%3Acommand%253Amcp%253Aabc"
	assert.Equal(t, delegated, t3code.ThreadID(escaped))
}

func TestNativeSession(t *testing.T) {
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native},
		t3test.Row{ThreadID: delegated, Ordinal: 1, UpdatedAt: "2026-01-03", NativeID: "first"},
		t3test.Row{ThreadID: delegated, Ordinal: 3, UpdatedAt: "2026-01-02", NativeID: "third"},
		t3test.Row{ThreadID: delegated, Ordinal: 2, UpdatedAt: "2026-01-04", NativeID: "second"},
		t3test.Row{ThreadID: "null-ordinal", NullOrdinal: true, UpdatedAt: "2026-01-05", NativeID: "unordered"},
		t3test.Row{ThreadID: "null-ordinal", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "ordered"},
		t3test.Row{ThreadID: "only-null", NullOrdinal: true, UpdatedAt: "2026-01-01", NativeID: "lone"},
		t3test.Row{ThreadID: "pending", Ordinal: 1, UpdatedAt: "2026-01-01", NoNativeID: true},
		t3test.Row{ThreadID: "resumed", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "older"},
		t3test.Row{ThreadID: "resumed", Ordinal: 2, UpdatedAt: "2026-01-02", NoNativeID: true},
	)
	t3test.AddSubagents(t, path,
		t3test.Subagent{ChildThreadID: subThread, Driver: "claudeAgent", Origin: "provider_native", TaskID: "ab0d788a9cd0dc3f1"},
		t3test.Subagent{ChildThreadID: "custom-instance", Driver: "claudeAgent", Provider: "claude-work", Origin: "provider_native", TaskID: "c9"},
		t3test.Subagent{ChildThreadID: "app-owned", Driver: "claudeAgent", Origin: "app_owned", TaskID: "x1"},
		t3test.Subagent{ChildThreadID: "codex-sub", Driver: "codex", Origin: "provider_native", TaskID: "x2"},
	)
	escapedLink := "https://app.t3.codes/threads/inst/thread%3Adelegated-task%3Acommand%253Amcp%253Aabc"

	for _, tc := range []struct{ input, want string }{
		{thread, native},
		{"https://app.t3.codes/threads/inst/" + thread, native},
		{delegated, "third"},
		{escapedLink, "third"},
		{"null-ordinal", "ordered"},
		{"only-null", "lone"},
		{"resumed", ""},
		{subThread, "agent-ab0d788a9cd0dc3f1"},
		{"custom-instance", "agent-c9"},
		{"pending", ""},
		{"app-owned", ""},
		{"codex-sub", ""},
		{"unknown", ""},
	} {
		got, err := t3code.NativeSession(t.Context(), path, tc.input)
		require.NoError(t, err, tc.input)
		assert.Equal(t, tc.want, got, tc.input)
	}
}

func TestNativeSessionPiPathAndWrongTypes(t *testing.T) {
	piPath := filepath.Join(t.TempDir(), `a"b\c`, "pi.jsonl")
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: "pi", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: piPath},
		t3test.Row{ThreadID: "num", Ordinal: 1, UpdatedAt: "2026-01-01", Payload: `{"nativeThreadRef":{"nativeId":5}}`},
		t3test.Row{ThreadID: "obj", Ordinal: 1, UpdatedAt: "2026-01-01", Payload: `{"nativeThreadRef":{"nativeId":{}}}`},
		t3test.Row{ThreadID: "nul", Ordinal: 1, UpdatedAt: "2026-01-01", Payload: `{"nativeThreadRef":{"nativeId":null}}`},
	)
	sub := func(child, payload string) t3test.Subagent {
		return t3test.Subagent{ChildThreadID: child, Origin: "provider_native", Payload: payload}
	}
	t3test.AddSubagents(t, path,
		sub("num-driver", `{"nativeTaskRef":{"driver":5,"nativeId":"x"}}`),
		sub("null-task", `{"nativeTaskRef":{"driver":"claudeAgent","nativeId":null}}`),
		sub("num-task", `{"nativeTaskRef":{"driver":"claudeAgent","nativeId":7}}`),
		sub("obj-task", `{"nativeTaskRef":{"driver":"claudeAgent","nativeId":{}}}`),
		sub("null-driver", `{"nativeTaskRef":{"driver":null,"nativeId":"x"}}`),
		sub("other-driver", `{"nativeTaskRef":{"driver":"codex","nativeId":7}}`),
	)
	got, err := t3code.NativeSession(t.Context(), path, "pi")
	require.NoError(t, err)
	assert.Equal(t, piPath, got)
	for _, in := range []string{"num", "obj", "num-driver", "num-task", "obj-task"} {
		_, err := t3code.NativeSession(t.Context(), path, in)
		require.Error(t, err, in)
	}
	for _, in := range []string{"nul", "null-task", "null-driver", "other-driver"} {
		got, err := t3code.NativeSession(t.Context(), path, in)
		require.NoError(t, err, in)
		assert.Empty(t, got, in)
	}
}

func TestNativeSessionMissingState(t *testing.T) {
	got, err := t3code.NativeSession(t.Context(), filepath.Join(t.TempDir(), "none.sqlite"), thread)
	require.NoError(t, err)
	assert.Empty(t, got)

	// An older T3 without orchestration v2 has no tables to read.
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native})
	require.NoError(t, exec(t, path, `DROP TABLE orchestration_v2_projection_subagents`))
	require.NoError(t, exec(t, path, `DROP TABLE orchestration_v2_projection_provider_threads`))
	got, err = t3code.NativeSession(t.Context(), path, thread)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestNativeSessionMalformedJSON(t *testing.T) {
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", Payload: `{not json`})
	_, err := t3code.NativeSession(t.Context(), path, thread)
	require.Error(t, err)
}

func exec(t *testing.T, path, stmt string) error {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(t.Context(), stmt)
	return err
}
