package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/testjsonl"
)

// useTempDir points os.TempDir at a fresh directory so a test can see what a
// request leaves behind there.
func useTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// Windows reads SystemTemp instead of TMP and TEMP when running as SYSTEM.
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "SystemTemp"} {
		t.Setenv(key, dir)
	}
	require.Equal(t, dir, os.TempDir()) //nolint:usetesting // asserts the redirect
	return dir
}

func multipartSpoolFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "multipart-") {
			names = append(names, entry.Name())
		}
	}
	return names
}

// openFilesUnder lists the files under dir that this process still holds
// open. Windows cannot remove an open file, so a handler that leaves the
// upload open leaves its spool file behind there. Linux removes it anyway, so
// read the open descriptors to catch the same leak on Linux.
func openFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	if runtime.GOOS != "linux" {
		return nil
	}
	fds, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	var open []string
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err == nil && strings.HasPrefix(target, dir+string(filepath.Separator)) {
			open = append(open, target)
		}
	}
	return open
}

// File parts larger than Huma's in-memory limit are spooled to disk. The
// routes must remove them once the request, including a streamed response,
// is done.
func TestMultipartUploadsRemoveSpooledFiles(t *testing.T) {
	t.Run("session upload", func(t *testing.T) {
		srv := testServer(t, 5*time.Second)
		dir := useTempDir(t)
		b := testjsonl.NewSessionBuilder()
		for i := range 96 {
			b.AddClaudeUser("2024-01-01T10:00:00Z", fmt.Sprintf("question %d", i))
		}
		transcript := b.String()
		require.Greater(t, len(transcript), 8<<10, "the upload must be large enough to spool to disk")
		req := importRequest(t, "/api/v1/sessions/upload?project=myproj&machine=remote",
			"upload-spool.jsonl", []byte(transcript), false)
		rec := httptest.NewRecorder()

		srv.mux.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		assert.Empty(t, multipartSpoolFiles(t, dir))
		assert.Empty(t, openFilesUnder(t, dir))
	})
	t.Run("streamed import", func(t *testing.T) {
		srv := testServer(t, 5*time.Second)
		dir := useTempDir(t)
		conversations := "[" + claudeAIUploadConv + strings.Repeat(" ", 16<<10) + "]"
		req := importRequest(t, "/api/v1/import/claude-ai", "conversations.json", []byte(conversations), true)
		rec := httptest.NewRecorder()

		srv.mux.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		require.Contains(t, rec.Body.String(), "event: done")
		assert.Empty(t, multipartSpoolFiles(t, dir))
		assert.Empty(t, openFilesUnder(t, dir))
	})
}
