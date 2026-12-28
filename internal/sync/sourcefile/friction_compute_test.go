package sourcefile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
)

func TestFrictionRawInput(t *testing.T) {
	t.Parallel()
	msgs := []db.Message{
		{
			Ordinal: 0, Role: "user", Content: "please fix it",
			Timestamp: "2026-09-16T01:00:00Z",
		},
		{
			Ordinal: 2, Role: "assistant", Content: "[Bash] make test",
			ThinkingText: "hmm", Timestamp: "2026-09-16T01:00:01.5Z",
			ContextTokens: 1200, HasContextTokens: true,
			ToolCalls: []db.ToolCall{
				{
					ToolName: "Bash", Category: "Bash",
					InputJSON: `{"command":"make test"}`, ResultContent: "old",
					ResultEvents: []db.ToolResultEvent{
						{Status: "running", Content: "partial"},
						{Status: "errored", Content: "boom"},
					},
				},
				{
					ToolName: "Read", Category: "Read", InputJSON: `{}`,
					ResultContent: "file body",
				},
			},
		},
		{
			Ordinal: 4, Role: "user", Content: "[Request interrupted by user]",
			IsSystem: true, SourceSubtype: "interrupted",
			Timestamp: "2026-09-16T01:00:04Z",
		},
		{
			Ordinal: 5, Role: "assistant", Content: "summary", IsSystem: true,
			IsCompactBoundary: true, SourceSubtype: "compact_boundary",
			Timestamp: "not a time",
		},
	}
	raw, calls := ingest.FrictionRawInput(msgs)
	require.Len(t, raw, 4, "every stored row is handed to the adapter")
	assert.Equal(t, 2, raw[1].Ordinal)
	assert.Equal(t, "hmm", raw[1].ThinkingText)
	assert.Equal(t, 1200, raw[1].ContextTokens)
	assert.True(t, raw[1].HasContextTokens)
	assert.True(t, raw[2].IsSystem)
	assert.Equal(t, "interrupted", raw[2].SourceSubtype)
	assert.True(t, raw[3].IsCompactBoundary)
	assert.True(t, raw[3].Timestamp.IsZero(), "unparseable timestamps map to zero")
	msgTime := time.Date(2026, 9, 16, 1, 0, 1, 500000000, time.UTC)
	require.Len(t, calls, 2)
	assert.Equal(t, friction.RawToolCall{
		MessageOrdinal: 2, CallIndex: 0, ToolName: "Bash", Category: "Bash",
		InputJSON: `{"command":"make test"}`, ResultContent: "old",
		LastEventContent: "boom", EventStatus: "errored",
		Timestamp: msgTime,
	}, calls[0])
	assert.Equal(t, 1, calls[1].CallIndex)
	assert.Empty(t, calls[1].EventStatus)
	assert.Equal(t, msgTime, calls[1].Timestamp,
		"calls take the owning message timestamp")
}

func TestComputeSessionFrictionEditChurnUsesTranscriptFilePath(t *testing.T) {
	t.Parallel()
	const sessionID = "friction-transcript-edit-churn"
	messages := make([]db.Message, 3)
	toolNames := []string{"Edit", "apply_patch", "write_file"}
	for i := range messages {
		messages[i] = db.Message{
			SessionID: sessionID, Ordinal: i, Role: "assistant",
			ToolCalls: []db.ToolCall{{
				ToolName: toolNames[i], Category: "Edit",
				InputJSON: `{"file_path":"src/main.go"}`,
				FilePath:  "src/main.go",
			}},
		}
	}

	session, projected := db.ProjectSessionForStoragePolicy(
		db.Session{ID: sessionID, Agent: "codex"},
		messages, config.ArchiveContentTranscripts,
	)
	for _, message := range projected {
		require.Len(t, message.ToolCalls, 1)
		assert.Empty(t, message.ToolCalls[0].InputJSON)
		assert.Equal(t, "src/main.go", message.ToolCalls[0].FilePath)
	}

	update, err := ingest.ComputeSessionFriction(session, projected, nil,
		ingest.FrictionOptions{RedactedToolRenderings: true},
	)
	require.NoError(t, err)
	require.Len(t, update.Findings, 1)
	assert.Equal(t, string(friction.KindPattern), update.Findings[0].Kind)
	assert.Equal(t, friction.PatternDetector(friction.PatternEditChurn),
		update.Findings[0].Detector)
	assert.Equal(t, "edit churn: `main.go` edited 3 times within 10 messages",
		update.Findings[0].Text)
}

func TestFrictionIsSubAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    db.Session
		want bool
	}{
		{"root", db.Session{}, false},
		{"subagent", db.Session{ParentSessionID: new("p"), RelationshipType: "subagent"}, true},
		{"continuation", db.Session{ParentSessionID: new("p"), RelationshipType: "continuation"}, false},
		{"empty parent", db.Session{ParentSessionID: new(""), RelationshipType: "subagent"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ingest.FrictionIsSubAgent(tt.s))
		})
	}
}

func frictionTestMessages(sessionID string) []db.Message {
	return []db.Message{
		{
			SessionID: sessionID, Ordinal: 0, Role: "user", Content: "please fix the failing build",
			Timestamp: "2026-09-16T01:00:00Z",
		},
		{
			SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "Sure, I'll hardcode the path for now.",
			Timestamp: "2026-09-16T01:00:01Z",
		},
		{
			SessionID: sessionID, Ordinal: 2, Role: "user", Content: "no, use the config file instead",
			Timestamp: "2026-09-16T01:00:02Z",
		},
		{
			SessionID: sessionID, Ordinal: 3, Role: "assistant", Content: "Understood.",
			Timestamp: "2026-09-16T01:00:03Z",
		},
		{
			SessionID: sessionID, Ordinal: 4, Role: "user", Content: "this is broken again, same error!!!",
			Timestamp: "2026-09-16T01:00:04Z",
		},
		{
			SessionID: sessionID, Ordinal: 5, Role: "user", Content: "[Request interrupted by user]",
			IsSystem: true, SourceSubtype: "interrupted",
			Timestamp: "2026-09-16T01:00:05Z",
		},
	}
}

func TestComputeSessionFriction(t *testing.T) {
	t.Parallel()
	s := db.Session{ID: "s1", Agent: "claude", Machine: "local"}
	u, err := ingest.ComputeSessionFriction(s, frictionTestMessages("s1"), nil, ingest.FrictionOptions{})
	require.NoError(t, err)
	require.Len(t, u.Findings, 4)
	assert.Equal(t, friction.RulesVersion, u.RulesVersion)

	var kinds []string
	for i, f := range u.Findings {
		kinds = append(kinds, f.Kind+":"+f.Detector)
		assert.Equal(t, i, f.Seq)
		assert.Equal(t, "s1", f.SessionID)
		assert.Equal(t, friction.RulesVersion, f.RulesVersion)
		assert.Len(t, f.Fingerprint, len("fl1:")+64)
	}
	assert.Equal(t, []string{
		"correction:correction.coding",
		"workaround:workaround",
		"frustration:frustration",
		"interruption:interruption",
	}, kinds, "detector order; frustration and interruption persist")
	assert.Equal(t, db.FrictionHash(u.Findings, friction.RulesVersion), u.Hash)
	require.NotNil(t, u.Findings[0].MessageOrdinal)
	assert.Equal(t, 2, *u.Findings[0].MessageOrdinal)
	assert.Equal(t, "no, use the config file instead", u.Findings[0].Text)
	require.NotNil(t, u.Findings[3].MessageOrdinal)
	assert.Equal(t, 5, *u.Findings[3].MessageOrdinal)
	assert.Empty(t, u.Findings[3].Text, "interruption findings carry no text")
}

func TestComputeSessionFrictionRecoversPanic(t *testing.T) {
	t.Parallel()
	s := db.Session{ID: "s1"}
	_, err := ingest.ComputeSessionFriction(s, frictionTestMessages("s1"), nil,
		ingest.FrictionOptions{Review: func(friction.SessionInput) []friction.Signal {
			panic("detector bug")
		}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "detector bug")
}
