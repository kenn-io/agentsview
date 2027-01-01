package frictiondb

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/friction"
)

func seedFrictionListFixture(t *testing.T, d *Friction) {
	t.Helper()
	ctx := t.Context()
	for _, id := range []string{"claude:s1", "claude:s2", "claude:gone"} {
		coretest.InsertSession(t, d.DB, id, "proj")
	}
	at := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	finding := func(sid, kind, detector, fp string, seq int, ord *int) db.FrictionFinding {
		return db.FrictionFinding{
			SessionID: sid, Kind: kind, Detector: detector,
			MessageOrdinal: ord, Title: "[friction/" + kind + "] " + sid,
			Fingerprint: fp, OccurredAt: &at, Seq: seq,
			RulesVersion: "friction-v1",
		}
	}
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "claude:s1", []db.FrictionFinding{
		finding("claude:s1", "correction", "correction.coding", "fl1:aaa", 0, new(3)),
		finding("claude:s1", "error", "error", "fl1:bbb", 1, new(5)),
	}, "friction-v1", "hash-s1"))
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "claude:s2", []db.FrictionFinding{
		finding("claude:s2", "pattern", "pattern.retry_loop", "fl1:ccc", 0, nil),
	}, "friction-v1", "hash-s2"))
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "claude:gone", []db.FrictionFinding{
		finding("claude:gone", "error", "error", "fl1:bbb", 0, new(1)),
	}, "friction-v1", "hash-gone"))
	require.NoError(t, d.SoftDeleteSession(ctx, "claude:gone"))

	built := time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC)
	save := func(date, subject string, patterns []FrictionPatternUpdate) {
		require.NoError(t, d.SaveFrictionDigest(ctx, FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: "friction-v1",
			BuiltAt: built, Revision: 1, SessionsScanned: 1,
			SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}\n"),
			Markdown:       []byte("# Friction Log — " + date + "\n"),
			MarkdownSHA256: "sha-" + date, RunID: "run-" + date,
		}, []FrictionDigestSubject{{SubjectID: subject, Date: date, SubjectKind: "session"}}, patterns))
	}
	save("2026-09-13", "claude:s2", []FrictionPatternUpdate{
		{Fingerprint: "fl1:ccc", Kind: "pattern", Title: "ccc", Date: "2026-09-13", SubjectID: "claude:s2", Occurrences: 1},
	})
	save("2026-09-14", "claude:s1", []FrictionPatternUpdate{
		{Fingerprint: "fl1:aaa", Kind: "correction", Title: "aaa", Date: "2026-09-14", SubjectID: "claude:s1", Ordinal: new(3), Occurrences: 1},
		{Fingerprint: "fl1:bbb", Kind: "error", Title: "bbb", Date: "2026-09-14", SubjectID: "claude:s1", Ordinal: new(5), Occurrences: 2},
	})
}

type findingKey struct {
	SessionID string
	Seq       int
}

func findingKeys(rows []db.FrictionFinding) []findingKey {
	out := make([]findingKey, 0, len(rows))
	for _, r := range rows {
		out = append(out, findingKey{r.SessionID, r.Seq})
	}
	return out
}

