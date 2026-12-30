package searchdb

import (
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// seedTermsAnchorSessions writes sessions whose transcripts mix the cases
// that decide exchange boundaries: sidechain branches, assistant rows before
// the first user message, user rows that are system messages by flag or by
// prefix, other roles, and dialogue text that differs from content.
func seedTermsAnchorSessions(t *testing.T, d *Searcher) {
	t.Helper()
	rng := rand.New(rand.NewPCG(7, 11))
	words := []string{"alpha-term", "ALPHA-TERM", "beta-term", "gamma-term", "filler", "filler", "filler"}
	roles := []string{"user", "user", "assistant", "assistant", "assistant", "tool"}
	for i := range 40 {
		id := fmt.Sprintf("anchor-%02d", i)
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.StartedAt = new(fmt.Sprintf("2026-05-%02dT12:00:00Z", 1+i%20))
			if i%7 == 3 {
				s.RelationshipType = "subagent"
				s.ParentSessionID = new("anchor-00")
			}
		})
		var msgs []db.Message
		for ordinal := range 6 + rng.IntN(20) {
			m := db.Message{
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
		_, err := d.Writer().Exec(t.Context(),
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
	old := db.TermsRareHits
	t.Cleanup(func() { db.TermsRareHits = old })
	for _, rareHits := range []int{2, old} {
		db.TermsRareHits = rareHits
		for _, pattern := range []string{
			"alpha-term", "alpha-term beta-term", "beta-term gamma-term",
			"gamma-term filler", "filler alpha-term beta-term", "dialogue beta-term",
		} {
			for _, scope := range []string{"all", "top", "subordinate"} {
				for _, cursor := range []int{0, 4, 8} {
					f := db.ContentSearchFilter{Pattern: pattern, Mode: "terms", Scope: scope, Limit: 4, Cursor: cursor}
					terms := ParseContentSearchTerms(pattern)
					indexed, err := d.TermsIndexQueries(ctx, snapshot.Tx, f, terms)
					require.NoError(t, err)
					_, anchored := termsAnchorTerm(terms, indexed)
					require.True(t, anchored, pattern)

					got, err := d.SearchContent(ctx, f)
					require.NoError(t, err)
					want, err := d.termsSearchPage(ctx, snapshot.Tx, f, terms, nil)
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

func TestSearchContentTermsAnchorSubordinateBatch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "parent", "project", func(s *db.Session) { s.UserMessageCount = 2 })
	coretest.InsertSession(t, d.DB, "child", "project", func(s *db.Session) {
		s.UserMessageCount = 2
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("parent")
	})
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("child", 0, "needle child"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("parent", 0, "needle main"), db.Message{SessionID: "parent", Ordinal: 1, Role: "user", Content: "needle sidechain", IsSidechain: true})
	f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "subordinate", Limit: 10}
	scope, args, err := db.ContentSessionScope([]string{"parent", "child"})
	require.NoError(t, err)
	query, args := buildTermsAnchorSQL(f, []string{"needle"}, "needle", "", "m."+scope, args, true)
	rows, err := d.Reader().QueryContext(ctx, query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var timestamp string
	page, err := ScanTermsMatches(rows, f, []string{"needle"}, &timestamp, func() string { return timestamp })
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	assert.ElementsMatch(t, []string{"parent", "child"}, []string{page.Matches[0].SessionID, page.Matches[1].SessionID})
	for _, match := range page.Matches {
		if match.SessionID == "parent" {
			assert.Equal(t, 1, match.Ordinal)
			assert.Contains(t, match.Snippet, "needle sidechain")
		}
	}
}

func TestTermsWalkSubordinateMatchesScanAcrossBatches(t *testing.T) {
	oldRare, oldBatch := db.TermsRareHits, termsWalkFirstBatchSessions
	db.TermsRareHits, termsWalkFirstBatchSessions = 2, 2
	t.Cleanup(func() { db.TermsRareHits, termsWalkFirstBatchSessions = oldRare, oldBatch })
	d := testDB(t)
	ctx := t.Context()
	for i := range 30 {
		id := fmt.Sprintf("subwalk-%03d", i)
		project := "other"
		if i%2 == 0 {
			project = "project"
		}
		coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-%02dT%02d:00:00Z", 1+i/6, (i/2)%3))
			s.UserMessageCount = 2
			if i%3 == 0 {
				s.RelationshipType = "subagent"
				s.ParentSessionID = new("root")
			}
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "needle extra"), db.Message{SessionID: id, Ordinal: 1, Role: "user", Content: "needle extra sidechain", IsSidechain: true})
	}
	var filters []db.ContentSearchFilter
	for _, cursor := range []int{-1, 0, 4, 8, 22, 50} {
		filters = append(filters, db.ContentSearchFilter{Pattern: "needle extra", Mode: "terms", Scope: "subordinate", Limit: 4, Cursor: cursor})
	}
	filters = append(filters,
		db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "subordinate", Limit: 4, Project: "project", DateFrom: "2026-05-02", DateTo: "2026-05-05", ExcludeSessionIDs: []string{"subwalk-010"}},
		db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Cursor: 19},
	)
	snap, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snap.Close()
	for _, f := range filters {
		terms := ParseContentSearchTerms(f.Pattern)
		indexed, err := d.TermsIndexQueries(ctx, snap.Tx, f, terms)
		require.NoError(t, err)
		want, err := d.termsSearchPage(ctx, snap.Tx, f, terms, nil)
		require.NoError(t, err)
		got, err := d.termsSearchPage(ctx, snap.Tx, f, terms, indexed)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%+v", f)
	}
}

func TestTermsWalkMatchesScanAcrossBatches(t *testing.T) {
	t.Run("large", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		old := db.TermsRareHits
		db.TermsRareHits = 2
		t.Cleanup(func() { db.TermsRareHits = old })
		for i := range 30 {
			id := fmt.Sprintf("walk-%02d", i)
			project := "other"
			if i%2 == 0 {
				project = "project"
			}
			coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
				s.StartedAt = new(fmt.Sprintf("2026-05-%02dT12:00:00Z", i+1))
				s.UserMessageCount = 2
			})
			coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "needle text"))
			_, err := d.Writer().Exec(ctx, `UPDATE sessions SET message_count = 10000 WHERE id = ?`, id)
			require.NoError(t, err)
		}
		coretest.InsertSession(t, d.DB, "child", "project", func(s *db.Session) {
			s.StartedAt = new("2026-06-02T12:00:00Z")
			s.RelationshipType = "subagent"
			s.ParentSessionID = new("walk-00")
			s.UserMessageCount = 2
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsg("child", 0, "needle child"))
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: "walk-29", Ordinal: 1, Role: "user", Content: "needle sidechain", IsSidechain: true})
		for _, f := range []db.ContentSearchFilter{
			{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Cursor: -1},
			{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4},
			{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Cursor: 8},
			{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 40},
			{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4, Project: "project", ExcludeSessionIDs: []string{"walk-28"}, DateFrom: "2026-05-10"},
		} {
			snap, err := d.BeginMessageSnapshot(ctx)
			require.NoError(t, err)
			terms := ParseContentSearchTerms(f.Pattern)
			want, err := d.termsSearchPage(ctx, snap.Tx, f, terms, nil)
			require.NoError(t, err)
			require.NoError(t, snap.Close())
			got, err := d.SearchContent(ctx, f)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
		// A created_at-only row sorts among dated sessions.
		_, err := d.Writer().Exec(ctx, `UPDATE sessions SET started_at = NULL, ended_at = NULL, created_at = ? WHERE id = ?`, "2026-06-01T00:00:00Z", "walk-00")
		require.NoError(t, err)
		f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 4}
		snap, err := d.BeginMessageSnapshot(ctx)
		require.NoError(t, err)
		want, err := d.termsSearchPage(ctx, snap.Tx, f, ParseContentSearchTerms(f.Pattern), nil)
		require.NoError(t, err)
		require.NoError(t, snap.Close())
		got, err := d.SearchContent(ctx, f)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("small", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		old := db.TermsRareHits
		db.TermsRareHits = 2
		t.Cleanup(func() { db.TermsRareHits = old })
		for i := range 5 {
			id := fmt.Sprintf("small-%d", i)
			project := "other"
			if i == 0 {
				project = "small"
			}
			coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
				s.StartedAt = new(fmt.Sprintf("2026-05-0%dT00:00:00Z", i+1))
				s.UserMessageCount = 2
				if i == 1 {
					s.RelationshipType = "subagent"
					s.ParentSessionID = new("small-0")
				}
			})
			coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "needle"))
			if i == 0 {
				coretest.InsertMessages(t, d.DB, db.Message{SessionID: id, Ordinal: 1, Role: "user", Content: "needle sidechain", IsSidechain: true})
			}
			_, err := d.Writer().Exec(ctx, `UPDATE sessions SET message_count = ? WHERE id = ?`, 1, id)
			require.NoError(t, err)
		}
		for _, f := range []db.ContentSearchFilter{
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
			want, err := d.termsSearchPage(ctx, snap.Tx, f, ParseContentSearchTerms(f.Pattern), nil)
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
	})
}

