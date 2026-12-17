package parser

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestModelSourcePiInlineAndFallback(t *testing.T) {
	_, messages := runPiParserTest(t, strings.Join([]string{
		`{"type":"session","version":3,"id":"source-session","timestamp":"2026-01-01T00:00:00Z","cwd":"/tmp/project"}`,
		`{"type":"model_change","id":"model","modelId":"model-test"}`,
		`{"type":"message","id":"a","message":{"role":"assistant","content":"fallback"}}`,
		`{"type":"message","id":"b","message":{"role":"assistant","model":"model-test","content":"inline"}}`,
	}, "\n")+"\n")
	require.Len(t, messages, 2)
	assert.Equal(t, "model-test", messages[0].Model)
	assert.Equal(t, messages[0].Model, messages[1].Model)
	assert.Equal(t, "inherited", messages[0].ModelSource)
	assert.Equal(t, "entry", messages[1].ModelSource)
}

func TestModelSourceClaudeChunkAgreement(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		models                []string
		wantModel, wantSource string
	}{
		{"single", []string{"model-a"}, "model-a", "entry"},
		{"agree", []string{"model-a", "model-a"}, "model-a", "entry"},
		{"conflict", []string{"model-a", "model-b"}, "model-b", "inherited"},
		{"last missing", []string{"model-a", ""}, "", ""},
		{"first missing", []string{"", "model-a"}, "model-a", "inherited"},
		{"synthetic", []string{"<synthetic>"}, "<synthetic>", "entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{testjsonl.ClaudeUserJSON("hello", tsEarly)}
			for i, model := range tc.models {
				lines = append(lines, fmt.Sprintf(`{"type":"assistant","uuid":"a%d","parentUuid":"%s","timestamp":"2026-01-01T00:00:01Z","message":{"id":"reply","model":%q,"content":[{"type":"text","text":"answer %d"}]}}`, i, func() string {
					if i == 0 {
						return ""
					}
					return fmt.Sprintf("a%d", i-1)
				}(), model, i))
			}
			results, err := parseClaudeSession(createTestFile(t, "models.jsonl", testjsonl.JoinJSONL(lines...)), "proj", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)
			msgs := results[0].Messages
			require.NotEmpty(t, msgs)
			assert.Equal(t, tc.wantModel, msgs[len(msgs)-1].Model)
			assert.Equal(t, tc.wantSource, msgs[len(msgs)-1].ModelSource)
			assert.Empty(t, msgs[0].ModelSource)
		})
	}
}

func TestModelSourceCodexTurnAndEverySplit(t *testing.T) {
	const uuid = "0198c0de-0000-7000-8000-00000000c0de"
	lines := []string{
		testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project", "codex_cli_rs", tsEarly),
		testjsonl.CodexTurnContextJSON("model-a", tsEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "before any task", tsEarlyS1),
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}`,
		testjsonl.CodexMsgJSON("user", "question", tsEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "no own context", tsEarlyS1),
		testjsonl.CodexTurnContextJSON("model-a", tsEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "own context", tsEarlyS5),
		testjsonl.CodexFunctionCallJSON("shell", "echo fixture", tsLate),
		`{"type":"event_msg","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"two"}}`,
		testjsonl.CodexMsgJSON("assistant", "second task carries model", tsLateS5),
	}
	_, full, err := parseCodexTestSession(t, createTestFile(t, "full.jsonl", testjsonl.JoinJSONL(lines...)), "local", false)
	require.NoError(t, err)
	require.Len(t, full, 6)
	for i, want := range []string{"inherited", "", "inherited", "turn", "turn", "inherited"} {
		assert.Equal(t, want, full[i].ModelSource, "message %d", i)
	}
	clearOrigins := func(msgs []ParsedMessage) []ParsedMessage {
		for i := range msgs {
			msgs[i].CodexOrigin = CodexMessageOrigin{}
		}
		return msgs
	}
	for split := 1; split < len(lines); split++ {
		t.Run(fmt.Sprint(split), func(t *testing.T) {
			prefix := testjsonl.JoinJSONL(lines[:split]...)
			root := t.TempDir()
			path := writeCodexProviderSessionContent(t, root, uuid, prefix)
			provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source := requireCodexProviderSource(t, provider, uuid)
			ctx := WithoutFilesystemProjectDiscovery(t.Context())
			fp, err := provider.Fingerprint(ctx, source)
			require.NoError(t, err)
			parsed, err := provider.Parse(ctx, ParseRequest{Source: source, Fingerprint: fp})
			require.NoError(t, err)
			require.Len(t, parsed.Results, 1)
			first := parsed.Results[0].Result
			provider.(*codexProvider).cursorCache = newProductionCodexCursorCache()
			appendCodexProviderContent(t, path, testjsonl.JoinJSONL(lines[split:]...))
			fp, err = provider.Fingerprint(ctx, source)
			require.NoError(t, err)
			inc, status, err := provider.ParseIncremental(ctx, IncrementalRequest{Source: source, Fingerprint: fp, SessionID: "codex:" + uuid, Offset: int64(len(prefix)), StartOrdinal: len(first.Messages), Seed: first.Checkpoint, StoredUsageTargetsExact: true})
			require.NoError(t, err)
			require.Equal(t, IncrementalApplied, status)
			assert.Equal(t, clearOrigins(append([]ParsedMessage(nil), full...)), clearOrigins(append(first.Messages, inc.Messages...)))
		})
	}
}

