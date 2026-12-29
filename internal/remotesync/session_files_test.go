package remotesync

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestRemoteSessionCompanions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	agy, claude, buddy := t.TempDir(), t.TempDir(), t.TempDir()
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentAntigravityCLI: {agy}, parser.AgentClaude: {claude}, parser.AgentCodeBuddy: {buddy},
	}}
	const id = "33333333-4444-5555-6666-777777777777"
	trajectory := filepath.Join(agy, "implicit", id+".trajectory.json")
	output := filepath.Join(claude, "project", "example", "tool-results", "batches", "result.txt")
	subagent := filepath.Join(claude, "project", "example", "subagents", "workflow", "agent-child")
	childOutput := filepath.Join(subagent, "tool-results", "batch", "logs", "output.txt")
	workspace := filepath.Join(buddy, "history", "ws")
	index := filepath.Join(workspace, "index.json")
	files := map[string]string{
		filepath.Join(agy, "implicit", id+".pb"): "encrypted-placeholder",
		trajectory: `{"trajectoryId":"sample","cascadeId":"` + id + `",
			"steps":[{"type":"CORTEX_STEP_TYPE_USER_INPUT","userInput":{"userResponse":"Explain the patch"}}],
			"generatorMetadata":[{"stepIndices":[0],"chatModel":{"model":"MODEL_PLACEHOLDER_M20","usage":{"inputTokens":"500","outputTokens":"40"}}}]}`,
		filepath.Join(claude, "project", "example.jsonl"): strings.Join([]string{
			testjsonl.ClaudeUserJSON("Run the tests", "2026-04-01T00:00:00Z"),
			testjsonl.ClaudeAssistantJSON([]map[string]any{{
				"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]string{"command": "make test"},
			}}, "2026-04-01T00:00:01Z"),
			testjsonl.ClaudeToolResultUserJSON("t1", "<persisted-output>\nFull output saved to: "+output+"\n</persisted-output>", "2026-04-01T00:00:02Z"),
		}, "\n") + "\n",
		output:              "full nested tool output",
		subagent + ".jsonl": testjsonl.ClaudeUserJSON("Check results", "2026-04-01T00:00:02Z") + "\n",
		childOutput:         "nested subagent output",
		index:               `{"conversations":[{"id":"chat","name":"Saved title","createdAt":"2026-04-01T00:00:00Z","selectedModelId":"example-model"}]}`,
		filepath.Join(workspace, "chat", "index.json"):          `{"messages":[{"id":"u1"},{"id":"a1"}]}`,
		filepath.Join(workspace, "chat", "messages", "u1.json"): `{"role":"user","message":{"content":[{"type":"text","text":"Hello"}]}}`,
		filepath.Join(workspace, "chat", "messages", "a1.json"): `{"role":"assistant","message":{"content":[{"type":"text","text":"Welcome"}]}}`,
	}
	var paths []string
	for path, body := range files {
		testkit.WriteSourceFile(t, path, body)
		paths = append(paths, path)
	}
	excluded := []string{
		filepath.Join(agy, "implicit", "oauth-token.trajectory.json"),
		filepath.Join(agy, "implicit", "unrelated.json"),
		filepath.Join(agy, "implicit", "unrelated.db"),
		filepath.Join(filepath.Dir(output), "credentials.txt"),
		filepath.Join(filepath.Dir(output), "oauth", "cache.txt"),
		filepath.Join(filepath.Dir(childOutput), "auth.json"),
		filepath.Join(claude, "project", "example", "other", "tool-results", "result.txt"),
		filepath.Join(buddy, "history", "index.json"),
		filepath.Join(workspace, "config.json"),
		filepath.Join(workspace, "chat", "other", "message.json"),
	}
	for _, path := range excluded {
		testkit.WriteSourceFile(t, path, loginMarker)
	}
	targets := resolveTargetsForTest(t, cfg)
	m, err := ServeManifest(ctx, cfg, targets)
	require.NoError(t, err)
	assert.ElementsMatch(t, paths, manifestPaths(m))
	for _, path := range excluded {
		_, err := PlanArchive(ctx, cfg, ArchiveRequest{TargetSet: targets, DeltaFiles: []string{path}})
		require.ErrorIs(t, err, ErrFileNotAllowed, path)
	}
	companions := []string{trajectory, output, childOutput, index}
	mirror := t.TempDir()
	for _, delta := range [][]string{nil, companions} {
		plan, err := PlanArchive(ctx, cfg, ArchiveRequest{TargetSet: targets, DeltaFiles: delta})
		require.NoError(t, err)
		var archive bytes.Buffer
		require.NoError(t, plan.Write(ctx, &archive))
		assert.False(t, bytes.Contains(archive.Bytes(), []byte(loginMarker)))
		entries := archiveEntries(t, archive.Bytes())
		for _, path := range companions {
			assert.Equal(t, files[path], string(entries[archiveNameForTest(t, path)]), path)
		}
		if delta == nil {
			_, err = ExtractTarStream(ctx, &archive, mirror)
			require.NoError(t, err)
		}
	}

	db := dbtest.OpenTestDB(t)
	_, err = Importer{Host: "devbox", DB: db}.ImportExtracted(ctx, targets, mirror)
	require.NoError(t, err)
	const implicit = "devbox~antigravity-cli:implicit-" + id
	messages, err := db.GetAllMessages(ctx, implicit)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "Explain the patch", messages[0].Content)
	usage, err := db.GetUsageEvents(ctx, implicit)
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.Equal(t, 500, usage[0].InputTokens)
	assert.Equal(t, 40, usage[0].OutputTokens)

	messages, err = db.GetMessages(ctx, "devbox~example", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, files[output], messages[1].ToolCalls[0].ResultContent)

	const chat = "devbox~codebuddy:chat"
	session, err := db.GetSessionFull(ctx, chat)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new("Saved title"), session.SessionName)
	assert.Equal(t, new("2026-04-01T00:00:00Z"), session.StartedAt)
	messages, err = db.GetAllMessages(ctx, chat)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "example-model", messages[1].Model)
}