func TestTermsWalkTiedAndUndatedSessions(t *testing.T) {
	oldRare, oldBatch := db.TermsRareHits, termsWalkFirstBatchSessions
	db.TermsRareHits, termsWalkFirstBatchSessions = 1, 2
	t.Cleanup(func() { db.TermsRareHits, termsWalkFirstBatchSessions = oldRare, oldBatch })
	d := testDB(t)
	ctx := t.Context()
	for i := range 11 {
		id := fmt.Sprintf("boundary-%02d", i)
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new("2026-05-01T00:00:00Z")
			s.UserMessageCount = 2
			if i%2 == 0 {
				s.RelationshipType = "subagent"
				s.ParentSessionID = new("root")
			}
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "needle"))
		if i >= 5 {
			_, err := d.Writer().Exec(ctx, `UPDATE sessions SET started_at = NULL, ended_at = NULL, created_at = '' WHERE id = ?`, id)
			require.NoError(t, err)
		}
	}
	for _, scope := range []string{"top", "subordinate"} {
		for _, cursor := range []int{0, 1, 3, 5, 8} {
			f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: scope, Limit: 3, Cursor: cursor}
			snap, err := d.BeginMessageSnapshot(ctx)
			require.NoError(t, err)
			want, err := d.termsSearchPage(ctx, snap.Tx, f, ParseContentSearchTerms(f.Pattern), nil)
			require.NoError(t, err)
			require.NoError(t, snap.Close())
			got, err := d.SearchContent(ctx, f)
			require.NoError(t, err)
			assert.Equal(t, want, got, "scope=%s cursor=%d", scope, cursor)
		}
	}
	_, err := d.Writer().Exec(ctx, `UPDATE sessions SET created_at = ? WHERE id = ?`, "2026-05-02T00:00:00Z", "boundary-06")
	require.NoError(t, err)
	f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "subordinate", Limit: 3}
	snap, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snap.Close()
	want, err := d.termsSearchPage(ctx, snap.Tx, f, ParseContentSearchTerms(f.Pattern), nil)
	require.NoError(t, err)
	got, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestTermsWalkJumpsToCandidateSessions(t *testing.T) {
	oldRare, oldBatch := db.TermsRareHits, termsWalkFirstBatchSessions
	db.TermsRareHits, termsWalkFirstBatchSessions = 1, 4
	t.Cleanup(func() { db.TermsRareHits, termsWalkFirstBatchSessions = oldRare, oldBatch })
	d := testDB(t)
	ctx := t.Context()
	for i := range 16 {
		id := fmt.Sprintf("jump-%02d", i)
		project := "project"
		if i%4 < 2 {
			project = "other"
		}
		coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-01T%02d:00:00Z", i))
			s.UserMessageCount = 2
			if i%2 == 0 {
				s.RelationshipType = "subagent"
				s.ParentSessionID = new("root")
			}
		})
		body := "unrelated"
		if i < 8 {
			body = "needle"
			if i < 4 {
				body += " secondword"
			}
		}
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, body))
		if i == 15 {
			coretest.InsertMessages(t, d.DB,
				db.Message{SessionID: id, Ordinal: 1, Role: "user", Content: "needle sidechain", IsSidechain: true},
				db.Message{SessionID: id, Ordinal: 2, Role: "user", Content: "needle system", IsSystem: true},
			)
		}
		switch i {
		case 0, 1:
			_, err := d.Writer().Exec(ctx, `UPDATE sessions SET started_at = NULL, ended_at = NULL, created_at = '' WHERE id = ?`, id)
			require.NoError(t, err)
		case 2, 3:
			_, err := d.Writer().Exec(ctx, `UPDATE sessions SET started_at = '2026-05-01T02:00:00Z' WHERE id = ?`, id)
			require.NoError(t, err)
		}
	}
	// The newest session has excluded anchor hits. Reject the fallback's
	// SUM(message_count) query to prove the jump still fills a top-level page.
	conn, err := d.Reader().Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error {
		sqlite = raw.(*db.DiagnosticReaderConn).SQLiteConn
		return nil
	}))
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "top", Limit: 2}
	terms := ParseContentSearchTerms(f.Pattern)
	indexed, err := d.TermsIndexQueries(ctx, tx, f, terms)
	require.NoError(t, err)
	sqlite.RegisterAuthorizer(func(op int, _, name, _ string) int {
		if op == sqlite3.SQLITE_FUNCTION && name == "sum" {
			return sqlite3.SQLITE_DENY
		}
		return sqlite3.SQLITE_OK
	})
	page, err := d.termsSearchPage(ctx, tx, f, terms, indexed)
	sqlite.RegisterAuthorizer(nil)
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	require.NoError(t, tx.Rollback())
	for _, pattern := range []string{"needle", "needle secondword"} {
		for _, scope := range []string{"all", "top", "subordinate"} {
			for _, cursor := range []int{0, 1, 3} {
				for _, project := range []string{"", "project"} {
					f := db.ContentSearchFilter{Pattern: pattern, Mode: "terms", Scope: scope, Project: project, Limit: 2, Cursor: cursor}
					snap, err := d.BeginMessageSnapshot(ctx)
					require.NoError(t, err)
					want, err := d.termsSearchPage(ctx, snap.Tx, f, ParseContentSearchTerms(pattern), nil)
					require.NoError(t, err)
					require.NoError(t, snap.Close())
					got, err := d.SearchContent(ctx, f)
					require.NoError(t, err)
					assert.Equal(t, want, got, "pattern=%s scope=%s cursor=%d project=%s", pattern, scope, cursor, project)
				}
			}
		}
	}
}

