package listingdb

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSidebarRecentRootsSelection(t *testing.T) {
	for _, tt := range []struct {
		name   string
		filter db.SessionFilter
		want   bool
	}{
		{"default", db.SessionFilter{}, true},
		{"sidebar defaults", db.SessionFilter{ExcludeOneShot: true, ExcludeAutomated: true, IncludeEmpty: true, IncludeChildren: true, IncludeOrphans: true, SidebarTree: true, Limit: 500}, true},
		{"all scopes", db.SessionFilter{AutomatedScope: "all", Termination: "all"}, true},
		{"cursor", db.SessionFilter{Cursor: "next"}, true},
		{"starred", db.SessionFilter{Starred: true}, false},
		{"ids", db.SessionFilter{IDs: []string{}}, false},
		{"session", db.SessionFilter{SessionID: "session"}, false},
		{"project", db.SessionFilter{Project: "project"}, false},
		{"project labels", db.SessionFilter{ProjectLabels: []string{}}, false},
		{"excluded project", db.SessionFilter{ExcludeProject: "project"}, false},
		{"machine", db.SessionFilter{Machine: "machine"}, false},
		{"folder", db.SessionFilter{StartFolders: []string{"folder"}}, false},
		{"branch", db.SessionFilter{GitBranch: "branch"}, false},
		{"exact branch", db.SessionFilter{GitBranchExact: "branch"}, false},
		{"agent", db.SessionFilter{Agent: "agent"}, false},
		{"date", db.SessionFilter{Date: "2024-01-01"}, false},
		{"date from", db.SessionFilter{DateFrom: "2024-01-01"}, false},
		{"date to", db.SessionFilter{DateTo: "2024-01-01"}, false},
		{"active since", db.SessionFilter{ActiveSince: "2024-01-01"}, false},
		{"exclude active since", db.SessionFilter{ExcludeActiveSince: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}, false},
		{"minimum messages", db.SessionFilter{MinMessages: 1}, false},
		{"maximum messages", db.SessionFilter{MaxMessages: 1}, false},
		{"minimum user messages", db.SessionFilter{MinUserMessages: 1}, false},
		{"automated scope", db.SessionFilter{AutomatedScope: "automated"}, false},
		{"outcome", db.SessionFilter{Outcome: []string{"completed"}}, false},
		{"health", db.SessionFilter{HealthGrade: []string{"A"}}, false},
		{"tool failures", db.SessionFilter{MinToolFailures: new(1)}, false},
		{"secret", db.SessionFilter{HasSecret: true}, false},
		{"label", db.SessionFilter{Labels: []string{"label"}}, false},
		{"model", db.SessionFilter{Model: "model"}, false},
		{"pull request", db.SessionFilter{PR: db.PRFilter{Repository: "owner/repo"}}, false},
		{"termination", db.SessionFilter{Termination: "clean"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sidebarUseRecentRoots(tt.filter))
		})
	}
}

func sidebarChildLookupPlan(t *testing.T, d *Listing) string {
	t.Helper()
	filter := db.SessionFilter{
		Project: "project", ExcludeAutomated: true, IncludeOrphans: true, Limit: 1,
	}
	query, args := sidebarRootPageQuery(filter, db.SessionCursor{}, buildSidebarPredicates(filter))
	return coretest.QueryPlanOf(t, d.DB, query, args...)
}

