package visualstudio

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func TestVisualStudioCopilotRejectsDamagedConversationIDDuringDiscovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "20260612T194439_11111111_VSGitHubCopilot_traces.jsonl")
	raw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83d"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"First\"}]}]"}}]},` +
		`{"traceId":"t2","spanId":"s2","name":"chat gpt-4","startTimeUnixNano":"1700000002000000000","endTimeUnixNano":"1700000003000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-clean"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Clean\"}]}]"}}]}` +
		`]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(raw), 0o644))

	_, err := VisualStudioCopilotFileConversationIDs(tracePath)
	require.ErrorIs(t, err, errVSCopilotDamagedID)

	err = vsCopilotDiscoverEach(t.Context(), dir, func(sourceset.MultiSessionMatch) error {
		return nil
	})
	require.ErrorIs(t, err, errVSCopilotDamagedID)
}

func TestVisualStudioCopilotIsolatesDamagedOutputMessageToolCallID(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "single-escaped outer surrogate",
			raw: `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-1"}},` +
				`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask 1\"}]}]"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\ud83d\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-\ud83e\",\"name\":\"write\",\"arguments\":{}}]}]"}}` +
				`]}]}]}]}` + "\n",
		},
		{
			name: "double-escaped inner surrogate",
			raw: `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-1"}},` +
				`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask 1\"}]}]"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\\ud83d\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-\\ud83e\",\"name\":\"write\",\"arguments\":{}}]}]"}}` +
				`]}]}]}]}` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			trace1 := filepath.Join(dir, "20260612T194439_11111111_VSGitHubCopilot_traces.jsonl")
			trace2 := filepath.Join(dir, "20260612T194440_22222222_VSGitHubCopilot_traces.jsonl")
			require.NoError(t, os.WriteFile(trace1, []byte(tc.raw), 0o644))
			cleanRaw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t2","spanId":"s2","name":"chat gpt-4","startTimeUnixNano":"1700000002000000000","endTimeUnixNano":"1700000003000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-other"}},` +
				`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Other ask\"}]}]"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"Other reply\"}]}]"}}` +
				`]}]}]}]}` + "\n"
			require.NoError(t, os.WriteFile(trace2, []byte(cleanRaw), 0o644))

			// Sibling conversation must archive cleanly despite the damaged span.
			otherSess, otherMsgs, err := parseVisualStudioCopilotConversation(t.Context(), trace2, "conv-other", "proj", "local")
			require.NoError(t, err)
			require.NotNil(t, otherSess)
			require.Len(t, otherMsgs, 2)
			assert.Equal(t, "Other reply", otherMsgs[1].Content)

			// Damaged conversation must fail rather than silently dropping the reply.
			_, _, err = parseVisualStudioCopilotConversation(t.Context(), trace1, "conv-1", "proj", "local")
			require.ErrorIs(t, err, errVSCopilotDamagedID)
		})
	}

	// Damaged text inside gen_ai.output.messages with a valid tool_call ID
	// must still recover cleanly.
	tracePath := filepath.Join(t.TempDir(), "copilot-ok.jsonl")
	rawOK := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-ok"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"hello \ud83d\"}]}]"}},` +
		`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"reply \ud83e\"},{\"type\":\"tool_call\",\"id\":\"call-1\",\"name\":\"read\",\"arguments\":{}}]}]"}}` +
		`]}]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(rawOK), 0o644))
	sess, msgs, err := parseVisualStudioCopilotConversation(t.Context(), tracePath, "conv-ok", "proj", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotEmpty(t, msgs)
	assert.Contains(t, msgs[len(msgs)-1].Content, "\ufffd")
	require.Len(t, msgs[len(msgs)-1].ToolCalls, 1)
	assert.Equal(t, "call-1", msgs[len(msgs)-1].ToolCalls[0].ToolUseID)
}

