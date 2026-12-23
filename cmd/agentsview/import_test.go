// ABOUTME: tests for the import CLI summary: refused conversations
// ABOUTME: are grouped by reason next to the error count.
package main

import (
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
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
	var err error
	require.NoError(t, os.Mkdir("takeout", 0o755))
	for _, tc := range []struct{ kind, path, html, want string }{
		{"claude-ai", claudeAIExportFile(t, 2), "", "1 new"},
		{"gemini-apps", "takeout", strings.Replace(geminiAppsCLIHTML, "Prompted&nbsp;cli prompt", "Gave feedback: Good response", 1), "1 skipped"},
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
	short := ImportConfig{Type: "claude-ai", Path: claudeAIExportFile(t, 1)}
	output := captureStderr(t, func() { err = importSessions(t.Context(), short) })
	require.ErrorContains(t, err, "import completed with 1 errors")
	assert.Contains(t, output, "import: skipping claude-ai:replace-001: shorter_export")
}

func TestAbsoluteImportPathSymlinkedWorkingDirectory(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("requires Unix working directory semantics")
	}
	root := t.TempDir()
	wd := filepath.Join(root, "real", "work")
	require.NoError(t, os.MkdirAll(wd, 0o755))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(wd, link))
	t.Chdir(link)
	t.Setenv("PWD", link)
	require.NoError(t, os.Mkdir("../exports", 0o755))
	path, err := absoluteImportPath("../exports")
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(filepath.Join(root, "real", "exports"))
	require.NoError(t, err)
	assert.Equal(t, want, filepath.Clean(path))
}

func TestAbsoluteImportPathEmpty(t *testing.T) {
	t.Parallel()
	_, err := absoluteImportPath("")
	require.Error(t, err)
}

// importEventServer answers every path import with the given server-sent events.
func importEventServer(t *testing.T, body *map[string]any, events string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.UnmarshalRead(r.Body, body))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, events)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestImportViaDaemonSendsTimeZone(t *testing.T) {
	t.Setenv("TZ", "Asia/Kolkata")
	var body map[string]any
	url := importEventServer(t, &body, "event: done\ndata: {}\n\n")
	_, err := importViaDaemon(t.Context(), url, "", ImportConfig{Type: "gemini-apps", Path: t.TempDir()}, func(importer.ImportStats) {})
	require.NoError(t, err)
	assert.Equal(t, "Asia/Kolkata", body["time_zone"])
}

func TestImportViaDaemonFailureListsRefusals(t *testing.T) {
	stats, err := json.Marshal(importer.ImportStats{Errors: 1, Refusals: []importer.ImportRefusal{{SessionID: "claude-ai:one", Reason: "shorter_export"}}})
	require.NoError(t, err)
	var body map[string]any
	url := importEventServer(t, &body, "event: progress\ndata: "+string(stats)+"\n\nevent: error\ndata: {\"error\":\"index failed\"}\n\n")
	var got importer.ImportStats
	output := captureStderr(t, func() {
		got, err = importViaDaemon(t.Context(), url, "", ImportConfig{Type: "claude-ai", Path: t.TempDir()}, func(importer.ImportStats) {})
	})
	require.ErrorContains(t, err, "index failed")
	assert.Equal(t, 1, got.Errors)
	assert.Contains(t, output, "import: skipping claude-ai:one: shorter_export")
}

func TestImportViaDaemonRefusesDevice(t *testing.T) {
	var body map[string]any
	url := importEventServer(t, &body, "event: done\ndata: {}\n\n")
	_, err := importViaDaemon(t.Context(), url, "", ImportConfig{Type: "claude-ai", Path: os.DevNull}, func(importer.ImportStats) {})
	require.ErrorContains(t, err, os.DevNull+" is not a regular file or directory")
	assert.Nil(t, body, "nothing may reach the service")
}