func TestSidebarTreeSeeksChildrenAfterOptimize(t *testing.T) {
	d := testDB(t)
	for i := range 20 {
		coretest.InsertSession(t, d.DB, fmt.Sprintf("root-%02d", i), "project")
	}
	path := d.Path()
	require.NoError(t, d.Close())
	reopened, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	d = New(reopened)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	filter := db.SessionFilter{Project: "project", ExcludeAutomated: true, IncludeOrphans: true, Limit: 20}
	predicates := buildSidebarPredicates(filter)
	for _, tt := range []struct {
		name string
		plan func() string
	}{
		{"root page", func() string { return sidebarChildLookupPlan(t, d) }},
		{"starred count", func() string {
			return coretest.QueryPlanOf(t, d.DB, sidebarStarredRootCountQuery(predicates), predicates.rootArgs...)
		}},
		{"tree page", func() string {
			return coretest.QueryPlanOf(t, d.DB, sidebarTreePageQuery(predicates, []string{"SELECT ? AS id, ? AS ord"}), "root-00", 0)
		}},
		{"include children", func() string {
			where, args := buildSessionFilter(db.SessionFilter{IncludeChildren: true, ExcludeAutomated: true})
			return coretest.QueryPlanOf(t, d.DB, "SELECT id FROM sessions WHERE "+where, args...)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := tt.plan()
			_, step, ok := strings.Cut(plan, "RECURSIVE STEP\n")
			require.True(t, ok, "expected recursive child lookup\n%s", plan)
			assert.True(t, strings.HasPrefix(step, "SCAN t\nSEARCH s USING COVERING INDEX idx_sessions_parent (parent_session_id=? AND is_automated=?)"),
				"each queued tree row must seek its children\n%s", plan)
		})
	}
}

func TestSidebarParentAutomationIndexUpgrade(t *testing.T) {
	d := testDB(t)
	// A few parents with many mostly automated children exercise both
	// the parent-only lookup and the upgraded automation filter.
	for i := range 40 {
		parent := fmt.Sprintf("root-%02d", i)
		coretest.InsertSession(t, d.DB, parent, "project")
		if i%4 != 0 {
			continue
		}
		for j := range 8 {
			coretest.InsertSession(t, d.DB, fmt.Sprintf("%s-child-%d", parent, j), "project", func(s *db.Session) {
				s.ParentSessionID = &parent
				s.RelationshipType = "subagent"
				if j > 0 {
					s.FirstMessage = new("You are a code reviewer. Review the code.")
				}
			})
		}
	}
	_, err := d.Writer().Exec(t.Context(), `
		DROP INDEX idx_sessions_parent;
		CREATE INDEX idx_sessions_parent ON sessions(parent_session_id)
		WHERE parent_session_id IS NOT NULL;
		ANALYZE`)
	require.NoError(t, err)

	output := coretest.CaptureLog(t)
	path := d.Path()
	require.NoError(t, d.Close())
	dReopened138, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	d = New(dReopened138)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.Contains(t, output.String(), coretest.SidebarParentIndexRebuildLog)

	var stat string
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		`SELECT stat FROM sqlite_stat1 WHERE idx = 'idx_sessions_parent'`).Scan(&stat))
	assert.NotEmpty(t, stat)

	plan := sidebarChildLookupPlan(t, d)
	assert.Contains(t, plan,
		"USING COVERING INDEX idx_sessions_parent (parent_session_id=? AND is_automated=?)")
}

