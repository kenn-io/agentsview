package frictiondb

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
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

func TestListFrictionPatternsMatchesExactFingerprintWithoutSubstitution(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const (
		sessionID = "claude:s-exact-first"
		keyA      = "AKIA" + "7QHWN2DKR4FYPLJM"
		keyB      = "AKIA" + "9XKV3N8Q2M5RZZZZ"
	)
	prefix := strings.Repeat("x", 60) + " token="
	findingA := db.FrictionFinding{
		SessionID: sessionID, Kind: "error", Detector: "error", ToolName: "Bash",
		MessageOrdinal: new(0), CallIndex: new(0), Seq: 0,
		Text: prefix + keyA + " alpha", RulesVersion: "friction-v11",
	}
	findingA.Title = findingA.CanonicalTitle()
	findingA.Fingerprint = "fl1:exact-a"

	// Inserted after findingA so ORDER BY id DESC returns findingB first.
	// It shares the same (session_id, kind, message_ordinal) and prefix.
	findingB := db.FrictionFinding{
		SessionID: sessionID, Kind: "error", Detector: "error", ToolName: "Bash",
		MessageOrdinal: new(0), CallIndex: new(1), Seq: 1,
		Text: prefix + keyB + " beta", RulesVersion: "friction-v11",
	}
	findingB.Title = findingB.CanonicalTitle()
	findingB.Fingerprint = "fl1:other-b"

	coretest.InsertSession(t, d.DB, sessionID, "project-a")
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, sessionID,
		[]db.FrictionFinding{findingA, findingB}, "friction-v11", "hash-order"))
	require.NoError(t, d.SaveFrictionDigest(ctx, FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: "friction-v11",
		Revision: 1, SnapshotJSON: []byte(`{}`), SummaryJSON: []byte(`{}`),
		Markdown: []byte("# md\n"), MarkdownSHA256: "sha", RunID: "run",
	}, nil, []FrictionPatternUpdate{{
		Fingerprint: findingA.Fingerprint, Kind: findingA.Kind, Title: findingA.Title,
		Date: "2026-09-15", SubjectID: sessionID, Ordinal: new(0), Occurrences: 1,
	}}))

	patterns, _, err := d.ListFrictionPatterns(ctx, FrictionPatternFilter{
		Fingerprints: []string{findingA.Fingerprint},
	})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	masked := patterns[0].Masked()
	assert.Contains(t, masked.Title, "AKIA…PLJM", "exact fingerprint match must redact pre-v12 title")
	assert.NotContains(t, masked.Title, "ZZZZ", "must not substitute another finding's title")
	assert.NotContains(t, masked.Title, keyA[:8], "must mask secret straddling title cut")

	// When two long errors share an ordinal and prefix and preserve their v11
	// fingerprints across v12 backfill, each keeps its own distinct description.
	const sessionID2 = "claude:s-distinct-long"
	longPre := "auth error token="
	longOldA := db.FrictionFinding{
		SessionID: sessionID2, Kind: "error", Detector: "error", ToolName: "Bash",
		MessageOrdinal: new(0), Text: longPre + keyA + " " + strings.Repeat("a", 40) + " alpha",
	}
	longOldB := db.FrictionFinding{
		SessionID: sessionID2, Kind: "error", Detector: "error", ToolName: "Bash",
		MessageOrdinal: new(0), Text: longPre + keyB + " " + strings.Repeat("b", 40) + " beta",
	}
	longNewA := longOldA
	longNewA.Text = longPre + "AKIA…PLJM " + strings.Repeat("a", 40) + " alpha"
	longNewA.Title = longNewA.CanonicalTitle()
	longNewA.Fingerprint = "fl1:v11-long-a"
	longNewB := longOldB
	longNewB.Text = longPre + "AKIA…ZZZZ " + strings.Repeat("b", 40) + " beta"
	longNewB.Title = longNewB.CanonicalTitle()
	longNewB.Fingerprint = "fl1:v11-long-b"

	pats := []FrictionPattern{
		{Fingerprint: "fl1:v11-long-a", Kind: "error", Title: longOldA.CanonicalTitle(), LastSubjectID: sessionID2, LastOrdinal: new(0)},
		{Fingerprint: "fl1:v11-long-b", Kind: "error", Title: longOldB.CanonicalTitle(), LastSubjectID: sessionID2, LastOrdinal: new(0)},
	}
	_, byFP := PatternSourceLookup(pats)
	AttachPatternSources(pats, []db.FrictionFinding{longNewB, longNewA}, byFP)
	assert.Contains(t, pats[0].Masked().Title, "AKIA…PLJM "+strings.Repeat("a", 40))
	assert.Contains(t, pats[1].Masked().Title, "AKIA…ZZZZ "+strings.Repeat("b", 40))
	assert.NotEqual(t, pats[0].Masked().Title, pats[1].Masked().Title)

	// On v12, if the first of two failures sharing an ordinal and prefix later
	// succeeds (so its finding disappears from friction_findings), its historical
	// pattern must keep its own title rather than borrowing the second error's.
	const sessionID3 = "claude:s-resolved-first"
	resolvedPats := []FrictionPattern{
		{Fingerprint: "fl1:v12-first", Kind: "error", Title: "[friction/error] Bash: auth error token=AKIA…PLJM denied for upload", LastSubjectID: sessionID3, LastOrdinal: new(0)},
		{Fingerprint: "fl1:v12-second", Kind: "error", Title: "[friction/error] Bash: auth error token=AKIA…ZZZZ quota exceeded", LastSubjectID: sessionID3, LastOrdinal: new(0)},
	}
	remainingSecond := db.FrictionFinding{
		SessionID: sessionID3, Kind: "error", Detector: "error", ToolName: "Bash",
		MessageOrdinal: new(0), Text: "auth error token=AKIA…ZZZZ quota exceeded",
		Title: "[friction/error] Bash: auth error token=AKIA…ZZZZ quota exceeded", Fingerprint: "fl1:v12-second",
	}
	_, byFP3 := PatternSourceLookup(resolvedPats)
	AttachPatternSources(resolvedPats, []db.FrictionFinding{remainingSecond}, byFP3)
	assert.Equal(t, "[friction/error] Bash: auth error token=AKIA…PLJM denied for upload", resolvedPats[0].Masked().Title)
	assert.Equal(t, "[friction/error] Bash: auth error token=AKIA…ZZZZ quota exceeded", resolvedPats[1].Masked().Title)

	// Historical v11 pattern whose 80-rune title ends with a partial credential
	// (e.g. 9 chars of an AWS key) must still mask that tail after its source
	// finding disappears (for example when the failure later succeeds).
	orphanTitle := "[friction/error] Bash: " + strings.Repeat("x", 70) + " " + keyA[:9]
	orphanPat := FrictionPattern{
		Fingerprint:   "fl1:v11-orphan",
		Kind:          "error",
		Title:         orphanTitle,
		LastSubjectID: "claude:s-resolved-v11",
		LastOrdinal:   new(0),
	}
	maskedOrphan := orphanPat.Masked()
	assert.NotContains(t, maskedOrphan.Title, keyA[4:9], "orphan historical pattern must mask truncated key body")
	assert.True(t, strings.HasSuffix(maskedOrphan.Title, "AKIA…"), "got %q", maskedOrphan.Title)

	coloredOrphan := FrictionPattern{
		Fingerprint:   "fl1:v11-orphan-ansi",
		Kind:          "error",
		Title:         "[friction/error] Bash: " + strings.Repeat("x", 65) + " \x1b[31m" + keyA[:9],
		LastSubjectID: "claude:s-resolved-v11",
		LastOrdinal:   new(0),
	}
	maskedColored := coloredOrphan.Masked()
	assert.NotContains(t, maskedColored.Title, keyA[4:9], "colored orphan pattern must mask truncated key body")
	assert.True(t, strings.HasSuffix(maskedColored.Title, "\x1b[31mAKIA…"), "got %q", maskedColored.Title)

	sgrOrphan := FrictionPattern{
		Fingerprint:   "fl1:v11-orphan-sgr",
		Kind:          "error",
		Title:         "[friction/error] Bash: " + strings.Repeat("x", 66) + " [31m" + keyA[:9],
		LastSubjectID: "claude:s-resolved-v11",
		LastOrdinal:   new(0),
	}
	maskedSGR := sgrOrphan.Masked()
	assert.NotContains(t, maskedSGR.Title, keyA[4:9], "ESC-stripped SGR orphan pattern must mask truncated key body")
	assert.True(t, strings.HasSuffix(maskedSGR.Title, "[31mAKIA…"), "got %q", maskedSGR.Title)
}
