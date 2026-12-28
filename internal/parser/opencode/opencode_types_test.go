package opencode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestResolveMiMoCodeSourcePrefersStorage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "storage", "session_diff", "global")
	require.NoError(t, os.MkdirAll(dir, 0o755), "mkdir")
	dbPath := filepath.Join(root, "mimocode.db")
	require.NoError(t, os.WriteFile(dbPath, []byte("x"), 0o644), "write db marker")

	src := parser.ResolveMiMoCodeSource(root)
	require.Equal(t, parser.OpenCodeSourceStorage, src.Mode, "Mode")
	require.Equal(t, filepath.Join(root, "storage", "session_diff"), src.SessionRoot)

	path := filepath.Join(dir, "ses_test.json")
	require.NoError(t, os.WriteFile(path,
		[]byte(`{"id":"ses_test","directory":"/home/user/code/my-app"}`),
		0o644))

	discovered := discoverOpenCodeFormatSessions(parser.MimoFmt, root)
	require.Len(t, discovered, 1)
	require.Equal(t, parser.AgentMiMoCode, discovered[0].Agent)

	require.Equal(t, path, findOpenCodeFormatSourceFile(t.Context(), parser.MimoFmt, root, "ses_test"))
}

func TestDiscoverOpenCodeSessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "storage", "session", "global")
	require.NoError(t, os.MkdirAll(dir, 0o755), "mkdir")
	path := filepath.Join(dir, "ses_test.json")
	data := []byte(`{"id":"ses_test","directory":"/home/user/code/my-app"}`)
	require.NoError(t, os.WriteFile(path, data, 0o644), "write session")

	got := discoverOpenCodeFormatSessions(parser.OpenCodeFmt, root)
	require.Len(t, got, 1, "len")
	require.Equal(t, path, got[0].Path, "Path")
	require.Equal(t, "my_app", got[0].Project, "Project")
	require.Equal(t, parser.AgentOpenCode, got[0].Agent, "Agent")
}

func TestDiscoverOpenCodeSessionsIgnoresNestedJSON(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "storage", "session", "global")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested"), 0o755), "mkdir")
	path := filepath.Join(dir, "ses_test.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"id":"ses_test"}`), 0o644), "write session")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nested", "meta.json"), []byte(`{"id":"meta"}`), 0o644), "write nested json")

	got := discoverOpenCodeFormatSessions(parser.OpenCodeFmt, root)
	require.Len(t, got, 1, "len")
	require.Equal(t, path, got[0].Path, "Path")
}

func TestFindOpenCodeSourceFilePrefersStorage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "storage", "session", "global", "ses_123.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "mkdir")
	require.NoError(t, os.WriteFile(path, []byte(`{"id":"ses_123"}`), 0o644), "write session")
	require.NoError(t, os.WriteFile(filepath.Join(root, "opencode.db"), []byte("x"), 0o644), "write db marker")

	got := findOpenCodeFormatSourceFile(t.Context(), parser.OpenCodeFmt, root, "ses_123")
	require.Equal(t, path, got, "FindOpenCodeSourceFile()")
}

func TestFindOpenCodeSourceFileFallsBackToSQLiteInHybridRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "storage", "session", "global"),
		0o755,
	), "mkdir session dir")
	dbPath := filepath.Join(root, "opencode.db")
	seedHybridSQLiteDB(t, dbPath, "ses_456")

	got := findOpenCodeFormatSourceFile(t.Context(), parser.OpenCodeFmt, root, "ses_456")
	want := OpenCodeSQLiteVirtualPath(dbPath, "ses_456")
	require.Equal(t, want, got, "FindOpenCodeSourceFile()")
}

// TestFindOpenCodeSourceFileReturnsEmptyWhenSessionMissing covers
// the multi-root shadowing case: an early hybrid root with an
// opencode.db file that does NOT contain the session must return
// "" so the engine's FindSourceFile loop continues to later roots
// where the session actually lives.
func TestFindOpenCodeSourceFileReturnsEmptyWhenSessionMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "storage", "session", "global"),
		0o755,
	), "mkdir session dir")
	dbPath := filepath.Join(root, "opencode.db")
	seedHybridSQLiteDB(t, dbPath, "ses_unrelated")

	got := findOpenCodeFormatSourceFile(t.Context(), parser.OpenCodeFmt, root, "ses_missing")
	assert.Empty(t, got, "FindOpenCodeSourceFile()")
}

func TestFindOpenCodeSourceFilePureSQLiteOnlyForExistingSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "opencode.db")
	seedHybridSQLiteDB(t, dbPath, "ses_present")

	got := findOpenCodeFormatSourceFile(t.Context(), parser.OpenCodeFmt, root, "ses_present")
	assert.Equal(t,
		OpenCodeSQLiteVirtualPath(dbPath, "ses_present"),
		got, "FindOpenCodeSourceFile(present)")
	got = findOpenCodeFormatSourceFile(t.Context(), parser.OpenCodeFmt, root, "ses_absent")
	assert.Empty(t, got, "FindOpenCodeSourceFile(absent)")
}

func TestParseOpenCodeSQLiteVirtualPath(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join("/tmp", "opencode.db")
	virtual := OpenCodeSQLiteVirtualPath(dbPath, "ses_123")
	gotDB, gotSessionID, ok := parser.ParseOpenCodeFormatVirtualPath(parser.OpenCodeFmt.DBName, virtual)
	require.True(t, ok, "expected virtual path to parse")
	assert.Equal(t, dbPath, gotDB, "db path")
	assert.Equal(t, "ses_123", gotSessionID, "session ID")
	hashDBPath := filepath.Join("/tmp", "opencode#dev", "opencode.db")
	hashVirtual := OpenCodeSQLiteVirtualPath(hashDBPath, "ses_456")
	gotDB, gotSessionID, ok = parser.ParseOpenCodeFormatVirtualPath(parser.OpenCodeFmt.DBName, hashVirtual)
	require.True(t, ok, "expected virtual path with # in db path to parse")
	assert.Equal(t, hashDBPath, gotDB, "db path with #")
	assert.Equal(t, "ses_456", gotSessionID, "session ID with #")
	_, _, ok = parser.ParseOpenCodeFormatVirtualPath(
		parser.OpenCodeFmt.DBName,
		"/tmp/project#dir/storage/session/global/ses_123.json",
	)
	assert.False(t, ok, "expected real storage path with # to be rejected")
}