func TestVisualStudioCopilotCachedSyncDoesNotCollapseDamagedEmbeddedToolIDs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "20260612T194439_11111111_VSGitHubCopilot_traces.jsonl")
	raw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-raw"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask\"}]}]"}},` +
		`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-` + "\xff" + `\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-` + "\xfe" + `\",\"name\":\"write\",\"arguments\":{}}]}]"}}` +
		`]}]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(raw), 0o644))

	ctx, closeCache, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, closeCache()) }()

	var matches []sourceset.MultiSessionMatch
	err = vsCopilotDiscoverEach(ctx, dir, func(m sourceset.MultiSessionMatch) error {
		matches = append(matches, m)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, matches, 1)

	_, err = vsCopilotParseMemberContext(ctx, sourceset.MultiSessionSource{
		Root:      dir,
		Container: matches[0].Container,
		MemberID:  matches[0].MemberID,
	}, parser.ParseRequest{Machine: "local"})
	require.ErrorIs(t, err, errVSCopilotDamagedID)
}

func TestVisualStudioCopilotContainerParseIsolatesDamagedSpanIDToAffectedConversation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "20260612T194439_11111111_VSGitHubCopilot_traces.jsonl")
	raw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s-\ud83d","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-bad"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Bad ask\"}]}]"}}` +
		`]},` +
		`{"traceId":"t2","spanId":"s2","name":"chat gpt-4","startTimeUnixNano":"1700000002000000000","endTimeUnixNano":"1700000003000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-good"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Good ask\"}]}]"}},` +
		`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"Good reply\"}]}]"}}` +
		`]}]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(raw), 0o644))

	outcome, err := vsCopilotParseContainerOutcome(t.Context(), sourceset.MultiSessionSource{
		Root:      dir,
		Container: tracePath,
	}, parser.ParseRequest{Machine: "local"})
	require.NoError(t, err)
	assert.False(t, outcome.ResultSetComplete)
	require.Len(t, outcome.SourceErrors, 1)
	assert.Equal(t, "visualstudio-copilot:conv-bad", outcome.SourceErrors[0].SessionID)
	require.ErrorIs(t, outcome.SourceErrors[0].Err, errVSCopilotDamagedID)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "visualstudio-copilot:conv-good", outcome.Results[0].Result.Session.ID)
	require.Len(t, outcome.Results[0].Result.Messages, 2)
	assert.Equal(t, "Good reply", outcome.Results[0].Result.Messages[1].Content)
}

func TestVisualStudioCopilotMixedSurrogateEscapesDoNotSynthesizeValidIDs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	convID := "aaaaaaaa-1111-4111-8111-111111111111"
	tracePath := filepath.Join(dir, "mixed_VSGitHubCopilot_traces.jsonl")
	// Outer JSON string contains mixed outer/inner surrogate escapes:
	//   c-\ud83d\\ude00  (outer lone high surrogate + inner \ude00)
	//   c-\\ud83d\ude00  (inner \ud83d + outer lone low surrogate)
	// Neither may unescape into a synthetic valid surrogate pair.
	embeddedA := `"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\ud83d\\ude00\",\"name\":\"read\",\"arguments\":{}}]}]"`
	embeddedB := `"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\\ud83d\ude00\",\"name\":\"write\",\"arguments\":{}}]}]"`
	line := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convID + `"}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask\"}]}]"}},{"key":"gen_ai.output.messages","value":{"stringValue":` + embeddedA + `}}]},` +
		`{"traceId":"t1","spanId":"s2","name":"chat gpt-5.5","startTimeUnixNano":"1781293620000000000","endTimeUnixNano":"1781293630000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convID + `"}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.output.messages","value":{"stringValue":` + embeddedB + `}}]}` +
		`]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(line), 0o644))

	// Direct conversation parse must reject both damaged embedded tool-call
	// payloads rather than synthesizing emoji IDs or silently dropping replies.
	_, _, err := parseVisualStudioCopilotConversation(t.Context(), tracePath, convID, "proj", "local")
	require.ErrorIs(t, err, errVSCopilotDamagedID)

	// Container parse must isolate the failure as a per-session SourceError.
	outcome, err := vsCopilotParseContainerOutcome(t.Context(), sourceset.MultiSessionSource{
		Root:      dir,
		Container: tracePath,
	}, parser.ParseRequest{Machine: "local"})
	require.NoError(t, err)
	assert.False(t, outcome.ResultSetComplete)
	require.Len(t, outcome.SourceErrors, 1)
	require.ErrorIs(t, outcome.SourceErrors[0].Err, errVSCopilotDamagedID)
	assert.Empty(t, outcome.Results)
}

