package frictiondb

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/friction"
)

func seedFrictionFindingSession(
	t *testing.T, d *db.DB, id, started, ended string, findings []db.FrictionFinding,
) {
	t.Helper()
	s := db.Session{ID: id, Project: "proj", Machine: "machine-a", Agent: "claude", MessageCount: 2}
	if started != "" {
		s.StartedAt = &started
	}
	if ended != "" {
		s.EndedAt = &ended
	}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	require.NoError(t, coretest.ReplaceSessionFriction(t.Context(), d, id, findings, friction.RulesVersion, "h-"+id))
}

func makeFinding(sessionID string, kind friction.Kind, tool, text string, seq int) db.FrictionFinding {
	ord := seq + 1
	sig := friction.Signal{
		Kind:        kind,
		SubjectID:   sessionID,
		SubjectKind: friction.SubjectSession,
		Detector:    string(kind),
		ToolName:    tool,
		Text:        text,
		Ordinal:     &ord,
		Seq:         seq,
	}
	return db.FrictionFinding{
		SessionID:      sessionID,
		Kind:           string(kind),
		Detector:       string(kind),
		MessageOrdinal: &ord,
		ToolName:       tool,
		Text:           text,
		Title:          sig.Title(),
		Fingerprint:    sig.Fingerprint(),
		Seq:            seq,
		RulesVersion:   friction.RulesVersion,
	}
}

func signalFromTestFinding(f db.FrictionFinding) friction.Signal {
	return friction.Signal{
		Kind:        friction.Kind(f.Kind),
		SubjectID:   f.SessionID,
		SubjectKind: friction.SubjectSession,
		Dims:        friction.Dims{Agent: "claude", Machine: "machine-a"},
		Detector:    f.Detector,
		ToolName:    f.ToolName,
		Label:       f.Label,
		Text:        f.Text,
		Evidence:    f.Evidence,
		Ordinal:     f.MessageOrdinal,
		Seq:         f.Seq,
	}
}

func saveTestDigest(
	t *testing.T, fdb *Friction, date string, sigs []friction.Signal,
	memberIDs []string, patterns []FrictionPatternUpdate,
) {
	t.Helper()
	var errorSigs []friction.Signal
	counted := make([]friction.PatternSubject, 0, len(sigs))
	for _, s := range sigs {
		if s.Kind == friction.KindError {
			errorSigs = append(errorSigs, s)
		}
		counted = append(counted, friction.PatternSubject{Fingerprint: s.Fingerprint(), SubjectID: s.SubjectID})
	}
	snap := friction.StoredSnapshot{
		Counted:         counted,
		Date:            date,
		Signals:         sigs,
		P0Alerts:        friction.DetectP0Alerts(errorSigs, nil),
		SessionsScanned: len(memberIDs),
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	summary := friction.RenderSummaryJSON(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	members := make([]FrictionDigestSubject, 0, len(memberIDs))
	for _, id := range memberIDs {
		members = append(members, FrictionDigestSubject{SubjectID: id, Date: date, SubjectKind: friction.SubjectSession})
	}
	require.NoError(t, fdb.SaveFrictionDigest(t.Context(), FrictionDigest{
		Date:            date,
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		BuiltAt:         time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
		Revision:        1,
		SessionsScanned: len(memberIDs),
		SnapshotJSON:    snapJSON,
		SummaryJSON:     summary,
		Markdown:        md,
		MarkdownSHA256:  hex.EncodeToString(sum[:]),
		RunID:           "run-" + date,
	}, members, patterns))
}

func TestReconcileSessionsTrashRestoreAndPermanentDelete(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	ann := annotationdb.New(fdb.DB)

	errF1 := makeFinding("s1", friction.KindError, "Bash", "exit status 1", 0)
	errF2 := makeFinding("s2", friction.KindError, "Bash", "exit status 1", 0)
	corrF2 := makeFinding("s2", friction.KindCorrection, "", "UNIQUE-SECRET-CORRECTION", 1)
	errF3 := makeFinding("s3", friction.KindError, "Bash", "exit status 1", 0)
	errPrev := makeFinding("s0", friction.KindError, "Bash", "exit status 1", 0)
	pausedF := makeFinding("s-paused", friction.KindCorrection, "", "PAUSED-ONLY-CORRECTION", 0)
	linkedF := makeFinding("s-paused", friction.KindCorrection, "", "LINKED-ONLY-CORRECTION", 1)

	seedFrictionFindingSession(t, fdb.DB, "s0", "2026-09-10T10:00:00Z", "2026-09-10T11:00:00Z", []db.FrictionFinding{errPrev})
	seedFrictionFindingSession(t, fdb.DB, "s1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{errF1})
	seedFrictionFindingSession(t, fdb.DB, "s2", "2026-09-15T11:00:00Z", "2026-09-15T12:00:00Z", []db.FrictionFinding{errF2, corrF2})
	seedFrictionFindingSession(t, fdb.DB, "s3", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", []db.FrictionFinding{errF3})
	seedFrictionFindingSession(t, fdb.DB, "s4-empty", "2026-09-15T13:00:00Z", "2026-09-15T14:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-paused", "2026-09-15T14:00:00Z", "2026-09-15T15:00:00Z", []db.FrictionFinding{pausedF, linkedF})

	saveTestDigest(t, fdb, "2026-09-10",
		[]friction.Signal{signalFromTestFinding(errPrev)},
		[]string{"s0"},
		[]FrictionPatternUpdate{{
			Fingerprint: errPrev.Fingerprint, Kind: "error", Title: errPrev.Title,
			Date: "2026-09-10", SubjectID: "s0", Ordinal: errPrev.MessageOrdinal, Occurrences: 1,
		}},
	)
	saveTestDigest(t, fdb, "2026-09-15",
		[]friction.Signal{
			signalFromTestFinding(errF1),
			signalFromTestFinding(errF2),
			signalFromTestFinding(corrF2),
			signalFromTestFinding(errF3),
			signalFromTestFinding(pausedF),
			signalFromTestFinding(linkedF),
		},
		[]string{"s1", "s2", "s3", "s4-empty", "s-paused"},
		[]FrictionPatternUpdate{
			{Fingerprint: errF1.Fingerprint, Kind: "error", Title: errF1.Title, Date: "2026-09-15", SubjectID: "s1", Ordinal: errF1.MessageOrdinal, Occurrences: 1},
			{Fingerprint: errF2.Fingerprint, Kind: "error", Title: errF2.Title, Date: "2026-09-15", SubjectID: "s2", Ordinal: errF2.MessageOrdinal, Occurrences: 1},
			{Fingerprint: errF3.Fingerprint, Kind: "error", Title: errF3.Title, Date: "2026-09-15", SubjectID: "s3", Ordinal: errF3.MessageOrdinal, Occurrences: 1},
			{Fingerprint: corrF2.Fingerprint, Kind: "correction", Title: corrF2.Title, Date: "2026-09-15", SubjectID: "s2", Ordinal: corrF2.MessageOrdinal, Occurrences: 1},
			{Fingerprint: pausedF.Fingerprint, Kind: "correction", Title: pausedF.Title, Date: "2026-09-15", SubjectID: "s-paused", Ordinal: pausedF.MessageOrdinal, Occurrences: 1},
			{Fingerprint: linkedF.Fingerprint, Kind: "correction", Title: linkedF.Title, Date: "2026-09-15", SubjectID: "s-paused", Ordinal: linkedF.MessageOrdinal, Occurrences: 1},
		},
	)

	// Attach a non-paused filing state to corrF2, a paused state to pausedF, and an issue link to linkedF.
	require.NoError(t, fdb.SaveFrictionFilingState(ctx, FrictionFilingState{
		Fingerprint: corrF2.Fingerprint, State: FrictionFilingRetry,
		LastError: "transient", UpdatedAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
	}))
	require.NoError(t, fdb.SaveFrictionFilingState(ctx, FrictionFilingState{
		Fingerprint: pausedF.Fingerprint, State: FrictionFilingPaused,
		UpdatedAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
	}))
	require.NoError(t, fdb.SaveFrictionIssueLink(ctx, FrictionIssueLink{
		Fingerprint: linkedF.Fingerprint, KataInstanceUID: "inst", KataProjectUID: "proj",
		IssueUID: "issue-1", QualifiedID: "agentsview#1", Source: FrictionIssueSourceManual,
		LinkedAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
	}))

	// Save a cached friction_review insight tied to revision 1.
	rev1 := `{"source_versions":{"friction_digest_revision":"1"}}`
	_, err := ann.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review",
		DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "stale summary mentioning UNIQUE-SECRET-CORRECTION", ProvenanceJSON: rev1,
	})
	require.NoError(t, err)

	// 1. Trash s2: removes s2's text from digest, drops P0 alert (2 < 3), deletes
	// unique pattern + failed filing state, decrements shared error count, clears insight,
	// and keeps friction_digest_sessions membership for future restore.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s2"})
	require.NoError(t, err)

	d1, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d1)
	assert.Equal(t, 2, d1.Revision)
	assert.Equal(t, 4, d1.SessionsScanned)
	assert.NotContains(t, string(d1.SnapshotJSON), "UNIQUE-SECRET-CORRECTION")
	assert.NotContains(t, string(d1.Markdown), "UNIQUE-SECRET-CORRECTION")
	assert.NotContains(t, string(d1.SummaryJSON), "UNIQUE-SECRET-CORRECTION")
	snap1, err := friction.DecodeStoredSnapshot(d1.SnapshotJSON)
	require.NoError(t, err)
	assert.Empty(t, snap1.P0Alerts, "dropping from 3 to 2 Bash sessions clears P0 alert")

	pats, _, err := fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{errF1.Fingerprint, corrF2.Fingerprint}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, pats, 1, "sole-session correction pattern must be deleted while trashed")
	assert.Equal(t, errF1.Fingerprint, pats[0].Fingerprint)
	assert.Equal(t, 3, pats[0].SessionCount, "s0 + s1 + s3 remain live")
	assert.Equal(t, 3, pats[0].OccurrenceCount)

	var failedStateCount int
	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_filing_state WHERE fingerprint = ?`, corrF2.Fingerprint,
	).Scan(&failedStateCount))
	assert.Zero(t, failedStateCount, "non-paused filing state must be removed with empty pattern")

	insights, err := ann.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Empty(t, insights, "cached friction_review summary must be purged on trash")

	var memberCount int
	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_digest_sessions WHERE date = '2026-09-15' AND subject_id = 's2'`,
	).Scan(&memberCount))
	assert.Equal(t, 1, memberCount, "membership stays across Trash so Restore reattaches s2")

	// 2. Restore s2: brings findings, P0 alert, sessions_scanned, and unique pattern back.
	restored, err := fdb.RestoreSessionIDs(ctx, "s2")
	require.NoError(t, err)
	assert.Equal(t, []string{"s2"}, restored)

	d2, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Equal(t, 3, d2.Revision)
	assert.Equal(t, 5, d2.SessionsScanned)
	assert.Contains(t, string(d2.SnapshotJSON), "UNIQUE-SECRET-CORRECTION")
	assert.Contains(t, string(d2.Markdown), "UNIQUE-SECRET-CORRECTION")
	snap2, err := friction.DecodeStoredSnapshot(d2.SnapshotJSON)
	require.NoError(t, err)
	assert.Contains(t, snap2.P0Alerts, "Bash", "restoring third Bash error session restores P0 alert")

	pats, _, err = fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{errF1.Fingerprint, corrF2.Fingerprint}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, pats, 2, "restored session recreates its deleted pattern row")
	byFP := map[string]FrictionPattern{}
	for _, p := range pats {
		byFP[p.Fingerprint] = p
	}
	assert.Equal(t, 4, byFP[errF1.Fingerprint].SessionCount)
	assert.Equal(t, 1, byFP[corrF2.Fingerprint].SessionCount)

	// 3. Trash s2, save a fresh insight at the new revision, then permanently delete s2:
	// membership is removed, revision does NOT bump again, and the fresh insight survives.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s2"})
	require.NoError(t, err)
	d3, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Equal(t, 4, d3.Revision)

	rev4 := `{"source_versions":{"friction_digest_revision":"4"}}`
	_, err = ann.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review",
		DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "clean summary after trash", ProvenanceJSON: rev4,
	})
	require.NoError(t, err)

	deletedCount, err := fdb.DeleteSessionIfTrashed(ctx, "s2")
	require.NoError(t, err)
	assert.EqualValues(t, 1, deletedCount)

	d4, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Equal(t, 4, d4.Revision, "permanently deleting an already-trashed session must not rewrite an unchanged digest")
	insights, err = ann.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Len(t, insights, 1, "clean insight built after trash must survive permanent deletion")

	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_digest_sessions WHERE date = '2026-09-15' AND subject_id = 's2'`,
	).Scan(&memberCount))
	assert.Zero(t, memberCount, "permanent deletion removes friction_digest_sessions row")

	// 4. Trashing and restoring a findingless session updates sessions_scanned and clears insights.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s4-empty"})
	require.NoError(t, err)
	d5, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Equal(t, 3, d5.SessionsScanned)
	insights, err = ann.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Empty(t, insights)

	_, err = fdb.RestoreSessionIDs(ctx, "s4-empty")
	require.NoError(t, err)
	d6, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Equal(t, 4, d6.SessionsScanned)

	// 5. Permanently deleting sole session of paused/linked patterns deletes the
	// pattern rows while preserving friction_issue_links and state='paused'.
	require.NoError(t, fdb.DeleteSession(ctx, "s-paused"))
	pats, _, err = fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{pausedF.Fingerprint, linkedF.Fingerprint}, Limit: 5})
	require.NoError(t, err)
	assert.Empty(t, pats)

	var pausedState string
	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT state FROM friction_filing_state WHERE fingerprint = ?`, pausedF.Fingerprint,
	).Scan(&pausedState))
	assert.Equal(t, FrictionFilingPaused, pausedState)

	var linkUID string
	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT issue_uid FROM friction_issue_links WHERE fingerprint = ?`, linkedF.Fingerprint,
	).Scan(&linkUID))
	assert.Equal(t, "issue-1", linkUID)
}

func TestStartupReconcileScrubsPreUpgradeOrphansAndTrashedIdempotently(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	liveF := makeFinding("live-1", friction.KindError, "Bash", "live failure", 0)
	trashF := makeFinding("trashed-pre", friction.KindCorrection, "", "PRE-UPGRADE-TRASHED-TEXT", 0)
	orphanF := makeFinding("orphan-pre", friction.KindCorrection, "", "PRE-UPGRADE-ORPHAN-TEXT", 0)

	seedFrictionFindingSession(t, fdb.DB, "live-1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{liveF})
	seedFrictionFindingSession(t, fdb.DB, "trashed-pre", "2026-09-15T11:00:00Z", "2026-09-15T12:00:00Z", []db.FrictionFinding{trashF})

	saveTestDigest(t, fdb, "2026-09-15",
		[]friction.Signal{
			signalFromTestFinding(liveF),
			signalFromTestFinding(trashF),
			signalFromTestFinding(orphanF),
		},
		[]string{"live-1", "trashed-pre", "orphan-pre"},
		[]FrictionPatternUpdate{
			{Fingerprint: liveF.Fingerprint, Kind: "error", Title: liveF.Title, Date: "2026-09-15", SubjectID: "live-1", Ordinal: liveF.MessageOrdinal, Occurrences: 1},
			{Fingerprint: trashF.Fingerprint, Kind: "correction", Title: trashF.Title, Date: "2026-09-15", SubjectID: "trashed-pre", Ordinal: trashF.MessageOrdinal, Occurrences: 1},
			{Fingerprint: orphanF.Fingerprint, Kind: "correction", Title: orphanF.Title, Date: "2026-09-15", SubjectID: "orphan-pre", Ordinal: orphanF.MessageOrdinal, Occurrences: 1},
		},
	)

	// Simulate pre-upgrade trashed session by setting deleted_at directly via SQL
	// (bypassing SoftDeleteSessions' write-time reconcile).
	_, err := fdb.Writer().ExecContext(ctx,
		`UPDATE sessions SET deleted_at = '2026-09-16T00:00:00Z' WHERE id = 'trashed-pre'`)
	require.NoError(t, err)
	require.NoError(t, fdb.Close())

	// First reopen: scrubs both orphan-pre and trashed-pre.
	core1, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	f1 := New(core1)
	d1, err := f1.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d1)
	assert.Equal(t, 2, d1.Revision)
	assert.Equal(t, 1, d1.SessionsScanned)
	assert.Contains(t, string(d1.SnapshotJSON), "live failure")
	assert.NotContains(t, string(d1.SnapshotJSON), "PRE-UPGRADE-TRASHED-TEXT")
	assert.NotContains(t, string(d1.SnapshotJSON), "PRE-UPGRADE-ORPHAN-TEXT")
	assert.NotContains(t, string(d1.Markdown), "PRE-UPGRADE-TRASHED-TEXT")
	assert.NotContains(t, string(d1.Markdown), "PRE-UPGRADE-ORPHAN-TEXT")

	var orphanMembers, trashedMembers int
	require.NoError(t, f1.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_digest_sessions WHERE subject_id = 'orphan-pre'`,
	).Scan(&orphanMembers))
	require.NoError(t, f1.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_digest_sessions WHERE subject_id = 'trashed-pre'`,
	).Scan(&trashedMembers))
	assert.Zero(t, orphanMembers, "permanently deleted orphan membership must be pruned on startup")
	assert.Equal(t, 1, trashedMembers, "trashed membership stays so restore still works")
	require.NoError(t, f1.Close())

	// Second reopen: must be a no-op (revision stays 2).
	core2, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, core2.Close()) })
	f2 := New(core2)
	d2, err := f2.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Equal(t, 2, d2.Revision, "startup reconcile must not rewrite already-scrubbed digests")
}

func TestInsertInsightRejectsStaleFrictionDigestRevision(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	ann := annotationdb.New(fdb.DB)

	f := makeFinding("s1", friction.KindError, "Bash", "boom", 0)
	seedFrictionFindingSession(t, fdb.DB, "s1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{f})
	saveTestDigest(t, fdb, "2026-09-15", []friction.Signal{signalFromTestFinding(f)}, []string{"s1"}, nil)
	require.NoError(t, fdb.UpdateFrictionDigestRender(ctx, "2026-09-15", []byte("# v2"), []byte("{}"), 2))

	staleProv := `{"source_versions":{"friction_digest_revision":"1"}}`
	_, err := ann.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review",
		DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "stale summary", ProvenanceJSON: staleProv,
	})
	require.ErrorIs(t, err, annotationdb.ErrStaleFrictionInsight)

	rows, err := ann.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Empty(t, rows)

	freshProv := `{"source_versions":{"friction_digest_revision":"2"}}`
	id, err := ann.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review",
		DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "fresh summary", ProvenanceJSON: freshProv,
	})
	require.NoError(t, err)
	assert.Positive(t, id)
}

func TestSaveFrictionFilingStateSkipsDeletedPattern(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	require.NoError(t, fdb.SaveFrictionFilingState(ctx, FrictionFilingState{
		Fingerprint: "nonexistent-fingerprint",
		State:       FrictionFilingRetry,
		LastError:   "503 unavailable",
		UpdatedAt:   time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
	}))
	var count int
	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_filing_state WHERE fingerprint = 'nonexistent-fingerprint'`,
	).Scan(&count))
	assert.Zero(t, count)
}

