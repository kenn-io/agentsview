package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
)

const FrictionErrorText = "main.ts:3:5: error TS2322: incompatible type\ncheck the assignment"

// SeedFrictionError stores an observed compiler error for transport tests.
func SeedFrictionError(t *testing.T, d *db.DB) {
	t.Helper()
	const id = "claude:compiler-error"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: id, Agent: "claude", Project: "sample", Machine: "local"}))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{
			ToolName: "Bash", ResultContent: FrictionErrorText,
			ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: FrictionErrorText}},
		}}},
	}))
	s := friction.Signal{Kind: friction.KindError, ToolName: "Bash", Text: FrictionErrorText}
	findings := []db.FrictionFinding{{
		Kind: string(s.Kind), Detector: friction.DetectorError, ToolName: s.ToolName, Text: s.Text,
		Title: s.Title(), Fingerprint: s.Fingerprint(),
		MessageOrdinal: new(1), CallIndex: new(0), OccurredAt: new(time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)),
	}}
	require.NoError(t, d.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		Findings: findings, RulesVersion: friction.RulesVersion, Hash: db.FrictionHash(findings, friction.RulesVersion),
	}}))
}
