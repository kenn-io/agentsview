package annotationdb

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/secrets"
)

func TestReplaceSessionSecretFindings(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "proj")
	findings := []db.SecretFinding{
		{
			SessionID: "s1", RuleName: "aws-access-key", Confidence: "definite",
			LocationKind: "message", MessageOrdinal: 0, MatchStart: 5, MatchEnd: 25,
			MatchIndex: 0, RedactedMatch: "AKIA…MPLE",
		},
		{
			SessionID: "s1", RuleName: "high-entropy-assignment", Confidence: "candidate",
			LocationKind: "tool_result", MessageOrdinal: 1, CallIndex: coretest.Ptr(0),
			MatchStart: 0, MatchEnd: 24, MatchIndex: 0, RedactedMatch: "…abcd",
		},
	}
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "s1", findings, 1, "rulesv1"),
		"ReplaceSessionSecretFindings")
	got, err := d.SessionSecretFindings(t.Context(), "s1")
	require.NoError(t, err, "read")
	require.Len(t, got, 2)
	// A message finding has no call/event index (NULL round-trips to nil); a
	// tool finding with CallIndex 0 must read back as a non-nil pointer to 0,
	// not collapse to nil (the NULL-vs-zero trap for nullable ints).
	assert.Nil(t, got[0].CallIndex, "message finding CallIndex")
	assert.Nil(t, got[0].EventIndex, "message finding EventIndex")
	require.NotNil(t, got[1].CallIndex, "tool finding CallIndex")
	assert.Equal(t, 0, *got[1].CallIndex, "tool finding CallIndex")
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "s1", findings[:1], 1, "rulesv1"),
		"re-replace")
	got, _ = d.SessionSecretFindings(t.Context(), "s1")
	require.Len(t, got, 1, "replace not idempotent")
}

// TestReplaceSessionMessagesResetsSecretState verifies that replacing a
// session's messages clears stale secret findings and resets the scan-state
// columns. A session re-imported with different content (the importer calls
// ReplaceSessionMessages directly) must not keep an obsolete leak count, and
// must be re-scanned by `secrets scan --backfill`, which skips sessions already
// at the current rules version.
func TestReplaceSessionMessagesResetsSecretState(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "key AKIA7QHWN2DKR4FYPLJM"},
	}), "seed messages")
	findings := []db.SecretFinding{{
		SessionID: "s1", RuleName: "aws-access-key", Confidence: "definite",
		LocationKind: "message", MessageOrdinal: 0, MatchStart: 4, MatchEnd: 24,
		MatchIndex: 0, RedactedMatch: "AKIA…MPLE",
	}}
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "s1", findings, 1, "rulesvX"),
		"seed findings")

	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "nothing secret here"},
	}), "replace messages")

	got, err := d.SessionSecretFindings(ctx, "s1")
	require.NoError(t, err, "read findings")
	assert.Empty(t, got, "stale findings survived message replace")
	var leak int
	var ver string
	err = d.Reader().QueryRow(ctx,
		"SELECT secret_leak_count, secrets_rules_version FROM sessions WHERE id = 's1'",
	).Scan(&leak, &ver)
	require.NoError(t, err, "read scan state")
	assert.Equal(t, 0, leak, "secret_leak_count after content replace")
	assert.Empty(t, ver, "secrets_rules_version (forces backfill rescan)")
}

func TestReplaceSessionMessagesPreservesSecretStateWhenTranscriptIsUnchanged(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	messages := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "user", Content: "same content",
	}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", messages), "seed messages")
	findings := []db.SecretFinding{{
		SessionID: "s1", RuleName: "test-rule", Confidence: "definite",
		LocationKind: "message", MessageOrdinal: 0, MatchStart: 0, MatchEnd: 4,
		MatchIndex: 0, RedactedMatch: "same",
	}}
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "s1", findings, 1, "rules-v1"),
		"seed findings",
	)

	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", messages), "no-op replace")

	got, err := d.SessionSecretFindings(ctx, "s1")
	require.NoError(t, err, "read findings")
	require.Len(t, got, 1, "no-op replace must preserve current findings")
	assert.Equal(t, "test-rule", got[0].RuleName)
	var leak int
	var version string
	err = d.Reader().QueryRow(ctx, `
		SELECT secret_leak_count, secrets_rules_version
		FROM sessions WHERE id = 's1'`,
	).Scan(&leak, &version)
	require.NoError(t, err, "read scan state")
	assert.Equal(t, 1, leak)
	assert.Equal(t, "rules-v1", version)
}

