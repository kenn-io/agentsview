package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestStagedPublishWithoutSignalsInvalidatesChangedTranscript(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "project-a")
	staged := coretest.NewScratchStagedResults(t)
	staged.AddEvent(t, "call", "output")
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant", Content: "original",
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "exec_command", Category: "Bash"}},
	}}
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "s1", msgs, staged, nil,
		func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
			signals := db.SessionSignalUpdate{
				QualitySignals:  db.QualitySignals{Version: db.CurrentQualitySignalVersion},
				SecretLeakCount: 1, SecretsRulesVersion: "test-rules",
			}
			return signals, []db.SecretFinding{{
				SessionID: "s1", RuleName: "test-secret", Confidence: "definite",
				LocationKind: "message", MessageOrdinal: 0, MatchEnd: 4,
				RedactedMatch: "****", RulesVersion: "test-rules",
			}}, nil
		}))
	originalRevision, err := d.TranscriptRevision(t.Context(), "s1")
	require.NoError(t, err)

	// A no-op publish can retain findings for the same transcript even when
	// recomputation is disabled. A changed transcript must become stale.
	for _, content := range []string{"original", "replacement"} {
		msgs[0].Content = content
		require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "s1", msgs, staged, nil, nil))
		stored, err := d.GetAllMessages(t.Context(), "s1")
		require.NoError(t, err)
		require.Len(t, stored, 1)
		require.Equal(t, content, stored[0].Content)
		session, err := d.GetSessionFull(t.Context(), "s1")
		require.NoError(t, err)
		require.NotNil(t, session)
		findings, err := d.SessionSecretFindings(t.Context(), "s1")
		require.NoError(t, err)
		revision, err := d.TranscriptRevision(t.Context(), "s1")
		require.NoError(t, err)
		if content == "original" {
			require.Equal(t, originalRevision, revision)
			require.Len(t, findings, 1)
			require.Equal(t, 1, session.SecretLeakCount)
			require.Equal(t, "test-rules", session.SecretsRulesVersion)
			require.Equal(t, db.CurrentQualitySignalVersion, session.QualitySignalVersion)
		} else {
			require.NotEqual(t, originalRevision, revision)
			require.Empty(t, findings)
			require.Zero(t, session.SecretLeakCount)
			require.Empty(t, session.SecretsRulesVersion)
			require.Zero(t, session.QualitySignalVersion)
		}
	}
}
