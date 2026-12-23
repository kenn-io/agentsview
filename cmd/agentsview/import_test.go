// ABOUTME: tests for the import CLI summary: refused conversations
// ABOUTME: are grouped by reason next to the error count.
package main

import (
	"archive/zip"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/server"
)

func TestFormatImportSummaryRefusalReasons(t *testing.T) {
	stats := importer.ImportStats{
		Imported: 1,
		Errors:   3,
		Refusals: []importer.ImportRefusal{
			{SessionID: "chatgpt:a", Reason: importer.RefusalDiverged},
			{SessionID: "chatgpt:b", Reason: importer.RefusalTransient},
			{SessionID: "chatgpt:c", Reason: importer.RefusalDiverged},
		},
	}
	assert.Equal(t,
		"\rDone: 1 processed (1 new)\n  3 errors (2 diverged, 1 transient)\n",
		formatImportSummary(stats),
	)
	assert.Equal(t,
		"\rDone: 0 processed\n  2 errors\n",
		formatImportSummary(importer.ImportStats{Errors: 2}),
	)
}

func TestImportViaRunningDaemon(t *testing.T) {
	dir := testDataDir(t)
	ts := httptest.NewUnstartedServer(nil)
	defer ts.Close()
	addr := ts.Listener.Addr().(*net.TCPAddr)
	srv := server.New(config.Config{Host: addr.IP.String(), Port: addr.Port, DataDir: dir, InstallationID: "test"}, dbtest.OpenTestDB(t), nil)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(t.Context())) })
	t.Setenv("TZ", "Asia/Shanghai")
	handler := srv.Handler()
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/import/path" {
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Contains(t, string(body), `"time_zone":"Asia/Shanghai"`)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		handler.ServeHTTP(w, r)
	})
	ts.Start()
	writeDaemonRuntimeForTest(t, dir, addr.IP.String(), addr.Port, "test", false)
	t.Chdir(t.TempDir())
	require.ErrorContains(t, importSessions(t.Context(), ImportConfig{Type: "bad", Path: "."}), "unknown import type: bad")
	archive := "chat.zip"
	if runtime.GOOS != "windows" {
		require.NoError(t, os.MkdirAll("exports/sub", 0755))
		require.NoError(t, os.Symlink("exports/sub", "link"))
		archive = "link/../chat.zip"
	}
	f, err := os.Create(archive)
	require.NoError(t, err)
	z := zip.NewWriter(f)
	entry, err := z.Create("conversations.json")
	require.NoError(t, err)
	_, err = entry.Write([]byte(`[{"id":"chat","title":"Test","current_node":"n","mapping":{"n":{"id":"n","message":{"id":"m","create_time":1706745600,"author":{"role":"user"},"content":{"content_type":"text","parts":["Hello"]}}}}}]`))
	require.NoError(t, err)
	require.NoError(t, z.Close())
	require.NoError(t, f.Close())
	require.NoError(t, os.Mkdir("takeout", 0755))
	for _, tc := range []struct{ kind, path, html, want string }{
		{"chatgpt", archive, "", "1 new"},
		{"gemini-apps", "takeout", geminiAppsCLIHTML, "1 new"},
		{"gemini-apps", "takeout", strings.Replace(geminiAppsCLIHTML, "Prompted&nbsp;cli prompt", "Gave feedback: Good response", 1), "1 skipped"},
	} {
		if tc.html != "" {
			require.NoError(t, os.WriteFile(filepath.Join(tc.path, "activity.html"), []byte(tc.html), 0644))
		}
		output := captureStderr(t, func() { err = importSessions(t.Context(), ImportConfig{Type: tc.kind, Path: tc.path}) })
		if tc.want == "1 skipped" {
			require.ErrorContains(t, err, "no admissible Prompted records")
		} else {
			require.NoError(t, err)
		}
		if tc.kind == "chatgpt" {
			assert.Contains(t, output, "Rebuilding search index")
		}
		assert.Contains(t, output, "Done: 1 processed ("+tc.want+")")
	}
}

func TestDirectImportMissingExport(t *testing.T) {
	dir := testDataDir(t)
	err := importSessions(t.Context(), ImportConfig{Type: "chatgpt", Path: filepath.Join(dir, "missing")})
	require.ErrorIs(t, err, os.ErrNotExist)
}