func TestSaveFrictionDigestRejectsConcurrentlyTrashedSession(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	seedFrictionSession(t, fdb.DB, "s1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)

	subjects, err := fdb.FrictionSubjectsForDate(ctx, "2026-09-15", time.UTC, false)
	require.NoError(t, err)
	require.Len(t, subjects, 1)

	_, err = fdb.SoftDeleteSessions(ctx, []string{"s1"})
	require.NoError(t, err)

	err = fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1,
		SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "r1",
	}, []FrictionDigestSubject{{
		SubjectID:      subjects[0].SubjectID,
		Date:           "2026-09-15",
		SubjectKind:    subjects[0].SubjectKind,
		SessionVersion: subjects[0].SessionVersion,
	}}, nil)
	require.ErrorIs(t, err, ErrFrictionSubjectsChanged)
}

func TestReconcileRemovesSkippedSessionsOnTrashDeleteAndStartup(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	liveF := makeFinding("live-1", friction.KindError, "Bash", "live failure", 0)
	seedFrictionFindingSession(t, fdb.DB, "live-1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{liveF})
	seedFrictionFindingSession(t, fdb.DB, "skip-trash", "2026-09-15T11:00:00Z", "2026-09-15T12:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "skip-keep", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "skip-pre-orphan", "2026-09-15T13:00:00Z", "2026-09-15T14:00:00Z", nil)

	snap := friction.StoredSnapshot{
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		Date:            "2026-09-15",
		Signals:         []friction.Signal{signalFromTestFinding(liveF)},
		SessionsScanned: 1,
		SessionsSkipped: []string{"skip-trash", "skip-keep", "skip-pre-orphan"},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date:            "2026-09-15",
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		BuiltAt:         time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
		Revision:        1,
		SessionsScanned: 1,
		SnapshotJSON:    snapJSON,
		SummaryJSON:     friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown:        md,
		MarkdownSHA256:  hex.EncodeToString(sum[:]),
		RunID:           "run-skip",
	}, []FrictionDigestSubject{
		{SubjectID: "live-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))
	// Simulate a pre-upgrade archive where skip-pre-orphan was deleted without
	// reconciling friction_digests.
	_, err = fdb.Writer().Exec(ctx, `DELETE FROM sessions WHERE id = 'skip-pre-orphan'`)
	require.NoError(t, err)

	// Permanently delete skip-trash (via SoftDelete + DeleteSession): must remove
	// skip-trash from sessions_skipped and rendered markdown even though it was
	// never inserted into friction_digest_sessions.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"skip-trash"})
	require.NoError(t, err)
	dAfterTrash, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.NotContains(t, string(dAfterTrash.SnapshotJSON), "skip-trash")
	assert.NotContains(t, string(dAfterTrash.Markdown), "skip-trash")
	assert.Contains(t, string(dAfterTrash.SnapshotJSON), "skip-keep")

	require.NoError(t, fdb.DeleteSession(ctx, "skip-trash"))
	require.NoError(t, fdb.Close())

	// Reopening scrubs pre-upgrade orphaned skip-pre-orphan too.
	core, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, core.Close()) })
	f2 := New(core)
	dAfterReopen, err := f2.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.NotContains(t, string(dAfterReopen.SnapshotJSON), "skip-pre-orphan")
	assert.NotContains(t, string(dAfterReopen.Markdown), "skip-pre-orphan")
	assert.Contains(t, string(dAfterReopen.SnapshotJSON), "skip-keep")
	assert.Contains(t, string(dAfterReopen.Markdown), "skip-keep")
}

func TestReconcilePreservesHistoricalCountedPairsForLiveSessions(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	liveF := makeFinding("live-1", friction.KindError, "Bash", "live failure", 0)
	otherF := makeFinding("trash-1", friction.KindError, "Bash", "other failure", 0)
	seedFrictionFindingSession(t, fdb.DB, "live-1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{liveF})
	seedFrictionFindingSession(t, fdb.DB, "trash-1", "2026-09-15T11:00:00Z", "2026-09-15T12:00:00Z", []db.FrictionFinding{otherF})

	histPair := friction.PatternSubject{Fingerprint: "fl1:historical-returning-correction", SubjectID: "live-1"}
	snap := friction.StoredSnapshot{
		Timezone:     "UTC",
		RulesVersion: friction.RulesVersion,
		Counted: []friction.PatternSubject{
			{Fingerprint: liveF.Fingerprint, SubjectID: "live-1"},
			histPair,
			{Fingerprint: otherF.Fingerprint, SubjectID: "trash-1"},
		},
		Date:            "2026-09-15",
		Signals:         []friction.Signal{signalFromTestFinding(liveF), signalFromTestFinding(otherF)},
		SessionsScanned: 2,
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-counted",
	}, []FrictionDigestSubject{
		{SubjectID: "live-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "trash-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	_, err = fdb.SoftDeleteSessions(ctx, []string{"trash-1"})
	require.NoError(t, err)

	d, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	rebuilt, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	require.NoError(t, err)
	assert.Contains(t, rebuilt.Counted, histPair, "trashing an unrelated session must preserve historical Counted pairs for live sessions")
	assert.NotContains(t, rebuilt.Counted, friction.PatternSubject{Fingerprint: otherF.Fingerprint, SubjectID: "trash-1"})
}

func TestReconcileRestorePreservesConfiguredSeatPatterns(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	patterns, err := friction.CompileSeatPatterns([]string{"/work/{seat}/"})
	require.NoError(t, err)
	fdb.SetFrictionSeatPatterns(patterns)

	fp := "/work/alpha/session-1.jsonl"
	started := "2026-09-15T10:00:00Z"
	ended := "2026-09-15T11:00:00Z"
	finding := makeFinding("s-seat", friction.KindCorrection, "", "fix the seat label", 0)
	require.NoError(t, fdb.UpsertSession(ctx, db.Session{
		ID: "s-seat", Project: "proj", Machine: "machine-a", Agent: "claude",
		MessageCount: 2, StartedAt: &started, EndedAt: &ended, FilePath: &fp,
	}))
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-seat", []db.FrictionFinding{finding}, friction.RulesVersion, "h-seat"))

	sig := signalFromTestFinding(finding)
	sig.Dims.Seat = "alpha"
	saveTestDigest(t, fdb, "2026-09-15", []friction.Signal{sig}, []string{"s-seat"}, []FrictionPatternUpdate{{
		Fingerprint: finding.Fingerprint, Kind: "correction", Title: finding.Title,
		Date: "2026-09-15", SubjectID: "s-seat", Ordinal: finding.MessageOrdinal, Occurrences: 1,
	}})

	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-seat"})
	require.NoError(t, err)
	_, err = fdb.RestoreSessionIDs(ctx, "s-seat")
	require.NoError(t, err)

	d, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	snap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	require.NoError(t, err)
	require.Len(t, snap.Signals, 1)
	assert.Equal(t, "alpha", snap.Signals[0].Dims.Seat, "restoring a session must preserve configured [friction] seat_patterns")
	assert.Contains(t, string(d.Markdown), "alpha")
}

func TestSaveFrictionDigestRejectsDeletedSkippedSession(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	liveF := makeFinding("live-1", friction.KindError, "Bash", "live failure", 0)
	seedFrictionFindingSession(t, fdb.DB, "live-1", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{liveF})
	seedFrictionFindingSession(t, fdb.DB, "skip-deleted", "2026-09-15T11:00:00Z", "2026-09-15T12:00:00Z", nil)
	require.NoError(t, fdb.DeleteSession(ctx, "skip-deleted"))

	snap := friction.StoredSnapshot{
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		Date:            "2026-09-15",
		Signals:         []friction.Signal{signalFromTestFinding(liveF)},
		SessionsScanned: 1,
		SessionsSkipped: []string{"skip-deleted"},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)

	err = fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date:            "2026-09-15",
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		BuiltAt:         time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
		Revision:        1,
		SessionsScanned: 1,
		SnapshotJSON:    snapJSON,
		SummaryJSON:     friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown:        md,
		MarkdownSHA256:  hex.EncodeToString(sum[:]),
		RunID:           "run-skip-deleted",
	}, []FrictionDigestSubject{
		{SubjectID: "live-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil)
	require.ErrorIs(t, err, ErrFrictionSubjectsChanged)
	got, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Nil(t, got, "rejected digest must not persist deleted skipped session ID")
}

func TestReconcileClearsStaleCountedBeforeFindingReturns(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	sharedA := makeFinding("sess-a", friction.KindError, "Bash", "shared error", 0)
	sharedB := makeFinding("sess-b", friction.KindError, "Bash", "shared error", 0)
	seedFrictionFindingSession(t, fdb.DB, "sess-a", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "sess-b", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", []db.FrictionFinding{sharedB})

	// Simulate sess-a having previously emitted sharedA (recorded in Counted)
	// and later losing the finding on rebuild while sess-b still holds it.
	snap := friction.StoredSnapshot{
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		Date:            "2026-09-15",
		Signals:         []friction.Signal{signalFromTestFinding(sharedB)},
		SessionsScanned: 2,
		Counted: []friction.PatternSubject{
			{Fingerprint: sharedA.Fingerprint, SubjectID: "sess-a"},
			{Fingerprint: sharedB.Fingerprint, SubjectID: "sess-b"},
		},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date:            "2026-09-15",
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		BuiltAt:         time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC),
		Revision:        1,
		SessionsScanned: 2,
		SnapshotJSON:    snapJSON,
		SummaryJSON:     friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown:        md,
		MarkdownSHA256:  hex.EncodeToString(sum[:]),
		RunID:           "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "sess-a", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "sess-b", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []FrictionPatternUpdate{
		{Fingerprint: sharedA.Fingerprint, Kind: "error", Title: sharedA.Title, Date: "2026-09-15", SubjectID: "sess-a", Ordinal: sharedA.MessageOrdinal, Occurrences: 1},
		{Fingerprint: sharedB.Fingerprint, Kind: "error", Title: sharedB.Title, Date: "2026-09-15", SubjectID: "sess-b", Ordinal: sharedB.MessageOrdinal, Occurrences: 1},
	}))

	// Trashing sess-b drops the shared pattern to 0 live signals and deletes
	// its friction_patterns row. Stale Counted entry (sharedA, sess-a) must
	// also be pruned so a future return of sharedA on sess-a is counted again.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"sess-b"})
	require.NoError(t, err)

	dAfterTrash, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	snapAfterTrash, err := friction.DecodeStoredSnapshot(dAfterTrash.SnapshotJSON)
	require.NoError(t, err)
	assert.NotContains(t, snapAfterTrash.Counted, friction.PatternSubject{Fingerprint: sharedA.Fingerprint, SubjectID: "sess-a"})

	// Restore sharedA on sess-a and restore sess-b, then rebuild via the real
	// Builder/SaveFrictionDigest path: SessionCount must reflect both live signals.
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "sess-a", []db.FrictionFinding{sharedA}, friction.RulesVersion, "h-a2"))
	_, err = fdb.RestoreSessionIDs(ctx, "sess-b")
	require.NoError(t, err)

	// Re-save the rebuilt digest using prior.Counted delta logic.
	dBefore, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	priorSnap, err := friction.DecodeStoredSnapshot(dBefore.SnapshotJSON)
	require.NoError(t, err)
	priorCounted := make(map[friction.PatternSubject]bool, len(priorSnap.Counted))
	for _, ps := range priorSnap.Counted {
		priorCounted[ps] = true
	}
	assert.False(t, priorCounted[friction.PatternSubject{Fingerprint: sharedA.Fingerprint, SubjectID: "sess-a"}])

	rebuiltSnap := friction.StoredSnapshot{
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		Date:            "2026-09-15",
		Signals:         []friction.Signal{signalFromTestFinding(sharedA), signalFromTestFinding(sharedB)},
		SessionsScanned: 2,
		Counted: []friction.PatternSubject{
			{Fingerprint: sharedA.Fingerprint, SubjectID: "sess-a"},
			{Fingerprint: sharedB.Fingerprint, SubjectID: "sess-b"},
		},
	}
	rebuiltJSON, err := friction.EncodeStoredSnapshot(rebuiltSnap)
	require.NoError(t, err)
	rebuiltMD := friction.RenderMarkdown(rebuiltSnap.DigestSnapshot)
	rebuiltSum := sha256.Sum256(rebuiltMD)
	var updates []FrictionPatternUpdate
	for _, f := range []db.FrictionFinding{sharedA, sharedB} {
		ps := friction.PatternSubject{Fingerprint: f.Fingerprint, SubjectID: f.SessionID}
		if !priorCounted[ps] {
			updates = append(updates, FrictionPatternUpdate{
				Fingerprint: f.Fingerprint, Kind: "error", Title: f.Title,
				Date: "2026-09-15", SubjectID: f.SessionID, Ordinal: f.MessageOrdinal, Occurrences: 1,
			})
		}
	}
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date:            "2026-09-15",
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		BuiltAt:         time.Date(2026, 9, 16, 1, 0, 0, 0, time.UTC),
		Revision:        dBefore.Revision + 1,
		SessionsScanned: 2,
		SnapshotJSON:    rebuiltJSON,
		SummaryJSON:     friction.RenderSummaryJSON(rebuiltSnap.DigestSnapshot),
		Markdown:        rebuiltMD,
		MarkdownSHA256:  hex.EncodeToString(rebuiltSum[:]),
		RunID:           "run-2",
	}, []FrictionDigestSubject{
		{SubjectID: "sess-a", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "sess-b", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, updates))

	patterns, _, err := fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{sharedA.Fingerprint}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 2, patterns[0].SessionCount, "both live sessions must be counted after stale Counted entry was pruned")
}