func TestTermsWalkFallback(t *testing.T) {
	oldRare, oldBatch, oldMax, oldLimit := db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages, db.SubstringMaterializeLimit
	db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages = 1, 1, 1
	t.Cleanup(func() {
		db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages, db.SubstringMaterializeLimit = oldRare, oldBatch, oldMax, oldLimit
	})
	for _, tc := range []struct {
		name, newest string
		limit        int64
		rowidReads   int64
	}{
		{"recent match skips jump", "needle", oldLimit, 0},
		{"candidate walk caps", "unrelated", oldLimit, 1},
		{"too many candidates", "unrelated", 2, 0},
	} {
		for _, scope := range []string{"all", "top", "subordinate"} {
			for _, pattern := range []string{"needle", "needle secondword"} {
				t.Run(tc.name+"/"+scope+"/"+pattern, func(t *testing.T) {
					db.SubstringMaterializeLimit = tc.limit
					d := testDB(t)
					ctx := t.Context()
					for i, body := range []string{"needle secondword", "needle secondword", "needle", tc.newest} {
						id := fmt.Sprintf("fallback-%d", i)
						coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
							s.StartedAt = new(fmt.Sprintf("2026-05-0%dT00:00:00Z", i+1))
							s.UserMessageCount = 2
							if scope == "subordinate" {
								s.RelationshipType = "subagent"
								s.ParentSessionID = new("root")
							}
						})
						coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, body))
					}
					f := db.ContentSearchFilter{Pattern: pattern, Mode: "terms", Scope: scope, Limit: 2}
					terms := ParseContentSearchTerms(f.Pattern)
					conn, err := d.Reader().Conn(ctx)
					require.NoError(t, err)
					defer conn.Close()
					var sqlite *sqlite3.SQLiteConn
					require.NoError(t, conn.Raw(func(raw any) error { sqlite = raw.(*db.DiagnosticReaderConn).SQLiteConn; return nil }))
					tx, err := conn.BeginTx(ctx, nil)
					require.NoError(t, err)
					defer tx.Rollback()
					want, err := d.termsSearchPage(ctx, tx, f, terms, nil)
					require.NoError(t, err)
					indexed, err := d.TermsIndexQueries(ctx, tx, f, terms)
					require.NoError(t, err)
					var sums, ftsRows atomic.Int64
					sqlite.RegisterAuthorizer(func(op int, table, name, _ string) int {
						if op == sqlite3.SQLITE_FUNCTION && name == "sum" {
							sums.Add(1)
						}
						if op == sqlite3.SQLITE_READ && table == "message_trigram_fts" && name == "ROWID" && sums.Load() == 0 {
							ftsRows.Add(1)
						}
						return sqlite3.SQLITE_OK
					})
					got, err := d.termsSearchPage(ctx, tx, f, terms, indexed)
					sqlite.RegisterAuthorizer(nil)
					require.NoError(t, err)
					assert.Equal(t, want, got)
					assert.Len(t, got.Matches, 2)
					assert.Positive(t, sums.Load(), "full fallback must run")
					wantReads := tc.rowidReads
					if pattern != "needle" {
						wantReads = 0
					}
					assert.Equal(t, wantReads, ftsRows.Load(), "index rowid reads before fallback")
				})
			}
		}
	}
}