func TestListSecretFindings(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "alpha", func(s *db.Session) { s.Agent = "claude" })
	coretest.InsertSession(t, d.DB, "s2", "beta", func(s *db.Session) { s.Agent = "codex" })
	_ = d.ReplaceSessionSecretFindings(t.Context(), "s1", []db.SecretFinding{
		{
			SessionID: "s1", RuleName: "aws-access-key", Confidence: "definite",
			LocationKind: "message", MessageOrdinal: 0, MatchStart: 0, MatchEnd: 20,
			MatchIndex: 0, RedactedMatch: "AKIA…MPLE",
		},
	}, 1, "v1")
	_ = d.ReplaceSessionSecretFindings(t.Context(), "s2", []db.SecretFinding{
		{
			SessionID: "s2", RuleName: "jwt", Confidence: "candidate",
			LocationKind: "message", MessageOrdinal: 0, MatchStart: 0, MatchEnd: 10,
			MatchIndex: 0, RedactedMatch: "eyJ…",
		},
	}, 0, "v1")

	all, err := d.ListSecretFindings(t.Context(), SecretFindingFilter{Limit: 50})
	require.NoError(t, err, "ListSecretFindings")
	require.Len(t, all.Findings, 2)
	// project filter
	alpha, _ := d.ListSecretFindings(t.Context(),
		SecretFindingFilter{Project: "alpha", Limit: 50})
	require.Len(t, alpha.Findings, 1, "project filter")
	assert.Equal(t, "s1", alpha.Findings[0].SessionID, "project filter")
	// confidence filter
	def, _ := d.ListSecretFindings(t.Context(),
		SecretFindingFilter{Confidence: "definite", Limit: 50})
	require.Len(t, def.Findings, 1, "confidence filter")
	assert.Equal(t, "aws-access-key", def.Findings[0].RuleName, "confidence filter")
	current, _ := d.ListSecretFindings(t.Context(),
		SecretFindingFilter{RulesVersions: []string{"v1"}, Limit: 50})
	assert.Len(t, current.Findings, 2, "rules version filter current")
	stale, _ := d.ListSecretFindings(t.Context(),
		SecretFindingFilter{RulesVersions: []string{"v2"}, Limit: 50})
	assert.Empty(t, stale.Findings, "rules version filter stale")
}

// TestListSecretFindingsPagination walks pages with a small limit and asserts
// every finding is seen exactly once (no OFFSET drop/duplicate at the page
// boundary) and NextCursor advances then stops.
func TestListSecretFindingsPagination(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "proj", func(s *db.Session) { s.Agent = "claude" })
	var findings []db.SecretFinding
	for i := range 5 {
		findings = append(findings, db.SecretFinding{
			SessionID: "s1", RuleName: "aws-access-key", Confidence: "definite",
			LocationKind: "message", MessageOrdinal: 0,
			MatchStart: i * 10, MatchEnd: i*10 + 5, MatchIndex: i,
			RedactedMatch: "AKIA…",
		})
	}
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "s1", findings, 5, "v1"),
		"ReplaceSessionSecretFindings")
	seen := map[int]int{}
	cursor, pages := 0, 0
	for {
		page, err := d.ListSecretFindings(t.Context(),
			SecretFindingFilter{Limit: 2, Cursor: cursor})
		require.NoError(t, err, "page at cursor %d", cursor)
		for _, f := range page.Findings {
			seen[f.MatchStart]++
		}
		pages++
		require.LessOrEqual(t, pages, 10, "pagination did not terminate")
		if page.NextCursor == 0 {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, seen, 5, "distinct findings across pages")
	for start, n := range seen {
		assert.Equal(t, 1, n, "finding at MatchStart=%d seen %d times", start, n)
	}
}