func TestModelSourceCodexCheckpoint(t *testing.T) {
	state := codexCursorState{model: "model-a", modelFromTurn: true, lastTaskEvent: "task_started"}
	data, err := state.MarshalBinary()
	require.NoError(t, err)
	var restored codexCursorState
	require.NoError(t, restored.UnmarshalBinary(data))
	assert.Equal(t, state, restored)
	data[0] = 11
	assert.Error(t, restored.UnmarshalBinary(data))
}

func TestModelSourcePiUsageEntry(t *testing.T) {
	msg, ok := parsePiUsageEntry(`{"type":"usage","model":"model-a","usage":{"input":1,"output":2}}`, 0, "u", "")
	require.True(t, ok)
	assert.Equal(t, "entry", msg.ModelSource)
	assert.Equal(t, RoleAssistant, msg.Role)
}

func TestModelSourceOMPInlineAndFallback(t *testing.T) {
	content := testjsonl.JoinJSONL(
		`{"type":"session","version":3,"id":"omp-source","cwd":"/workspace/project"}`,
		`{"type":"model_change","id":"model","modelId":"model-a"}`,
		`{"type":"message","id":"a","message":{"role":"assistant","content":"fallback"}}`,
		`{"type":"message","id":"b","message":{"role":"assistant","model":"model-a","content":"inline"}}`,
	)
	_, messages, err := parsePiLikeSession(t.Context(), createTestFile(t, "omp.jsonl", content), "proj", "local", AgentOMP, "omp:")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "model-a", messages[0].Model)
	assert.Equal(t, "inherited", messages[0].ModelSource)
	assert.Equal(t, "entry", messages[1].ModelSource)
}

func TestModelSourceClaudeIncrementalEmptyTail(t *testing.T) {
	lines := []string{
		`{"type":"assistant","uuid":"a1","timestamp":"2026-01-01T00:00:01Z","message":{"id":"reply","model":"model-a","content":[{"type":"text","text":"first"}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"a1","timestamp":"2026-01-01T00:00:02Z","message":{"id":"reply","model":"model-a","content":[{"type":"text","text":"second"}]}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"a2","timestamp":"2026-01-01T00:00:03Z","message":{"id":"reply","model":"","content":[{"type":"text","text":"third"}]}}`,
	}
	path := createTestFile(t, "empty-tail.jsonl", testjsonl.JoinJSONL(lines...))
	full, err := parseClaudeSession(path, "proj", "local")
	require.NoError(t, err)
	inc, _, _, err := callParseClaudeSessionFrom(path, 0, 0, "")
	require.NoError(t, err)
	require.Len(t, inc, 1)
	assert.Equal(t, full[0].Messages[0].Model, inc[0].Model)
	assert.Equal(t, full[0].Messages[0].ModelSource, inc[0].ModelSource)
}