func TestTermsWalkJumpsToSparseOldMatches(t *testing.T) {
	oldRare, oldMax, oldBatch := db.TermsRareHits, termsWalkMaxMessages, termsWalkFirstBatchSessions
	db.TermsRareHits, termsWalkMaxMessages, termsWalkFirstBatchSessions = 1, 10000, 1
	t.Cleanup(func() {
		db.TermsRareHits, termsWalkMaxMessages, termsWalkFirstBatchSessions = oldRare, oldMax, oldBatch
	})
	d := testDB(t)
	ctx := t.Context()
	bodies := []string{"needle older", "needle oldest"}
	for range 22 {
		bodies = append(bodies, "unrelated")
	}
	for i, body := range bodies {
		id := fmt.Sprintf("sparse-%d", i)
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-01T%02d:00:00Z", i))
			s.UserMessageCount = 2
			s.RelationshipType = "subagent"
			s.ParentSessionID = new("root")
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, body))
		_, err := d.Writer().Exec(ctx, `UPDATE sessions SET message_count = 100 WHERE id = ?`, id)
		require.NoError(t, err)
	}
	f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "subordinate", Limit: 2}
	terms := ParseContentSearchTerms(f.Pattern)
	conn, err := d.Reader().Conn(ctx)
	require.NoError(t, err)
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error {
		sqlite = raw.(*db.DiagnosticReaderConn).SQLiteConn
		return nil
	}))
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer conn.Close()
	defer tx.Rollback()
	indexed, err := d.TermsIndexQueries(ctx, tx, f, terms)
	require.NoError(t, err)
	sqlite.RegisterAuthorizer(func(op int, _, name, _ string) int {
		if op == sqlite3.SQLITE_FUNCTION && name == "sum" {
			return sqlite3.SQLITE_DENY
		}
		return sqlite3.SQLITE_OK
	})
	defer sqlite.RegisterAuthorizer(nil)
	page, err := d.termsSearchPage(ctx, tx, f, terms, indexed)
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
}

