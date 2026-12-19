package parser

// Phase-1 Codex expansion: the two known call_id-less codex_app cross-thread
// inputs (create_thread / send_message_to_thread) must become user-visible
// rows carrying the source thread id and record kind. Other namespaces and
// malformed envelopes keep the historical skip.

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const codexAppDelegationEnvelope = "<codex_delegation>\n" +
	"  <source_thread_id>01a262e5-b656-7ea1-b3f1-ffff0815adcb</source_thread_id>\n" +
	"  <input>侧对话结论同步，供主对话接续。</input>\n" +
	"</codex_delegation>"

func codexAppTestJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func codexAppOutputRecord(namespace, name, output string) string {
	return fmt.Sprintf(`{"timestamp":"2026-12-11T04:43:49.909Z","ordinal":10,`+
		`"type":"response_item","payload":{"type":"function_call_output",`+
		`"id":"fco-1","name":%q,"namespace":%q,"output":%s}}`,
		name, namespace, string(codexAppTestJSON(output)))
}

func TestCodexAppDelegationWithoutCallIDBecomesUserInput(t *testing.T) {
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("delegation-thread", "/tmp", "user", tsEarly),
		codexAppOutputRecord("codex_app", "send_message_to_thread", codexAppDelegationEnvelope),
	)
	_, msgs := runCodexParserTest(t, "delegation.jsonl", content, false)
	require.Len(t, msgs, 1, "the delegation envelope becomes one user-visible row")
	assert.Equal(t, "侧对话结论同步，供主对话接续。", msgs[0].Content)
	assert.Equal(t, "codex_app_send_message_to_thread", msgs[0].SourceSubtype)
	assert.Equal(t, "01a262e5-b656-7ea1-b3f1-ffff0815adcb", msgs[0].SourceUUID)
}

func TestCodexAppDelegationCreateThreadAlsoProjects(t *testing.T) {
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("delegation-thread", "/tmp", "user", tsEarly),
		codexAppOutputRecord("codex_app", "create_thread", codexAppDelegationEnvelope),
	)
	_, msgs := runCodexParserTest(t, "delegation-create.jsonl", content, false)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].SourceSubtype, "create_thread")
}

func TestCodexAppDelegationNegativeCasesStaySkipped(t *testing.T) {
	t.Run("other_namespace", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("neg-ns", "/tmp", "user", tsEarly),
			codexAppOutputRecord("other_namespace", "send_message_to_thread", codexAppDelegationEnvelope),
		)
		_, msgs := runCodexParserTest(t, "neg-ns.jsonl", content, false)
		assert.Empty(t, msgs, "non-codex_app namespaces keep the historical skip")
	})
	t.Run("malformed_envelope_missing_input", func(t *testing.T) {
		broken := "<codex_delegation>\n  <source_thread_id>01a262e5</source_thread_id>\n</codex_delegation>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("neg-broken", "/tmp", "user", tsEarly),
			codexAppOutputRecord("codex_app", "send_message_to_thread", broken),
		)
		_, msgs := runCodexParserTest(t, "neg-broken.jsonl", content, false)
		assert.Empty(t, msgs, "truncated envelope keeps the historical skip")
	})
	t.Run("normal_function_output_with_call_id_unchanged", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("pos-call", "/tmp", "user", tsEarly),
			testjsonl.CodexFunctionCallWithCallIDJSON("shell", "call-1", nil, tsEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call-1", "normal result", tsLateS5),
		)
		_, msgs := runCodexParserTest(t, "pos-call.jsonl", content, false)
		require.NotEmpty(t, msgs)
		require.NotEmpty(t, msgs[len(msgs)-1].ToolCalls)
		assert.NotContains(t, msgs[len(msgs)-1].Content, "normal result",
			"normal outputs stay on the tool-result path, not user rows")
	})
}
