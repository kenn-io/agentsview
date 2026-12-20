package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fingerprintBatchFixture builds two populated sessions plus one empty
// session and returns their IDs along with a never-inserted ID, covering
// the missing-key defaults the batched twins must share with the
// per-session methods.
func fingerprintBatchFixture(t *testing.T) (*DB, []string) {
	t.Helper()

	d := testDB(t)

	insertSession(t, d, "fp-a", "alpha")
	insertSession(t, d, "fp-b", "alpha")
	insertSession(t, d, "fp-empty", "alpha")

	sysMsg := userMsgAt("fp-a", 0, "system prompt", "2026-07-01T10:00:00Z")
	sysMsg.IsSystem = true
	// A non-empty prompt_source pins the batched/per-session identity for
	// the newest token-fingerprint field; empty values hash identically
	// whether or not the batched query selects the column.
	sysMsg.PromptSource = "typed"
	asst := asstMsgAt("fp-a", 1, "raw\x00bytes\x80here", "2026-07-01T10:00:05Z")
	asst.ThinkingText = "thinking\x00text"
	asst.HasThinking = true
	asst.HasToolUse = true
	asst.Model = "claude-test"
	asst.ContextTokens = 100
	asst.OutputTokens = 20
	asst.HasContextTokens = true
	asst.HasOutputTokens = true
	asst.ClaudeMessageID = "msg-1"
	asst.SourceUUID = "uuid-1"
	// A recorded location pins the batched/per-session identity for the
	// location suffix of the token fingerprint.
	asst.Cwd = "/work/app"
	asst.GitBranch = "fix/login"
	asst.ToolCalls = []ToolCall{
		{
			ToolName:            "Bash",
			Category:            "execution",
			ToolUseID:           "tu-1",
			InputJSON:           `{"command":"ls"}`,
			ResultContentLength: 4,
			ResultContent:       "ok\x00!",
			FilePath:            "/tmp/x",
			ResultEvents: []ToolResultEvent{
				{
					ToolUseID: "tu-1", Source: "cli", Status: "ok",
					Content: "done", ContentLength: 4,
					Timestamp: "2026-07-01T10:00:06Z", EventIndex: 0,
				},
				{
					ToolUseID: "tu-1", Source: "cli", Status: "ok",
					Content: "more", ContentLength: 4, EventIndex: 1,
				},
			},
		},
		{
			ToolName:  "Read",
			Category:  "file",
			ToolUseID: "tu-2",
			InputJSON: `{"path":"a.go"}`,
		},
	}
	tail := userMsg("fp-a", 2, "follow-up")
	tail.IsSystem = true
	insertMessages(t, d, sysMsg, asst, tail)

	other := asstMsg("fp-b", 0, "short")
	other.ToolCalls = []ToolCall{{ToolName: "Grep", Category: "search"}}
	insertMessages(t, d, other, userMsg("fp-b", 1, "longer message body"))

	// A NULL timestamp exercises the COALESCE both paths must share.
	_, err := d.getWriter().Exec(t.Context(),
		"UPDATE messages SET timestamp = NULL"+
			" WHERE session_id = 'fp-b' AND ordinal = 1",
	)
	require.NoError(t, err)

	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(),
		"fp-a",
		[]SecretFinding{
			{
				SessionID: "fp-a", RuleName: "aws-key",
				Confidence: "high", LocationKind: "message",
				MessageOrdinal: 1, MatchStart: 3, MatchEnd: 9,
				RedactedMatch: "AKIA…", RulesVersion: "v1",
			},
			{
				SessionID: "fp-a", RuleName: "token",
				Confidence: "low", LocationKind: "tool_result",
				MessageOrdinal: 1, CallIndex: Ptr(0),
				MatchStart: 1, MatchEnd: 2, MatchIndex: 1,
				RedactedMatch: "t…", RulesVersion: "v1",
			},
		},
		2, "v1",
	))

	var msgID int64
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT id FROM messages WHERE session_id = 'fp-a' AND ordinal = 1",
	).Scan(&msgID))
	pinID, err := d.PinMessage(t.Context(), "fp-a", msgID, Ptr("note"))
	require.NoError(t, err)
	require.NotZero(t, pinID)

	return d, []string{"fp-a", "fp-b", "fp-empty", "fp-missing"}
}