func TestSidebarRootCountUsesCoveringMessageCountIndex(t *testing.T) {
	d := testDB(t)
	for i := range 100 {
		coretest.InsertSession(t, d.DB, fmt.Sprintf("root-%03d", i), "project", func(s *db.Session) {
			s.UserMessageCount = 2
		})
	}
	_, err := d.Writer().Exec(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	for _, tt := range []struct {
		name   string
		filter db.SessionFilter
	}{
		{"default", db.SessionFilter{ExcludeAutomated: true, IncludeOrphans: true}},
		{"include automated", db.SessionFilter{AutomatedScope: "all", IncludeOrphans: true}},
		{"exclude one shot", db.SessionFilter{ExcludeAutomated: true, ExcludeOneShot: true, IncludeOrphans: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := buildSidebarPredicates(tt.filter)
			query := "SELECT COUNT(*) FROM sessions WHERE " + p.rootWhere
			assert.Contains(t, coretest.QueryPlanOf(t, d.DB, query, p.rootArgs...), "USING COVERING INDEX idx_sessions_message_count")
			where, args := buildSessionFilter(tt.filter)
			query = "SELECT COUNT(*) FROM sessions WHERE " + where
			assert.Contains(t, coretest.QueryPlanOf(t, d.DB, query, args...), "USING COVERING INDEX idx_sessions_message_count")
		})
	}
}

func TestSidebarFirstPageMatchesTreeOrder(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, item := range []struct {
		id, parent, relation, project, date string
		empty, automated, oneShot           bool
	}{
		{"old-root", "", "", "alpha", "01", false, false, false},
		{"recent-child", "old-root", "subagent", "beta", "20", false, false, false},
		{"nested", "recent-child", "fork", "beta", "19", false, false, false},
		{"newer-root", "", "", "alpha", "15", false, false, false},
		{"orphan", "missing", "subagent", "alpha", "12", false, false, false},
		{"orphan-fork", "orphan", "fork", "beta", "13", false, false, false},
		{"continuation", "newer-root", "continuation", "alpha", "14", false, false, false},
		{"deleted-parent", "", "", "alpha", "05", false, false, false},
		{"deleted-continuation", "deleted-parent", "continuation", "alpha", "18", false, false, false},
		{"noncanonical", "old-root", "other", "alpha", "17", false, false, false},
		{"automated-root", "", "", "alpha", "10", false, true, false},
		{"automated-child", "automated-root", "subagent", "alpha", "11", false, false, false},
		{"newest-automated", "old-root", "subagent", "alpha", "22", false, true, false},
		{"tie-a", "", "", "alpha", "09", false, false, false},
		{"tie-b", "", "", "beta", "09", false, false, false},
		{"tie-c", "", "", "alpha", "09", false, false, true},
		{"empty-root", "", "", "alpha", "08", true, false, false},
		{"nested-continuation", "recent-child", "continuation", "alpha", "16", false, false, false},
		{"promoted", "empty-child", "continuation", "alpha", "07", false, false, false},
		{"loop-a", "loop-b", "other", "alpha", "06", false, false, false},
		{"loop-b", "loop-a", "other", "alpha", "04", false, false, false},
		{"empty-child", "old-root", "subagent", "alpha", "21", true, false, false},
	} {
		coretest.InsertSession(t, d.DB, item.id, item.project, func(s *db.Session) {
			s.EndedAt = new("2024-01-" + item.date + "T00:00:00Z")
			s.UserMessageCount = 2
			if item.parent != "" {
				s.ParentSessionID = new(item.parent)
				s.RelationshipType = item.relation
			}
			if item.empty {
				s.MessageCount = 0
			}
			if item.oneShot {
				s.UserMessageCount = 1
			}
			if item.automated {
				s.FirstMessage = new("You are a code reviewer. Review the code.")
			}
		})
	}
	require.NoError(t, d.SoftDeleteSession(t.Context(), "deleted-parent"))

	for _, filter := range []db.SessionFilter{
		{},
		{Project: "alpha"},
		{ExcludeOneShot: true},
		{IncludeEmpty: true},
		{ExcludeAutomated: true},
		{Project: "no-match"},
	} {
		filter.IncludeChildren, filter.IncludeOrphans, filter.SidebarTree = true, true, true
		predicates := buildSidebarPredicates(filter)
		var total int
		countQuery := "SELECT COUNT(*) FROM sessions WHERE " + predicates.rootWhere
		require.NoError(t, d.Reader().QueryRowContext(t.Context(), countQuery, predicates.rootArgs...).Scan(&total))
		for limit := 1; limit <= 3; limit++ {
			filter.Limit = limit
			query, args := sidebarRootPageQuery(filter, db.SessionCursor{}, predicates)
			want := func() []sidebarRootRow {
				rows, err := d.Reader().QueryContext(t.Context(), query, args...)
				require.NoError(t, err)
				defer rows.Close()
				roots := []sidebarRootRow{}
				for rows.Next() {
					var row sidebarRootRow
					require.NoError(t, rows.Scan(&row.id, &row.activity))
					roots = append(roots, row)
				}
				require.NoError(t, rows.Err())
				return roots
			}()
			for _, window := range []int{4 * (limit + 1), 100} {
				got, err := d.sidebarFirstRootPage(t.Context(), filter, db.SessionCursor{}, predicates, window)
				require.NoError(t, err)
				require.NotNil(t, got, "filter=%+v limit=%d window=%d", filter, limit, window)
				assert.Equal(t, want, got, "filter=%+v limit=%d window=%d", filter, limit, window)
			}
			got, err := d.GetSidebarSessionIndex(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, total, got.Total)
			if total == 0 {
				continue
			}
			legacy := filter
			legacy.ExcludeProject = "not-in-fixture"
			old, err := d.GetSidebarSessionIndex(t.Context(), legacy)
			require.NoError(t, err)
			assert.Equal(t, old, got, "filter=%+v limit=%d", filter, limit)
			for got.NextCursor != "" {
				filter.Cursor = got.NextCursor
				cur, err := d.DecodeCursor(filter.Cursor)
				require.NoError(t, err)
				query, args := sidebarRootPageQuery(filter, cur, predicates)
				want := func() []sidebarRootRow {
					rows, err := d.Reader().QueryContext(t.Context(), query, args...)
					require.NoError(t, err)
					defer rows.Close()
					var roots []sidebarRootRow
					for rows.Next() {
						var row sidebarRootRow
						require.NoError(t, rows.Scan(&row.id, &row.activity))
						roots = append(roots, row)
					}
					require.NoError(t, rows.Err())
					return roots
				}()
				fast, err := d.sidebarFirstRootPage(t.Context(), filter, cur, predicates, 100)
				require.NoError(t, err)
				assert.Equal(t, want, fast)
				got, err = d.GetSidebarSessionIndex(t.Context(), filter)
				require.NoError(t, err)
				full := filter
				full.ExcludeProject = "not-in-fixture"
				assert.False(t, sidebarUseRecentRoots(full))
				wantPage, err := d.GetSidebarSessionIndex(t.Context(), full)
				require.NoError(t, err)
				assert.Equal(t, wantPage, got)
				require.NotEmpty(t, want)
			}
			filter.Cursor = ""
		}
	}
}

func TestSidebarFirstPageSeeksActivityIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for i, id := range []string{"trashed", "empty", "first", "second", "third"} {
		coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) {
			s.EndedAt = new(fmt.Sprintf("2024-01-0%dT00:00:00Z", 5-i))
			if id == "empty" {
				s.MessageCount = 0
			}
		})
	}
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
	f := db.SessionFilter{Limit: 1, IncludeOrphans: true}
	plan := coretest.QueryPlanOf(t, d.DB, sidebarRecentRootsQuery(f, buildSidebarPredicates(f), 4))
	assert.Contains(t, plan, "USING COVERING INDEX idx_sessions_recent_utc")
	_, recent, ok := strings.Cut(plan, "MATERIALIZE recent\n")
	require.True(t, ok, "%s", plan)
	first, _, _ := strings.Cut(recent, "SCAN recent")
	assert.NotContains(t, first, "USE TEMP B-TREE FOR ORDER BY")
	page, err := d.GetSidebarSessionIndex(t.Context(), f)
	require.NoError(t, err)
	requireSidebarIndexIDs(t, page.Sessions, []string{"first"})
	require.Equal(t, 3, page.Total)
	require.NotEmpty(t, page.NextCursor)
	f.Cursor = page.NextCursor
	page, err = d.GetSidebarSessionIndex(t.Context(), f)
	require.NoError(t, err)
	requireSidebarIndexIDs(t, page.Sessions, []string{"second"})
	assert.Equal(t, 3, page.Total)
	plan = coretest.QueryPlanOf(t, d.DB, sidebarRecentRootsQuery(f, buildSidebarPredicates(f), 4), "2024-01-01", "id")
	assert.Contains(t, plan, "SEARCH sessions USING COVERING INDEX idx_sessions_recent_utc")
}