func TestReadOnlySQLite_SanitizesDigestsPatternsAndInsights(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	adb := annotationdb.New(fdb.DB)
	path := fdb.Path()

	oldF := makeFinding("s-old", friction.KindError, "Bash", "shared error", 0)
	newF := makeFinding("s-new", friction.KindError, "Bash", "shared error", 0)
	oldF.Evidence = "SECRET-OLD-DELETED"
	newF.Evidence = "LIVE-NEW-EVIDENCE"
	seedFrictionFindingSession(t, fdb.DB, "s-old", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", []db.FrictionFinding{oldF})
	seedFrictionFindingSession(t, fdb.DB, "s-new", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{newF})
	seedFrictionFindingSession(t, fdb.DB, "s-skip-del", "2026-09-14T12:00:00Z", "2026-09-14T13:00:00Z", nil)

	snapOld := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-14",
		Signals: []friction.Signal{signalFromTestFinding(oldF)}, SessionsScanned: 1,
		SessionsSkipped: []string{"s-skip-del"},
	}
	snapOldJSON, err := friction.EncodeStoredSnapshot(snapOld)
	require.NoError(t, err)
	mdOld := friction.RenderMarkdown(snapOld.DigestSnapshot)
	sumOld := sha256.Sum256(mdOld)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapOldJSON, SummaryJSON: friction.RenderSummaryJSON(snapOld.DigestSnapshot),
		Markdown: mdOld, MarkdownSHA256: hex.EncodeToString(sumOld[:]), RunID: "run-old",
	}, []FrictionDigestSubject{
		{SubjectID: "s-old", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
	}, []FrictionPatternUpdate{{
		Fingerprint: oldF.Fingerprint, Kind: "error", Title: oldF.Title,
		Date: "2026-09-14", SubjectID: "s-old", Ordinal: oldF.MessageOrdinal, Occurrences: 1,
	}}))

	saveTestDigest(t, fdb, "2026-09-15", []friction.Signal{signalFromTestFinding(newF)}, []string{"s-new"}, []FrictionPatternUpdate{{
		Fingerprint: newF.Fingerprint, Kind: "error", Title: newF.Title,
		Date: "2026-09-15", SubjectID: "s-new", Ordinal: newF.MessageOrdinal, Occurrences: 1,
	}})

	// Seed a friction_review insight for the 2026-09-14 digest and another clean
	// revision-matched insight for 2026-09-15 after trashing an unrelated session.
	staleID, err := adb.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-14", DateTo: "2026-09-14",
		Content: "stale summary quoting SECRET-OLD-DELETED", CacheKey: "k-stale",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
	})
	require.NoError(t, err)
	cleanID, err := adb.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "clean summary for s-new", CacheKey: "k-clean",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
	})
	require.NoError(t, err)

	// Simulate pre-upgrade deletion of the OLDER session (s-old) and skipped
	// session without reconciling friction tables. Notice p.last_subject_id is
	// still the live session s-new!
	_, err = fdb.Writer().Exec(ctx, `DELETE FROM sessions WHERE id IN ('s-old', 's-skip-del')`)
	require.NoError(t, err)
	require.NoError(t, fdb.Close())

	roCore, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = roCore.Close() })
	roFDB := New(roCore)
	roADB := annotationdb.New(roCore)

	// Digest read strips deleted session text and skipped session ID.
	dOld, err := roFDB.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, dOld)
	assert.Equal(t, 0, dOld.SessionsScanned)
	assert.NotContains(t, string(dOld.Markdown), "SECRET-OLD-DELETED")
	assert.NotContains(t, string(dOld.Markdown), "s-skip-del")

	// Digest list reports live SessionsScanned.
	digests, err := roFDB.ListFrictionDigests(ctx, "2026-09-14", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, digests, 2)
	assert.Equal(t, 1, digests[0].SessionsScanned) // 2026-09-15
	assert.Equal(t, 0, digests[1].SessionsScanned) // 2026-09-14

	// Pattern list recomputes exact counts even though the older session was
	// deleted while last_subject_id (s-new) remained live.
	patterns, _, err := roFDB.ListFrictionPatterns(ctx, FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 1, patterns[0].SessionCount)
	assert.Equal(t, 1, patterns[0].OccurrenceCount)
	assert.Equal(t, "2026-09-15", patterns[0].FirstSeenDate)
	assert.Equal(t, "2026-09-15", patterns[0].LastSeenDate)
	assert.Equal(t, "s-new", patterns[0].LastSubjectID)

	// Stale insight is hidden across all three insight read paths, while the
	// clean insight remains visible.
	gotStale, err := roADB.GetInsight(ctx, staleID)
	require.NoError(t, err)
	assert.Nil(t, gotStale)
	gotStaleCache, err := roADB.GetCachedInsight(ctx, "k-stale")
	require.NoError(t, err)
	assert.Nil(t, gotStaleCache)
	gotClean, err := roADB.GetInsight(ctx, cleanID)
	require.NoError(t, err)
	require.NotNil(t, gotClean)
	gotCleanCache, err := roADB.GetCachedInsight(ctx, "k-clean")
	require.NoError(t, err)
	require.NotNil(t, gotCleanCache)
	listed, err := roADB.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, cleanID, listed[0].ID)
}

