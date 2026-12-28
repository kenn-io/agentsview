package db_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// seedEmbeddableScopeCorpus inserts one session per scope case an
// incremental refresh has to decide about, each carrying two messages so a
// caller can also assert per-session ordering. Every session ends after the
// watermark the tests pass, ends before it, or has no usable ended_at at
// all.
func seedEmbeddableScopeCorpus(t *testing.T, d *db.DB) {
	t.Helper()
	sessions := []struct {
		id       string
		endedAt  *string
		mutate   func(*db.Session)
		softKill bool
	}{
		{id: "a-new", endedAt: coretest.Ptr(coretest.TsMidYear)},
		{id: "b-old", endedAt: coretest.Ptr(coretest.TsZero)},
		{id: "c-open", endedAt: nil},
		{id: "d-legacy", endedAt: coretest.Ptr("")},
		{id: "e-auto", endedAt: coretest.Ptr(coretest.TsMidYear), mutate: func(s *db.Session) {
			s.IsAutomated = true
		}},
		{id: "f-trashed", endedAt: coretest.Ptr(coretest.TsMidYear), softKill: true},
	}
	for _, sess := range sessions {
		coretest.InsertSession(t, d, sess.id, "proj", func(s *db.Session) {
			s.EndedAt = sess.endedAt
			if sess.mutate != nil {
				sess.mutate(s)
			}
		})
		coretest.InsertMessages(t, d,
			db.Message{
				SessionID: sess.id, Ordinal: 0, Role: "user",
				Content: sess.id + "-u0", ContentLength: len(sess.id) + 3,
				Timestamp: coretest.TsZero,
			},
			db.Message{
				SessionID: sess.id, Ordinal: 1, Role: "user",
				Content: sess.id + "-u1", ContentLength: len(sess.id) + 3,
				Timestamp: coretest.TsZeroS1,
			},
		)
		if sess.softKill {
			require.NoError(t, d.SoftDeleteSession(t.Context(), sess.id))
		}
	}
}

// TestScanEmbeddableUnitsSinceScope pins the exact session set an
// incremental scan emits now that the since watermark is applied through a
// session-id subquery rather than a predicate on the joined sessions row.
// The two forms must agree on every scope case: newer than the watermark,
// older than it, no ended_at at all (NULL or the legacy empty-string
// sentinel), automated, and trashed.
func TestScanEmbeddableUnitsSinceScope(t *testing.T) {
	d := coretest.Open(t)
	seedEmbeddableScopeCorpus(t, d)

	tests := []struct {
		name             string
		since            string
		includeAutomated bool
		want             []string
	}{
		{
			name:             "SinceKeepsNewerOpenAndLegacySessions",
			since:            coretest.TsHour1,
			includeAutomated: true,
			want:             []string{"a-new", "c-open", "d-legacy", "e-auto"},
		},
		{
			name:             "SinceStillExcludesAutomatedByDefault",
			since:            coretest.TsHour1,
			includeAutomated: false,
			want:             []string{"a-new", "c-open", "d-legacy"},
		},
		{
			name:             "EmptySinceScansEverySession",
			since:            "",
			includeAutomated: true,
			want:             []string{"a-new", "b-old", "c-open", "d-legacy", "e-auto"},
		},
		{
			name:             "SinceAfterEveryEndedAtKeepsOnlyUnendedSessions",
			since:            "2030-01-01T00:00:00Z",
			includeAutomated: true,
			want:             []string{"c-open", "d-legacy"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := scanUnits(t, d, tt.since, tt.includeAutomated)

			var ids []string
			for _, u := range got {
				ids = append(ids, u.SessionID)
			}
			// Two user messages per session, so every kept session
			// contributes exactly two units in session order.
			var want []string
			for _, id := range tt.want {
				want = append(want, id, id)
			}
			assert.Equal(t, want, ids)
			assert.NotContains(t, ids, "f-trashed",
				"a trashed session must never reach the embedding scan")
		})
	}
}

