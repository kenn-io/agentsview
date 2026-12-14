package db

import (
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedTermsAnchorSessions writes sessions whose transcripts mix the cases
// that decide exchange boundaries: sidechain branches, assistant rows before
// the first user message, user rows that are system messages by flag or by
// prefix, other roles, and dialogue text that differs from content.
func seedTermsAnchorSessions(t *testing.T, d *DB) {
	t.Helper()
	rng := rand.New(rand.NewPCG(7, 11))
	words := []string{"alpha-term", "ALPHA-TERM", "beta-term", "gamma-term", "filler", "filler", "filler"}
	roles := []string{"user", "user", "assistant", "assistant", "assistant", "tool"}
	for i := range 40 {
		id := fmt.Sprintf("anchor-%02d", i)
		insertSession(t, d, id, "proj", func(s *Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.StartedAt = new(fmt.Sprintf("2026-05-%02dT12:00:00Z", 1+i%20))
			if i%7 == 3 {
				s.RelationshipType = "subagent"
				s.ParentSessionID = new("anchor-00")
			}
		})
		var msgs []Message
		for ordinal := range 6 + rng.IntN(20) {
			m := Message{
				SessionID: id, Ordinal: ordinal, Role: roles[rng.IntN(len(roles))],
				Content:     words[rng.IntN(len(words))] + " text " + words[rng.IntN(len(words))],
				Timestamp:   fmt.Sprintf("2026-05-20T12:%02d:00Z", ordinal),
				IsSidechain: rng.IntN(5) == 0,
			}
			switch rng.IntN(12) {
			case 0:
				m.IsSystem = true
			case 1:
				m.Content = "<command-name>" + m.Content
			case 2:
				m.DialogueText = new(words[rng.IntN(len(words))] + " dialogue")
			}
			msgs = append(msgs, m)
		}
		require.NoError(t, d.InsertMessages(t.Context(), msgs))
		_, err := d.getWriter().Exec(t.Context(),
			`UPDATE sessions SET message_count = 1000 WHERE id = ?`, id)
		require.NoError(t, err)
	}
}

// The query that starts from the messages the substring index lists returns
// the same pages as the query that groups every message into exchanges.
func TestSearchContentTermsAnchorMatchesScan(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedTermsAnchorSessions(t, d)
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	var nonEmpty int
	for _, rareHits := range []int{2, 2048} {
		old := termsRareHits
		termsRareHits = rareHits
		defer func() { termsRareHits = old }()
		for _, pattern := range []string{
			"alpha-term", "alpha-term beta-term", "beta-term gamma-term",
			"gamma-term filler", "filler alpha-term beta-term", "dialogue beta-term",
		} {
			for _, scope := range []string{"all", "top", "subordinate"} {
				for _, cursor := range []int{0, 4, 8} {
					f := ContentSearchFilter{Pattern: pattern, Mode: "terms", Scope: scope, Limit: 4, Cursor: cursor}
					terms := ParseContentSearchTerms(pattern)
					indexed, err := d.termsIndexQueries(ctx, snapshot.tx, f, terms)
					require.NoError(t, err)
					_, anchored := termsAnchorTerm(terms, indexed)
					require.True(t, anchored, pattern)

					got, err := d.SearchContent(ctx, f)
					require.NoError(t, err)
					want, err := d.termsSearchPage(ctx, snapshot.tx, f, terms, nil)
					require.NoError(t, err)
					assert.Equal(t, want, got, "%s scope=%s cursor=%d", pattern, scope, cursor)
					if len(want.Matches) > 0 {
						nonEmpty++
					}
				}
			}
		}
	}
	assert.Greater(t, nonEmpty, 20)
}

func TestTermsWalkMatchesScanAcrossBatches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	old := termsRareHits
	termsRareHits = 2
	t.Cleanup(func() { termsRareHits = old })
	for i := range 30 {
		id := fmt.Sprintf("walk-%02d", i)
		project := "other"
		if i%2 == 0 {
			project = "project"
		}
		insertSession(t, d, id, project, func(s *Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-%02dT12:00:00Z", i+1))
			s.UserMessageCount = 2
		})
		insertMessages(t, d, userMsg(id, 0, "needle text"))
		_, err := d.getWriter().Exec(ctx, `UPDATE sessions SET message_count = 10000 WHERE id = ?`, id)
		require.NoError(t, err)
	}
	insertSession(t, d, "child", "project", func(s *Session) {
		s.StartedAt = new("2026-06-02T12:00:00Z")
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("walk-00")
		s.UserMessageCount = 2
	})
	insertMessages(t, d, userMsg("child", 0, "needle child"))
	insertMessages(t, d, Message{SessionID: "walk-29", Ordinal: 1, Role: "user", Content: "needle sidechain", IsSidechain: true})
	for _, f := range []ContentSearchFilter{
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Cursor: -1},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Cursor: 8},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 40},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Project: "project", ExcludeSessionIDs: []string{"walk-28"}, DateFrom: "2026-05-10"},
	} {
		snap, err := d.BeginMessageSnapshot(ctx)
		require.NoError(t, err)
		terms := ParseContentSearchTerms(f.Pattern)
		want, err := d.termsSearchPage(ctx, snap.tx, f, terms, nil)
		require.NoError(t, err)
		require.NoError(t, snap.Close())
		got, err := d.SearchContent(ctx, f)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	// A created_at-only row sorts among dated sessions, while an invalid date sorts last.
	for id, date := range map[string]string{"walk-00": "2026-06-01T00:00:00Z", "walk-01": ""} {
		_, err := d.getWriter().Exec(ctx, `UPDATE sessions SET started_at = NULL, ended_at = NULL, created_at = ? WHERE id = ?`, date, id)
		require.NoError(t, err)
	}
	f := ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4}
	snap, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	want, err := d.termsSearchPage(ctx, snap.tx, f, ParseContentSearchTerms(f.Pattern), nil)
	require.NoError(t, err)
	require.NoError(t, snap.Close())
	got, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestTermsSearchSnapshotExcludesLaterWrites(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	old := termsRareHits
	termsRareHits = 2
	t.Cleanup(func() { termsRareHits = old })
	for i := range 5 {
		id := fmt.Sprintf("snapshot-%d", i)
		insertSession(t, d, id, "project", func(s *Session) {
			s.StartedAt = new("2026-05-01T00:00:00Z")
			s.UserMessageCount = 2
		})
		insertMessages(t, d, userMsg(id, 0, "needle"))
	}
	f := ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2}
	terms := ParseContentSearchTerms(f.Pattern)
	page, err := searchWithTermsIndex(ctx, d, f, terms, func(tx *sql.Tx, indexed map[string]termsIndexEntry) (ContentSearchPage, error) {
		insertSession(t, d, "newest", "project", func(s *Session) {
			s.StartedAt = new("2026-06-01T00:00:00Z")
			s.UserMessageCount = 2
		})
		insertMessages(t, d, userMsg("newest", 0, "needle"))
		return d.termsSearchPage(ctx, tx, f, terms, indexed)
	})
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	assert.NotEqual(t, "newest", page.Matches[0].SessionID)
	fresh, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	require.Len(t, fresh.Matches, 2)
	assert.Equal(t, "newest", fresh.Matches[0].SessionID)
}