func TestReadOnlySQLite_OverBudgetSkippedSessionMatchesGetAndList(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	seedFrictionFindingSession(t, fdb.DB, "s-scan", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-overbudget", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-trashed", "2026-09-15T14:00:00Z", "2026-09-15T15:00:00Z", nil)

	// Revision 1 scanned s-scan and s-overbudget (recording both in
	// friction_digest_sessions). Revision 2 rebuilt after s-overbudget grew
	// over budget: s-overbudget stays in friction_digest_sessions and moves
	// into SessionsSkipped, leaving SessionsScanned = 1.
	snap1 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 1, SessionsSkipped: []string{"s-overbudget"},
	}
	snap1JSON, err := friction.EncodeStoredSnapshot(snap1)
	require.NoError(t, err)
	md1 := friction.RenderMarkdown(snap1.DigestSnapshot)
	sum1 := sha256.Sum256(md1)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snap1JSON, SummaryJSON: friction.RenderSummaryJSON(snap1.DigestSnapshot),
		Markdown: md1, MarkdownSHA256: hex.EncodeToString(sum1[:]), RunID: "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-scan", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-overbudget", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))
	require.NoError(t, fdb.Close())

	roCore, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	roFDB := New(roCore)
	got, err := roFDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, got)
	listed, err := roFDB.ListFrictionDigests(ctx, "2026-09-15", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, 1, got.SessionsScanned, "clean over-budget digest must report 1 scanned session via Get")
	assert.Equal(t, 1, listed[0].SessionsScanned, "clean over-budget digest must report 1 scanned session via List")
	require.NoError(t, roCore.Close())

	// Also verify parity when a second scanned session on that day was deleted
	// pre-upgrade while s-overbudget remains live in SessionsSkipped.
	rwCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	rwFDB := New(rwCore)
	snap2 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 2, SessionsSkipped: []string{"s-overbudget"},
	}
	snap2JSON, err := friction.EncodeStoredSnapshot(snap2)
	require.NoError(t, err)
	md2 := friction.RenderMarkdown(snap2.DigestSnapshot)
	sum2 := sha256.Sum256(md2)
	require.NoError(t, rwFDB.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 1, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 2,
		SnapshotJSON: snap2JSON, SummaryJSON: friction.RenderSummaryJSON(snap2.DigestSnapshot),
		Markdown: md2, MarkdownSHA256: hex.EncodeToString(sum2[:]), RunID: "run-2",
	}, []FrictionDigestSubject{
		{SubjectID: "s-scan", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-overbudget", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-trashed", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))
	_, err = rwFDB.Writer().Exec(ctx, `UPDATE sessions SET deleted_at = '2026-09-16T02:00:00Z' WHERE id = 's-trashed'`)
	require.NoError(t, err)
	require.NoError(t, rwCore.Close())

	roCore2, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = roCore2.Close() })
	roFDB2 := New(roCore2)
	got2, err := roFDB2.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, got2)
	listed2, err := roFDB2.ListFrictionDigests(ctx, "2026-09-15", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, listed2, 1)
	assert.Equal(t, 1, got2.SessionsScanned, "dirty digest with live over-budget skipped session must report 1 via Get")
	assert.Equal(t, 1, listed2[0].SessionsScanned, "dirty digest with live over-budget skipped session must report 1 via List")
}

func TestReconcileMultiDayTrashPrunesStaleCountedOnAffectedDate(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	sharedF := func(sessionID string) db.FrictionFinding {
		f := db.FrictionFinding{
			SessionID: sessionID, Kind: "error", Detector: "error",
			ToolName: "Bash", Text: "shared flaky build", Evidence: "err-" + sessionID,
			Title: "Bash: shared flaky build", MessageOrdinal: new(1), Seq: 1,
			RulesVersion: friction.RulesVersion,
		}
		f.Fingerprint = signalFromTestFinding(f).Fingerprint()
		return f
	}
	fA := sharedF("s-a")
	fB := sharedF("s-b")

	// Day 1 has s-a (finding removed, but Counted still carries (fp, s-a)) and
	// unrelated session s-u (no findings). Day 2 has s-b (active finding fp).
	seedFrictionFindingSession(t, fdb.DB, "s-a", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-u", "2026-09-14T12:00:00Z", "2026-09-14T13:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-b", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{fB})

	snapDay1 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-14",
		Signals: []friction.Signal{}, SessionsScanned: 2,
		Counted: []friction.PatternSubject{{Fingerprint: fA.Fingerprint, SubjectID: "s-a"}},
	}
	snapDay1JSON, err := friction.EncodeStoredSnapshot(snapDay1)
	require.NoError(t, err)
	md1 := friction.RenderMarkdown(snapDay1.DigestSnapshot)
	sum1 := sha256.Sum256(md1)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 14, 23, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snapDay1JSON, SummaryJSON: friction.RenderSummaryJSON(snapDay1.DigestSnapshot),
		Markdown: md1, MarkdownSHA256: hex.EncodeToString(sum1[:]), RunID: "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-a", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-u", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
	}, []FrictionPatternUpdate{{
		Fingerprint: fA.Fingerprint, Kind: "error", Title: fA.Title,
		Date: "2026-09-14", SubjectID: "s-a", Ordinal: fA.MessageOrdinal, Occurrences: 1,
	}}))

	saveTestDigest(t, fdb, "2026-09-15", []friction.Signal{signalFromTestFinding(fB)}, []string{"s-b"}, []FrictionPatternUpdate{{
		Fingerprint: fB.Fingerprint, Kind: "error", Title: fB.Title,
		Date: "2026-09-15", SubjectID: "s-b", Ordinal: fB.MessageOrdinal, Occurrences: 1,
	}})

	// Trash unrelated s-u on Day 1 alongside s-b on Day 2 in a single batch.
	// Day 1 is in affectedDates because of s-u, even though its local rebuild
	// did not touch fA.Fingerprint — the Counted cleanup must still prune the
	// stale (fp, s-a) pair from Day 1.
	n, err := fdb.SoftDeleteSessions(ctx, []string{"s-u", "s-b"})
	require.NoError(t, err)
	require.Equal(t, 2, n)

	d1, err := fdb.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, d1)
	decoded, err := friction.DecodeStoredSnapshot(d1.SnapshotJSON)
	require.NoError(t, err)
	assert.Empty(t, decoded.Counted, "stale (fp, s-a) pair on affected Day 1 must be pruned during multi-day trash")
}