// TestBatchedFingerprintsMatchPerSession pins the byte-identity contract
// between each batched fingerprint method and its per-session twin: push
// fingerprints hash these values and compare them against fingerprints
// stored by earlier pushes, so any divergence re-pushes every session.
func TestBatchedFingerprintsMatchPerSession(t *testing.T) {
	d, ids := fingerprintBatchFixture(t)
	normalize := func(ts string) string {
		if ts == "" {
			return ""
		}
		return "norm:" + ts
	}

	content, err := d.MessageContentFingerprints(t.Context(), ids)
	require.NoError(t, err)
	tokens, err := d.MessageTokenFingerprints(t.Context(), ids)
	require.NoError(t, err)
	contentHash, err := d.MessageContentHashFingerprints(t.Context(), ids)
	require.NoError(t, err)
	roleTime, err := d.MessageRoleTimeFingerprintsWithTimestampNormalizer(t.Context(),
		ids, normalize,
	)
	require.NoError(t, err)
	flags, err := d.MessageFlagsFingerprints(t.Context(), ids)
	require.NoError(t, err)
	system, err := d.SystemMessageFingerprints(t.Context(), ids)
	require.NoError(t, err)
	callCounts, err := d.ToolCallCounts(t.Context(), ids)
	require.NoError(t, err)
	callSums, err := d.ToolCallContentFingerprints(t.Context(), ids)
	require.NoError(t, err)
	callFPs, err := d.ToolCallFingerprints(t.Context(), ids)
	require.NoError(t, err)
	resultFPs, err := d.ToolResultEventFingerprintsWithTimestampNormalizer(t.Context(),
		ids, normalize,
	)
	require.NoError(t, err)

	for _, id := range ids {
		sum, maxLen, minLen, err := d.MessageContentFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		count, err := d.MessageCount(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, MessageContentAggregate{Count: count, Sum: sum, Max: maxLen, Min: minLen},
			content[id], "content aggregate %s", id)

		wantToken, err := d.MessageTokenFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantToken, tokens[id], "token fp %s", id)

		wantHash, err := d.MessageContentHashFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantHash, contentHash[id], "content hash fp %s", id)

		wantRoleTime, err := d.MessageRoleTimeFingerprintWithTimestampNormalizer(t.Context(),
			id, normalize,
		)
		require.NoError(t, err, id)
		assert.Equal(t, wantRoleTime, roleTime[id], "role/time fp %s", id)

		wantFlags, err := d.MessageFlagsFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantFlags, flags[id], "flags fp %s", id)

		wantSystem, err := d.SystemMessageFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantSystem, system[id], "system fp %s", id)

		wantCount, err := d.ToolCallCount(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantCount, callCounts[id], "tool call count %s", id)

		wantSum, err := d.ToolCallContentFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantSum, callSums[id], "tool call sum %s", id)

		wantCallFP, err := d.ToolCallFingerprint(t.Context(), id)
		require.NoError(t, err, id)
		assert.Equal(t, wantCallFP, callFPs[id], "tool call fp %s", id)

		wantResultFP, err := d.ToolResultEventFingerprintWithTimestampNormalizer(t.Context(),
			id, normalize,
		)
		require.NoError(t, err, id)
		assert.Equal(t, wantResultFP, resultFPs[id], "tool result fp %s", id)
	}

	assert.NotEmpty(t, tokens["fp-a"], "fixture must produce a token fp")
	assert.NotEmpty(t, callFPs["fp-a"], "fixture must produce a tool call fp")
	assert.Equal(t, "0,2", system["fp-a"], "system ordinals")
}

// TestBatchedFindingsAndPinsMatchPerSession pins nil-vs-empty slice
// semantics: the push dependency fingerprint JSON-encodes both slices, so
// a session without findings must stay [] and a session without pins must
// stay null, exactly as the per-session methods return them.
func TestBatchedFindingsAndPinsMatchPerSession(t *testing.T) {
	d, ids := fingerprintBatchFixture(t)
	ctx := t.Context()

	findings, err := d.SessionSecretFindingsBySession(ctx, ids)
	require.NoError(t, err)
	pins, err := d.PinnedMessagesBySession(ctx, ids)
	require.NoError(t, err)

	for _, id := range ids {
		wantFindings, err := d.SessionSecretFindings(ctx, id)
		require.NoError(t, err, id)
		got, ok := findings[id]
		require.True(t, ok, "findings entry %s", id)
		assert.Equal(t, wantFindings, got, "findings %s", id)
		assert.NotNil(t, got, "findings must be non-nil for %s", id)

		wantPins, err := d.ListPinnedMessages(ctx, id, "")
		require.NoError(t, err, id)
		assert.Equal(t, wantPins, pins[id], "pins %s", id)
	}

	require.Len(t, findings["fp-a"], 2)
	assert.Equal(t, "token", findings["fp-a"][0].RuleName,
		"findings keep natural position order (match_start ascending)")
	require.Len(t, pins["fp-a"], 1)
	_, hasEmptyPins := pins["fp-empty"]
	assert.False(t, hasEmptyPins, "pin map omits sessions without pins")
}

func TestMessageDialogueFingerprints(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "classified", "proj")
	insertSession(t, d, "legacy", "proj")
	insertMessages(t, d,
		Message{SessionID: "classified", Ordinal: 2, Role: "assistant", DialogueText: new("a\x00bc\xff")},
		Message{SessionID: "classified", Ordinal: 1, Role: "tool", Content: "tool output", DialogueText: new("")},
		Message{SessionID: "classified", Ordinal: 0, Role: "assistant", Content: "unclassified"},
		Message{SessionID: "classified", Ordinal: 3, Role: "user", Content: "copy", DialogueText: new("copy")},
		Message{SessionID: "legacy", Ordinal: 0, Role: "assistant", Content: "legacy"},
	)
	got, err := d.MessageDialogueFingerprints(t.Context(), []string{"classified", "legacy", "missing"})
	require.NoError(t, err)
	assert.Equal(t, "1|e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855;"+
		"2|ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad;"+
		"3|6f5a6034e770acbfb3f797e6a7eb7948d470d45f9928f92b7d72dc7c45e6d0cd;", got["classified"])
	assert.Empty(t, got["legacy"])
	assert.Empty(t, got["missing"])

	// The suffix comparator builds the same records from hydrated messages.
	messages, err := d.GetMessages(t.Context(), "classified", 0, 10, true)
	require.NoError(t, err)
	var compact strings.Builder
	for _, m := range messages {
		compact.WriteString(MessageComparisonRow(m, func(s string) string { return s }).Dialogue)
	}
	assert.Equal(t, got["classified"], compact.String())

	// SQLite can still have old explicit copies while dedupe is pending.
	_, err = d.getWriter().ExecContext(t.Context(), `UPDATE messages SET dialogue_text=content, dialogue_is_content=0 WHERE session_id='classified' AND ordinal=3`)
	require.NoError(t, err)
	legacy, err := d.MessageDialogueFingerprints(t.Context(), []string{"classified"})
	require.NoError(t, err)
	assert.Equal(t, got["classified"], legacy["classified"])
}
