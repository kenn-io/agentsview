package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestWatchRestoreRefreshesChangedSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		linked  bool
		missing bool
	}{{"regular", false, false}, {"symlinked", true, false}, {"missing", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.linked {
				linked := t.TempDir()
				require.NoError(t, os.Symlink(linked, filepath.Join(root, "project")))
			}
			write := func(id string, prompts ...string) {
				t.Helper()
				b := testjsonl.NewSessionBuilder()
				for _, p := range prompts {
					b.AddClaudeUser("2024-01-01T00:00:00Z", p)
				}
				project := "project"
				if id == "control" {
					project = "control-project"
				}
				path := filepath.Join(root, project, id+".jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
			}
			write("restored", "first")
			write("control", "first")
			database := dbtest.OpenTestDB(t)
			cfg := config.Config{Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, SyncInterval: time.Second}
			for _, factory := range providers.Factories() {
				if agent := factory.Definition().Type; agent != parser.AgentClaude {
					cfg.DisabledAgents = append(cfg.DisabledAgents, agent)
				}
			}
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, DisabledAgents: cfg.DisabledAgents, Machine: "local", DisableFilesystemProjectDiscovery: true})
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
			t.Cleanup(ingestion.Stop)
			ingestion.OpenWatcherDispatch()
			ts := serveIngestionArchive(t, cfg, database, engine, ingestion)
			request := func(method, path string) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, nil)
				require.NoError(t, err)
				req.Header.Set("Origin", ts.URL)
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, http.StatusNoContent, resp.StatusCode)
			}
			request(http.MethodDelete, "/api/v1/sessions/restored")
			write("restored", "first", "second")
			write("control", "first", "second")
			count := func(id string) int {
				s, err := database.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				if s == nil {
					return 0
				}
				return s.UserMessageCount
			}
			require.Eventually(t, func() bool { return count("control") == 2 }, 20*time.Second, 100*time.Millisecond)
			_, err := ingestion.FlushChanges(t.Context())
			require.NoError(t, err)
			if tc.missing {
				require.NoError(t, os.Remove(filepath.Join(root, "project", "restored.jsonl")))
			}
			request(http.MethodPost, "/api/v1/sessions/restored/restore")
			_, err = ingestion.FlushChanges(t.Context())
			require.NoError(t, err)
			want := 2
			if tc.missing {
				want = 1
			}
			require.Equal(t, want, count("restored"))
		})
	}
}

func TestQueueRestoredSessionRejectsSourcesOutsideRoots(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	external := filepath.Join(outside, "external.jsonl")
	require.NoError(t, os.WriteFile(external, []byte("outside"), 0o600))
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	valid := filepath.Join(project, "valid.jsonl")
	require.NoError(t, os.WriteFile(valid, []byte("valid"), 0o600))
	link := filepath.Join(project, "link.jsonl")
	require.NoError(t, os.Symlink(external, link))
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	var batches []filewatch.WatchBatch
	ingestion := newDaemonIngestionDeferred(t.Context(), config.Config{}, engine, database, nil, nil)
	ingestion.watchers = &ingestionWatchers{queueRetry: func(batch filewatch.WatchBatch) { batches = append(batches, batch) }}
	for _, tc := range []struct {
		name   string
		path   string
		queued bool
	}{{"valid", valid, true}, {"outside", external, false}, {"file symlink", link, false}, {"unclean", project + string(filepath.Separator) + ".." + string(filepath.Separator) + "project" + string(filepath.Separator) + "valid.jsonl", false}, {"missing", filepath.Join(project, "missing.jsonl"), false}} {
		t.Run(tc.name, func(t *testing.T) {
			batches = nil
			dbtest.SeedSession(t, database, "restored", "project", func(s *db.Session) { s.FilePath = &tc.path })
			ingestion.QueueRestoredSession(t.Context(), "restored")
			if tc.queued {
				require.Equal(t, []filewatch.WatchBatch{{Paths: []string{tc.path}}}, batches)
			} else {
				require.Empty(t, batches)
			}
		})
	}
}

func TestQueueRestoredSessionIgnoresSharedDatabaseRows(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	container := filepath.Join(root, "state.db")
	require.NoError(t, os.WriteFile(container, []byte("synthetic"), 0o600))
	path := container + "#restored"
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	var batches []filewatch.WatchBatch
	ingestion := newDaemonIngestionDeferred(t.Context(), config.Config{}, engine, database, nil, nil)
	ingestion.watchers = &ingestionWatchers{queueRetry: func(batch filewatch.WatchBatch) { batches = append(batches, batch) }}
	dbtest.SeedSession(t, database, "hermes:restored", "project", func(s *db.Session) { s.FilePath = &path })
	ingestion.QueueRestoredSession(t.Context(), "hermes:restored")
	require.Empty(t, batches)
}