func TestSidebarFirstPageAncestorWalkSeeksSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.Writer().ExecContext(t.Context(), `
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 20)
		INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, started_at)
		SELECT printf('session-%04d', n), 'project', 'local', 'claude', 4, 2, '2026-01-01T00:00:00Z' FROM seq`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(t.Context(), `
		UPDATE sessions SET parent_session_id = 'session-0001', relationship_type = 'subagent'
		WHERE id = 'session-0002'`)
	require.NoError(t, err)
	for _, project := range []string{"", "project"} {
		f := db.SessionFilter{Project: project, Limit: 20, IncludeOrphans: true, SidebarTree: true, ExcludeAutomated: true}
		predicates := buildSidebarPredicates(f)
		plan := coretest.QueryPlanOf(t, d.DB, sidebarRecentRootsQuery(f, predicates, 84), predicates.rootArgs...)
		_, ancestor, ok := strings.Cut(plan, "CO-ROUTINE up\n")
		require.True(t, ok, "%s", plan)
		_, ancestor, ok = strings.Cut(ancestor, "RECURSIVE STEP\n")
		require.True(t, ok, "%s", plan)
		assert.True(t, strings.HasPrefix(ancestor, "SCAN up\nSEARCH s USING INDEX sqlite_autoindex_sessions_1 (id=?)"), "%s", plan)
	}
}

