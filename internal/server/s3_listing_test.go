package server_test

import (
	"context"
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

	"go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/server"
)

// newS3ListingServer scans a local folder and an S3 root that cannot be listed.
func newS3ListingServer(t *testing.T, root string, edit func(*config.Config), opts ...server.Option) *testEnv {
	t.Helper()
	t.Setenv("AWS_S3_ENDPOINT", "invalid://example.com")
	dir := t.TempDir()
	cfg := config.Config{
		Host:         "127.0.0.1",
		DataDir:      dir,
		DBPath:       filepath.Join(dir, "test.db"),
		WriteTimeout: 30 * time.Second,
		AgentDirs:    map[parser.AgentType][]string{parser.AgentClaude: {t.TempDir(), root}},
	}
	if edit != nil {
		edit(&cfg)
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	opts = append(opts, server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}))
	srv := server.New(cfg, database, nil, opts...)
	return &testEnv{srv: srv, handler: wrapTestHandler(cfg, srv.Handler()), db: database, dataDir: dir}
}

func TestHumaLocalSyncReportsFailedS3Listing(t *testing.T) {
	const root = "s3://bucket/laptop/raw/claude"
	te := newS3ListingServer(t, root, nil)

	body := te.post(t, "/api/v1/sync", "").Body.String()
	assert.Contains(t, body, "event: error")
	assert.NotContains(t, body, "event: done")
	assert.Contains(t, body, root)
	assert.NotContains(t, body, "disabled_agents")
	assert.Contains(t, body, server.S3ListingFailedCode)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sync/status", nil)
	status := httptest.NewRecorder()
	te.handler.ServeHTTP(status, req)
	warnings := decode[struct {
		Stats struct {
			Warnings []string `json:"warnings"`
		} `json:"stats"`
	}](t, status).Stats.Warnings
	assert.Contains(t, strings.Join(warnings, " "), root)
}

func TestManualSyncReportsArchiveAndS3ListingErrors(t *testing.T) {
	const root = "s3://bucket/laptop/raw/claude"
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		t.Run(path, func(t *testing.T) {
			te := newS3ListingServer(t, root, func(c *config.Config) {
				c.NoSync = true
				c.ArchiveSources = []config.ArchiveSource{{Name: "missing", Directory: filepath.Join(c.DataDir, "missing")}}
			})
			body := te.post(t, path, "").Body.String()
			assert.Contains(t, body, "event: error")
			assert.Contains(t, body, "missing")
			assert.Contains(t, body, root)
			assert.Contains(t, body, "unsupported S3 endpoint scheme")
		})
	}
}

type readyWatcher struct{ server.IngestionFreshness }

func (readyWatcher) Pending() bool { return true }

func (readyWatcher) FlushChanges(context.Context) (bool, error) { return true, nil }

func TestWatcherFlushWithS3(t *testing.T) {
	te := newS3ListingServer(t, "s3://bucket/sessions", nil, server.WithIngestionFreshness(readyWatcher{}))
	body := te.post(t, "/api/v1/sync?changes_only=true", "").Body.String()
	require.Contains(t, body, server.S3ListingFailedCode)
}

func TestHumaLocalSyncKeepsProviderWarningsWithFailedS3Listing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	const root = "s3://bucket/laptop/raw/claude"
	deniedRoot := t.TempDir()
	require.NoError(t, os.Chmod(deniedRoot, 0o000))
	t.Cleanup(func() { _ = os.Chmod(deniedRoot, 0o755) })
	te := newS3ListingServer(t, root, func(c *config.Config) {
		c.AgentDirs[parser.AgentAmp] = []string{deniedRoot}
	})

	body := te.post(t, "/api/v1/sync", "").Body.String()
	assert.Contains(t, body, "event: error")
	assert.Contains(t, body, server.S3ListingFailedCode)
	assert.Contains(t, body, root)
	assert.Contains(t, body, deniedRoot)
	assert.Contains(t, body, "disabled_agents")
	assert.Equal(t, 1, strings.Count(body, root))
}
