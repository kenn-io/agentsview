package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Each agent notes in its own way which source files a sync has seen, so a
// change made while the session was in Trash is not found again by itself.
func TestWatchRestoreRefreshesFileBasedAgents(t *testing.T) {
	const at = "2026-01-01T00:00:00Z"
	const uuid = "0198c0de-0000-7000-8000-00000000%04d"
	pi := func(id string) string {
		return fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":%q,"cwd":"/workspace/app"}`+"\n", id, at)
	}
	piPrompt := func(_ string, i int) string {
		return fmt.Sprintf(`{"type":"message","id":"m%d","timestamp":%q,"message":{"role":"user","content":[{"type":"text","text":"prompt %d"}]}}`+"\n", i, at, i)
	}
	for _, tc := range []struct {
		agent        parser.AgentType
		path, prefix string // both take the raw session ID
		header       func(id string) string
		prompt       func(id string, i int) string
	}{
		{
			agent: parser.AgentCodex, path: "2026/01/01/rollout-2026-01-01T00-00-00-%s.jsonl", prefix: "codex:%s",
			header: func(id string) string {
				return testjsonl.CodexSessionMetaJSON(id, "/workspace/app", "user", at) + "\n"
			},
			prompt: func(_ string, i int) string {
				return testjsonl.CodexMsgJSON("user", fmt.Sprintf("prompt %d", i), at) + "\n"
			},
		},
		{agent: parser.AgentPi, path: "encoded-cwd/%s.jsonl", prefix: "pi:%s", header: pi, prompt: piPrompt},
		{agent: parser.AgentOpenClaw, path: "main/sessions/%s.jsonl", prefix: "openclaw:main:%s", header: pi, prompt: piPrompt},
		{
			agent: parser.AgentGemini, path: "tmp/abcdef1234567890/chats/session-%s.jsonl", prefix: "gemini:%s",
			header: func(id string) string {
				return fmt.Sprintf(`{"sessionId":%q,"projectHash":"abcdef1234567890","startTime":%q,"kind":"main"}`+"\n", id, at)
			},
			prompt: func(_ string, i int) string {
				return fmt.Sprintf(`{"id":"m%d","type":"user","content":[{"text":"prompt %d"}]}`+"\n", i, i)
			},
		},
		{
			agent: parser.AgentQwen, path: "project/chats/%s.jsonl", prefix: "qwen:%s",
			header: func(string) string { return "" },
			prompt: func(id string, i int) string {
				return fmt.Sprintf(`{"uuid":"u%d","sessionId":%q,"timestamp":%q,"type":"user","cwd":"/workspace/app","message":{"role":"user","parts":[{"text":"prompt %d"}]}}`+"\n", i, id, at, i)
			},
		},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			restored, control := fmt.Sprintf(uuid, 1), fmt.Sprintf(uuid, 2)
			write := func(id string, prompts int) {
				t.Helper()
				var b strings.Builder
				b.WriteString(tc.header(id))
				for i := range prompts {
					b.WriteString(tc.prompt(id, i))
				}
				path := filepath.Join(root, filepath.FromSlash(fmt.Sprintf(tc.path, id)))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
			}
			write(restored, 1)
			write(control, 1)
			database := dbtest.OpenTestDB(t)
			cfg := config.Config{Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, SyncInterval: time.Second}
			for _, factory := range providers.Factories() {
				if agent := factory.Definition().Type; agent != tc.agent {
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
			count := func(id string) int {
				t.Helper()
				messages, err := database.GetAllMessages(t.Context(), fmt.Sprintf(tc.prefix, id))
				require.NoError(t, err)
				return len(messages)
			}
			require.Equal(t, 1, count(restored))
			url := "/api/v1/sessions/" + fmt.Sprintf(tc.prefix, restored)
			request(http.MethodDelete, url)
			write(restored, 2)
			write(control, 2)
			require.Eventually(t, func() bool { return count(control) == 2 }, 20*time.Second, 100*time.Millisecond)
			_, err := ingestion.FlushChanges(t.Context())
			require.NoError(t, err)

			request(http.MethodPost, url+"/restore")
			_, err = ingestion.FlushChanges(t.Context())
			require.NoError(t, err)
			require.Equal(t, 2, count(restored))
		})
	}
}