func TestWriteVisualStudioCopilotConversationJSONLPreservesRawInvalidUTF8IDs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	convA := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	tracePath := filepath.Join(dir, "export_VSGitHubCopilot_traces.jsonl")

	// Multi-conversation OTLP line so filtering rewrites the spans array.
	// Conversation A has two distinct raw invalid UTF-8 tool IDs (0xff and 0xfe).
	line := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convA + `"}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask A\"}]}]"}},{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-` + "\xff" + `\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-` + "\xfe" + `\",\"name\":\"write\",\"arguments\":{}}]}]"}}]},` +
		`{"traceId":"t2","spanId":"s2","name":"chat gpt-5.5","startTimeUnixNano":"1781293620000000000","endTimeUnixNano":"1781293630000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convB + `"}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"other\"}]}]"}}]}` +
		`]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(line), 0o644))

	var buf bytes.Buffer
	require.NoError(t, WriteVisualStudioCopilotConversationJSONL(&buf, tracePath, convA))
	exported := buf.Bytes()
	assert.True(t, bytes.Contains(exported, []byte("c-\xff")))
	assert.True(t, bytes.Contains(exported, []byte("c-\xfe")))
	assert.NotContains(t, string(exported), convB)

	// Parsing the filtered export must reject the damaged tool calls rather
	// than collapsing them to c-\ufffd or silently dropping the reply.
	exportedPath := filepath.Join(t.TempDir(), "filtered_VSGitHubCopilot_traces.jsonl")
	require.NoError(t, os.WriteFile(exportedPath, exported, 0o644))
	_, _, err := parseVisualStudioCopilotConversation(t.Context(), exportedPath, convA, "proj", "local")
	require.ErrorIs(t, err, errVSCopilotDamagedID)
}

