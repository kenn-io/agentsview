package sync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/secrets"
)

// TestInlineScanThenBackfillStoresCandidates verifies the full split-version
// lifecycle: an inline sync (RecomputeSignals) stores only definite findings at
// the definite version; because that version differs from the full ruleset
// version, secrets scan --backfill treats the session as stale, re-scans it,
// adds candidate findings, and stamps the full version (so a second backfill is
// a no-op).
func TestInlineScanThenBackfillStoresCandidates(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	ctx := t.Context()
	const id = "s1"
	require.NoError(t, fx.db.UpsertSession(ctx, db.Session{
		ID: id, Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, fx.db.ReplaceSessionMessages(ctx, id, []db.Message{
		{
			SessionID: id, Ordinal: 0, Role: "user",
			Content: "aws AKIA7QHWN2DKR4FYPLJM and SECRET=Xa9Kd03Lm5Qp7Rt2Vw8Zb4Nc6",
		},
	}))

	// Inline sync path: definite-only findings, definite version.
	require.NoError(t, fx.engine.RecomputeSignals(ctx, id))
	got, err := fx.db.SessionSecretFindings(ctx, id)
	require.NoError(t, err)
	assert.Zero(t, countConfidence(got, secrets.ConfidenceCandidate), "inline scan stored candidate findings: %+v", got)
	assert.NotZero(t, countConfidence(got, secrets.ConfidenceDefinite), "inline scan stored no definite findings")

	// Backfill must treat the inline-only session as stale and rescan it.
	sum, err := fx.engine.ScanSecrets(ctx, SecretScanInput{Backfill: true}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, sum.Scanned, "backfill Scanned = %d, want 1 (inline-only session is stale)", sum.Scanned)
	got, err = fx.db.SessionSecretFindings(ctx, id)
	require.NoError(t, err)
	assert.NotZero(t, countConfidence(got, secrets.ConfidenceCandidate), "backfill did not store candidate findings: %+v", got)

	// Now current at the full version: a second backfill scans nothing.
	sum2, err := fx.engine.ScanSecrets(ctx, SecretScanInput{Backfill: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, sum2.Scanned, "second backfill Scanned = %d, want 0 (now at full version)", sum2.Scanned)
}

// TestScanSecretsBreakdown verifies that ScanSecrets reports definite
// and candidate findings separately while preserving the existing
// WithSecrets semantic (sessions with ≥1 definite finding).
func TestScanSecretsBreakdown(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	ctx := t.Context()
	const id = "s1"
	if err := fx.db.UpsertSession(ctx, db.Session{
		ID: id, Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 1, UserMessageCount: 1,
	}); err != nil {
		require.FailNowf(t, "test failed", "UpsertSession: %v", err)
	}
	// One message containing both a definite AWS key and a candidate
	// high-entropy assignment.
	if err := fx.db.ReplaceSessionMessages(ctx, id, []db.Message{
		{
			SessionID: id, Ordinal: 0, Role: "user",
			Content: "aws AKIA7QHWN2DKR4FYPLJM and SECRET=Xa9Kd03Lm5Qp7Rt2Vw8Zb4Nc6",
		},
	}); err != nil {
		require.FailNowf(t, "test failed", "ReplaceSessionMessages: %v", err)
	}
	sum, err := fx.engine.ScanSecrets(ctx, SecretScanInput{Backfill: true}, nil)
	if err != nil {
		require.FailNowf(t, "test failed", "ScanSecrets: %v", err)
	}
	if sum.Scanned != 1 {
		require.FailNowf(t, "test failed", "Scanned = %d, want 1", sum.Scanned)
	}
	if sum.DefiniteFindings != 1 {
		assert.Failf(t, "test failed", "DefiniteFindings = %d, want 1", sum.DefiniteFindings)
	}
	if sum.CandidateFindings != 1 {
		assert.Failf(t, "test failed", "CandidateFindings = %d, want 1", sum.CandidateFindings)
	}
	if sum.TotalFindings != 2 {
		assert.Failf(t, "test failed", "TotalFindings = %d, want 2", sum.TotalFindings)
	}
	if sum.WithSecrets != 1 {
		assert.Failf(t, "test failed", "WithSecrets = %d, want 1 (session has ≥1 definite finding)", sum.WithSecrets)
	}
}

func countConfidence(findings []db.SecretFinding, confidence string) int {
	n := 0
	for _, f := range findings {
		if f.Confidence == confidence {
			n++
		}
	}
	return n
}

func TestEngineScanSecretsBackfillResumable(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	ctx := t.Context()
	// Seed two sessions with secret-bearing content directly, bypassing the
	// sync scan path, so secrets_rules_version stays "" (unscanned).
	for _, id := range []string{"s1", "s2"} {
		require.NoError(t, fx.db.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: "m", Agent: "claude",
			MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, fx.db.ReplaceSessionMessages(ctx, id, []db.Message{
			{
				SessionID: id, Ordinal: 0, Role: "user",
				Content: "my key AKIA7QHWN2DKR4FYPLJM here",
			},
		}))
	}
	ticks := 0
	sum, err := fx.engine.ScanSecrets(ctx, SecretScanInput{Backfill: true},
		func(SecretScanProgress) { ticks++ })
	require.NoError(t, err)
	require.Equal(t, 2, sum.Scanned, "scan summary = %+v, want Scanned=2", sum)
	require.Equal(t, 2, sum.WithSecrets, "scan summary = %+v, want WithSecrets=2", sum)
	assert.NotZero(t, ticks, "expected at least one progress tick")
	for _, id := range []string{"s1", "s2"} {
		s, err := fx.db.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.GreaterOrEqual(t, s.SecretLeakCount, 1, "%s SecretLeakCount = %d, want >=1", id, s.SecretLeakCount)
	}
	// Re-running the backfill scans nothing: all sessions are now current.
	sum2, err := fx.engine.ScanSecrets(ctx, SecretScanInput{Backfill: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, sum2.Scanned, "resumed Scanned = %d, want 0 (already current)", sum2.Scanned)
}

// TestScanSecretsCanceledContextReturnsError pins the cancellation contract: a
// scan run with a canceled context must return that error rather than report a
// partial scan as success, and must persist nothing.
func TestScanSecretsCanceledContextReturnsError(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, fx.db.ReplaceSessionMessages(t.Context(), "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "my key AKIA7QHWN2DKR4FYPLJM here",
		},
	}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := fx.engine.ScanSecrets(ctx, SecretScanInput{Backfill: true}, nil)
	require.ErrorIs(t, err, context.Canceled)
	s, err := fx.db.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Zero(t, s.SecretLeakCount, "SecretLeakCount = %d, want 0 (canceled scan persisted nothing)", s.SecretLeakCount)
}
