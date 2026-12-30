// Package testkit holds fixtures for parser tests. It does not import the
// parser package, so tests inside that package can use it too.
package testkit

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/consolewindow"
)

// ProtoField is one field of a hand-built protobuf payload: a varint,
// length-delimited bytes, or a nested message.
type ProtoField struct {
	Num    int
	Wire   int
	Varint uint64
	Bytes  []byte
}

func EncodeVarint(v uint64) []byte {
	buf := make([]byte, binary.MaxVarintLen64)
	n := binary.PutUvarint(buf, v)
	return buf[:n]
}

func MustExec(
	t *testing.T, db *sql.DB, q string, args ...any,
) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), q, args...)
	require.NoError(t, err, "exec %q", q)
}

func MustJSONString(tb testing.TB, value string) string {
	tb.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(tb, err)
	return string(encoded)
}

func Load(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "testdata", name)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

type cancelOnErrCheckContext struct {
	context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	remaining int
}

func NewCancelOnErrCheckContext(
	t *testing.T, checks int,
) context.Context {
	t.Helper()
	base, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &cancelOnErrCheckContext{
		Context: base, cancel: cancel, remaining: checks,
	}
}

func (ctx *cancelOnErrCheckContext) Err() error {
	ctx.mu.Lock()
	if ctx.remaining > 0 {
		ctx.remaining--
		if ctx.remaining == 0 {
			ctx.cancel()
		}
	}
	ctx.mu.Unlock()
	return ctx.Context.Err()
}

// WriteTree creates a temporary directory and populates
// it with the given relative file paths and contents.
func WriteTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		fullPath := filepath.Join(dir, path)

		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755),
			"mkdir %s", filepath.Dir(fullPath))
		require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o644),
			"write %s", fullPath)
	}
}

func SymlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

type FailingInfoDirEntry struct {
	Entry string
	Err   error
}

func (entry FailingInfoDirEntry) Name() string { return entry.Entry }

func (FailingInfoDirEntry) IsDir() bool { return false }

func (FailingInfoDirEntry) Type() os.FileMode { return 0 }

func (entry FailingInfoDirEntry) Info() (os.FileInfo, error) { return nil, entry.Err }

func WriteSourceFile(tb testing.TB, path, content string) {
	tb.Helper()

	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(tb, os.WriteFile(path, []byte(content), 0o644))
}

func AssertEq[T comparable](t *testing.T, name string, got, want T) {
	t.Helper()
	assert.Equal(t, want, got, name)
}

func CreateFile(
	t *testing.T, name, content string,
) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoErrorf(t, os.WriteFile(path, []byte(content), 0o644), "create %s", name)
	return path
}

// NewWorktreeContainer builds a worktree container holding one linked
// worktree of my-project, the layout a deleted worktree's siblings reveal.
func NewWorktreeContainer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mainRepo := filepath.Join(root, "my-project")
	worktreeGitDir := filepath.Join(mainRepo, ".git", "worktrees", "other-branch")
	MustMkdirAll(t, worktreeGitDir)
	container := filepath.Join(root, "worktrees", "my-project")
	sibling := filepath.Join(container, "other-branch")
	MustMkdirAll(t, sibling)
	MustWriteFile(t, filepath.Join(sibling, ".git"), "gitdir: "+worktreeGitDir+"\n")
	MustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"), "../..\n")
	return container
}

func MustMkdirAll(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o755), "MkdirAll(%q)", path)
}

func MustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644),
		"WriteFile(%q)", path)
}

func SkipIfNoGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available on PATH: %v", err)
	}
}

func GitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := consolewindow.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
}

var sharedParserFixtureRoots = struct {
	sync.Mutex
	paths []string
}{}

// RunWithSharedDir runs the tests of a package with a directory for fixtures
// that several tests read, and pins time.Local when a test asked for it. Call it
// from TestMain.
func RunWithSharedDir(m *testing.M) int {
	testutil.PinZone()
	var err error
	SharedDir, err = os.MkdirTemp("", "agentsview-parser-fixtures-*")
	if err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(SharedDir)
	cleanupSharedParserFixtureRoots()
	return code
}

var SharedDir string