func TestSidebarFirstPageFallbackAndCursor(t *testing.T) {
	for _, tt := range []struct {
		name       string
		otherCount int
		fallback   bool
	}{
		{"one window", 3, false},
		{"widened window", 10, false},
		{"fallback", 40, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			for i := range tt.otherCount {
				coretest.InsertSession(t, d.DB, fmt.Sprintf("other-%02d", i), "other", func(s *db.Session) {
					s.EndedAt = new(fmt.Sprintf("2025-01-01T00:00:%02dZ", i))
					s.IsAutomated = true
				})
			}
			for i := range 3 {
				coretest.InsertSession(t, d.DB, fmt.Sprintf("selected-%d", i), "selected", func(s *db.Session) {
					s.EndedAt = new(fmt.Sprintf("2024-01-01T00:00:0%dZ", i))
					if i == 2 {
						s.EndedAt = new("2026-01-01T00:00:00Z")
					}
				})
			}
			filter := db.SessionFilter{Limit: 1, IncludeOrphans: true, SidebarTree: true, ExcludeAutomated: true}
			roots, err := d.sidebarFirstRootPage(t.Context(), filter, db.SessionCursor{}, buildSidebarPredicates(filter), 4*(filter.Limit+1))
			require.NoError(t, err)
			if tt.fallback {
				assert.Nil(t, roots)
			} else {
				require.Len(t, roots, 2)
			}
			got, err := d.GetSidebarSessionIndex(t.Context(), filter)
			require.NoError(t, err)
			require.NotEmpty(t, got.NextCursor)
			full := filter
			full.ExcludeProject = "not-in-fixture"
			want, err := d.GetSidebarSessionIndex(t.Context(), full)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			filter.Cursor = got.NextCursor
			cur, err := d.DecodeCursor(filter.Cursor)
			require.NoError(t, err)
			roots, err = d.sidebarFirstRootPage(t.Context(), filter, cur, buildSidebarPredicates(filter), 4*(filter.Limit+1))
			require.NoError(t, err)
			if tt.fallback {
				assert.Nil(t, roots)
			} else {
				require.Len(t, roots, 2)
			}
			second, err := d.GetSidebarSessionIndex(t.Context(), filter)
			require.NoError(t, err)
			full.Cursor = filter.Cursor
			want, err = d.GetSidebarSessionIndex(t.Context(), full)
			require.NoError(t, err)
			assert.Equal(t, want, second)
			require.Len(t, second.Sessions, 1)
			assert.Equal(t, "selected-1", second.Sessions[0].ID)
		})
	}
}

func TestSidebarRecentRootsBoundary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, item := range []struct{ id, date string }{
		{"new", "03"}, {"tie-a", "02"}, {"tie-b", "02"}, {"old", "01"},
	} {
		coretest.InsertSession(t, d.DB, item.id, "project", func(s *db.Session) {
			s.EndedAt = new("2024-01-" + item.date + "T00:00:00Z")
		})
	}
	f := db.SessionFilter{Limit: 10, IncludeOrphans: true}
	predicates := buildSidebarPredicates(f)
	for _, tt := range []struct {
		window int
		ids    []string
		short  bool
	}{
		{2, []string{"new"}, false},
		{4, []string{"new", "tie-b", "tie-a"}, false},
		{5, []string{"new", "tie-b", "tie-a", "old"}, true},
	} {
		func() {
			rows, err := d.Reader().QueryContext(t.Context(), sidebarRecentRootsQuery(f, predicates, tt.window), predicates.rootArgs...)
			require.NoError(t, err)
			defer rows.Close()
			var ids []string
			for rows.Next() {
				var id, activity string
				var short bool
				require.NoError(t, rows.Scan(&id, &activity, &short))
				assert.Equal(t, tt.short, short)
				ids = append(ids, id)
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, tt.ids, ids)
		}()
	}
}

