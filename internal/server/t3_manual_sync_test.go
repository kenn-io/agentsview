package server_test

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	t3TestOrchestrator = "11111111-1111-4111-8111-111111111111"
	t3TestChild        = "22222222-2222-4222-8222-222222222222"
)

func TestServerTestsIgnoreInheritedT3Data(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGENTSVIEW_TEST_T3_CHILD") == "1" {
		te := newT3NoSyncServer(t)
		assertStatus(t, te.post(t, "/api/v1/sync", "{}"), http.StatusOK)
		for _, id := range []string{t3TestOrchestrator, t3TestChild} {
			session, err := te.db.GetSession(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
		}
		children, err := te.db.GetChildSessions(t.Context(), t3TestOrchestrator)
		require.NoError(t, err)
		assert.Empty(t, children)
		return
	}

	home := t.TempDir()
	t3home := filepath.Join(home, ".t3")
	statePath := filepath.Join(t3home, "userdata", "statev2.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
	dbtest.WriteT3Delegations(t, statePath, t3TestOrchestrator, map[string]dbtest.T3Delegate{
		"claude": {Driver: "claudeAgent", NativeID: t3TestChild},
	})
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestServerTestsIgnoreInheritedT3Data$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "T3CODE_HOME="+t3home, "AGENTSVIEW_TEST_T3_CHILD=1", "TMPDIR=.")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

// A daemon started with --no-sync registers no background T3 job, so every
// manual sync that ingests local sessions, normal or full, must replay the T3
// delegation links itself.
func TestManualSyncNoSyncDaemonReplaysT3Delegations(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
	}{
		{"sync", "/api/v1/sync", "{}"},
		{"resync", "/api/v1/resync", "{}"},
		{"remotes with local", "/api/v1/sync/remotes", `{"include_local":true,"full":false,"hosts":[{"host":"alpha"}]}`},
		{"remotes with local full", "/api/v1/sync/remotes", `{"include_local":true,"full":true,"hosts":[{"host":"alpha"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, orchestrator := newT3NoSyncEnv(t)
			assertStatus(t, te.post(t, tc.path, tc.body), http.StatusOK)
			children, err := te.db.GetChildSessions(t.Context(), orchestrator)
			require.NoError(t, err)
			assert.Len(t, children, 1)
		})
	}
}

// newT3NoSyncEnv serves a --no-sync daemon whose sessions exist only as
// files, so a replay finds them only after a manual sync has ingested them.
func newT3NoSyncEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	t.Setenv("T3CODE_HOME", filepath.Join(t.TempDir(), "t3"))
	statePath := config.T3StateDBPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
	dbtest.WriteT3Delegations(t, statePath, t3TestOrchestrator, map[string]dbtest.T3Delegate{
		"claude": {Driver: "claudeAgent", NativeID: t3TestChild},
	})
	return newT3NoSyncServer(t), t3TestOrchestrator
}

func newT3NoSyncServer(t *testing.T) *testEnv {
	t.Helper()
	// The sessions exist only as files, so the replay finds them only if it
	// runs after the manual sync has ingested them.
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	for _, id := range []string{t3TestOrchestrator, t3TestChild} {
		path := filepath.Join(claudeDir, "project", id+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", "hello "+id).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").
			String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	cfg := config.Config{
		Host:         "127.0.0.1",
		DataDir:      dir,
		DBPath:       filepath.Join(dir, "test.db"),
		WriteTimeout: 30 * time.Second,
		NoSync:       true,
		RemoteHosts: []config.RemoteHost{{
			Host: "alpha", Transport: config.RemoteTransportHTTP,
			URL: "http://127.0.0.1:1", Token: "secret",
		}},
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	srv := server.New(cfg, database, nil,
		server.WithBroadcaster(server.NewBroadcaster(0)),
		server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}))
	te := &testEnv{srv: srv, handler: wrapTestHandler(cfg, srv.Handler()), db: database, dataDir: dir}

	return te
}
