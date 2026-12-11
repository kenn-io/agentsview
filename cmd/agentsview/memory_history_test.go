package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	mcpserver "go.kenn.io/agentsview/internal/mcp"
	"go.kenn.io/agentsview/internal/mcpdiscovery"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	histA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	histB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

var (
	hintSessionRe  = regexp.MustCompile(`session_id "([^"]+)"`)
	hintRelationRe = regexp.MustCompile(`parent_session_id whose relationship is ([a-z]+(?: or [a-z]+)*)`)
)

func writeHistoryRollout(t *testing.T, root, stamp, key string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(root, "2026", "09", "01")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "rollout-2026-09-01T"+stamp+"-"+key+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o600))
	return path
}

func historyTurn(turnID, text, ts string) []string {
	return []string{
		testjsonl.CodexTurnContextWithIDJSON("m", turnID, ts),
		testjsonl.CodexMsgJSON("user", text, ts),
		testjsonl.CodexMsgJSON("assistant", "ok", ts),
	}
}

func historyMeta(id, ts string, extra map[string]any) string {
	return testjsonl.CodexSessionMetaWithFieldsJSON(id, "/tmp", "codex_cli_rs", ts, extra)
}

// followHint does what the compaction hint tells an agent to do. It returns
// the messages of the sessions the hint names and, separately, those it
// finds only by walking up parent_session_id, which the hint says to confirm.
func followHint(t *testing.T, agent parser.AgentType, root, sessionID, transcript string) (named, ancestors string) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	var hint bytes.Buffer
	require.NoError(t, printCompactionHistoryHint(&hint, &agenthook.SessionStartInput{
		SessionID: sessionID, TranscriptPath: transcript,
		Source: agenthook.SessionSourceCompact,
	}))
	var follow []string
	if m := hintRelationRe.FindStringSubmatch(hint.String()); m != nil {
		follow = strings.Split(m[1], " or ")
	}
	read := func(id string, into *strings.Builder) *db.Session {
		s, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, s, "hint names %s", id)
		msgs, err := database.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		for _, msg := range msgs {
			into.WriteString(msg.Content + "\n")
		}
		return s
	}
	var own, walked strings.Builder
	for _, m := range hintSessionRe.FindAllStringSubmatch(hint.String(), -1) {
		id := m[1]
		if agent == parser.AgentCodex {
			id = "codex:" + id
		}
		s := read(id, &own)
		for s.ParentSessionID != nil && slices.Contains(follow, s.RelationshipType) {
			s = read(*s.ParentSessionID, &walked)
		}
	}
	return own.String(), walked.String()
}

func TestCompactionHintReachesEarlierHistory(t *testing.T) {
	t.Run("fork", func(t *testing.T) {
		root := t.TempDir()
		decide := historyTurn("t1", "retry limit is five", "2026-09-01T10:00:01Z")
		writeHistoryRollout(t, root, "10-00-00", histA,
			append([]string{historyMeta(histA, "2026-09-01T10:00:00Z", nil)}, decide...)...)
		b := []string{historyMeta(histB, "2026-09-01T10:10:00Z", map[string]any{"forked_from_id": histA})}
		path := writeHistoryRollout(t, root, "10-10-00", histB,
			slices.Concat(b, decide, historyTurn("t2", "bravo", "2026-09-01T10:10:01Z"))...)

		own, ancestors := followHint(t, parser.AgentCodex, root, histB, path)
		assert.Contains(t, own, "bravo")
		assert.Contains(t, ancestors, "retry limit is five", "turn inherited from the fork's parent")
	})

	t.Run("revert pages", func(t *testing.T) {
		root := t.TempDir()
		const page1 = "11111111-1111-4111-8111-111111111111"
		const page2 = "22222222-2222-4222-8222-222222222222"
		writeHistoryRollout(t, root, "10-00-00", histA, append(
			[]string{historyMeta(histA, "2026-09-01T10:00:00Z", nil)},
			historyTurn("t1", "alpha", "2026-09-01T10:00:01Z")...)...)
		writeHistoryRollout(t, root, "10-10-00", histA+"_"+page1, append(
			[]string{historyMeta(histA, "2026-09-01T10:10:00Z", map[string]any{"history_base": map[string]any{"thread_id": histA}})},
			historyTurn("t2", "retry limit is five", "2026-09-01T10:10:01Z")...)...)
		path := writeHistoryRollout(t, root, "10-20-00", histA+"_"+page2, append(
			[]string{historyMeta(histA, "2026-09-01T10:20:00Z", map[string]any{"history_base": map[string]any{"thread_id": page1}})},
			historyTurn("t3", "charlie", "2026-09-01T10:20:01Z")...)...)

		own, ancestors := followHint(t, parser.AgentCodex, root, histA, path)
		assert.Contains(t, own, "charlie")
		assert.Contains(t, own+ancestors, "retry limit is five", "turn from the first revert page")
		assert.Contains(t, own+ancestors, "alpha")
	})
}

