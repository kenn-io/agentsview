package ingest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestCodeModePatchCountsAsOneCall(t *testing.T) {
	// Assembled at run time so the fixture is not itself a committed secret.
	secret := "AKIA" + "Z7QF3MPL9XKD2WTB"
	patch := "*** Begin Patch\n*** Add File: a.go\n+k = " + secret +
		"\n*** Add File: b.go\n+x\n*** Add File: c.go\n+x\n*** End Patch"
	script := db.ToolCall{
		ToolUseID: "call-1", ToolName: "exec", Category: "Bash",
		InputJSON: "const p = `" + patch + "`; await tools.apply_patch(p);",
	}
	messages := func(calls ...db.ToolCall) []db.Message {
		return []db.Message{{Role: "assistant", HasToolUse: true, ToolCalls: calls}}
	}
	split := []db.ToolCall{script}
	for i, file := range []string{"a.go", "b.go", "c.go"} {
		split = append(split, db.ToolCall{
			ToolUseID: "call-1", ToolName: "apply_patch", Category: "Edit",
			InputJSON: patch, FilePath: file, CallIndex: i + 1,
		})
	}
	session := db.Session{Agent: "codex", MessageCount: 1}

	want, _ := ComputeSignalsAndSecrets(session, messages(script))
	got, _ := ComputeSignalsAndSecrets(session, messages(split...))

	require.Positive(t, want.SecretLeakCount)
	assert.Equal(t, want.SecretLeakCount, got.SecretLeakCount)
	assert.Zero(t, got.ToolRetryCount)
	require.NotNil(t, got.HealthScore)
	assert.Equal(t, 100, *got.HealthScore)
}

func TestFailedCodeModePatchKeepsFailureStreak(t *testing.T) {
	var messages []db.Message
	for ordinal, id := range []string{"call-1", "call-2", "call-3"} {
		messages = append(messages, db.Message{
			Ordinal: ordinal, Role: "assistant", HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{
					ToolUseID: id, ToolName: "exec", Category: "Bash",
					ResultEvents: []db.ToolResultEvent{{Status: "errored"}},
				},
				{ToolUseID: id, ToolName: "apply_patch", Category: "Edit", CallIndex: 1},
			},
		})
	}

	got := ComputeSignalsFromMessages(db.Session{Agent: "codex"}, messages)

	assert.Equal(t, 3, got.ConsecutiveFailureMax)
	assert.Equal(t, 3, got.FinalFailureStreak)
}