// TestListSecretFindingsDateFilter covers the COALESCE(NULLIF(...)) fallback:
// a session with an empty-string started_at must filter on created_at rather
// than being silently dropped (date(”) is NULL).
func TestListSecretFindingsDateFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "dated", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-03-15T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "empty", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("")
	})
	// Pin the empty session's created_at so the assertions are deterministic.
	_, err := d.Writer().Exec(t.Context(),
		"UPDATE sessions SET created_at = ? WHERE id = 'empty'",
		"2026-05-10T00:00:00Z")
	require.NoError(t, err, "stamp created_at")
	for _, id := range []string{"dated", "empty"} {
		require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), id, []db.SecretFinding{{
			SessionID: id, RuleName: "aws-access-key", Confidence: "definite",
			LocationKind: "message", MessageOrdinal: 0, MatchStart: 0,
			MatchEnd: 20, MatchIndex: 0, RedactedMatch: "AKIA…MPLE",
		}}, 1, "v1"), "ReplaceSessionSecretFindings %s", id)
	}
	// Wide range includes both; the empty started_at falls back to created_at.
	wide, err := d.ListSecretFindings(t.Context(),
		SecretFindingFilter{DateFrom: "2000-01-01", Limit: 50})
	require.NoError(t, err, "wide")
	assert.Len(t, wide.Findings, 2,
		"DateFrom 2000-01-01 (empty must fall back to created_at)")
	// Range covering only the dated session (empty's created_at is in May).
	mar, _ := d.ListSecretFindings(t.Context(),
		SecretFindingFilter{DateFrom: "2026-03-01", DateTo: "2026-03-31", Limit: 50})
	require.Len(t, mar.Findings, 1, "March range")
	assert.Equal(t, "dated", mar.Findings[0].SessionID, "March range")
}

// TestUpdateSessionSignalsPreservesSecretColumns verifies a signals-only
// recompute (whose SessionSignalUpdate carries zero secret fields) does not
// reset secret_leak_count/secrets_rules_version or drop findings: the
// secret columns are owned solely by the findings replacement path.
func TestUpdateSessionSignalsPreservesSecretColumns(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "s1", []db.SecretFinding{{
		SessionID: "s1", RuleName: "aws-access-key", Confidence: "definite",
		LocationKind: "message", MessageOrdinal: 0, MatchStart: 0, MatchEnd: 20,
		MatchIndex: 0, RedactedMatch: "AKIA…MPLE",
	}}, 1, "rulesv1"), "ReplaceSessionSecretFindings")
	// A signals-only recompute carries zero secret fields; it must not reset
	// the secret summary while findings still exist.
	require.NoError(t, d.UpdateSessionSignals(ctx,
		"s1", db.SessionSignalUpdate{Outcome: "success"},
	), "UpdateSessionSignals")
	s, err := d.GetSession(ctx, "s1")
	require.NoError(t, err, "GetSession")
	require.NotNil(t, s, "GetSession")
	assert.Equal(t, 1, s.SecretLeakCount, "SecretLeakCount preserved")
	findings, err := d.SessionSecretFindings(ctx, "s1")
	require.NoError(t, err, "SessionSecretFindings")
	assert.Len(t, findings, 1, "findings preserved")
	var rv string
	err = d.Reader().QueryRow(ctx,
		"SELECT secrets_rules_version FROM sessions WHERE id = 's1'",
	).Scan(&rv)
	require.NoError(t, err, "query secrets_rules_version")
	assert.Equal(t, "rulesv1", rv, "secrets_rules_version preserved")
}