func TestSidebarActivityInstants(t *testing.T) {
	d := testDB(t)
	for id, fraction := range map[string]string{"early": "31", "also": "310", "late": "319"} {
		coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) { s.EndedAt = coretest.Ptr("2026-01-01T12:00:00." + fraction + "Z") })
	}
	for _, f := range []db.SessionFilter{{}, {Limit: 1}, {Limit: 1, Project: "p"}} {
		var ids []string
		for first := true; first || f.Cursor != ""; first = false {
			page, err := d.GetSidebarSessionIndex(t.Context(), f)
			require.NoError(t, err)
			for _, s := range page.Sessions {
				ids = append(ids, s.ID)
			}
			if page.NextCursor != "" {
				require.NotEqual(t, f.Cursor, page.NextCursor)
			}
			f.Cursor = page.NextCursor
		}
		assert.Equal(t, []string{"late", "early", "also"}, ids)
	}
}

func TestSidebarRootIndexLookups(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.Writer().Exec(t.Context(), `
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 256),
		values_to_find AS (
			SELECT n, CASE WHEN n <= 128 THEN 'common' ELSE printf('rare%d', n) END AS value FROM seq
		)
		INSERT INTO sessions(id, project, git_branch, agent, machine, message_count, user_message_count, termination_status)
		SELECT printf('s%d', n), value, value, value, value, n, n % 12,
			CASE n % 5 WHEN 0 THEN 'truncated' WHEN 1 THEN 'clean' WHEN 2 THEN 'tool_call_pending' WHEN 3 THEN 'awaiting_user' END
		FROM values_to_find;
		ANALYZE`)
	require.NoError(t, err)
	require.NoError(t, d.Reopen()) // Load the writer's ANALYZE statistics on the readers.
	for _, value := range []string{"common", "rare256"} {
		for _, tt := range []struct {
			filter db.SessionFilter
			seek   string
		}{
			{db.SessionFilter{Project: value}, "idx_sessions_project_git_branch (project=?"},
			{db.SessionFilter{GitBranch: db.EncodeBranchFilterToken(value, value)}, "idx_sessions_project_git_branch (project=? AND git_branch=?"},
			{db.SessionFilter{Agent: value}, "idx_sessions_agent (agent=?"},
			{db.SessionFilter{Machine: value}, "idx_sessions_machine (machine=?"},
		} {
			checkSidebarPlans(t, d, tt.filter, "SEARCH sessions USING COVERING INDEX "+tt.seek)
		}
	}
	for _, status := range []string{"", "active", "stale", "unclean", "clean"} {
		checkSidebarPlans(t, d, db.SessionFilter{Termination: status, ExcludeOneShot: true}, "sessions USING COVERING INDEX")
	}
	checkSidebarPlans(t, d, db.SessionFilter{}, "sessions USING COVERING INDEX")
	checkSidebarPlans(t, d, db.SessionFilter{Starred: true}, "sessions USING COVERING INDEX")
}

func checkSidebarPlans(t *testing.T, d *Listing, f db.SessionFilter, lookup string) {
	t.Helper()
	f.SidebarTree, f.IncludeOrphans, f.Limit = true, true, 1
	p := buildSidebarPredicates(f)
	query, args := sidebarRootPageQuery(f, db.SessionCursor{}, p)
	rank := coretest.QueryPlanOf(t, d.DB, query, args...)
	assert.Contains(t, rank, lookup, "%+v", f)
	count := "SELECT COUNT(*) FROM sessions WHERE " + p.rootWhere
	if f.Starred {
		count = sidebarStarredRootCountQuery(p)
	}
	assert.Contains(t, coretest.QueryPlanOf(t, d.DB, count, p.rootArgs...), lookup, "%+v", f)
	const child = "COVERING INDEX idx_sessions_parent (parent_session_id=?)"
	assert.Contains(t, rank, child)
	assert.Contains(t, coretest.QueryPlanOf(t, d.DB, sidebarTreePageQuery(p, []string{"SELECT 'root', 0"})), child)
	if sidebarUseRecentRoots(f) {
		assert.Contains(t, coretest.QueryPlanOf(t, d.DB, sidebarRecentRootsQuery(f, p, 8), p.rootArgs...), child)
	}
}