// A fork that compacted before exchanging any message stores only the system
// compaction marker, so the hint's parent lookup has to ask for system rows.
func TestCompactionHintFindsParentOfMarkerOnlyFork(t *testing.T) {
	root := t.TempDir()
	decide := historyTurn("t1", "retry limit is five", "2026-09-01T10:00:01Z")
	writeHistoryRollout(t, root, "10-00-00", histA,
		append([]string{historyMeta(histA, "2026-09-01T10:00:00Z", nil)}, decide...)...)
	meta := historyMeta(histB, "2026-09-01T10:10:00Z", map[string]any{"forked_from_id": histA})
	// Compacting is a turn of the fork's own, with no messages besides the marker.
	compact := []string{
		testjsonl.CodexTurnContextWithIDJSON("m", "t2", "2026-09-01T10:10:01Z"),
		`{"type":"compacted","timestamp":"2026-09-01T10:10:01Z","payload":{"message":"summary"}}`,
	}
	path := writeHistoryRollout(t, root, "10-10-00", histB,
		slices.Concat([]string{meta}, decide, compact)...)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	stored, err := database.GetAllMessages(t.Context(), "codex:"+histB)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.True(t, stored[0].IsSystem)

	var out bytes.Buffer
	require.NoError(t, printCompactionHistoryHint(&out, &agenthook.SessionStartInput{
		SessionID: histB, TranscriptPath: path,
		Source: agenthook.SessionSourceCompact,
	}))
	hint := out.String()
	lookup := regexp.MustCompile(`a call with only session_id(.*?) shows both`).FindStringSubmatch(hint)
	require.NotNil(t, lookup, hint)
	relations := hintRelationRe.FindStringSubmatch(hint)
	require.NotNil(t, relations, hint)

	search := searchContentTool(t, service.NewDirectBackend(database, engine))
	args := map[string]any{"session_id": histB}
	for _, arg := range regexp.MustCompile(`([a-z_]+): (true|false)`).FindAllStringSubmatch(lookup[1], -1) {
		args[arg[1]] = arg[2] == "true"
	}
	own := search(args)
	require.NotEmpty(t, own, "the hinted lookup shows no row to read the parent from")
	assert.Equal(t, "codex:"+histA, own[0].ParentSessionID)
	assert.Contains(t, strings.Split(relations[1], " or "), own[0].Relationship)

	inherited := search(map[string]any{
		"session_id": own[0].ParentSessionID, "pattern": "retry limit",
		"include_active": true, "include_one_shot": true, "include_automated": true,
	})
	require.NotEmpty(t, inherited)
	assert.Contains(t, inherited[0].Snippet, "retry limit is five")
}

type searchContentRow struct {
	Snippet         string `json:"snippet"`
	Relationship    string `json:"relationship"`
	ParentSessionID string `json:"parent_session_id"`
}

// searchContentTool serves svc over MCP and returns a caller for its
// search_content tool.
func searchContentTool(t *testing.T, svc service.SessionService) func(map[string]any) []searchContentRow {
	t.Helper()
	discovery := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- mcpserver.ServeHTTP(ctx, mcpserver.ServeOptions{Service: svc, DiscoveryDirectory: discovery}, "127.0.0.1:0")
	}()
	t.Cleanup(func() { cancel(); <-done })
	var endpoints []mcpdiscovery.Endpoint
	require.Eventually(t, func() bool {
		var err error
		endpoints, err = mcpdiscovery.List(discovery)
		return err == nil && len(endpoints) == 1
	}, 5*time.Second, 10*time.Millisecond)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoints[0].URL}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return func(args map[string]any) []searchContentRow {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: mcpserver.ToolSearchContent, Arguments: args})
		require.NoError(t, err)
		require.False(t, res.IsError, "search_content: %v", res.Content)
		raw, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var body struct {
			Matches []searchContentRow `json:"matches"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		return body.Matches
	}
}