func TestSecretScanCandidates(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "scanned", "proj", func(s *db.Session) { s.MessageCount = 1 })
	coretest.InsertSession(t, d.DB, "stale", "proj", func(s *db.Session) { s.MessageCount = 1 })
	coretest.InsertSession(t, d.DB, "empty", "proj", func(s *db.Session) { s.MessageCount = 0 })
	// Mark "scanned" at the current version; the others stay at "".
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "scanned", nil, 0, "vCur"),
		"mark scanned")
	ctx := t.Context()
	stale, err := d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", OnlyStale: true,
	})
	require.NoError(t, err, "SecretScanCandidates stale")
	// Only "stale" qualifies: "scanned" is current, "empty" has no messages.
	require.Equal(t, []string{"stale"}, stale, "OnlyStale candidates")
	all, err := d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", OnlyStale: false,
	})
	require.NoError(t, err, "SecretScanCandidates forced")
	// Forced rescan ignores version but still requires messages.
	require.Len(t, all, 2, "forced candidates (scanned+stale)")

	old := "2020-01-01T00:00:00Z"
	recent := "2022-01-01T00:00:00Z"
	for _, tc := range []struct{ id, project, ended string }{
		{"old", "included", old},
		{"recent", "included", recent},
		{"elsewhere", "other", old},
		{"excluded", "excluded", old},
	} {
		coretest.InsertSession(t, d.DB, tc.id, tc.project, func(s *db.Session) { s.MessageCount = 1; s.EndedAt = &tc.ended })
	}
	cutoff := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		filter SecretScanCandidateFilter
		want   []string
	}{
		{"included projects", SecretScanCandidateFilter{EndedBefore: cutoff, Projects: []string{"included"}}, []string{"old"}},
		{"excluded projects", SecretScanCandidateFilter{EndedBefore: cutoff, ExcludeProjects: []string{"excluded"}}, []string{"old", "elsewhere"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.SecretScanCandidates(ctx, tc.filter)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestSecretScanCandidatesReplaceableVersions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, id := range []string{"never", "inline", "current", "other"} {
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) { s.MessageCount = 1 })
	}
	ctx := t.Context()
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "inline", nil, 0, "vInline"))
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "current", nil, 0, "vCur"))
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "other", []db.SecretFinding{{
		SessionID: "other", RuleName: "r", Confidence: "definite",
		LocationKind: "message", MatchEnd: 4, RedactedMatch: "xxxx",
		RulesVersion: "vOther",
	}}, 1, "vOther"))
	got, err := d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", OnlyStale: true,
		ReplaceableVersions: []string{"vInline", "vCur"},
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"never", "inline"}, got)

	got, err = d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", ReplaceableVersions: []string{"vInline", "vCur"},
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"never", "inline", "current"}, got)

	got, err = d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", OnlyStale: true, ReplaceableVersions: []string{"vCur"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"never"}, got)
}

func TestSecretScanCandidatesIndexedNewestFirst(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	// A database created before this index must gain it on the next writable open.
	_, err := d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_secret_scan_version`)
	require.NoError(t, err)
	require.NoError(t, db.ApplySchemaColumnMigrations(ctx, d.Writer(), nil))
	for _, item := range []struct{ id, ended, version string }{
		{"old", "2020-01-01T00:00:00Z", ""},
		{"new", "2022-01-01T00:00:00Z", "old"},
		{"current", "2023-01-01T00:00:00Z", "current"},
	} {
		coretest.InsertSession(t, d.DB, item.id, "proj", func(s *db.Session) { s.MessageCount = 1; s.EndedAt = &item.ended })
		if item.version != "" {
			require.NoError(t, d.ReplaceSessionSecretFindings(ctx, item.id, nil, 0, item.version))
		}
	}
	got, err := d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "current", OnlyStale: true, ReplaceableVersions: []string{"old"},
		NewestEndedFirst: true, Limit: 2, ExcludeAutomated: true, EndedBefore: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"new", "old"}, got)

	rows, err := d.Reader().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT id FROM sessions
		WHERE message_count > 0 AND deleted_at IS NULL AND secrets_rules_version != ?
		AND COALESCE(secrets_rules_version, '') IN ('', ?) AND strftime('%Y-%m-%dT%H:%M:%fZ', ended_at) <= ?
		AND is_automated = 0 ORDER BY ended_at DESC, id DESC LIMIT ?`, "current", "old", "2024-01-01T00:00:00.000Z", 2)
	require.NoError(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, strings.Join(plan, "\n"), "idx_sessions_secret_scan_version")
}

func TestSecretScanCandidatesExcludeAutomated(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "human", "proj", func(s *db.Session) { s.MessageCount = 1 })
	coretest.InsertSession(t, d.DB, "bot", "proj", func(s *db.Session) {
		s.MessageCount = 1
		s.IsAutomated = true
	})
	ctx := t.Context()
	got, err := d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", OnlyStale: true, ExcludeAutomated: true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"human"}, got)
	got, err = d.SecretScanCandidates(ctx, SecretScanCandidateFilter{
		CurrentVersion: "vCur", OnlyStale: true,
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"human", "bot"}, got)
}

