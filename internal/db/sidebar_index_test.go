package db

import (
	"bytes"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sidebarParentIndexRebuildLog = "rebuilding stale SQLite index idx_sessions_parent"

func TestSidebarRecentRootsSelection(t *testing.T) {
	for _, tt := range []struct {
		name   string
		filter SessionFilter
		want   bool
	}{
		{"default", SessionFilter{}, true},
		{"sidebar defaults", SessionFilter{ExcludeOneShot: true, ExcludeAutomated: true, IncludeEmpty: true, IncludeChildren: true, IncludeOrphans: true, SidebarTree: true, Limit: 500}, true},
		{"all scopes", SessionFilter{AutomatedScope: "all", Termination: "all"}, true},
		{"cursor", SessionFilter{Cursor: "next"}, true},
		{"starred", SessionFilter{Starred: true}, false},
		{"ids", SessionFilter{IDs: []string{}}, false},
		{"session", SessionFilter{SessionID: "session"}, false},
		{"project", SessionFilter{Project: "project"}, false},
		{"project labels", SessionFilter{ProjectLabels: []string{}}, false},
		{"excluded project", SessionFilter{ExcludeProject: "project"}, false},
		{"machine", SessionFilter{Machine: "machine"}, false},
		{"folder", SessionFilter{StartFolders: []string{"folder"}}, false},
		{"branch", SessionFilter{GitBranch: "branch"}, false},
		{"exact branch", SessionFilter{GitBranchExact: "branch"}, false},
		{"agent", SessionFilter{Agent: "agent"}, false},
		{"date", SessionFilter{Date: "2024-01-01"}, false},
		{"date from", SessionFilter{DateFrom: "2024-01-01"}, false},
		{"date to", SessionFilter{DateTo: "2024-01-01"}, false},
		{"active since", SessionFilter{ActiveSince: "2024-01-01"}, false},
		{"exclude active since", SessionFilter{ExcludeActiveSince: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}, false},
		{"minimum messages", SessionFilter{MinMessages: 1}, false},
		{"maximum messages", SessionFilter{MaxMessages: 1}, false},
		{"minimum user messages", SessionFilter{MinUserMessages: 1}, false},
		{"automated scope", SessionFilter{AutomatedScope: "automated"}, false},
		{"outcome", SessionFilter{Outcome: []string{"completed"}}, false},
		{"health", SessionFilter{HealthGrade: []string{"A"}}, false},
		{"tool failures", SessionFilter{MinToolFailures: new(1)}, false},
		{"secret", SessionFilter{HasSecret: true}, false},
		{"label", SessionFilter{Labels: []string{"label"}}, false},
		{"model", SessionFilter{Model: "model"}, false},
		{"pull request", SessionFilter{PR: PRFilter{Repository: "owner/repo"}}, false},
		{"termination", SessionFilter{Termination: "clean"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sidebarUseRecentRoots(tt.filter))
		})
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	return &output
}

func sidebarChildLookupPlan(t *testing.T, d *DB) string {
	t.Helper()
	filter := SessionFilter{
		Project: "project", ExcludeAutomated: true, IncludeOrphans: true, Limit: 1,
	}
	query, args := sidebarRootPageQuery(filter, SessionCursor{}, buildSidebarPredicates(filter))
	return queryPlanOf(t, d, query, args...)
}

func TestSidebarTreeSeeksChildrenAfterOptimize(t *testing.T) {
	d := testDB(t)
	for i := range 20 {
		insertSession(t, d, fmt.Sprintf("root-%02d", i), "project")
	}
	path := d.Path()
	require.NoError(t, d.Close())
	d, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	filter := SessionFilter{Project: "project", ExcludeAutomated: true, IncludeOrphans: true, Limit: 20}
	predicates := buildSidebarPredicates(filter)
	for _, tt := range []struct {
		name string
		plan func() string
	}{
		{"root page", func() string { return sidebarChildLookupPlan(t, d) }},
		{"starred count", func() string {
			return queryPlanOf(t, d, sidebarStarredRootCountQuery(predicates), predicates.rootArgs...)
		}},
		{"tree page", func() string {
			return queryPlanOf(t, d, sidebarTreePageQuery(predicates, []string{"SELECT ? AS id, ? AS ord"}), "root-00", 0)
		}},
		{"include children", func() string {
			where, args := buildSessionFilter(SessionFilter{IncludeChildren: true, ExcludeAutomated: true})
			return queryPlanOf(t, d, "SELECT id FROM sessions WHERE "+where, args...)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := tt.plan()
			_, step, ok := strings.Cut(plan, "RECURSIVE STEP\n")
			require.True(t, ok, "expected recursive child lookup\n%s", plan)
			assert.True(t, strings.HasPrefix(step, "SCAN t\nSEARCH s USING INDEX idx_sessions_parent (parent_session_id=? AND is_automated=?)"),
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
		insertSession(t, d, parent, "project")
		if i%4 != 0 {
			continue
		}
		for j := range 8 {
			insertSession(t, d, fmt.Sprintf("%s-child-%d", parent, j), "project", func(s *Session) {
				s.ParentSessionID = &parent
				s.RelationshipType = "subagent"
				if j > 0 {
					s.FirstMessage = new("You are a code reviewer. Review the code.")
				}
			})
		}
	}
	_, err := d.getWriter().Exec(t.Context(), `
		DROP INDEX idx_sessions_parent;
		CREATE INDEX idx_sessions_parent ON sessions(parent_session_id)
		WHERE parent_session_id IS NOT NULL;
		ANALYZE`)
	require.NoError(t, err)

	output := captureLog(t)
	path := d.Path()
	require.NoError(t, d.Close())
	d, err = OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.Contains(t, output.String(), sidebarParentIndexRebuildLog)

	var stat string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		`SELECT stat FROM sqlite_stat1 WHERE idx = 'idx_sessions_parent'`).Scan(&stat))
	assert.NotEmpty(t, stat)

	plan := sidebarChildLookupPlan(t, d)
	assert.Contains(t, plan,
		"USING INDEX idx_sessions_parent (parent_session_id=? AND is_automated=?)")
}

func TestSidebarParentIndexOnFreshArchiveIsQuiet(t *testing.T) {
	output := captureLog(t)
	d, err := OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "fresh.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	requireIndexColumns(t, d, "idx_sessions_parent", []string{"parent_session_id", "is_automated"})
	assert.NotContains(t, output.String(), sidebarParentIndexRebuildLog)
}

func TestSidebarMessageCountIndexUpgrade(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "root", "project")
	_, err := d.getWriter().Exec(t.Context(), `DROP INDEX idx_sessions_message_count;
		CREATE INDEX idx_sessions_message_count ON sessions(message_count)`)
	require.NoError(t, err)
	path := d.Path()
	require.NoError(t, d.Close())
	output := captureLog(t)
	d, err = OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	requireIndexColumns(t, d, "idx_sessions_message_count", sessionMessageCountIndexColumns)
	assert.Contains(t, output.String(), "rebuilding stale SQLite index idx_sessions_message_count")
}

func TestSidebarRootCountUsesCoveringMessageCountIndex(t *testing.T) {
	d := testDB(t)
	for i := range 100 {
		insertSession(t, d, fmt.Sprintf("root-%03d", i), "project", func(s *Session) {
			s.UserMessageCount = 2
		})
	}
	_, err := d.getWriter().Exec(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	for _, tt := range []struct {
		name   string
		filter SessionFilter
	}{
		{"default", SessionFilter{ExcludeAutomated: true, IncludeOrphans: true}},
		{"include automated", SessionFilter{AutomatedScope: "all", IncludeOrphans: true}},
		{"exclude one shot", SessionFilter{ExcludeAutomated: true, ExcludeOneShot: true, IncludeOrphans: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := buildSidebarPredicates(tt.filter)
			query := "SELECT COUNT(*) FROM sessions WHERE " + p.rootWhere + " AND " + p.canonicalRootWhere
			assert.Contains(t, queryPlanOf(t, d, query, p.rootArgs...), "USING COVERING INDEX idx_sessions_message_count")
			where, args := buildSessionFilter(tt.filter)
			query = "SELECT COUNT(*) FROM sessions WHERE " + where
			assert.Contains(t, queryPlanOf(t, d, query, args...), "USING COVERING INDEX idx_sessions_message_count")
		})
	}
}

func TestSidebarFirstPageMatchesTreeOrder(t *testing.T) {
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
		{"empty-child", "old-root", "subagent", "alpha", "21", true, false, false},
	} {
		insertSession(t, d, item.id, item.project, func(s *Session) {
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

	for _, filter := range []SessionFilter{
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
		countQuery := "SELECT COUNT(*) FROM sessions WHERE " + predicates.rootWhere + " AND " + predicates.canonicalRootWhere
		require.NoError(t, d.getReader().QueryRowContext(t.Context(), countQuery, predicates.rootArgs...).Scan(&total))
		for limit := 1; limit <= 3; limit++ {
			filter.Limit = limit
			query, args := sidebarRootPageQuery(filter, SessionCursor{}, predicates)
			want := func() []sidebarRootRow {
				rows, err := d.getReader().QueryContext(t.Context(), query, args...)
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
				got, err := d.sidebarFirstRootPage(t.Context(), filter, SessionCursor{}, predicates, window)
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
					rows, err := d.getReader().QueryContext(t.Context(), query, args...)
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
	d := testDB(t)
	f := SessionFilter{Limit: 1, IncludeOrphans: true}
	plan := queryPlanOf(t, d, sidebarRecentRootsQuery(f, buildSidebarPredicates(f), 4))
	assert.Contains(t, plan, "USING INDEX idx_sessions_recent_utc")
	_, recent, ok := strings.Cut(plan, "MATERIALIZE recent\n")
	require.True(t, ok, "%s", plan)
	first, _, _ := strings.Cut(recent, "SCAN recent")
	assert.NotContains(t, first, "USE TEMP B-TREE FOR ORDER BY")
	f.Cursor = "next"
	plan = queryPlanOf(t, d, sidebarRecentRootsQuery(f, buildSidebarPredicates(f), 4), "2024-01-01", "id")
	assert.Contains(t, plan, "SEARCH sessions USING INDEX idx_sessions_recent_utc")
}

func TestSidebarFirstPageAncestorWalkSeeksSessions(t *testing.T) {
	d := testDB(t)
	_, err := d.getWriter().ExecContext(t.Context(), `
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 20)
		INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, started_at)
		SELECT printf('session-%04d', n), 'project', 'local', 'claude', 4, 2, '2026-01-01T00:00:00Z' FROM seq`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `
		UPDATE sessions SET parent_session_id = 'session-0001', relationship_type = 'subagent'
		WHERE id = 'session-0002'`)
	require.NoError(t, err)
	for _, project := range []string{"", "project"} {
		f := SessionFilter{Project: project, Limit: 20, IncludeOrphans: true, SidebarTree: true, ExcludeAutomated: true}
		predicates := buildSidebarPredicates(f)
		plan := queryPlanOf(t, d, sidebarRecentRootsQuery(f, predicates, 84), predicates.rootArgs...)
		_, ancestor, ok := strings.Cut(plan, "CO-ROUTINE up\n")
		require.True(t, ok, "%s", plan)
		_, ancestor, ok = strings.Cut(ancestor, "RECURSIVE STEP\n")
		require.True(t, ok, "%s", plan)
		assert.True(t, strings.HasPrefix(ancestor, "SCAN up\nSEARCH s USING INDEX sqlite_autoindex_sessions_1 (id=?)"), "%s", plan)
	}
}

func TestSidebarFirstPageFallbackAndWidenedCursor(t *testing.T) {
	for _, tt := range []struct {
		name       string
		otherCount int
		fallback   bool
	}{
		{"widened", 10, false},
		{"fallback", 40, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			for i := range tt.otherCount {
				insertSession(t, d, fmt.Sprintf("other-%02d", i), "other", func(s *Session) {
					s.EndedAt = new(fmt.Sprintf("2025-01-01T00:00:%02dZ", i))
					s.IsAutomated = true
				})
			}
			for i := range 3 {
				insertSession(t, d, fmt.Sprintf("selected-%d", i), "selected", func(s *Session) {
					s.EndedAt = new(fmt.Sprintf("2024-01-01T00:00:0%dZ", i))
					if i == 2 {
						s.EndedAt = new("2026-01-01T00:00:00Z")
					}
				})
			}
			filter := SessionFilter{Limit: 1, IncludeOrphans: true, SidebarTree: true, ExcludeAutomated: true}
			roots, err := d.sidebarFirstRootPage(t.Context(), filter, SessionCursor{}, buildSidebarPredicates(filter), 4*(filter.Limit+1))
			require.NoError(t, err)
			if tt.fallback {
				assert.Nil(t, roots)
			} else {
				require.Len(t, roots, 2)
			}
			got, err := d.GetSidebarSessionIndex(t.Context(), filter)
			require.NoError(t, err)
			require.NotEmpty(t, got.NextCursor)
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
			require.Len(t, second.Sessions, 1)
			assert.Equal(t, "selected-1", second.Sessions[0].ID)
		})
	}
}

func TestSidebarRecentRootsBoundary(t *testing.T) {
	d := testDB(t)
	for _, item := range []struct{ id, date string }{
		{"new", "03"}, {"tie-a", "02"}, {"tie-b", "02"}, {"old", "01"},
	} {
		insertSession(t, d, item.id, "project", func(s *Session) {
			s.EndedAt = new("2024-01-" + item.date + "T00:00:00Z")
		})
	}
	f := SessionFilter{Limit: 10, IncludeOrphans: true}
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
			rows, err := d.getReader().QueryContext(t.Context(), sidebarRecentRootsQuery(f, predicates, tt.window), predicates.rootArgs...)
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

func TestMetadataQueriesUseCoveringMessageCountIndex(t *testing.T) {
	d := testDB(t)
	for i := range 4 {
		insertSession(t, d, fmt.Sprintf("session-%03d", i), fmt.Sprintf("project-%d", i%4))
	}
	_, err := d.getWriter().Exec(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	for _, oneShot := range []bool{false, true} {
		for _, automated := range []bool{false, true} {
			t.Run(fmt.Sprintf("oneShot=%t/automated=%t", oneShot, automated), func(t *testing.T) {
				query, args := statsSQL(oneShot, automated, "NULL")
				for _, plan := range []string{
					queryPlanDetails(t, d, true, query, args...),
					queryPlanDetails(t, d, true, projectsSQL(oneShot, automated)),
					queryPlanDetails(t, d, true, agentsSQL(oneShot, automated)),
				} {
					assert.Contains(t, plan, "USING COVERING INDEX idx_sessions_message_count")
				}
			})
		}
	}
}

func TestSidebarActivityInstants(t *testing.T) {
	d := testDB(t)
	for id, fraction := range map[string]string{"early": "31", "also": "310", "late": "319"} {
		insertSession(t, d, id, "p", func(s *Session) { s.EndedAt = Ptr("2026-01-01T12:00:00." + fraction + "Z") })
	}
	for _, f := range []SessionFilter{{}, {Limit: 1}, {Limit: 1, Project: "p"}} {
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

func TestLiteralCommaProjects(t *testing.T) {
	d := testDB(t)
	for _, name := range []string{",", "alpha", "unknown", "alpha,unknown"} {
		insertSession(t, d, name, name)
	}
	page, err := d.ListSessions(t.Context(), SessionFilter{Project: ",", Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 1)
	page, err = d.ListSessions(t.Context(), SessionFilter{ExcludeProject: "alpha,unknown", Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 3)
}

func TestProjectListFilters(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	for _, name := range []string{"alpha", "beta", "team,core", "team", "core", "unknown"} {
		insertSession(t, d, name, name, func(s *Session) { s.StartedAt = new("2026-06-01T12:00:00Z") })
		insertMessages(t, d, userMsg(name, 0, "needle"))
	}
	for _, tc := range []struct {
		include, exclude string
		want             []string
	}{
		{"alpha,beta", "", []string{"alpha", "beta"}},
		{"", "alpha,beta", []string{"team,core", "team", "core", "unknown"}},
		{"", "team,core", []string{"alpha", "beta", "team", "core", "unknown"}},
		{"", "team,core,unknown", []string{"alpha", "beta", "team,core"}},
		{"team,core", "", []string{"team,core"}},
	} {
		filter := SessionFilter{Project: tc.include, ExcludeProject: tc.exclude, Limit: 10}
		page, err := d.ListSessions(t.Context(), filter)
		require.NoError(t, err)
		var ids []string
		for _, s := range page.Sessions {
			ids = append(ids, s.ID)
		}
		assert.ElementsMatch(t, tc.want, ids)
		filter.SidebarTree = true
		filter.IncludeChildren = true
		index, err := d.GetSidebarSessionIndex(t.Context(), filter)
		require.NoError(t, err)
		ids = nil
		for _, s := range index.Sessions {
			ids = append(ids, s.ID)
		}
		assert.ElementsMatch(t, tc.want, ids)
		if tc.include != "" {
			summary, err := d.GetAnalyticsSummary(t.Context(), AnalyticsFilter{From: "2026-06-01", To: "2026-06-01", Timezone: "UTC", Project: tc.include})
			require.NoError(t, err)
			assert.Equal(t, len(tc.want), summary.TotalSessions)
			results, err := d.Search(t.Context(), SearchFilter{Query: "needle", Project: tc.include})
			require.NoError(t, err)
			require.Len(t, results.Results, len(tc.want))
		}
	}
}