func TestListFrictionFindings(t *testing.T) {
	d := testDB(t)
	seedFrictionListFixture(t, d)
	tests := []struct {
		name       string
		filter     FrictionFindingFilter
		want       []findingKey
		wantCursor string
	}{
		{
			"all_hides_soft_deleted",
			FrictionFindingFilter{},
			[]findingKey{{"claude:s1", 0}, {"claude:s1", 1}, {"claude:s2", 0}},
			"",
		},
		{"kind", FrictionFindingFilter{Kind: "error"}, []findingKey{{"claude:s1", 1}}, ""},
		{"session", FrictionFindingFilter{SessionID: "claude:s2"}, []findingKey{{"claude:s2", 0}}, ""},
		{"fingerprint", FrictionFindingFilter{Fingerprint: "fl1:bbb"}, []findingKey{{"claude:s1", 1}}, ""},
		{
			"digest_date",
			FrictionFindingFilter{Date: "2026-09-14"},
			[]findingKey{{"claude:s1", 0}, {"claude:s1", 1}},
			"",
		},
		{"digest_date_other", FrictionFindingFilter{Date: "2026-09-13"}, []findingKey{{"claude:s2", 0}}, ""},
		{
			"page_one",
			FrictionFindingFilter{Limit: 2},
			[]findingKey{{"claude:s1", 0}, {"claude:s1", 1}},
			"2",
		},
		{"page_two", FrictionFindingFilter{Limit: 2, Cursor: "2"}, []findingKey{{"claude:s2", 0}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, next, err := d.ListFrictionFindings(t.Context(), tt.filter)
			require.NoError(t, err)
			assert.Equal(t, tt.want, findingKeys(rows))
			assert.Equal(t, tt.wantCursor, next)
		})
	}
	t.Run("fields_round_trip", func(t *testing.T) {
		rows, _, err := d.ListFrictionFindings(t.Context(), FrictionFindingFilter{SessionID: "claude:s1", Kind: "correction"})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "correction.coding", rows[0].Detector)
		assert.Equal(t, "fl1:aaa", rows[0].Fingerprint)
		require.NotNil(t, rows[0].MessageOrdinal)
		assert.Equal(t, 3, *rows[0].MessageOrdinal)
		require.NotNil(t, rows[0].OccurredAt)
		assert.True(t, rows[0].OccurredAt.Equal(time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)))
	})
	for _, bad := range []string{"x", "-1", "1.5"} {
		t.Run("bad_cursor_"+bad, func(t *testing.T) {
			_, _, err := d.ListFrictionFindings(t.Context(), FrictionFindingFilter{Cursor: bad})
			require.ErrorIs(t, err, listingdb.ErrInvalidCursor)
		})
	}
}

func TestListFrictionDigests(t *testing.T) {
	d := testDB(t)
	seedFrictionListFixture(t, d)
	tests := []struct {
		name     string
		from, to string
		want     []string
	}{
		{"all_newest_first", "", "", []string{"2026-09-14", "2026-09-13"}},
		{"from", "2026-09-14", "", []string{"2026-09-14"}},
		{"to", "", "2026-09-13", []string{"2026-09-13"}},
		{"empty_range", "2026-10-01", "2026-10-02", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := d.ListFrictionDigests(t.Context(), tt.from, tt.to)
			require.NoError(t, err)
			dates := make([]string, 0, len(rows))
			for _, r := range rows {
				dates = append(dates, r.Date)
				assert.Nil(t, r.SnapshotJSON)
				assert.Nil(t, r.SummaryJSON)
				assert.Nil(t, r.Markdown)
				assert.Equal(t, "UTC", r.Timezone)
				assert.Equal(t, 1, r.Revision)
			}
			assert.Equal(t, tt.want, dates)
		})
	}
}

