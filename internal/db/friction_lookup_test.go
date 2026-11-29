package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/friction"
)

func lookupFinding(tool, text string, ordinal int, repair *int, at time.Time) FrictionFinding {
	s := friction.Signal{Kind: friction.KindError, ToolName: tool, Text: text}
	return FrictionFinding{
		Kind: string(s.Kind), Detector: friction.DetectorError, ToolName: tool, Text: text,
		MessageOrdinal: new(ordinal), RepairOrdinal: repair, OccurredAt: &at,
		Title: s.Title(), Fingerprint: s.Fingerprint(), ErrorKey: friction.ErrorKey(tool, text),
		Seq: ordinal,
	}
}

func TestLookupFrictionErrors(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	base := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	first := lookupFinding("Bash", "error[E0277]: first output", 1, new(5), base)
	latest := lookupFinding("Bash", "error[E0277]: latest output", 2, new(7), base.Add(time.Millisecond))
	unrepaired := lookupFinding("Bash", "error[E0277]: different output", 8, nil, base.Add(-time.Second))
	other := lookupFinding("exec", "error[E0277]: elsewhere", 0, new(3), base.AddDate(0, 0, -1))
	legacy := lookupFinding("Bash", "old failure: missing 100% of input", 0, nil, base)
	legacy.ErrorKey = ""
	for _, seed := range []struct {
		id   string
		rows []FrictionFinding
	}{
		{"a", []FrictionFinding{first, unrepaired, legacy}},
		{"b", []FrictionFinding{latest, other}},
		{"trashed", []FrictionFinding{latest}},
	} {
		insertSession(t, d, seed.id, "proj")
		require.NoError(t, d.replaceSessionFriction(ctx, seed.id, seed.rows, friction.RulesVersion,
			FrictionHash(seed.rows, friction.RulesVersion)))
	}
	_, err := d.getWriter().ExecContext(ctx, "UPDATE sessions SET deleted_at = ? WHERE id = 'trashed'", base.Format(time.RFC3339))
	require.NoError(t, err)

	for _, tc := range []struct {
		name, text, tool string
		limit            int
		fingerprints     []string
		ordinals         []int
	}{
		{"across tools", "E0277", "", 0, []string{latest.Fingerprint, other.Fingerprint}, []int{2, 1, 0}},
		{"exact tool", "E0277", "Bash", 0, []string{latest.Fingerprint}, []int{2, 1}},
		{"wrong tool", "E0277", "bash", 0, nil, nil},
		{"bounded independently", "E0277", "", 1, []string{latest.Fingerprint}, []int{2}},
		{"exact fingerprint", first.Fingerprint, "", 0, []string{first.Fingerprint}, []int{1}},
		{"legacy substring", "100%", "", 0, []string{legacy.Fingerprint}, nil},
		{"no wildcard", "missing %", "", 0, nil, nil},
		{"no match", "TS2322", "", 0, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.LookupFrictionErrors(t.Context(), FrictionLookupQuery{Text: tc.text, Tool: tc.tool, Limit: tc.limit})
			require.NoError(t, err)
			require.Len(t, got.Patterns, len(tc.fingerprints))
			require.Len(t, got.Repairs, len(tc.ordinals))
			for i, want := range tc.fingerprints {
				assert.Equal(t, want, got.Patterns[i].Fingerprint)
			}
			for i, want := range tc.ordinals {
				assert.Equal(t, want, got.Repairs[i].FailingOrdinal)
			}
		})
	}
	got, err := d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "E0277", Limit: 1})
	require.NoError(t, err)
	require.Len(t, got.Patterns, 1)
	assert.Equal(t, FrictionErrorPattern{
		Fingerprint: latest.Fingerprint, ErrorKey: latest.ErrorKey, Title: latest.Title, ToolName: "Bash",
		LastSeenDate: "2026-09-16", OccurrenceCount: 3, SessionCount: 2, RepairedCount: 2,
	}, got.Patterns[0])
	require.Len(t, got.Repairs, 1)
	assert.Equal(t, FrictionErrorRepair{
		Fingerprint: latest.Fingerprint, ErrorKey: latest.ErrorKey, SessionID: "b",
		FailingOrdinal: 2, RepairOrdinal: 7, OccurredAt: latest.OccurredAt,
	}, got.Repairs[0])

	_, err = d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "\x1b[38:2::1:2:3m"})
	require.ErrorIs(t, err, ErrInvalidFrictionLookup)
	_, err = d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "\x1b[31m\x1b[0m"})
	require.ErrorIs(t, err, ErrInvalidFrictionLookup)
	_, err = d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "E0277", Tool: strings.Repeat("é", 129)})
	require.ErrorIs(t, err, ErrInvalidFrictionLookup)

	// The newest group need not contain the newest repair.
	insertSession(t, d, "new", "proj")
	newest := lookupFinding("new-tool", "E0277", 1, nil, base.Add(time.Hour))
	require.NoError(t, d.replaceSessionFriction(ctx, "new", []FrictionFinding{newest}, friction.RulesVersion, "hash"))
	bounded, err := d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "E0277", Limit: 1})
	require.NoError(t, err)
	require.Len(t, bounded.Patterns, 1)
	assert.Equal(t, newest.Fingerprint, bounded.Patterns[0].Fingerprint)
	assert.Equal(t, got.Repairs, bounded.Repairs)

	// An edited transcript invalidates its repair coordinates until review.
	require.NoError(t, d.ReplaceSessionMessages(ctx, "b", []Message{{SessionID: "b", Ordinal: 0, Role: "user", Content: "new text"}}))
	stale, err := d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "E0277", Tool: "Bash"})
	require.NoError(t, err)
	require.Len(t, stale.Patterns, 1)
	assert.Equal(t, 1, stale.Patterns[0].RepairedCount)
	require.Len(t, stale.Repairs, 1)
	assert.Equal(t, "a", stale.Repairs[0].SessionID)
}

func TestFrictionLookupMigratesOldArchive(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "session.db")
	open := func() *DB {
		d, err := Open(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.CloseContext(context.WithoutCancel(ctx))) })
		return d
	}
	d := open()
	insertSession(t, d, "old", "proj")
	f := lookupFinding("Bash", "error[E0277]: bad type", 0, nil, time.Now().UTC())
	f.ErrorKey = ""
	require.NoError(t, d.replaceSessionFriction(ctx, "old", []FrictionFinding{f}, "friction-v2", "legacy-hash"))
	for _, stmt := range []string{
		"DROP INDEX idx_friction_error_lookup",
		"ALTER TABLE friction_findings DROP COLUMN error_key",
		"ALTER TABLE friction_findings DROP COLUMN repair_ordinal",
	} {
		_, err := d.getWriter().ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, d.CloseContext(ctx))

	readOnly, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readOnly.CloseContext(context.WithoutCancel(ctx))) })
	q := FrictionLookupQuery{Text: f.Fingerprint}
	before, err := readOnly.LookupFrictionErrors(ctx, q)
	require.NoError(t, err)
	require.Len(t, before.Patterns, 1)
	assert.Empty(t, before.Patterns[0].ErrorKey)
	assert.Empty(t, before.Repairs)
	require.NoError(t, readOnly.CloseContext(ctx))

	for range 2 {
		d = open()
		after, err := d.LookupFrictionErrors(ctx, q)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		ids, err := d.StaleFrictionSessions(ctx, 20)
		require.NoError(t, err)
		assert.Equal(t, []string{"old"}, ids, "the existing backfill must revisit this session")
		require.NoError(t, d.CloseContext(ctx))
	}
}
