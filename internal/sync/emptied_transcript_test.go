package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestEmptiedTranscript(t *testing.T) {
	t.Parallel()
	const id = forkReviewChild
	const ts = forkReviewTime
	const claudePath = "project/" + id + ".jsonl"
	const codexPath = "rollout-2026-09-01T11-00-00-" + id + ".jsonl"
	claude := testjsonl.JoinJSONL(testjsonl.ClaudeEntryJSON("user", "old", ts, "u1", ""))
	meta := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/work/project", "user", ts))
	codex := meta + testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "old", ts))
	gemini := func(messages ...map[string]any) string {
		return testjsonl.GeminiSessionJSON(id, "abcdef1234567890", ts, ts, messages)
	}
	summary := func(text string) string {
		return testjsonl.JoinJSONL(`{"type":"summary","summary":"` + text + `","leafUuid":"u1"}`)
	}
	for _, tc := range []struct {
		name                   string
		agent                  parser.AgentType
		path, initial, damaged string
		fullFirst              bool
	}{
		{"Claude empty", parser.AgentClaude, claudePath, claude, "", false},
		{"Claude rebuild first", parser.AgentClaude, claudePath, claude, "", true},
		{"Claude short summary", parser.AgentClaude, claudePath, claude, summary("brief"), false},
		{"Claude long summary", parser.AgentClaude, claudePath, claude, summary(strings.Repeat("x", len(claude))), false},
		{"Codex empty", parser.AgentCodex, codexPath, codex, "", false},
		{"Codex rebuild first", parser.AgentCodex, codexPath, codex, "", true},
		{"Codex headerless refill", parser.AgentCodex, codexPath, codex, "", false},
		{"Codex header", parser.AgentCodex, codexPath, codex, meta, false},
		{"Gemini empty list", parser.AgentGemini, "tmp/abcdef1234567890/chats/session-001.json", gemini(testjsonl.GeminiUserMsg("m1", ts, "old")), gemini([]map[string]any{}...), false},
		{"Qwen empty", parser.AgentQwen, "project/chats/" + id + ".jsonl", testjsonl.JoinJSONL(`{"uuid":"u1","sessionId":"` + id + `","timestamp":"` + ts + `","type":"user","message":{"role":"user","parts":[{"text":"old"}]}}`), "", false},
		{"Pi header", parser.AgentPi, "", "", "", false},
		{"OMP header", parser.AgentOMP, "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			dirs := map[parser.AgentType][]string{tc.agent: {root}}
			path := filepath.Join(root, tc.path)
			sid := string(tc.agent) + ":" + id
			if tc.agent == parser.AgentClaude {
				sid = id
			}
			if tc.path == "" {
				path = writePiCopy(t, root, id, 1)
			} else {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(tc.initial), 0o600))
			}
			d := openTestDB(t)
			e := NewEngine(ctx, d, EngineConfig{AgentDirs: dirs, Machine: "local", DisableFilesystemProjectDiscovery: true})
			t.Cleanup(e.Close)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			before, err := d.GetAllMessages(ctx, sid)
			require.NoError(t, err)
			require.Len(t, before, 1)
			_, err = d.PinMessage(ctx, sid, before[0].ID, new("saved"))
			require.NoError(t, err)
			_, err = d.StarSession(ctx, sid)
			require.NoError(t, err)
			require.NoError(t, d.RenameSession(ctx, sid, new("My chat")))
			check := func() {
				t.Helper()
				session, err := d.GetSessionFull(ctx, sid)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, 1, session.MessageCount)
				assert.Equal(t, new("My chat"), session.DisplayName)
				msgs, err := d.GetAllMessages(ctx, sid)
				require.NoError(t, err)
				require.Len(t, msgs, 1)
				assert.Equal(t, before[0].Content, msgs[0].Content)
				pins, err := d.ListPinnedMessages(ctx, sid, "")
				require.NoError(t, err)
				require.Len(t, pins, 1)
				assert.Equal(t, new("saved"), pins[0].Note)
				stars, err := d.ListStarredSessionIDs(ctx)
				require.NoError(t, err)
				assert.Equal(t, []string{sid}, stars)
				var count int
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&count))
				assert.Equal(t, 1, count)
			}
			if tc.path == "" {
				writePiCopy(t, root, id, 0)
			} else {
				require.NoError(t, os.WriteFile(path, []byte(tc.damaged), 0o600))
			}
			if !tc.fullFirst {
				e.SyncPaths([]string{path})
				check()
			}
			stats := e.ResyncAll(ctx, nil)
			require.False(t, stats.Aborted, "%v", stats.Warnings)
			check()
			if tc.damaged != "" || (tc.agent != parser.AgentClaude && tc.agent != parser.AgentCodex) {
				return
			}
			// End the first new line at the old offset so a stale append would succeed.
			refill := strings.Replace(tc.initial, "old", "new", 1)
			if tc.name == "Codex headerless refill" {
				refill = strings.TrimPrefix(refill, meta)
			}
			if tc.agent == parser.AgentClaude {
				refill += testjsonl.JoinJSONL(testjsonl.ClaudeEntryJSON("assistant", "reply", ts, "a1", "u1"))
			} else {
				refill += testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "reply", ts))
			}
			require.NoError(t, os.WriteFile(path, []byte(refill), 0o600))
			e.SyncPaths([]string{path})
			msgs, err := d.GetAllMessages(ctx, sid)
			require.NoError(t, err)
			require.Len(t, msgs, 2)
			assert.Equal(t, "new", msgs[0].Content)
			assert.Equal(t, "reply", msgs[1].Content)
		})
	}
}

func TestCodexForkEmptiedTranscript(t *testing.T) {
	t.Parallel()
	e, d, child, parent, meta := forkReviewEngine(t, 1<<30, parser.AgentCodex)
	replay := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent", forkReviewTime), testjsonl.CodexMsgJSON("user", "parent prompt", forkReviewTime))
	own := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", forkReviewTime), testjsonl.CodexMsgJSON("user", "child prompt", forkReviewTime))
	header := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime))
	require.NoError(t, os.WriteFile(parent, []byte(header+replay), 0o600))
	for _, content := range []string{meta + replay + own, meta + strings.Repeat(" ", 2000), meta, ""} {
		require.NoError(t, os.WriteFile(child, []byte(content), 0o600))
		e.SyncAll(t.Context(), nil)
		msgs, err := d.GetAllMessages(t.Context(), "codex:"+forkReviewChild)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		assert.Equal(t, "child prompt", msgs[0].Content)
	}
}