func TestListFrictionPatterns(t *testing.T) {
	d := testDB(t)
	seedFrictionListFixture(t, d)
	tests := []struct {
		name       string
		filter     FrictionPatternFilter
		want       []string
		wantCursor string
	}{
		{"ranked", FrictionPatternFilter{}, []string{"fl1:bbb", "fl1:aaa", "fl1:ccc"}, ""},
		{"kind", FrictionPatternFilter{Kind: "pattern"}, []string{"fl1:ccc"}, ""},
		{"since", FrictionPatternFilter{Since: "2026-09-14"}, []string{"fl1:bbb", "fl1:aaa"}, ""},
		{"fingerprints", FrictionPatternFilter{Fingerprints: []string{"fl1:ccc", "fl1:aaa", "fl1:missing"}}, []string{"fl1:aaa", "fl1:ccc"}, ""},
		{"no_fingerprints", FrictionPatternFilter{Fingerprints: []string{}}, []string{}, ""},
		{"page", FrictionPatternFilter{Limit: 1}, []string{"fl1:bbb"}, "1"},
		{"page_two", FrictionPatternFilter{Limit: 2, Cursor: "1"}, []string{"fl1:aaa", "fl1:ccc"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, next, err := d.ListFrictionPatterns(t.Context(), tt.filter)
			require.NoError(t, err)
			got := make([]string, 0, len(rows))
			for _, r := range rows {
				got = append(got, r.Fingerprint)
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantCursor, next)
		})
	}
	t.Run("fields", func(t *testing.T) {
		rows, _, err := d.ListFrictionPatterns(t.Context(), FrictionPatternFilter{Kind: "error"})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "2026-09-14", rows[0].FirstSeenDate)
		assert.Equal(t, "2026-09-14", rows[0].LastSeenDate)
		assert.Equal(t, 2, rows[0].OccurrenceCount)
		assert.Equal(t, "claude:s1", rows[0].LastSubjectID)
		require.NotNil(t, rows[0].LastOrdinal)
		assert.Equal(t, 5, *rows[0].LastOrdinal)
	})
}

func TestFrictionListHelpers(t *testing.T) {
	t.Parallel()
	limits := []struct{ in, want int }{{0, 100}, {-3, 100}, {50, 50}, {1000, 1000}, {1001, 100}}
	for _, tt := range limits {
		assert.Equal(t, tt.want, NormalizeFrictionLimit(tt.in), "limit %d", tt.in)
	}
	cursors := []struct {
		in   string
		want int
		ok   bool
	}{{"", 0, true}, {"0", 0, true}, {"25", 25, true}, {"-1", 0, false}, {"abc", 0, false}}
	for _, tt := range cursors {
		got, err := DecodeFrictionCursor(tt.in)
		if tt.ok {
			require.NoError(t, err, tt.in)
			assert.Equal(t, tt.want, got)
			continue
		}
		require.ErrorIs(t, err, listingdb.ErrInvalidCursor, tt.in)
	}
	assert.Empty(t, EncodeFrictionCursor(0))
	assert.Equal(t, "40", EncodeFrictionCursor(40))
}

func TestLiveSessionIDs(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedFrictionListFixture(t, d)

	live, err := d.LiveSessionIDs(t.Context(), []string{"claude:s1", "claude:gone", "claude:missing"})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"claude:s1": true}, live)

	require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:s1"))
	live, err = d.LiveSessionIDs(t.Context(), []string{"claude:s1"})
	require.NoError(t, err)
	assert.Empty(t, live)
}

