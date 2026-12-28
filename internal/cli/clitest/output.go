package clitest

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/tui/termtext"
)

// SyncBuffer is a mutex-guarded bytes.Buffer: the heartbeat goroutine writes
// while the test reads.
type SyncBuffer struct {
	mu  stdsync.Mutex
	buf bytes.Buffer
}

func (b *SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type CLISearchFailWriter struct{ Err error }

func (w CLISearchFailWriter) Write([]byte) (int, error) { return 0, w.Err }

func ExecuteCommand(root *cobra.Command, args ...string) (string, error) {
	_, output, err := executeCommandC(root, args...)
	return output, err
}

func executeCommandC(root *cobra.Command, args ...string) (*cobra.Command, string, error) {
	buf := new(bytes.Buffer)
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetArgs(args)

	cmd, err := root.ExecuteC()
	return cmd, buf.String(), err
}

// ObservedOutput lets concurrent fixtures wait for output produced by the
// command, rather than estimating when it reaches that stage.
type ObservedOutput struct {
	io.Writer
	Observe func([]byte)
}

func (w ObservedOutput) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.Observe(p[:n])
	return n, err
}

// WideName takes twice as many terminal cells as it has characters.
const WideName = "日本語プロジェクト"

// AssertColumnAligned checks that the value ending each row starts in the
// same terminal cell on every row.
func AssertColumnAligned(t *testing.T, out string, lastValues ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, len(lastValues), out)
	var starts []int
	for i, line := range lines {
		at := strings.LastIndex(line, lastValues[i])
		require.GreaterOrEqual(t, at, 0, out)
		starts = append(starts, termtext.DisplayWidth(line[:at]))
	}
	for _, start := range starts {
		assert.Equal(t, starts[0], start, out)
	}
}

// RequireReturns runs fn and fails the test if it has not returned within a
// hang guard. Callers configure the waits inside fn to last an hour, so fn
// returns within the guard only when the event under test, such as context
// cancellation, ends it. fn runs on another goroutine and must not call
// require.
func RequireReturns(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second): // hang guard; the event is fn returning
		require.FailNow(t, what+" did not return")
	}
}

// DataDir creates an isolated data directory, exports it via
// AGENTSVIEW_DATA_DIR for the duration of the test, and returns the path.
func DataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	return dir
}

// captureOutput redirects an os.File-backed stream (os.Stdout or os.Stderr)
// into a buffer while fn runs and returns everything written. set installs the
// pipe writer and restore returns the original stream; both are supplied by the
// thin wrappers below so callers do not repeat the pipe/copy/restore plumbing.
func captureOutput(
	t *testing.T, set func(*os.File), restore func() *os.File, fn func(),
) string {
	t.Helper()

	orig := restore()
	r, w, err := os.Pipe()
	require.NoError(t, err, "pipe")
	set(w)
	t.Cleanup(func() { set(orig) })

	var buf bytes.Buffer
	readDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(&buf, r)
		readDone <- err
	}()

	fn()

	require.NoError(t, w.Close(), "close pipe writer")
	set(orig)

	require.NoError(t, <-readDone, "read pipe")
	require.NoError(t, r.Close(), "close pipe reader")
	return buf.String()
}

// CaptureStdout returns everything fn writes to os.Stdout.
func CaptureStdout(t *testing.T, fn func()) string {
	t.Helper()
	return captureOutput(t,
		func(f *os.File) { os.Stdout = f },
		func() *os.File { return os.Stdout },
		fn,
	)
}

// CaptureStderr returns everything fn writes to os.Stderr.
func CaptureStderr(t *testing.T, fn func()) string {
	t.Helper()
	return captureOutput(t,
		func(f *os.File) { os.Stderr = f },
		func() *os.File { return os.Stderr },
		fn,
	)
}

// CaptureLogOutput redirects the standard logger into a buffer for the
// duration of the test and restores the previous writer on cleanup.
func CaptureLogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// WriteTestFile writes content to path, failing the test on error.
func WriteTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, content, 0o644), "write %s", path)
}

// RequireSymlinkOrSkip creates a symlink from link to target, skipping the test
// when the platform or filesystem does not support symlinks. The target must
// exist first: os.Symlink on Windows types the link (file vs directory) by
// statting the target at creation time, and a link created before its
// directory target exists becomes a file symlink whose directory reads later
// fail with access denied.
func RequireSymlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	_, statErr := os.Stat(target)
	require.NoError(t, statErr,
		"symlink target must exist before creating the link")
	err := os.Symlink(target, link)
	if err == nil {
		return
	}
	if errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.ENOTSUP) {
		t.Skip("symlinks not supported:", err)
	}
	require.NoError(t, err, "symlink")
}

func WriteDBConfig(t *testing.T) (string, config.Config) {
	t.Helper()
	dataDir := t.TempDir()
	return dataDir, config.Config{
		DataDir: dataDir,
		DBPath:  filepath.Join(dataDir, "sessions.db"),
	}
}

func AssertErrorContainsAll(
	t *testing.T,
	err error,
	substrings ...string,
) {
	t.Helper()
	require.Error(t, err)
	for _, substr := range substrings {
		assert.Contains(t, err.Error(), substr)
	}
}