func TestTermsSearchSnapshotExcludesLaterWrites(t *testing.T) {
	old := db.TermsRareHits
	t.Cleanup(func() { db.TermsRareHits = old })
	for _, rareHits := range []int{2, old} {
		t.Run(fmt.Sprintf("rareHits=%d", rareHits), func(t *testing.T) {
			db.TermsRareHits = rareHits
			d := testDB(t)
			ctx := t.Context()
			for i := range 3 {
				id := fmt.Sprintf("snapshot-%d", i)
				coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
					s.StartedAt = new("2026-05-01T00:00:00Z")
					s.UserMessageCount = 2
				})
				coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "needle"))
			}
			f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 2}
			terms := ParseContentSearchTerms(f.Pattern)
			var usedIndex []bool
			page, err := searchWithTermsIndex(ctx, d, f, terms, func(tx *sql.Tx, indexed map[string]db.TermsIndexEntry) (db.ContentSearchPage, error) {
				usedIndex = append(usedIndex, len(indexed) > 0)
				coretest.InsertSession(t, d.DB, "newest", "project", func(s *db.Session) {
					s.StartedAt = new("2026-06-01T00:00:00Z")
					s.UserMessageCount = 2
				})
				coretest.InsertMessages(t, d.DB, coretest.UserMsg("newest", 0, "needle"))
				require.NoError(t, d.DropFTS(ctx))
				return d.termsSearchPage(ctx, tx, f, terms, indexed)
			})
			require.NoError(t, err)
			assert.Equal(t, []bool{true}, usedIndex)
			require.Len(t, page.Matches, 2)
			assert.Equal(t, "snapshot-0", page.Matches[0].SessionID)
			assert.Equal(t, "message", page.Matches[0].Location)
			assert.Equal(t, 0, page.Matches[0].Ordinal)
			fresh, err := d.SearchContent(ctx, f)
			require.NoError(t, err)
			require.Len(t, fresh.Matches, 2)
			assert.Equal(t, "newest", fresh.Matches[0].SessionID)
		})
	}
}