func TestReconcileRestoreOverBudgetSessionPreservesSkippedCount(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	seedFrictionFindingSession(t, fdb.DB, "s-scan", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-overbudget", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", nil)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-overbudget", nil, friction.SkippedRulesVersion, "h-skip"))

	snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 1, SessionsSkipped: []string{"s-overbudget"},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	// Production review.Runner.BuildDate never inserts over-budget skipped
	// sessions into friction_digest_sessions; only s-scan is a digest member.
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-scan", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-overbudget"})
	require.NoError(t, err)

	dTrashed, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, dTrashed)
	assert.Equal(t, 1, dTrashed.SessionsScanned)
	trashedSnap, err := friction.DecodeStoredSnapshot(dTrashed.SnapshotJSON)
	require.NoError(t, err)
	assert.Empty(t, trashedSnap.SessionsSkipped)

	_, err = fdb.RestoreSessionIDs(ctx, "s-overbudget")
	require.NoError(t, err)

	dRestored, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, dRestored)
	assert.Equal(t, 1, dRestored.SessionsScanned, "restoring an over-budget session must not inflate SessionsScanned")
	restoredSnap, err := friction.DecodeStoredSnapshot(dRestored.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, []string{"s-overbudget"}, restoredSnap.SessionsSkipped)

	listed, err := fdb.ListFrictionDigests(ctx, "2026-09-15", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, 1, listed[0].SessionsScanned)
}

func TestReconcileCountedOnlyCleanupPreservesCleanInsightAndRevision(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	adb := annotationdb.New(fdb.DB)
	path := fdb.Path()

	liveF := makeFinding("s-live", friction.KindError, "Bash", "live failure", 0)
	trashedF := makeFinding("s-trashed", friction.KindError, "Bash", "old trashed failure", 0)
	seedFrictionFindingSession(t, fdb.DB, "s-live", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{liveF})
	seedFrictionFindingSession(t, fdb.DB, "s-trashed", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", []db.FrictionFinding{trashedF})

	// Revision 1 included both s-live and s-trashed, and saved a pre-trash summary.
	snap1 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		Signals:         []friction.Signal{signalFromTestFinding(liveF), signalFromTestFinding(trashedF)},
		SessionsScanned: 2,
		Counted: []friction.PatternSubject{
			{Fingerprint: liveF.Fingerprint, SubjectID: "s-live"},
			{Fingerprint: trashedF.Fingerprint, SubjectID: "s-trashed"},
		},
	}
	snap1JSON, err := friction.EncodeStoredSnapshot(snap1)
	require.NoError(t, err)
	md1 := friction.RenderMarkdown(snap1.DigestSnapshot)
	sum1 := sha256.Sum256(md1)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snap1JSON, SummaryJSON: friction.RenderSummaryJSON(snap1.DigestSnapshot),
		Markdown: md1, MarkdownSHA256: hex.EncodeToString(sum1[:]), RunID: "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-live", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-trashed", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []FrictionPatternUpdate{
		{Fingerprint: liveF.Fingerprint, Kind: "error", Title: liveF.Title, Date: "2026-09-15", SubjectID: "s-live", Ordinal: liveF.MessageOrdinal, Occurrences: 1},
		{Fingerprint: trashedF.Fingerprint, Kind: "error", Title: trashedF.Title, Date: "2026-09-15", SubjectID: "s-trashed", Ordinal: trashedF.MessageOrdinal, Occurrences: 1},
	}))

	preTrashInsightID, err := adb.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "pre-trash summary quoting old trashed failure", CacheKey: "k-pre-trash-rev1",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
	})
	require.NoError(t, err)

	// Mark s-trashed deleted directly (pre-upgrade behavior), then rebuild
	// Revision 2 without s-trashed in visible signals/counts while Counted
	// retains historical bookkeeping, and save a clean Revision 2 summary.
	_, err = fdb.Writer().Exec(ctx, `UPDATE sessions SET deleted_at = '2026-09-16T01:00:00Z' WHERE id = 's-trashed'`)
	require.NoError(t, err)

	snap2 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		Signals: []friction.Signal{signalFromTestFinding(liveF)}, SessionsScanned: 1,
		Counted: []friction.PatternSubject{
			{Fingerprint: liveF.Fingerprint, SubjectID: "s-live"},
			{Fingerprint: trashedF.Fingerprint, SubjectID: "s-trashed"},
		},
	}
	snap2JSON, err := friction.EncodeStoredSnapshot(snap2)
	require.NoError(t, err)
	md2 := friction.RenderMarkdown(snap2.DigestSnapshot)
	sum2 := sha256.Sum256(md2)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 2, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
		SnapshotJSON: snap2JSON, SummaryJSON: friction.RenderSummaryJSON(snap2.DigestSnapshot),
		Markdown: md2, MarkdownSHA256: hex.EncodeToString(sum2[:]), RunID: "run-2",
	}, []FrictionDigestSubject{
		{SubjectID: "s-live", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	insightID, err := adb.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "clean post-trash summary", CacheKey: "k-clean-post-trash",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"2"}}`,
	})
	require.NoError(t, err)
	require.NoError(t, fdb.Close())

	reopened, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	rfdb := New(reopened)
	radb := annotationdb.New(reopened)

	d, err := rfdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 2, d.Revision, "Counted-only cleanup must not bump digest revision")
	cleanedSnap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, []friction.PatternSubject{{Fingerprint: liveF.Fingerprint, SubjectID: "s-live"}}, cleanedSnap.Counted)

	// Stale Revision 1 pre-trash summary must be deleted across Get, Cache, and List.
	gotStale, err := radb.GetInsight(ctx, preTrashInsightID)
	require.NoError(t, err)
	assert.Nil(t, gotStale, "stale pre-trash Revision 1 summary must be removed on startup")
	cachedStale, err := radb.GetCachedInsight(ctx, "k-pre-trash-rev1")
	require.NoError(t, err)
	assert.Nil(t, cachedStale, "stale pre-trash Revision 1 cache entry must be removed on startup")

	// Clean Revision 2 summary must survive across Get, Cache, and List.
	got, err := radb.GetInsight(ctx, insightID)
	require.NoError(t, err)
	require.NotNil(t, got, "Counted-only cleanup must preserve clean post-trash friction_review insight")
	cached, err := radb.GetCachedInsight(ctx, "k-clean-post-trash")
	require.NoError(t, err)
	require.NotNil(t, cached)
	listed, err := radb.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, insightID, listed[0].ID)
}

func TestReconcileFormerlySkippedSessionNowReviewableOnLaterDate(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	// s-evolved was skipped on Day 1 (2026-09-10) and later became reviewable
	// on Day 5 (2026-09-15), where it is now recorded in friction_digest_sessions.
	fDay1 := makeFinding("s-live-1", friction.KindError, "Bash", "day 1 error", 0)
	fEvolved := makeFinding("s-evolved", friction.KindError, "Bash", "day 5 error", 0)
	seedFrictionFindingSession(t, fdb.DB, "s-live-1", "2026-09-10T10:00:00Z", "2026-09-10T11:00:00Z", []db.FrictionFinding{fDay1})
	seedFrictionFindingSession(t, fdb.DB, "s-evolved", "2026-09-10T12:00:00Z", "2026-09-15T13:00:00Z", []db.FrictionFinding{fEvolved})

	snap1 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-10",
		Signals: []friction.Signal{signalFromTestFinding(fDay1)}, SessionsScanned: 1,
		SessionsSkipped: []string{"s-evolved"},
	}
	snap1JSON, err := friction.EncodeStoredSnapshot(snap1)
	require.NoError(t, err)
	md1 := friction.RenderMarkdown(snap1.DigestSnapshot)
	sum1 := sha256.Sum256(md1)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-10", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snap1JSON, SummaryJSON: friction.RenderSummaryJSON(snap1.DigestSnapshot),
		Markdown: md1, MarkdownSHA256: hex.EncodeToString(sum1[:]), RunID: "run-day1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-live-1", Date: "2026-09-10", SubjectKind: friction.SubjectSession},
	}, nil))

	saveTestDigest(t, fdb, "2026-09-15", []friction.Signal{signalFromTestFinding(fEvolved)}, []string{"s-evolved"}, []FrictionPatternUpdate{{
		Fingerprint: fEvolved.Fingerprint, Kind: "error", Title: fEvolved.Title,
		Date: "2026-09-15", SubjectID: "s-evolved", Ordinal: fEvolved.MessageOrdinal, Occurrences: 1,
	}})

	// Trashing s-evolved must scrub it from BOTH Day 5 and Day 1's sessions_skipped.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-evolved"})
	require.NoError(t, err)
	d1, err := fdb.GetFrictionDigest(ctx, "2026-09-10")
	require.NoError(t, err)
	assert.NotContains(t, string(d1.SnapshotJSON), "s-evolved")
	assert.NotContains(t, string(d1.Markdown), "s-evolved")

	// Also verify startup upgrade backfill + scrub for pre-upgrade state where
	// friction_digest_skipped_sessions did not yet exist and s-evolved was
	// trashed directly without running reconcile.
	_, err = fdb.Writer().Exec(ctx, `UPDATE friction_digests SET snapshot_json = ? WHERE date = '2026-09-10'`, string(snap1JSON))
	require.NoError(t, err)
	_, err = fdb.Writer().Exec(ctx, `DROP TABLE friction_digest_skipped_sessions`)
	require.NoError(t, err)
	_, err = fdb.Writer().Exec(ctx, `DELETE FROM stats WHERE key = 'friction_digest_skipped_backfill_v1'`)
	require.NoError(t, err)
	require.NoError(t, fdb.Close())

	reopened, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	rfdb := New(reopened)
	d1After, err := rfdb.GetFrictionDigest(ctx, "2026-09-10")
	require.NoError(t, err)
	assert.NotContains(t, string(d1After.SnapshotJSON), "s-evolved", "startup must backfill skipped index and scrub formerly skipped session from original digest")
}

func TestSkippedSessionLookupAvoidsDigestScanWithStaleStats(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	// Seed clean digests plus 1 digest with a skipped session.
	seedFrictionFindingSession(t, fdb.DB, "s-skip-target", "2026-09-10T10:00:00Z", "2026-09-10T11:00:00Z", nil)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-skip-target", nil, friction.SkippedRulesVersion, "h-skip"))

	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for i := range 25 {
		date := base.AddDate(0, 0, i).Format("2006-01-02")
		snap := friction.StoredSnapshot{
			Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: date,
			SessionsScanned: 0,
		}
		if i == 0 {
			snap.SessionsSkipped = []string{"s-skip-target"}
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: base.AddDate(0, 0, i+1), Revision: 1, SessionsScanned: 0,
			SnapshotJSON: snapJSON, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
			MarkdownSHA256: "sha", RunID: "run-" + date,
		}, nil, nil))
	}

	// Simulate stale sqlite_stat1 (e.g. from an earlier empty/small table).
	_, err := fdb.Writer().Exec(ctx, `ANALYZE`)
	require.NoError(t, err)
	_, err = fdb.Writer().Exec(ctx, `DELETE FROM sqlite_stat1 WHERE tbl = 'friction_digest_skipped_sessions'`)
	require.NoError(t, err)

	var details []string
	rows, err := fdb.Reader().QueryContext(ctx, `
		EXPLAIN QUERY PLAN
		SELECT DISTINCT date
		FROM friction_digest_skipped_sessions
		WHERE subject_id IN ('s-skip-target')`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var (
			id, parent, notused int
			detail              string
		)
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "SEARCH friction_digest_skipped_sessions USING COVERING INDEX")
	assert.NotContains(t, plan, "SCAN friction_digests")

	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-skip-target"})
	require.NoError(t, err)
	d0, err := fdb.GetFrictionDigest(ctx, base.Format("2006-01-02"))
	require.NoError(t, err)
	assert.NotContains(t, string(d0.SnapshotJSON), "s-skip-target")
}

func TestReconcileRestoreRecoversMultiDaySkippedSession(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	// Session s-resumed-skip is skipped on Day 1 (2026-09-14), then resumed and
	// skipped again on Day 2 (2026-09-15).
	seedFrictionFindingSession(t, fdb.DB, "s-resumed-skip", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", nil)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-resumed-skip", nil, friction.SkippedRulesVersion, "h-skip-1"))

	saveSkippedDay := func(date string, builtAt time.Time) {
		snap := friction.StoredSnapshot{
			Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: date,
			SessionsScanned: 0, SessionsSkipped: []string{"s-resumed-skip"},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		md := friction.RenderMarkdown(snap.DigestSnapshot)
		sum := sha256.Sum256(md)
		require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: builtAt, Revision: 1, SessionsScanned: 0,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-" + date,
		}, nil, nil))
	}

	saveSkippedDay("2026-09-14", time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
	// Resume on Day 2 so ended_at advances to 2026-09-15.
	_, err := fdb.Writer().Exec(ctx, `UPDATE sessions SET ended_at = '2026-09-15T14:00:00Z' WHERE id = 's-resumed-skip'`)
	require.NoError(t, err)
	saveSkippedDay("2026-09-15", time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))

	// Trash clears s-resumed-skip from BOTH digests while keeping skipped
	// date membership for Restore.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-resumed-skip"})
	require.NoError(t, err)
	for _, date := range []string{"2026-09-14", "2026-09-15"} {
		d, err := fdb.GetFrictionDigest(ctx, date)
		require.NoError(t, err)
		assert.NotContains(t, string(d.SnapshotJSON), "s-resumed-skip", "Trash must clear %s", date)
	}

	// Restore recovers s-resumed-skip on BOTH Day 1 and Day 2.
	_, err = fdb.RestoreSession(ctx, "s-resumed-skip")
	require.NoError(t, err)
	for _, date := range []string{"2026-09-14", "2026-09-15"} {
		d, err := fdb.GetFrictionDigest(ctx, date)
		require.NoError(t, err)
		snap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
		require.NoError(t, err)
		assert.Equal(t, []string{"s-resumed-skip"}, snap.SessionsSkipped, "Restore must recover skipped membership on %s", date)
	}

	// Permanent Delete removes both digest entries and lookup rows.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-resumed-skip"})
	require.NoError(t, err)
	deleted, err := fdb.DeleteSessionIfTrashed(ctx, "s-resumed-skip")
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
	for _, date := range []string{"2026-09-14", "2026-09-15"} {
		d, err := fdb.GetFrictionDigest(ctx, date)
		require.NoError(t, err)
		assert.NotContains(t, string(d.SnapshotJSON), "s-resumed-skip")
	}
	var remaining int
	require.NoError(t, fdb.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_digest_skipped_sessions WHERE subject_id = 's-resumed-skip'`,
	).Scan(&remaining))
	assert.Zero(t, remaining, "permanent deletion must remove skipped lookup rows")
}