func TestSidebarFilteredPagesAcrossIndexUpgrade(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	now := time.Now().UTC()
	for i, age := range []time.Duration{time.Minute, 30 * time.Minute, 2 * time.Hour} {
		parent := ""
		for _, prefix := range []string{"root", "child", "leaf"} {
			id := fmt.Sprintf("%s%d", prefix, i)
			coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) {
				s.EndedAt = new(now.Add(-24 * time.Hour).Format(time.RFC3339))
				if parent != "" {
					s.ParentSessionID, s.RelationshipType = new(parent), "subagent"
				}
				if prefix == "leaf" {
					s.EndedAt = new(now.Add(-age).Format(time.RFC3339))
				}
			})
			parent = id
		}
	}
	_, err := d.Writer().Exec(t.Context(), `
		UPDATE sessions SET termination_status = 'truncated', git_branch = 'main';
		UPDATE sessions SET outcome = 'completed', health_grade = 'A', tool_failure_signal_count = 2,
			secret_leak_count = 1, start_cwd = '/project' WHERE id IN ('root0', 'leaf1')`)
	require.NoError(t, err)
	for _, columns := range []string{"", "message_count", "message_count, is_automated, deleted_at, relationship_type, parent_session_id, user_message_count, project, agent, machine, started_at, created_at"} {
		if columns != "" {
			_, err := d.Writer().Exec(t.Context(), `DROP INDEX idx_sessions_project_git_branch;
				CREATE INDEX idx_sessions_project_git_branch ON sessions(project, git_branch) WHERE git_branch != '';
				DROP INDEX idx_sessions_agent;
				CREATE INDEX idx_sessions_agent ON sessions(agent);
				DROP INDEX idx_sessions_machine;
				CREATE INDEX idx_sessions_machine ON sessions(machine);
				DROP INDEX idx_sessions_message_count;
				CREATE INDEX idx_sessions_message_count ON sessions(`+columns+")")
			require.NoError(t, err)
		}
		for _, tt := range []struct {
			filter db.SessionFilter
			roots  []int
		}{
			{db.SessionFilter{Project: "p"}, []int{0, 1, 2}},
			{db.SessionFilter{GitBranchExact: "main"}, []int{0, 1, 2}},
			{db.SessionFilter{GitBranch: db.EncodeBranchFilterToken("p", "main")}, []int{0, 1, 2}},
			{db.SessionFilter{Agent: coretest.DefaultAgent}, []int{0, 1, 2}},
			{db.SessionFilter{Machine: coretest.DefaultMachine}, []int{0, 1, 2}},
			{db.SessionFilter{Termination: "active"}, []int{0}},
			{db.SessionFilter{Termination: "stale"}, []int{1}},
			{db.SessionFilter{Termination: "unclean"}, []int{2}},
			{db.SessionFilter{Project: "p", Outcome: []string{"completed"}}, []int{0}},
			{db.SessionFilter{Project: "p", HealthGrade: []string{"A"}}, []int{0}},
			{db.SessionFilter{Project: "p", MinToolFailures: new(1)}, []int{0}},
			{db.SessionFilter{Project: "p", HasSecret: true}, []int{0}},
			{db.SessionFilter{Project: "p", StartFolders: []string{"/project"}, StartFolderMachines: []string{"local"}}, []int{0}},
		} {
			f := tt.filter
			f.Limit, f.ExcludeAutomated = 1, true
			for n, root := range tt.roots {
				page, err := d.GetSidebarSessionIndex(t.Context(), f)
				require.NoError(t, err)
				assert.Equal(t, len(tt.roots), page.Total, "%+v", f)
				requireSidebarIndexIDs(t, page.Sessions, []string{fmt.Sprintf("root%d", root), fmt.Sprintf("child%d", root), fmt.Sprintf("leaf%d", root)})
				assert.Equal(t, n+1 < len(tt.roots), page.NextCursor != "")
				f.Cursor = page.NextCursor
			}
		}
	}
}