func TestWriteVisualStudioCopilotConversationJSONLRejectsDuplicateContainerMembers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	convA := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	spanA := `{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convA + `"}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask A\"}]}]"}}]}`
	spanB := `{"traceId":"t2","spanId":"s2","name":"chat gpt-5.5","startTimeUnixNano":"1781293620000000000","endTimeUnixNano":"1781293630000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convB + `"}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Secret B\"}]}]"}}]}`

	for _, tc := range []struct {
		name string
		line string
	}{
		{
			name: "duplicate_spans",
			line: `{"resourceSpans":[{"scopeSpans":[{"spans":[` + spanB + `],"spans":[` + spanA + `]}]}]}` + "\n",
		},
		{
			name: "duplicate_scope_spans",
			line: `{"resourceSpans":[{"scopeSpans":[{"spans":[` + spanB + `]}],"scopeSpans":[{"spans":[` + spanA + `]}]}]}` + "\n",
		},
		{
			name: "duplicate_resource_spans",
			line: `{"resourceSpans":[{"scopeSpans":[{"spans":[` + spanB + `]}]}],"resourceSpans":[{"scopeSpans":[{"spans":[` + spanA + `]}]}]}` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracePath := filepath.Join(dir, tc.name+"_VSGitHubCopilot_traces.jsonl")
			require.NoError(t, os.WriteFile(tracePath, []byte(tc.line), 0o644))

			var buf bytes.Buffer
			err := WriteVisualStudioCopilotConversationJSONL(&buf, tracePath, convA)
			require.Error(t, err)
			assert.NotContains(t, buf.String(), convB)
			assert.NotContains(t, buf.String(), "Secret B")
		})
	}
}

func TestWriteVisualStudioCopilotConversationJSONLRejectsDuplicateSpanIdentityFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	convA := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	promptB := `{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Secret B\"}]}]"}}`
	opChat := `{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}}`

	for _, tc := range []struct {
		name string
		span string
	}{
		{
			name: "duplicate_attributes",
			span: `{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000",` +
				`"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convB + `"}},` + opChat + `,` + promptB + `],` +
				`"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convA + `"}},` + opChat + `,` + promptB + `]}`,
		},
		{
			name: "duplicate_value",
			span: `{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000",` +
				`"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convB + `"},"value":{"stringValue":"` + convA + `"}},` + opChat + `,` + promptB + `]}`,
		},
		{
			name: "duplicate_stringValue",
			span: `{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000",` +
				`"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convB + `","stringValue":"` + convA + `"}},` + opChat + `,` + promptB + `]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracePath := filepath.Join(dir, tc.name+"_VSGitHubCopilot_traces.jsonl")
			line := `{"resourceSpans":[{"scopeSpans":[{"spans":[` + tc.span + `]}]}]}` + "\n"
			require.NoError(t, os.WriteFile(tracePath, []byte(line), 0o644))

			var buf bytes.Buffer
			err := WriteVisualStudioCopilotConversationJSONL(&buf, tracePath, convA)
			require.Error(t, err)
			assert.NotContains(t, buf.String(), "Secret B")
		})
	}
}

func TestWriteVisualStudioCopilotConversationJSONLMatchesLastConversationIDAttribute(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	convA := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	tracePath := filepath.Join(dir, "multi_attr_VSGitHubCopilot_traces.jsonl")

	spanA := `{"traceId":"t1","spanId":"s1","name":"chat gpt-5.5","startTimeUnixNano":"1781293600000000000","endTimeUnixNano":"1781293610000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convA + `"}},` +
		`{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"A-only\"}]}]"}},` +
		`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"Reply A\"}]}]"}}` +
		`]}`
	// Span carries gen_ai.conversation.id A followed by B, prompt "B-only",
	// and reply containing a lone surrogate. Archive parsing assigns this span
	// exclusively to B (last attribute wins), so exporting A must omit it.
	spanB := `{"traceId":"t2","spanId":"s2","name":"chat gpt-5.5","startTimeUnixNano":"1781293620000000000","endTimeUnixNano":"1781293630000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convA + `"}},` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convB + `"}},` +
		`{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"B-only\"}]}]"}},` +
		`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"Reply \ud83d\"}]}]"}}` +
		`]}`
	// Span carrying A followed by a damaged conversation ID must be excluded
	// from A as well.
	spanDamaged := `{"traceId":"t3","spanId":"s3","name":"chat gpt-5.5","startTimeUnixNano":"1781293640000000000","endTimeUnixNano":"1781293650000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"` + convA + `"}},` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83d"}},` +
		`{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Damaged-only\"}]}]"}}` +
		`]}`
	line := `{"resourceSpans":[{"scopeSpans":[{"spans":[` + spanA + `,` + spanB + `,` + spanDamaged + `]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(line), 0o644))

	var bufA bytes.Buffer
	require.NoError(t, WriteVisualStudioCopilotConversationJSONL(&bufA, tracePath, convA))
	assert.Contains(t, bufA.String(), "A-only")
	assert.NotContains(t, bufA.String(), "B-only")
	assert.NotContains(t, bufA.String(), "Damaged-only")

	var bufB bytes.Buffer
	require.NoError(t, WriteVisualStudioCopilotConversationJSONL(&bufB, tracePath, convB))
	assert.Contains(t, bufB.String(), "B-only")
	assert.NotContains(t, bufB.String(), "A-only")
	assert.NotContains(t, bufB.String(), "Damaged-only")
}