func TestSecretFindingSource(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "proj", func(s *db.Session) { s.Agent = "claude" })
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		Content:   "key AKIA7QHWN2DKR4FYPLJM here",
		Timestamp: "2026-05-20T12:00:00Z",
		ToolCalls: []db.ToolCall{
			{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tu0",
				InputJSON:     `{"command":"printenv"}`,
				ResultContent: "AWS_SECRET=topsecretvalue123",
			},
			{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
				ResultEvents: []db.ToolResultEvent{{
					Source: "stdout", Status: "ok",
					Content: "event-secret-value", EventIndex: 0,
				}},
			},
		},
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s1", msgs),
		"ReplaceSessionMessages")
	ctx := t.Context()
	cases := []struct {
		name string
		f    db.SecretFinding
		want string
		ok   bool
	}{
		{"message", db.SecretFinding{
			SessionID: "s1", LocationKind: "message",
			MessageOrdinal: 0,
		}, "key AKIA7QHWN2DKR4FYPLJM here", true},
		{"tool_input", db.SecretFinding{
			SessionID: "s1", LocationKind: "tool_input",
			MessageOrdinal: 0, CallIndex: coretest.Ptr(0),
		}, `{"command":"printenv"}`, true},
		{"tool_result", db.SecretFinding{
			SessionID: "s1", LocationKind: "tool_result",
			MessageOrdinal: 0, CallIndex: coretest.Ptr(0),
		}, "AWS_SECRET=topsecretvalue123", true},
		{"tool_result_event", db.SecretFinding{
			SessionID:    "s1",
			LocationKind: "tool_result_event", MessageOrdinal: 0,
			CallIndex: coretest.Ptr(1), EventIndex: coretest.Ptr(0),
		}, "event-secret-value", true},
		{"missing ordinal", db.SecretFinding{
			SessionID: "s1", LocationKind: "message",
			MessageOrdinal: 99,
		}, "", false},
		{"call index out of range", db.SecretFinding{
			SessionID:    "s1",
			LocationKind: "tool_input", MessageOrdinal: 0, CallIndex: coretest.Ptr(9),
		}, "", false},
		{"event index not found", db.SecretFinding{
			SessionID:    "s1",
			LocationKind: "tool_result_event", MessageOrdinal: 0,
			CallIndex: coretest.Ptr(1), EventIndex: coretest.Ptr(99),
		}, "", false},
		// Call 1 has result events, so the scanner used those, not
		// result_content; a stale tool_result finding there must not resolve.
		{"tool_result skipped when events present", db.SecretFinding{
			SessionID:    "s1",
			LocationKind: "tool_result", MessageOrdinal: 0, CallIndex: coretest.Ptr(1),
		}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := d.SecretFindingSource(ctx, tc.f)
			require.NoError(t, err, "SecretFindingSource")
			assert.Equal(t, tc.ok, ok, "ok")
			assert.Equal(t, tc.want, got, "got")
		})
	}
}

func TestScanStoredSecretFindingsTxDeduplicatesMultiFilePatch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const pat = "ghp_" + "8Hk3Wn7Dz4Rp2Vx9Mb6Tj0Qc5Lm1Yp8Bv4Hg"
	patchInput := `{"patchText":"*** Begin Patch\n*** Update File: a.go\n+` + pat + `\n*** Update File: b.go\n+ok\n*** End Patch"}`

	coretest.InsertSession(t, d.DB, "patch-sess", "proj")
	calls := make([]db.ToolCall, 0, 7)
	for i := range 7 {
		calls = append(calls, db.ToolCall{
			ToolUseID:     "patch-1",
			ToolName:      "patch",
			Category:      "Edit",
			FilePath:      string(rune('a'+i)) + ".go",
			InputJSON:     patchInput,
			ResultContent: "patched ok",
			CallIndex:     i,
		})
	}
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{
		SessionID: "patch-sess", Ordinal: 0, Role: "assistant", Content: "[Patch]", HasToolUse: true, ToolCalls: calls,
	}}))

	tx, err := d.Writer().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	findings, definite, err := ScanStoredSecretFindingsTx(ctx, tx, "patch-sess")
	require.NoError(t, err)
	require.Equal(t, 1, definite)
	require.Len(t, findings, 1)
	assert.Equal(t, "tool_input", findings[0].LocationKind)
	require.NotNil(t, findings[0].CallIndex)
	assert.Equal(t, 0, *findings[0].CallIndex)

	src, ok, err := d.SecretFindingSource(ctx, findings[0])
	require.NoError(t, err)
	require.True(t, ok)
	val, verified := secrets.Verify(findings[0].RuleName, findings[0].LocationKind, src, findings[0].MatchStart, findings[0].MatchEnd)
	assert.True(t, verified)
	assert.Equal(t, pat, val)
}