func TestListFrictionPatternsUsesFrozenSnapshotsNotMutableFindings(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	t1 := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 14, 10, 0, 0, 100_000_000, time.UTC)
	sig1 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:live", SubjectKind: friction.SubjectSession,
		Detector: friction.DetectorError, ToolName: "Bash", Text: "frozen error",
		Ordinal: new(1), OccurredAt: t1,
	}
	sig2 := sig1
	sig2.SubjectID = "claude:later"
	sig2.Ordinal = new(2)
	sig2.OccurredAt = t2
	sig3 := sig1
	sig3.SubjectID = "claude:trashed"
	sig3.Ordinal = new(3)
	sig3.OccurredAt = t2.Add(time.Minute)
	fp := sig1.Fingerprint()

	for _, id := range []string{"claude:live", "claude:later", "claude:trashed"} {
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: id, Project: "demo", Machine: "local", Agent: "claude"}))
	}
	snapJSON, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Date: "2026-09-14", Signals: []friction.Signal{sig1, sig2, sig3}, SessionsScanned: 3,
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(ctx,
		FrictionDigest{
			Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: t2, Revision: 1, SessionsScanned: 3, SnapshotJSON: snapJSON,
			SummaryJSON: []byte("{}"), Markdown: []byte("# md"), MarkdownSHA256: "sha", RunID: "r1",
		},
		[]FrictionDigestSubject{
			{SubjectID: "claude:live", Date: "2026-09-14", SubjectKind: "session"},
			{SubjectID: "claude:later", Date: "2026-09-14", SubjectKind: "session"},
			{SubjectID: "claude:trashed", Date: "2026-09-14", SubjectKind: "session"},
		},
		[]FrictionPatternUpdate{{
			Fingerprint: fp, Kind: string(sig1.Kind), Title: sig1.Title(),
			Date: "2026-09-14", SubjectID: "claude:trashed", Ordinal: sig3.Ordinal, Occurrences: 3,
		}},
	))

	// Add an undigested extra finding to claude:live (resumed session), clear
	// claude:later's findings (simulating scan-budget skip), and trash claude:trashed.
	require.NoError(t, d.UpdateSessionSignals(ctx, "claude:live", db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{
			Findings: []db.FrictionFinding{
				{SessionID: "claude:live", Kind: "error", Detector: friction.DetectorError, Title: sig1.Title(), Fingerprint: fp, Seq: 0, RulesVersion: friction.RulesVersion},
				{SessionID: "claude:live", Kind: "error", Detector: friction.DetectorError, Title: sig1.Title(), Fingerprint: fp, Seq: 1, RulesVersion: friction.RulesVersion},
			},
			RulesVersion: friction.RulesVersion, Hash: "h1",
		},
	}))
	require.NoError(t, d.SoftDeleteSession(ctx, "claude:trashed"))

	rows, _, err := d.ListFrictionPatterns(ctx, FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 2, rows[0].SessionCount, "recomputation uses frozen snapshots, not cleared/extra findings")
	assert.Equal(t, 2, rows[0].OccurrenceCount, "undigested finding on resumed session is not counted")
	assert.Equal(t, "claude:later", rows[0].LastSubjectID, "fractional-ms timestamp beats exact-second")
	assert.Equal(t, new(2), rows[0].LastOrdinal)

	// Permanently deleting claude:trashed preserves claude:later even though
	// claude:later has no friction_findings rows.
	require.NoError(t, d.DeleteSession(ctx, "claude:trashed"))
	require.NoError(t, d.DeleteSession(ctx, "claude:live"))
	rows, _, err = d.ListFrictionPatterns(ctx, FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 1, rows[0].SessionCount)
	assert.Equal(t, "claude:later", rows[0].LastSubjectID)
}