func TestReconcileRestoreRecoversDay1SkippedAndDay2ReviewedSession(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	// Session s-skip-then-review is skipped on Day 1 (2026-09-14), then
	// becomes reviewable and is reviewed on Day 2 (2026-09-15).
	seedFrictionFindingSession(t, fdb.DB, "s-skip-then-review", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", nil)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-skip-then-review", nil, friction.SkippedRulesVersion, "h-skip"))

	day1Snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-14",
		SessionsScanned: 0, SessionsSkipped: []string{"s-skip-then-review"},
	}
	day1JSON, err := friction.EncodeStoredSnapshot(day1Snap)
	require.NoError(t, err)
	day1MD := friction.RenderMarkdown(day1Snap.DigestSnapshot)
	day1Sum := sha256.Sum256(day1MD)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 0,
		SnapshotJSON: day1JSON, SummaryJSON: friction.RenderSummaryJSON(day1Snap.DigestSnapshot),
		Markdown: day1MD, MarkdownSHA256: hex.EncodeToString(day1Sum[:]), RunID: "run-day1",
	}, nil, nil))

	// On Day 2 the session is reviewed (rules_version is no longer :skipped)
	// and has a genuine error finding recorded on 2026-09-15.
	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-skip-then-review", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "day2 failure",
		Ordinal: new(2), OccurredAt: time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC),
	}
	_, err = fdb.Writer().Exec(ctx, `UPDATE sessions SET ended_at = '2026-09-15T14:00:00Z' WHERE id = 's-skip-then-review'`)
	require.NoError(t, err)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-skip-then-review", []db.FrictionFinding{{
		SessionID: "s-skip-then-review", Kind: string(sig.Kind), Detector: sig.Detector,
		MessageOrdinal: sig.Ordinal, ToolName: sig.ToolName, Text: sig.Text,
		Title: sig.Title(), Fingerprint: sig.Fingerprint(),
		OccurredAt: new(sig.OccurredAt), Seq: 1,
	}}, friction.RulesVersion, "h-reviewed"))

	day2Snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-15", SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: "s-skip-then-review"}},
	}
	day2JSON, err := friction.EncodeStoredSnapshot(day2Snap)
	require.NoError(t, err)
	day2MD := friction.RenderMarkdown(day2Snap.DigestSnapshot)
	day2Sum := sha256.Sum256(day2MD)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: day2JSON, SummaryJSON: friction.RenderSummaryJSON(day2Snap.DigestSnapshot),
		Markdown: day2MD, MarkdownSHA256: hex.EncodeToString(day2Sum[:]), RunID: "run-day2",
	}, []FrictionDigestSubject{
		{SubjectID: "s-skip-then-review", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
		Date: "2026-09-15", Occurrences: 1, SubjectID: "s-skip-then-review", Ordinal: sig.Ordinal,
	}}))

	// Trash removes the session from BOTH Day 1 (skipped) and Day 2 (reviewed).
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-skip-then-review"})
	require.NoError(t, err)
	for _, date := range []string{"2026-09-14", "2026-09-15"} {
		d, err := fdb.GetFrictionDigest(ctx, date)
		require.NoError(t, err)
		assert.NotContains(t, string(d.SnapshotJSON), "s-skip-then-review", "Trash must scrub %s", date)
	}

	// Restore must return s-skip-then-review to BOTH Day 1 (skipped) AND Day 2 (reviewed).
	_, err = fdb.RestoreSession(ctx, "s-skip-then-review")
	require.NoError(t, err)

	d1, err := fdb.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	s1, err := friction.DecodeStoredSnapshot(d1.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, []string{"s-skip-then-review"}, s1.SessionsSkipped, "Restore must recover historical skipped day even after session was reviewed on Day 2")

	d2, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	s2, err := friction.DecodeStoredSnapshot(d2.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, 1, s2.SessionsScanned)
	require.Len(t, s2.Signals, 1)
	assert.Equal(t, "s-skip-then-review", s2.Signals[0].SubjectID)
	assert.Empty(t, s2.SessionsSkipped)
}