func TestTermsAnchorSelectsFewestHits(t *testing.T) {
	anchor, ok := termsAnchorTerm([]string{"common", "rare"}, map[string]termsIndexEntry{
		"common": {hits: 10}, "rare": {hits: 2},
	})
	require.True(t, ok)
	assert.Equal(t, "rare", anchor)
}

func TestTermsWalkKeepsSnapshotBetweenBatches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for i := range 3 {
		id := fmt.Sprintf("batch-%d", i)
		insertSession(t, d, id, "project", func(s *Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-0%dT00:00:00Z", i+1))
			s.UserMessageCount = 2
		})
		insertMessages(t, d, userMsg(id, 0, "needle original"))
		_, err := d.getWriter().Exec(ctx, `UPDATE sessions SET message_count = 20000 WHERE id = ?`, id)
		require.NoError(t, err)
	}
	snap, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snap.Close()
	f := ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 20}
	terms := ParseContentSearchTerms(f.Pattern)
	indexed, err := d.termsIndexQueries(ctx, snap.tx, f, terms)
	require.NoError(t, err)
	where, args := termsScopeSQL(f, SQLiteQueryDialect())
	sessions, err := listScopeSessions(ctx, snap.tx, where, args, "")
	require.NoError(t, err)
	var got []ContentMatch
	visits := 0
	err = walkContentSessions(sessions, func(scope string, args []any, _ int) (bool, error) {
		query, queryArgs := buildTermsAnchorSQL(f, terms, "needle", indexed["needle"].query, "m."+scope, args, true, true)
		rows, err := snap.tx.QueryContext(ctx, query, queryArgs...)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		var timestamp string
		found, err := scanTermsMatches(rows, f, terms, &timestamp, func() string { return timestamp })
		if err != nil {
			return false, err
		}
		got = append(got, found...)
		visits++
		if visits == 1 {
			insertMessages(t, d, userMsg("batch-0", 1, "needle added later"))
		}
		return false, nil
	})
	require.NoError(t, err)
	assert.Greater(t, visits, 1)
	assert.Len(t, got, 3)
	fresh, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	assert.Len(t, fresh.Matches, 4)
}

func TestTermsWalkShortAndSmallBatchMatchesScan(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	old := termsRareHits
	termsRareHits = 2
	t.Cleanup(func() { termsRareHits = old })
	for i := range 5 {
		id := fmt.Sprintf("small-%d", i)
		project := "other"
		if i == 0 {
			project = "small"
		}
		insertSession(t, d, id, project, func(s *Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-0%dT00:00:00Z", i+1))
			s.UserMessageCount = 2
			if i == 1 {
				s.RelationshipType = "subagent"
				s.ParentSessionID = new("small-0")
			}
		})
		insertMessages(t, d, userMsg(id, 0, "needle"))
		if i == 0 {
			insertMessages(t, d, Message{SessionID: id, Ordinal: 1, Role: "user", Content: "needle sidechain", IsSidechain: true})
		}
		_, err := d.getWriter().Exec(ctx, `UPDATE sessions SET message_count = ? WHERE id = ?`, 1, id)
		require.NoError(t, err)
	}
	for _, f := range []ContentSearchFilter{
		{Pattern: "needle", Mode: "terms", Limit: 10},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2, Cursor: 4},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2, Cursor: 3},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2, Cursor: 2},
		{Pattern: "needle", Mode: "terms", Scope: "top", Limit: 10},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 10, Project: "small"},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2, Cursor: 1 << 40},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2, Cursor: 1 << 40, Project: "absent"},
		{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2, Cursor: math.MaxInt},
	} {
		snap, err := d.BeginMessageSnapshot(ctx)
		require.NoError(t, err)
		want, err := d.termsSearchPage(ctx, snap.tx, f, ParseContentSearchTerms(f.Pattern), nil)
		require.NoError(t, err)
		require.NoError(t, snap.Close())
		got, err := d.SearchContent(ctx, f)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%+v", f)
		if f.Cursor >= 1<<40 {
			assert.Empty(t, got.Matches)
			assert.Zero(t, got.NextCursor)
		}
	}
}