func TestTermsAnchorSelectsFewestHits(t *testing.T) {
	t.Parallel()
	anchor, ok := termsAnchorTerm([]string{"common", "rare"}, map[string]db.TermsIndexEntry{
		"common": {Hits: 10}, "rare": {Hits: 2},
	})
	require.True(t, ok)
	assert.Equal(t, "rare", anchor)
}

func TestTermsWalkExhaustedCandidatesAvoidFallback(t *testing.T) {
	oldRare, oldBatch, oldMax := db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages
	db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages = 1, 4, 10
	t.Cleanup(func() {
		db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages = oldRare, oldBatch, oldMax
	})
	d := testDB(t)
	ctx := t.Context()
	for i := range 6 {
		id := fmt.Sprintf("exhausted-%d", i)
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-0%dT00:00:00Z", i+1))
			s.UserMessageCount = 2
		})
		body := "unrelated"
		if i < 2 {
			body = "needle"
		}
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, body))
		_, err := d.Writer().Exec(ctx, `UPDATE sessions SET message_count = 100 WHERE id = ?`, id)
		require.NoError(t, err)
	}
	f := db.ContentSearchFilter{Pattern: "needle", Mode: "terms", Scope: "all", Limit: 5}
	terms := ParseContentSearchTerms(f.Pattern)
	conn, err := d.Reader().Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error { sqlite = raw.(*db.DiagnosticReaderConn).SQLiteConn; return nil }))
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	indexed, err := d.TermsIndexQueries(ctx, tx, f, terms)
	require.NoError(t, err)
	sqlite.RegisterAuthorizer(func(op int, _, name, _ string) int {
		if op == sqlite3.SQLITE_FUNCTION && name == "sum" {
			return sqlite3.SQLITE_DENY
		}
		return sqlite3.SQLITE_OK
	})
	defer sqlite.RegisterAuthorizer(nil)
	page, err := d.termsSearchPage(ctx, tx, f, terms, indexed)
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
}

