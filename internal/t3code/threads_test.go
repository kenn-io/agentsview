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
	delegated = "thread:delegated-task:command:mcp:abc"
)

func TestThreadID(t *testing.T) {
	link := "https://app.t3.codes/threads/56b46e7a-0000-0000-0000-000000000000/" + thread
	assert.True(t, t3code.IsLink(link))
	assert.Equal(t, thread, t3code.ThreadID(link))
	assert.Equal(t, thread, t3code.ThreadID("  "+thread+" "))
	assert.False(t, t3code.IsLink(thread))
	assert.False(t, t3code.IsLink("https://example.com/other/a/b"))
	escaped := "https://t3.example/threads/inst/thread%3Adelegated-task%3Acommand%253Amcp%253Aabc"
	assert.Equal(t, "thread:delegated-task:command%3Amcp%3Aabc", t3code.ThreadID(escaped))
}

func TestLatestSession(t *testing.T) {
	home := t.TempDir()
	path := t3test.Write(t, home,
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native},
		t3test.Row{ThreadID: delegated, Ordinal: 1, UpdatedAt: "2026-01-03", NativeID: "first"},
		t3test.Row{ThreadID: delegated, Ordinal: 3, UpdatedAt: "2026-01-02", NativeID: "third"},
		t3test.Row{ThreadID: delegated, Ordinal: 2, UpdatedAt: "2026-01-04", NativeID: "second"},
		t3test.Row{ThreadID: "pending", Ordinal: 1, UpdatedAt: "2026-01-01", NoNativeID: true},
		t3test.Row{ThreadID: "resumed", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "older"},
		t3test.Row{ThreadID: "resumed", Ordinal: 2, UpdatedAt: "2026-01-02", NoNativeID: true},
	)
	link := "https://app.t3.codes/threads/inst/" + thread

	for _, in := range []string{thread, link} {
		got, ok, err := t3code.LatestSession(t.Context(), path, in)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, native, got)
	}
	got, ok, err := t3code.LatestSession(t.Context(), path, delegated)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "third", got)

	for _, in := range []string{"unknown", "pending", "resumed"} {
		_, ok, err = t3code.LatestSession(t.Context(), path, in)
		require.NoError(t, err)
		assert.False(t, ok)
	}
}

func TestLatestSessionMissingState(t *testing.T) {
	_, ok, err := t3code.LatestSession(t.Context(), filepath.Join(t.TempDir(), "none.sqlite"), thread)
	require.NoError(t, err)
	assert.False(t, ok)

	// A database without the provider-threads table.
	empty := t3test.Write(t, t.TempDir())
	require.NoError(t, dropTable(empty))
	_, ok, err = t3code.LatestSession(t.Context(), empty, thread)
	require.NoError(t, err)
	assert.False(t, ok)
}

func dropTable(path string) error {
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`DROP TABLE orchestration_v2_projection_provider_threads`)
	return err
}
