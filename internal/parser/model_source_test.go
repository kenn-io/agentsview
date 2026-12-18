package parser

import (
	"fmt"
	"strconv"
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
	assert.Equal(t, "model-test", messages[1].Model)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{testjsonl.ClaudeUserJSON("hello", tsEarly)}
			for i, model := range tc.models {
				parent := ""
				if i > 0 {
					parent = fmt.Sprintf("a%d", i-1)
				}
				lines = append(lines, fmt.Sprintf(`{"type":"assistant","uuid":"a%d","parentUuid":"%s","timestamp":"2026-01-01T00:00:01Z","message":{"id":"reply","model":%q,"content":[{"type":"text","text":"answer %d"}]}}`, i, parent, model, i))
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
		strings.ReplaceAll(testjsonl.CodexFunctionCallJSON("shell", "echo idless", tsEarlyS5), "call_test", "call_idless"),
		`{"type":"turn_context","payload":{"model":"model-a","turn_id":"other"}}`,
		strings.ReplaceAll(testjsonl.CodexFunctionCallJSON("shell", "echo mismatched", tsEarlyS5), "call_test", "call_mismatched"),
		testjsonl.CodexTurnContextJSON("model-a", tsEarlyS5, "one"),
		testjsonl.CodexMsgJSON("assistant", "own context", tsEarlyS5),
		testjsonl.CodexFunctionCallJSON("shell", "echo fixture", tsLate),
		`{"type":"event_msg","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"two"}}`,
		testjsonl.CodexMsgJSON("assistant", "second task carries model", tsLateS5),
		testjsonl.CodexTurnContextJSON("model-a", tsLateS5, "two"),
		testjsonl.CodexMsgJSON("assistant", "matching context before abort", tsLateS5),
		`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"two"}}`,
		testjsonl.CodexMsgJSON("assistant", "after abort without context", tsLateS5),
		testjsonl.CodexTurnContextJSON("model-a", tsLateS5, "two"),
		strings.ReplaceAll(testjsonl.CodexFunctionCallJSON("shell", "echo after abort stale context", tsLateS5), "call_test", "call_abort"),
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"two"}}`,
		testjsonl.CodexTurnContextJSON("model-a", tsLateS5, "two"),
		testjsonl.CodexMsgJSON("assistant", "matching context before restart", tsLateS5),
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"three"}}`,
		testjsonl.CodexMsgJSON("assistant", "after restart without context", tsLateS5),
		testjsonl.CodexTurnContextJSON("model-a", tsLateS5, "two"),
		strings.ReplaceAll(testjsonl.CodexFunctionCallJSON("shell", "echo after restart stale context", tsLateS5), "call_test", "call_restart"),
	}
	_, full, err := parseCodexTestSession(t, createTestFile(t, "full.jsonl", testjsonl.JoinJSONL(lines...)), "local", false)
	require.NoError(t, err)
	require.Len(t, full, 14)
	for i, want := range []string{"inherited", "", "inherited", "inherited", "inherited", "turn", "turn", "inherited", "turn", "inherited", "inherited", "turn", "inherited", "inherited"} {
		assert.Equal(t, want, full[i].ModelSource, "message %d", i)
	}
	clearOrigins := func(msgs []ParsedMessage) []ParsedMessage {
		for i := range msgs {
			msgs[i].CodexOrigin = CodexMessageOrigin{}
		}
		return msgs
	}
	for split := 1; split < len(lines); split++ {
		t.Run(strconv.Itoa(split), func(t *testing.T) {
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
	state := codexCursorState{model: "model-a", modelFromTurn: true, lastTaskEvent: "task_started", activeTurnID: "one"}
	data, err := state.MarshalBinary()
	require.NoError(t, err)
	var restored codexCursorState
	data[0] = 12
	assert.Error(t, restored.UnmarshalBinary(data))
}

func TestModelSourcePiUsageEntry(t *testing.T) {
	msg, ok := parsePiUsageEntry(`{"type":"usage","model":"model-a","usage":{"input":1,"output":2}}`, 0, "u", "")
	require.True(t, ok)
	assert.Equal(t, "entry", msg.ModelSource)
	assert.Equal(t, RoleAssistant, msg.Role)
}

func TestValidateModelSource(t *testing.T) {
	for _, tc := range []struct{ role, model, source, want string }{
		{"assistant", "m", "", ""},
		{"user", "", "", ""},
		{"assistant", "m", "entry", "entry"},
		{"assistant", "m", "turn", "turn"},
		{"assistant", "m", "inherited", "inherited"},
		{"assistant", "m", "unknown", ""},
		{"assistant", "", "entry", ""},
		{"user", "m", "entry", ""},
		{"tool", "m", "turn", ""},
	} {
		t.Run(tc.role+"/"+tc.model+"/"+tc.source, func(t *testing.T) {
			err := ValidateModelSource(tc.role, tc.model, tc.source)
			if tc.source != "" && tc.want == "" {
				require.ErrorContains(t, err, "invalid model_source")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