// TestScanEmbeddableUnitsForSessionScope pins the single-session scan the
// vector mirror uses to rescan journaled sessions: it ignores ended_at but
// keeps the automated and trash scope of the full scan.
func TestScanEmbeddableUnitsForSessionScope(t *testing.T) {
	d := coretest.Open(t)
	seedEmbeddableScopeCorpus(t, d)

	tests := []struct {
		name             string
		sessionID        string
		includeAutomated bool
		want             []string
	}{
		{name: "OldEndedAtStillScanned", sessionID: "b-old", want: []string{"b-old-u0", "b-old-u1"}},
		{name: "AutomatedExcludedByDefault", sessionID: "e-auto"},
		{
			name: "AutomatedIncludedWhenRequested", sessionID: "e-auto",
			includeAutomated: true, want: []string{"e-auto-u0", "e-auto-u1"},
		},
		{name: "TrashedExcluded", sessionID: "f-trashed", includeAutomated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			err := d.ScanEmbeddableUnitsForSession(t.Context(), tt.sessionID, tt.includeAutomated, nil, coretest.UncappedRunRunes,
				func(u db.EmbeddableUnit) error {
					assert.Equal(t, tt.sessionID, u.SessionID)
					got = append(got, u.Content)
					return nil
				})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	err := d.ScanEmbeddableUnitsForSession(t.Context(), "", true, nil, coretest.UncappedRunRunes,
		func(db.EmbeddableUnit) error { return nil })
	require.EqualError(t, err, "session ID is required")
}

// TestScanEmbeddableUnitsSinceOrdering asserts the (session_id, ordinal)
// stream contract unitReducer depends on still holds for a since-filtered
// scan, where the query now drives from sessions instead of messages.
func TestScanEmbeddableUnitsSinceOrdering(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, id := range []string{"sess-c", "sess-a", "sess-b"} {
		coretest.InsertSession(t, d, id, "proj", func(s *db.Session) {
			s.EndedAt = coretest.Ptr(coretest.TsMidYear)
		})
		coretest.InsertMessages(t, d,
			db.Message{
				SessionID: id, Ordinal: 2, Role: "user",
				Content: id + "-2", ContentLength: 8, Timestamp: tsZeroS2,
			},
			db.Message{
				SessionID: id, Ordinal: 0, Role: "user",
				Content: id + "-0", ContentLength: 8, Timestamp: coretest.TsZero,
			},
			db.Message{
				SessionID: id, Ordinal: 1, Role: "user",
				Content: id + "-1", ContentLength: 8, Timestamp: coretest.TsZeroS1,
			},
		)
	}

	got, maxEnded := scanUnits(t, d, coretest.TsHour1, true)

	require.Len(t, got, 9)
	var seen []string
	for _, u := range got {
		seen = append(seen, u.Content)
	}
	assert.Equal(t, []string{
		"sess-a-0", "sess-a-1", "sess-a-2",
		"sess-b-0", "sess-b-1", "sess-b-2",
		"sess-c-0", "sess-c-1", "sess-c-2",
	}, seen)
	assert.Equal(t, coretest.TsMidYear, maxEnded)
}

// TestEmbeddableUnitsQueryPlanDrivesFromSessionsWhenSinceIsSet is the
// regression guard for the after-sync refresh reading the entire message
// corpus (including content) on every run. With a watermark the planner must
// look messages up per candidate session through
// idx_messages_session_ordinal; a plan that scans messages means the
// watermark stopped narrowing the scan. Without a watermark the full scan is
// the intended shape and must stay.
func TestEmbeddableUnitsQueryPlanDrivesFromSessionsWhenSinceIsSet(t *testing.T) {
	d := coretest.Open(t)
	seedEmbeddableScopeCorpus(t, d)

	tests := []struct {
		name             string
		since            string
		agents           []string
		includeAutomated bool
		wantScanMessages bool
	}{
		{name: "SinceSetHumanScope", since: coretest.TsHour1, wantScanMessages: false},
		{name: "SinceSetAgentScope", since: coretest.TsHour1, agents: []string{"claude"}, wantScanMessages: false},
		{
			name: "SinceSetIncludingAutomated", since: coretest.TsHour1,
			includeAutomated: true, wantScanMessages: false,
		},
		{name: "EmptySinceKeepsFullScan", since: "", wantScanMessages: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var args []any
			for _, agent := range tt.agents {
				args = append(args, agent)
			}
			if tt.since != "" {
				args = append(args, tt.since)
			}
			plan := coretest.ExplainQueryPlan(t, d,
				db.EmbeddableUnitsQueryForTest(tt.since, "", tt.includeAutomated, tt.agents), args...)
			joined := strings.Join(plan, "\n")

			scansMessages := false
			searchesMessages := false
			for _, line := range plan {
				if strings.HasPrefix(line, "SCAN m") {
					scansMessages = true
				}
				if strings.HasPrefix(line,
					"SEARCH m USING INDEX idx_messages_session_ordinal (session_id=") {
					searchesMessages = true
				}
			}
			assert.Equal(t, tt.wantScanMessages, scansMessages,
				"unexpected messages scan in plan:\n%s", joined)
			assert.Equal(t, !tt.wantScanMessages, searchesMessages,
				"expected a per-session index search in plan:\n%s", joined)
			if tt.since != "" {
				assert.NotContains(t, joined, "USE TEMP B-TREE FOR ORDER BY",
					"the (session_id, ordinal) order must come from the index, not a sort:\n%s",
					joined)
			}
		})
	}
}

const tsZeroS2 = "2024-01-01T00:00:02Z"

func scanUnits(
	t *testing.T, d *db.DB, since string, includeAutomated bool,
) ([]db.EmbeddableUnit, string) {
	t.Helper()
	var got []db.EmbeddableUnit
	maxEnded, err := d.ScanEmbeddableUnits(
		t.Context(), since, includeAutomated, nil, coretest.UncappedRunRunes,
		func(u db.EmbeddableUnit) error {
			got = append(got, u)
			return nil
		})
	require.NoError(t, err)
	return got, maxEnded
}