func TestStartupPurgesStaleRevisionInsightAfterSkippedSessionRemoved(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	adb := annotationdb.New(fdb.DB)
	path := fdb.Path()

	seedFrictionFindingSession(t, fdb.DB, "s-live", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-skip", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", nil)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-skip", nil, friction.SkippedRulesVersion, "h-skip"))

	// Revision 1 includes s-skip in SessionsSkipped (not in friction_digest_sessions).
	snap1 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 1, SessionsSkipped: []string{"s-skip"},
	}
	snap1JSON, err := friction.EncodeStoredSnapshot(snap1)
	require.NoError(t, err)
	md1 := friction.RenderMarkdown(snap1.DigestSnapshot)
	sum1 := sha256.Sum256(md1)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snap1JSON, SummaryJSON: friction.RenderSummaryJSON(snap1.DigestSnapshot),
		Markdown: md1, MarkdownSHA256: hex.EncodeToString(sum1[:]), RunID: "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-live", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	rev1ID, err := adb.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "stale rev1 quoting s-skip", CacheKey: "k-skip-rev1",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
	})
	require.NoError(t, err)

	// Pre-upgrade trash s-skip, then rebuild Revision 2 so s-skip is no longer
	// referenced anywhere in friction_digests or friction_digest_sessions.
	_, err = fdb.Writer().Exec(ctx, `UPDATE sessions SET deleted_at = '2026-09-16T01:00:00Z' WHERE id = 's-skip'`)
	require.NoError(t, err)
	snap2 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 1,
	}
	snap2JSON, err := friction.EncodeStoredSnapshot(snap2)
	require.NoError(t, err)
	md2 := friction.RenderMarkdown(snap2.DigestSnapshot)
	sum2 := sha256.Sum256(md2)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 2, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
		SnapshotJSON: snap2JSON, SummaryJSON: friction.RenderSummaryJSON(snap2.DigestSnapshot),
		Markdown: md2, MarkdownSHA256: hex.EncodeToString(sum2[:]), RunID: "run-2",
	}, []FrictionDigestSubject{
		{SubjectID: "s-live", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	rev2ID, err := adb.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Content: "clean rev2 summary", CacheKey: "k-skip-rev2",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"2"}}`,
	})
	require.NoError(t, err)
	require.NoError(t, fdb.Close())

	reopened, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	radb := annotationdb.New(reopened)

	got1, err := radb.GetInsight(ctx, rev1ID)
	require.NoError(t, err)
	assert.Nil(t, got1, "stale Revision 1 summary must be removed on startup even when skipped session is no longer referenced")
	cached1, err := radb.GetCachedInsight(ctx, "k-skip-rev1")
	require.NoError(t, err)
	assert.Nil(t, cached1)

	got2, err := radb.GetInsight(ctx, rev2ID)
	require.NoError(t, err)
	require.NotNil(t, got2)
	listed, err := radb.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, rev2ID, listed[0].ID)
}

func TestReconcileCountedCleanupAdvancesRevisionAgainstConcurrentRebuild(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	sharedF := func(sessionID string) db.FrictionFinding {
		f := db.FrictionFinding{
			SessionID: sessionID, Kind: "error", Detector: "error",
			ToolName: "Bash", Text: "shared concurrent error", Evidence: "err-" + sessionID,
			Title: "Bash: shared concurrent error", MessageOrdinal: new(1), Seq: 1,
			RulesVersion: friction.RulesVersion,
		}
		f.Fingerprint = signalFromTestFinding(f).Fingerprint()
		return f
	}
	f1, f2, f3 := sharedF("s-day1"), sharedF("s-day2"), sharedF("s-day3")
	fp := f1.Fingerprint

	seedFrictionFindingSession(t, fdb.DB, "s-day1", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", []db.FrictionFinding{f1})
	seedFrictionFindingSession(t, fdb.DB, "s-day2", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{f2})
	seedFrictionFindingSession(t, fdb.DB, "s-day3", "2026-09-16T10:00:00Z", "2026-09-16T11:00:00Z", []db.FrictionFinding{f3})

	// Build 3 days with the same error fingerprint.
	for _, day := range []struct {
		date string
		f    db.FrictionFinding
	}{
		{"2026-09-14", f1},
		{"2026-09-15", f2},
		{"2026-09-16", f3},
	} {
		sig := signalFromTestFinding(day.f)
		snap := friction.StoredSnapshot{
			Timezone: "UTC", RulesVersion: friction.RulesVersion,
			Date: day.date, SessionsScanned: 1, Signals: []friction.Signal{sig},
			Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: day.f.SessionID}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		md := friction.RenderMarkdown(snap.DigestSnapshot)
		sum := sha256.Sum256(md)
		require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
			Date: day.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-" + day.date,
		}, []FrictionDigestSubject{
			{SubjectID: day.f.SessionID, Date: day.date, SubjectKind: friction.SubjectSession},
		}, []FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: day.f.Title, Date: day.date,
			SubjectID: day.f.SessionID, Ordinal: day.f.MessageOrdinal, Occurrences: 1,
		}}))
	}

	// Remove Day 1's finding and rebuild Day 1 to revision 2 (retaining (fp, s-day1) in Counted).
	day1Rev2Snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1,
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-day1"}},
	}
	day1Rev2JSON, err := friction.EncodeStoredSnapshot(day1Rev2Snap)
	require.NoError(t, err)
	day1Rev2MD := friction.RenderMarkdown(day1Rev2Snap.DigestSnapshot)
	day1Rev2Sum := sha256.Sum256(day1Rev2MD)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 1, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
		SnapshotJSON: day1Rev2JSON, SummaryJSON: friction.RenderSummaryJSON(day1Rev2Snap.DigestSnapshot),
		Markdown: day1Rev2MD, MarkdownSHA256: hex.EncodeToString(day1Rev2Sum[:]), RunID: "run-day1-r2",
	}, nil, nil))

	// A concurrent rebuild of Day 1 reads revision 2 (with (fp, s-day1) still
	// in Counted -> zero pattern delta) as Day 1's finding returns, then Day 2
	// is trashed immediately before Day 1 commits.
	sig1 := signalFromTestFinding(f1)
	staleRebuildSnap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1, Signals: []friction.Signal{sig1},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-day1"}},
	}
	staleJSON, err := friction.EncodeStoredSnapshot(staleRebuildSnap)
	require.NoError(t, err)
	staleMD := friction.RenderMarkdown(staleRebuildSnap.DigestSnapshot)
	staleSum := sha256.Sum256(staleMD)

	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-day2"})
	require.NoError(t, err)

	// Day 1's Counted cleanup must have pruned (fp, s-day1) AND advanced
	// revision from 2 to 3 so the stale delta=0 rebuild is rejected.
	d1, err := fdb.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	assert.Equal(t, 3, d1.Revision, "Counted cleanup on Day 1 must advance revision")

	err = fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 2, 0, 0, 0, time.UTC), Revision: 3, SessionsScanned: 1,
		SnapshotJSON: staleJSON, SummaryJSON: friction.RenderSummaryJSON(staleRebuildSnap.DigestSnapshot),
		Markdown: staleMD, MarkdownSHA256: hex.EncodeToString(staleSum[:]), RunID: "run-stale",
	}, nil, nil)
	require.ErrorIs(t, err, ErrFrictionDigestConflict, "stale rebuild using pre-cleanup Counted must conflict")

	// Fresh rebuild reading revision 3 (empty Counted) counts Day 1 again -> 2 live sessions.
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 3, 0, 0, 0, time.UTC), Revision: 4, SessionsScanned: 1,
		SnapshotJSON: staleJSON, SummaryJSON: friction.RenderSummaryJSON(staleRebuildSnap.DigestSnapshot),
		Markdown: staleMD, MarkdownSHA256: hex.EncodeToString(staleSum[:]), RunID: "run-fresh",
	}, nil, []FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: f1.Title, Date: "2026-09-14",
		SubjectID: "s-day1", Ordinal: f1.MessageOrdinal, Occurrences: 1,
	}}))

	patterns, _, err := fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 2, patterns[0].OccurrenceCount)
	assert.Equal(t, 2, patterns[0].SessionCount)
}

func TestReconcileTrashPreservesHistoricalCountOfNowOverBudgetSession(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)

	// Review two clean sessions on Day 1 (no findings).
	seedFrictionFindingSession(t, fdb.DB, "s-grew-over", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)
	seedFrictionFindingSession(t, fdb.DB, "s-trashed-peer", "2026-09-15T12:00:00Z", "2026-09-15T13:00:00Z", nil)

	snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-15", SessionsScanned: 2,
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-1",
	}, []FrictionDigestSubject{
		{SubjectID: "s-grew-over", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-trashed-peer", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	// s-grew-over later grows over budget without rebuilding Day 1.
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-grew-over", nil, friction.SkippedRulesVersion, "h-over"))

	// Trashing s-trashed-peer must preserve s-grew-over's historical scanned count.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-trashed-peer"})
	require.NoError(t, err)

	d, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	decoded, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, 1, d.SessionsScanned, "surviving session reviewed on Day 1 must remain counted")
	assert.Equal(t, 1, decoded.SessionsScanned)
	assert.Empty(t, decoded.SessionsSkipped)

	// Trashing and restoring s-grew-over itself must also restore its scanned
	// count rather than misclassifying it as skipped on Day 1.
	_, err = fdb.SoftDeleteSessions(ctx, []string{"s-grew-over"})
	require.NoError(t, err)
	d, err = fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Zero(t, d.SessionsScanned)

	_, err = fdb.RestoreSession(ctx, "s-grew-over")
	require.NoError(t, err)
	d, err = fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	decoded, err = friction.DecodeStoredSnapshot(d.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Empty(t, decoded.SessionsSkipped)
}

func TestReplaceSessionKeepingTrashedCopyScrubsFrictionAndResetsMetadata(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	const sid = "chatgpt:replace-1"
	const secretText = "REPLACED-IMPORT-SECRET-CORRECTION"
	seedFrictionFindingSession(t, fdb.DB, sid, "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", nil)
	require.NoError(t, fdb.InsertMessages(ctx, []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: secretText, Timestamp: "2026-09-15T10:00:00Z"},
		{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "acknowledged", Timestamp: "2026-09-15T10:01:00Z"},
	}))
	corr := makeFinding(sid, friction.KindCorrection, "", secretText, 0)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, sid, []db.FrictionFinding{corr}, friction.RulesVersion, "h-replace-1"))

	saveTestDigest(t, fdb, "2026-09-15",
		[]friction.Signal{signalFromTestFinding(corr)},
		[]string{sid},
		[]FrictionPatternUpdate{{
			Fingerprint: corr.Fingerprint, Kind: "correction", Title: corr.Title,
			Date: "2026-09-15", SubjectID: sid, Ordinal: corr.MessageOrdinal, Occurrences: 1,
		}},
	)

	copyID, err := fdb.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
		Session: db.Session{
			ID: sid, Project: "proj", Machine: "machine-a", Agent: "chatgpt",
			StartedAt: new("2026-09-15T10:00:00Z"), EndedAt: new("2026-09-15T11:00:00Z"),
			MessageCount: 2,
		},
		Messages: []db.Message{
			{SessionID: sid, Ordinal: 0, Role: "user", Content: "clean prompt", Timestamp: "2026-09-15T10:00:00Z"},
			{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "clean answer", Timestamp: "2026-09-15T10:01:00Z"},
		},
	})
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	deleted, err := fdb.DeleteSessionIfTrashed(ctx, copyID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)

	findings, err := fdb.SessionFrictionFindings(ctx, sid)
	require.NoError(t, err)
	assert.Empty(t, findings, "replaced session must not retain stale friction_findings")

	sess, err := fdb.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Zero(t, sess.FrictionCount)
	assert.Empty(t, sess.FrictionHash)
	assert.Empty(t, sess.FrictionRulesVersion)

	d, err := fdb.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Zero(t, d.SessionsScanned)
	assert.NotContains(t, string(d.SnapshotJSON), secretText)
	assert.NotContains(t, string(d.SummaryJSON), secretText)
	assert.NotContains(t, string(d.Markdown), secretText)

	patterns, _, err := fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{})
	require.NoError(t, err)
	assert.Empty(t, patterns, "replaced transcript correction must be removed from friction_patterns")

	require.NoError(t, fdb.Close())
	reopened, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	rfdb := New(reopened)
	patterns, _, err = rfdb.ListFrictionPatterns(ctx, FrictionPatternFilter{})
	require.NoError(t, err)
	assert.Empty(t, patterns)
}

func TestLegacyDigestWithoutCountedReconcilesPatternCount(t *testing.T) {
	for _, tc := range []struct {
		name              string
		membershipDropped bool
	}{
		{name: "membership_present", membershipDropped: false},
		{name: "membership_dropped", membershipDropped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fdb := testDB(t)
			path := fdb.Path()

			f1 := makeFinding("s-legacy-1", friction.KindError, "Bash", "legacy counted mismatch error", 0)
			f2 := makeFinding("s-legacy-2", friction.KindError, "Bash", "legacy counted mismatch error", 0)
			fp := f1.Fingerprint

			seedFrictionFindingSession(t, fdb.DB, "s-legacy-1", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", []db.FrictionFinding{f1})
			seedFrictionFindingSession(t, fdb.DB, "s-legacy-2", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{f2})

			saveTestDigest(t, fdb, "2026-09-14",
				[]friction.Signal{signalFromTestFinding(f1)},
				[]string{"s-legacy-1"},
				[]FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: f1.Title,
					Date: "2026-09-14", SubjectID: "s-legacy-1", Ordinal: f1.MessageOrdinal, Occurrences: 1,
				}},
			)
			saveTestDigest(t, fdb, "2026-09-15",
				[]friction.Signal{signalFromTestFinding(f2)},
				[]string{"s-legacy-2"},
				[]FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: f2.Title,
					Date: "2026-09-15", SubjectID: "s-legacy-2", Ordinal: f2.MessageOrdinal, Occurrences: 1,
				}},
			)

			// Rewrite Day 1's snapshot to legacy v0.53.0 format (no counted field, empty signals)
			// as left behind by a pre-upgrade rebuild after trashing s-legacy-1.
			const legacySnapJSON = `{"date":"2026-09-14","timezone":"UTC","rules_version":"friction-v12","sessions_scanned":0}`
			_, err := fdb.Writer().Exec(ctx,
				`UPDATE friction_digests SET snapshot_json = ?, sessions_scanned = 0 WHERE date = '2026-09-14'`,
				legacySnapJSON)
			require.NoError(t, err)

			if tc.membershipDropped {
				_, err = fdb.Writer().Exec(ctx, `UPDATE sessions SET deleted_at = '2026-09-16T00:00:00Z' WHERE id = 's-legacy-1'`)
				require.NoError(t, err)
				_, err = fdb.Writer().Exec(ctx, `DELETE FROM friction_digest_sessions WHERE date = '2026-09-14' AND subject_id = 's-legacy-1'`)
				require.NoError(t, err)
				require.NoError(t, fdb.Close())

				reopened, err := db.Open(ctx, path)
				require.NoError(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				fdb = New(reopened)
			} else {
				_, err = fdb.SoftDeleteSessions(ctx, []string{"s-legacy-1"})
				require.NoError(t, err)
			}

			patterns, _, err := fdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{fp}})
			require.NoError(t, err)
			require.Len(t, patterns, 1)
			assert.Equal(t, 1, patterns[0].SessionCount, "legacy v0.53.0 digest must reconcile drifted session_count down to 1")
			assert.Equal(t, 1, patterns[0].OccurrenceCount)
			assert.Equal(t, "2026-09-15", patterns[0].FirstSeenDate)
			assert.Equal(t, "2026-09-15", patterns[0].LastSeenDate)
		})
	}
}

func TestStartupDriftRepairPrunesStaleCountedSoReturningFindingRecounts(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	f1 := makeFinding("s-drift-1", friction.KindError, "Bash", "returning drift error", 0)
	f2 := makeFinding("s-drift-2", friction.KindError, "Bash", "returning drift error", 0)
	fp := f1.Fingerprint

	seedFrictionFindingSession(t, fdb.DB, "s-drift-1", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", []db.FrictionFinding{f1})
	seedFrictionFindingSession(t, fdb.DB, "s-drift-2", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{f2})

	for _, day := range []struct {
		date string
		f    db.FrictionFinding
	}{
		{"2026-09-14", f1},
		{"2026-09-15", f2},
	} {
		sig := signalFromTestFinding(day.f)
		snap := friction.StoredSnapshot{
			Timezone: "UTC", RulesVersion: friction.RulesVersion,
			Date: day.date, SessionsScanned: 1, Signals: []friction.Signal{sig},
			Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: day.f.SessionID}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		md := friction.RenderMarkdown(snap.DigestSnapshot)
		sum := sha256.Sum256(md)
		require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
			Date: day.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-" + day.date,
		}, []FrictionDigestSubject{
			{SubjectID: day.f.SessionID, Date: day.date, SubjectKind: friction.SubjectSession},
		}, []FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: day.f.Title, Date: day.date,
			SubjectID: day.f.SessionID, Ordinal: day.f.MessageOrdinal, Occurrences: 1,
		}}))
	}

	// Rebuild Day 1 without f1 while retaining (fp, s-drift-1) in Counted and
	// leaving friction_patterns at session_count = 2.
	day1Rev2 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1,
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-drift-1"}},
	}
	day1Rev2JSON, err := friction.EncodeStoredSnapshot(day1Rev2)
	require.NoError(t, err)
	day1Rev2MD := friction.RenderMarkdown(day1Rev2.DigestSnapshot)
	day1Rev2Sum := sha256.Sum256(day1Rev2MD)
	require.NoError(t, fdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 1, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
		SnapshotJSON: day1Rev2JSON, SummaryJSON: friction.RenderSummaryJSON(day1Rev2.DigestSnapshot),
		Markdown: day1Rev2MD, MarkdownSHA256: hex.EncodeToString(day1Rev2Sum[:]), RunID: "run-d1-r2",
	}, nil, nil))
	require.NoError(t, fdb.Close())

	// Startup drift repair must lower session_count to 1, prune stale
	// (fp, s-drift-1) from Day 1's Counted, and advance Day 1's revision to 3.
	reopened, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	rfdb := New(reopened)

	patterns, _, err := rfdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 1, patterns[0].SessionCount)
	assert.Equal(t, 1, patterns[0].OccurrenceCount)

	d1, err := rfdb.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	assert.Equal(t, 3, d1.Revision, "startup drift repair must advance revision when pruning stale Counted")
	d1Snap, err := friction.DecodeStoredSnapshot(d1.SnapshotJSON)
	require.NoError(t, err)
	assert.Empty(t, d1Snap.Counted, "startup drift repair must prune stale (fp, s-drift-1) from Counted")

	// When f1 returns on Day 1, a stale rebuild using revision 3 conflicts, and
	// a fresh rebuild reading empty Counted at revision 4 recounts back to 2.
	returnSnap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1, Signals: []friction.Signal{signalFromTestFinding(f1)},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-drift-1"}},
	}
	returnJSON, err := friction.EncodeStoredSnapshot(returnSnap)
	require.NoError(t, err)
	returnMD := friction.RenderMarkdown(returnSnap.DigestSnapshot)
	returnSum := sha256.Sum256(returnMD)

	err = rfdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 2, 0, 0, 0, time.UTC), Revision: 3, SessionsScanned: 1,
		SnapshotJSON: returnJSON, SummaryJSON: friction.RenderSummaryJSON(returnSnap.DigestSnapshot),
		Markdown: returnMD, MarkdownSHA256: hex.EncodeToString(returnSum[:]), RunID: "run-stale",
	}, nil, nil)
	require.ErrorIs(t, err, ErrFrictionDigestConflict)

	require.NoError(t, rfdb.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 3, 0, 0, 0, time.UTC), Revision: 4, SessionsScanned: 1,
		SnapshotJSON: returnJSON, SummaryJSON: friction.RenderSummaryJSON(returnSnap.DigestSnapshot),
		Markdown: returnMD, MarkdownSHA256: hex.EncodeToString(returnSum[:]), RunID: "run-return",
	}, nil, []FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: f1.Title, Date: "2026-09-14",
		SubjectID: "s-drift-1", Ordinal: f1.MessageOrdinal, Occurrences: 1,
	}}))

	patterns, _, err = rfdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 2, patterns[0].SessionCount, "returning finding after startup drift repair must recount back to 2")
	assert.Equal(t, 2, patterns[0].OccurrenceCount)
}

func TestReadOnlyLegacyDigestWithoutCountedAndDroppedMembershipReturnsLiveCounts(t *testing.T) {
	ctx := t.Context()
	fdb := testDB(t)
	path := fdb.Path()

	f1 := makeFinding("s-ro-leg-1", friction.KindError, "Bash", "readonly legacy dropped membership error", 0)
	f2 := makeFinding("s-ro-leg-2", friction.KindError, "Bash", "readonly legacy dropped membership error", 0)
	fp := f1.Fingerprint

	seedFrictionFindingSession(t, fdb.DB, "s-ro-leg-1", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", []db.FrictionFinding{f1})
	seedFrictionFindingSession(t, fdb.DB, "s-ro-leg-2", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{f2})

	saveTestDigest(t, fdb, "2026-09-14",
		[]friction.Signal{signalFromTestFinding(f1)},
		[]string{"s-ro-leg-1"},
		[]FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: f1.Title,
			Date: "2026-09-14", SubjectID: "s-ro-leg-1", Ordinal: f1.MessageOrdinal, Occurrences: 1,
		}},
	)
	saveTestDigest(t, fdb, "2026-09-15",
		[]friction.Signal{signalFromTestFinding(f2)},
		[]string{"s-ro-leg-2"},
		[]FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: f2.Title,
			Date: "2026-09-15", SubjectID: "s-ro-leg-2", Ordinal: f2.MessageOrdinal, Occurrences: 1,
		}},
	)

	// Rewrite Day 1 to a legacy v0.53.0 snapshot (empty signals, no "counted"),
	// mark s-ro-leg-1 trashed directly, and drop its friction_digest_sessions row.
	const legacySnapJSON = `{"date":"2026-09-14","timezone":"UTC","rules_version":"friction-v12","sessions_scanned":0}`
	_, err := fdb.Writer().Exec(ctx,
		`UPDATE friction_digests SET snapshot_json = ?, sessions_scanned = 0 WHERE date = '2026-09-14'`,
		legacySnapJSON)
	require.NoError(t, err)
	_, err = fdb.Writer().Exec(ctx, `UPDATE sessions SET deleted_at = '2026-09-16T00:00:00Z' WHERE id = 's-ro-leg-1'`)
	require.NoError(t, err)
	_, err = fdb.Writer().Exec(ctx, `DELETE FROM friction_digest_sessions WHERE date = '2026-09-14' AND subject_id = 's-ro-leg-1'`)
	require.NoError(t, err)
	require.NoError(t, fdb.Close())

	roCore, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = roCore.Close() })
	roFDB := New(roCore)

	aboveThreshold, _, err := roFDB.ListFrictionPatterns(ctx, FrictionPatternFilter{MinSessions: 2})
	require.NoError(t, err)
	assert.Empty(t, aboveThreshold, "read-only legacy pattern with only 1 live session must not satisfy MinSessions=2")

	live, _, err := roFDB.ListFrictionPatterns(ctx, FrictionPatternFilter{MinSessions: 1})
	require.NoError(t, err)
	require.Len(t, live, 1)
	assert.Equal(t, 1, live[0].SessionCount)
	assert.Equal(t, 1, live[0].OccurrenceCount)
	assert.Equal(t, "2026-09-15", live[0].FirstSeenDate)
	assert.Equal(t, "2026-09-15", live[0].LastSeenDate)
}

func TestStartupScrubsPreUpgradeReplacedTranscriptStaleDigestSignal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rulesVersion string
	}{
		{name: "after_backfill", rulesVersion: friction.RulesVersion},
		{name: "before_backfill", rulesVersion: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fdb := testDB(t)
			path := fdb.Path()

			const secretErr = "SQLITE-PRE-UPGRADE-REPLACED-SECRET"
			f1 := makeFinding("s-stale-1", friction.KindError, "Bash", secretErr, 0)
			f2 := makeFinding("s-stale-2", friction.KindError, "Bash", secretErr, 0)
			fp := f1.Fingerprint

			seedFrictionFindingSession(t, fdb.DB, "s-stale-1", "2026-09-14T10:00:00Z", "2026-09-14T11:00:00Z", []db.FrictionFinding{f1})
			seedFrictionFindingSession(t, fdb.DB, "s-stale-2", "2026-09-15T10:00:00Z", "2026-09-15T11:00:00Z", []db.FrictionFinding{f2})

			saveTestDigest(t, fdb, "2026-09-14",
				[]friction.Signal{signalFromTestFinding(f1)},
				[]string{"s-stale-1"},
				[]FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: f1.Title,
					Date: "2026-09-14", SubjectID: "s-stale-1", Ordinal: f1.MessageOrdinal, Occurrences: 1,
				}},
			)
			saveTestDigest(t, fdb, "2026-09-15",
				[]friction.Signal{signalFromTestFinding(f2)},
				[]string{"s-stale-2"},
				[]FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: f2.Title,
					Date: "2026-09-15", SubjectID: "s-stale-2", Ordinal: f2.MessageOrdinal, Occurrences: 1,
				}},
			)

			// Simulate pre-upgrade transcript replacement that cleared s-stale-1's
			// friction_findings without scrubbing Day 1's saved digest.
			hash := "h-clean"
			if tc.rulesVersion == "" {
				hash = ""
			}
			require.NoError(t, coretest.ReplaceSessionFriction(ctx, fdb.DB, "s-stale-1", nil, tc.rulesVersion, hash))
			require.NoError(t, fdb.Close())

			reopened, err := db.Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			rfdb := New(reopened)

			d1, err := rfdb.GetFrictionDigest(ctx, "2026-09-14")
			require.NoError(t, err)
			assert.Zero(t, d1.SessionsScanned)
			assert.NotContains(t, string(d1.SnapshotJSON), secretErr)
			assert.NotContains(t, string(d1.Markdown), secretErr)

			patterns, _, err := rfdb.ListFrictionPatterns(ctx, FrictionPatternFilter{Fingerprints: []string{fp}})
			require.NoError(t, err)
			require.Len(t, patterns, 1)
			assert.Equal(t, 1, patterns[0].SessionCount)
			assert.Equal(t, "2026-09-15", patterns[0].FirstSeenDate)
		})
	}
}