func TestOpenPurgesPreUpgradeOrphanFrictionSessions(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	rawDB, err := db.Open(ctx, dbPath)
	require.NoError(t, err)
	d := New(rawDB)

	t1 := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	liveSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:live", SubjectKind: friction.SubjectSession,
		Detector: friction.DetectorError, ToolName: "Bash", Text: "shared build error",
		Ordinal: new(1), OccurredAt: t1,
	}
	orphanSig := liveSig
	orphanSig.SubjectID = "claude:pre-upgrade-deleted"
	orphanSig.Ordinal = new(2)
	orphanSig.Text = "shared build error\nSECRET_ORPHAN_LINE"
	orphanSig.OccurredAt = t1.Add(time.Minute)
	trashedSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:trashed", SubjectKind: friction.SubjectSession,
		Detector: friction.DetectorError, ToolName: "Bash", Text: "trashed error kept for restore",
		Ordinal: new(1), OccurredAt: t1.Add(2 * time.Minute),
	}

	for _, id := range []string{"claude:live", "claude:pre-upgrade-deleted", "claude:trashed"} {
		require.NoError(t, rawDB.UpsertSession(ctx, db.Session{ID: id, Project: "demo", Machine: "local", Agent: "claude"}))
	}
	ds := friction.DigestSnapshot{
		Date: "2026-09-14", Signals: []friction.Signal{liveSig, orphanSig, trashedSig},
		SessionsScanned: 3,
	}
	snap := friction.StoredSnapshot{
		DigestSnapshot: ds,
		Timezone:       "UTC", RulesVersion: friction.RulesVersion,
		Counted: []friction.PatternSubject{
			{Fingerprint: liveSig.Fingerprint(), SubjectID: "claude:live", Occurrences: 1},
			{Fingerprint: orphanSig.Fingerprint(), SubjectID: "claude:pre-upgrade-deleted", Occurrences: 1},
			{Fingerprint: trashedSig.Fingerprint(), SubjectID: "claude:trashed", Occurrences: 1},
		},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(ctx,
		FrictionDigest{
			Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: t1, Revision: 1, SessionsScanned: 3, SnapshotJSON: snapJSON,
			SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown:    friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha", RunID: "r1",
		},
		[]FrictionDigestSubject{
			{SubjectID: "claude:live", Date: "2026-09-14", SubjectKind: "session"},
			{SubjectID: "claude:pre-upgrade-deleted", Date: "2026-09-14", SubjectKind: "session"},
			{SubjectID: "claude:trashed", Date: "2026-09-14", SubjectKind: "session"},
		},
		[]FrictionPatternUpdate{
			{Fingerprint: liveSig.Fingerprint(), Kind: string(liveSig.Kind), Title: liveSig.Title(), Date: "2026-09-14", SubjectID: "claude:live", Ordinal: liveSig.Ordinal, Occurrences: 1},
			{Fingerprint: orphanSig.Fingerprint(), Kind: string(orphanSig.Kind), Title: orphanSig.Title(), Date: "2026-09-14", SubjectID: "claude:pre-upgrade-deleted", Ordinal: orphanSig.Ordinal, Occurrences: 1},
			{Fingerprint: trashedSig.Fingerprint(), Kind: string(trashedSig.Kind), Title: trashedSig.Title(), Date: "2026-09-14", SubjectID: "claude:trashed", Ordinal: trashedSig.Ordinal, Occurrences: 1},
		},
	))

	// Simulate a pre-upgrade permanent deletion (row removed from sessions
	// without friction cleanup) plus an active Trash entry.
	require.NoError(t, rawDB.SoftDeleteSession(ctx, "claude:trashed"))
	_, err = rawDB.Writer().Exec(ctx, `DELETE FROM sessions WHERE id = ?`, "claude:pre-upgrade-deleted")
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	// Reopening runs the startup orphan scrub.
	reopened, err := db.Open(ctx, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	fr := New(reopened)

	digest, err := fr.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, digest)
	assert.NotContains(t, string(digest.SnapshotJSON), "SECRET_ORPHAN_LINE")
	assert.NotContains(t, string(digest.SnapshotJSON), "claude:pre-upgrade-deleted")
	assert.NotContains(t, string(digest.Markdown), "SECRET_ORPHAN_LINE")
	assert.Equal(t, 2, digest.SessionsScanned, "stored snapshot keeps live + trashed sessions for restore")

	// Live view hides the trashed session until restored.
	liveSnap, _, _, _, err := LiveDigestView(ctx, fr, digest)
	require.NoError(t, err)
	assert.Equal(t, 1, liveSnap.SessionsScanned)
	assert.Len(t, liveSnap.Signals, 1)
	assert.Equal(t, "claude:live", liveSnap.Signals[0].SubjectID)

	// The trashed session was NOT purged on startup and reappears when restored.
	assert.Contains(t, string(digest.SnapshotJSON), "claude:trashed")
	_, err = reopened.RestoreSession(ctx, "claude:trashed")
	require.NoError(t, err)

	// With no trashed sessions and orphans scrubbed, fast-path checks are empty.
	nonLiveByDate, err := fr.nonLiveDigestedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, nonLiveByDate)
	nonLiveLast, err := fr.nonLivePatternLastSubjects(ctx, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, nonLiveLast)

	rows, _, err := fr.ListFrictionPatterns(ctx, FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 2)
}
