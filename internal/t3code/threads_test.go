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
)

func TestNativeSession(t *testing.T) {
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native},
		t3test.Row{ThreadID: delegated, Ordinal: 1, UpdatedAt: "2026-01-03", NativeID: "first"},
		t3test.Row{ThreadID: delegated, Ordinal: 3, UpdatedAt: "2026-01-02", NativeID: "third"},
		t3test.Row{ThreadID: delegated, Ordinal: 2, UpdatedAt: "2026-01-04", NativeID: "second"},
		t3test.Row{ThreadID: "null-ordinal", NullOrdinal: true, UpdatedAt: "2026-01-05", NativeID: "unordered"},
		t3test.Row{ThreadID: "queued", NullOrdinal: true, UpdatedAt: "2026-01-05", NoNativeID: true},
		t3test.Row{ThreadID: "queued", Ordinal: 2, UpdatedAt: "2026-01-02", NativeID: "latest-run"},
		t3test.Row{ThreadID: "null-ordinal", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "ordered"},
		t3test.Row{ThreadID: "only-null", NullOrdinal: true, UpdatedAt: "2026-01-01", NativeID: "lone"},
		t3test.Row{ThreadID: "resumed", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "older"},
		t3test.Row{ThreadID: "resumed", Ordinal: 2, UpdatedAt: "2026-01-02", NoNativeID: true},
	)
	escapedLink := "https://app.t3.codes/threads/inst/thread%3Adelegated-task%3Acommand%253Amcp%253Aabc"

	for _, tc := range []struct{ input, want string }{
		{thread, native},
		{"  " + thread + " ", native},
		{"https://app.t3.codes/threads/inst/" + thread, native},
		{"https://example.com/other/a/b", ""},
		{delegated, "third"},
		{escapedLink, "third"},
		{"null-ordinal", "ordered"},
		{"queued", "latest-run"},
		{"only-null", "lone"},
		{"resumed", ""},
		{"unknown", ""},
	} {
		got, err := t3code.NativeSession(t.Context(), path, tc.input)
		require.NoError(t, err, tc.input)
		assert.Equal(t, tc.want, got, tc.input)
	}
}

func TestNativeSessionMissingState(t *testing.T) {
	got, err := t3code.NativeSession(t.Context(), filepath.Join(t.TempDir(), "none.sqlite"), thread)
	require.NoError(t, err)
	assert.Empty(t, got)

	// An older T3 without orchestration v2 has no table to read.
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native})
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DROP TABLE orchestration_v2_projection_provider_threads`)
	require.NoError(t, db.Close())
	require.NoError(t, err)
	got, err = t3code.NativeSession(t.Context(), path, thread)
	require.NoError(t, err)
	assert.Empty(t, got)
}