func TestTermsWalkTwoWordsSkipCandidateJump(t *testing.T) {
	oldRare, oldBatch, oldMax := db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages
	db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages = 1, 1, 1
	t.Cleanup(func() {
		db.TermsRareHits, termsWalkFirstBatchSessions, termsWalkMaxMessages = oldRare, oldBatch, oldMax
	})
	d := testDB(t)
	ctx := t.Context()
	for i, body := range []string{"needle secondword", "needle secondword", "unrelated"} {
		id := fmt.Sprintf("two-words-%d", i)
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new(fmt.Sprintf("2026-05-0%dT00:00:00Z", i+1))
			s.UserMessageCount = 2
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, body))
	}
	f := db.ContentSearchFilter{Pattern: "needle secondword", Mode: "terms", Scope: "all", Limit: 2}
	terms := ParseContentSearchTerms(f.Pattern)
	conn, err := d.Reader().Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error { sqlite = raw.(*db.DiagnosticReaderConn).SQLiteConn; return nil }))
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	indexed, err := d.TermsIndexQueries(ctx, tx, f, terms)
	require.NoError(t, err)
	var sums, ftsRows atomic.Int64
	sqlite.RegisterAuthorizer(func(op int, table, name, _ string) int {
		if op == sqlite3.SQLITE_FUNCTION && name == "sum" {
			sums.Add(1)
		}
		if op == sqlite3.SQLITE_READ && table == "message_trigram_fts" && name == "ROWID" && sums.Load() == 0 {
			ftsRows.Add(1)
		}
		return sqlite3.SQLITE_OK
	})
	defer sqlite.RegisterAuthorizer(nil)
	page, err := d.termsSearchPage(ctx, tx, f, terms, indexed)
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	assert.Positive(t, sums.Load())
	assert.Zero(t, ftsRows.Load(), "two-word search must go directly to fallback")
}

func TestTermsToolOutputDoesNotStartExchange(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedUnitSession(t, d, "output", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "amber"},
		{Ordinal: 1, Role: "user", Content: "violet", SourceSubtype: "tool_result"},
		{Ordinal: 2, Role: "assistant", Content: "approved"},
	})
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	for _, pattern := range []string{"amber approved", "violet approved"} {
		f := db.ContentSearchFilter{Mode: "terms", Pattern: pattern, Scope: "all", Limit: 10}
		terms := ParseContentSearchTerms(pattern)
		indexed, err := d.TermsIndexQueries(ctx, snapshot.Tx, f, terms)
		require.NoError(t, err)
		_, anchored := termsAnchorTerm(terms, indexed)
		require.True(t, anchored)
		scan, err := d.termsSearchPage(ctx, snapshot.Tx, f, terms, nil)
		require.NoError(t, err)
		got, err := d.SearchContent(ctx, f)
		require.NoError(t, err)
		assert.Equal(t, scan, got, pattern)
		if pattern == "amber approved" {
			require.Len(t, got.Matches, 1)
			assert.Equal(t, "amber\napproved", got.Matches[0].Snippet)
		} else {
			assert.Empty(t, got.Matches)
		}
	}
}