func RegisterSharedRoot(path string) {
	sharedParserFixtureRoots.Lock()
	defer sharedParserFixtureRoots.Unlock()
	sharedParserFixtureRoots.paths = append(sharedParserFixtureRoots.paths, path)
}

func cleanupSharedParserFixtureRoots() {
	sharedParserFixtureRoots.Lock()
	paths := append([]string(nil), sharedParserFixtureRoots.paths...)
	sharedParserFixtureRoots.Unlock()

	for _, path := range paths {
		_ = os.RemoveAll(path)
	}
}

func CopyShared(
	t *testing.T,
	srcPath string,
	relPath string,
) (string, string) {
	t.Helper()

	root := t.TempDir()
	dstPath := filepath.Join(root, relPath)
	raw, err := os.ReadFile(srcPath)
	require.NoError(t, err, "read shared fixture file %s", srcPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dstPath), 0o755),
		"mkdir shared fixture copy")
	require.NoError(t, os.WriteFile(dstPath, raw, 0o644),
		"copy shared fixture file %s", dstPath)
	return root, dstPath
}

func CanonicalPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return canonical
}

func Itoa(i int) string {
	return string(rune('0' + i))
}

func WriteTestSkill(t *testing.T, folder, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "skills", folder)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "SKILL.md")
	content := "---\nname: " + name + "\ndescription: Test skill\n---\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func QuoteJSON(t *testing.T, s string) string {
	t.Helper()
	return strconv.Quote(s)
}

// WALWithFrames is placeholder WAL content larger than the 32-byte
// WAL header. Composite-mtime fingerprints ignore WAL siblings at or under
// header size (readers create those empty), so tests that expect a WAL write
// to count need content past the header.
var WALWithFrames = strings.Repeat("w", 4096)

// BlockSQLiteSharedMemory makes the directory of dbPath read-only, so SQLite
// cannot create the -wal and -shm files it needs to read a WAL database. The
// broken link in place of -shm keeps that true for a test run as root.
func BlockSQLiteSharedMemory(t *testing.T, dbPath string) {
	t.Helper()
	dir := filepath.Dir(dbPath)
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing", "shm"), dbPath+"-shm"))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o755)) })
}

func WriteStatDigestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

const TimeEarly = "2024-01-01T10:00:00Z"

const TimeEarlyS1 = "2024-01-01T10:00:01Z"

const TimeEarlyS5 = "2024-01-01T10:00:05Z"

const TimeLate = "2024-01-01T10:01:00Z"

const TimeLateS5 = "2024-01-01T10:01:05Z"

func GenerateLargeString(size int) string {
	return strings.Repeat("x", size)
}

func AssertMessageCount(t *testing.T, count, want int) {
	t.Helper()
	require.Equal(t, want, count, "message count")
}

func AssertTimestamp(t *testing.T, got time.Time, want time.Time) {
	t.Helper()
	assert.True(t, got.Equal(want), "timestamp = %v, want %v", got, want)
}

func AssertZeroTimestamp(
	t *testing.T, ts time.Time, label string,
) {
	t.Helper()
	assert.True(t, ts.IsZero(), "%s = %v, want zero", label, ts)
}

// CaptureLog redirects log output to a buffer for the
// duration of the test and restores it on cleanup.
func CaptureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func AssertLogContains(
	t *testing.T, buf *bytes.Buffer, substrs ...string,
) {
	t.Helper()
	got := buf.String()
	for _, s := range substrs {
		assert.Contains(t, got, s, "log missing substring %q", s)
	}
}

func AssertLogNotContains(
	t *testing.T, buf *bytes.Buffer, substrs ...string,
) {
	t.Helper()
	got := buf.String()
	for _, s := range substrs {
		assert.NotContains(t, got, s, "log should not contain substring %q", s)
	}
}

func AssertToolCallField(t *testing.T, i int, field, got, want string) {
	t.Helper()
	assert.Equal(t, want, got, "tool_calls[%d].%s", i, field)
}

// MustWriteJSON marshalls v and writes it to path.
func MustWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o644))
}

// LockDir creates dir and makes it unreadable until the test ends. It skips the
// test where that is not possible.
func LockDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that this user cannot read")
	}
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
}
