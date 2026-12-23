// ABOUTME: tests for the import CLI summary: refused conversations
// ABOUTME: are grouped by reason next to the error count.
package main

import (
	"archive/zip"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestFormatImportSummaryRefusalReasons(t *testing.T) {
	t.Parallel()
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
	ts.Config.Handler = srv.Handler()
	ts.Start()
	writeDaemonRuntimeForTest(t, dir, addr.IP.String(), addr.Port, "test", false)
	t.Chdir(t.TempDir())
	require.ErrorContains(t, importSessions(t.Context(), ImportConfig{Type: "bad", Path: "."}), "unknown import type: bad")
	archive := "chat.zip"
	f, err := os.Create(archive)
	require.NoError(t, err)
	z := zip.NewWriter(f)
	for name, data := range testjsonl.ChatGPTImageExport() {
		entry, err := z.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(data))
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	require.NoError(t, f.Close())
	if os.PathSeparator == '/' {
		abs, err := filepath.Abs(archive)
		require.NoError(t, err)
		for _, path := range []string{archive + "/", archive + "/.", abs + "/", abs + "/."} {
			require.ErrorContains(t, importSessions(t.Context(), ImportConfig{Type: "chatgpt", Path: path}), "cannot access")
		}
	}
	require.NoError(t, os.Mkdir("takeout", 0o755))
	for _, tc := range []struct{ kind, path, html, want string }{
		{"chatgpt", archive, "", "1 new"},
		{"gemini-apps", "takeout", strings.Replace(dbtest.GeminiAppsHTML, "Prompted&nbsp;cli prompt", "Gave feedback: Good response", 1), "1 skipped"},
	} {
		if tc.html != "" {
			require.NoError(t, os.WriteFile(filepath.Join(tc.path, "activity.html"), []byte(tc.html), 0o644))
		}
		output := captureStderr(t, func() { err = importSessions(t.Context(), ImportConfig{Type: tc.kind, Path: tc.path}) })
		if tc.want == "1 skipped" {
			require.ErrorContains(t, err, "no admissible Prompted records")
		} else {
			require.NoError(t, err)
			assert.Contains(t, output, "Rebuilding search index...")
		}
		assert.Contains(t, output, "Done: 1 processed ("+tc.want+")")
	}
}

func TestDirectImportMissingExport(t *testing.T) {
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	dir := testDataDir(t)
	err := importSessions(t.Context(), ImportConfig{Type: "chatgpt", Path: filepath.Join(dir, "missing")})
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAbsoluteImportPathEmpty(t *testing.T) {
	t.Parallel()
	_, err := absoluteImportPath("")
	require.Error(t, err)
}

func TestImportViaDaemonInvalidUTF8(t *testing.T) {
	t.Parallel()
	if os.PathSeparator != '/' {
		t.Skip("requires byte-oriented paths")
	}
	path := filepath.Join(t.TempDir(), "chat-\xff")
	require.NoError(t, os.Mkdir(path, 0o755))
	_, err := importViaDaemon(t.Context(), "", "", ImportConfig{Type: "chatgpt", Path: path}, nil)
	require.ErrorContains(t, err, "UTF-8")
}
