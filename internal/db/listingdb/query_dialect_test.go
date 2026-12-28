package listingdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestBuildSessionFilterSQLRendersEquivalentDialectFilters(t *testing.T) {
	minToolFailures := 2
	filter := db.SessionFilter{
		Project:              "proj-a",
		ExcludeProject:       "unknown",
		Machine:              "laptop,server",
		Agent:                "claude,codex",
		Date:                 "2026-06-08",
		DateFrom:             "2026-06-01",
		DateTo:               "2026-06-30",
		Timezone:             "America/New_York",
		ActiveSince:          "2026-06-08T12:00:00Z",
		MinMessages:          3,
		MaxMessages:          100,
		MinUserMessages:      2,
		ExcludeOneShot:       true,
		ExcludeAutomated:     false,
		AutomatedScope:       "automated",
		Outcome:              []string{"success", "failed"},
		HealthGrade:          []string{"A", "C"},
		MinToolFailures:      &minToolFailures,
		HasSecret:            true,
		SecretsRulesVersions: []string{"v1", "", "v2"},
		Termination:          "clean,awaiting_user",
	}

	tests := []struct {
		name      string
		dialect   db.QueryDialect
		wantParts []string
		wantArgs  []any
	}{
		{
			name:    "sqlite",
			dialect: db.SQLiteQueryDialect(),
			wantParts: []string{
				"message_count > 0",
				"deleted_at IS NULL",
				"relationship_type NOT IN ('subagent', 'fork')",
				"project = ?",
				"project != ?",
				"machine IN (?,?)",
				"agent IN (?,?)",
				"rtrim(COALESCE(NULLIF(ended_at, ''), (SELECT m.timestamp FROM messages m WHERE m.session_id = sessions.id AND m.timestamp != '' ORDER BY rtrim(m.timestamp, 'Z0.') DESC, m.timestamp DESC LIMIT 1), NULLIF(started_at, ''), created_at), 'Z0.') >= rtrim(?, 'Z0.')",
				"julianday(COALESCE(NULLIF(started_at, ''), created_at)) < julianday(?)",
				"rtrim(COALESCE(NULLIF(ended_at, ''), (SELECT m.timestamp FROM messages m WHERE m.session_id = sessions.id AND m.timestamp != '' ORDER BY rtrim(m.timestamp, 'Z0.') DESC, m.timestamp DESC LIMIT 1), NULLIF(started_at, ''), created_at), 'Z0.') >= rtrim(?, 'Z0.')",
				"julianday(COALESCE(NULLIF(started_at, ''), created_at)) < julianday(?)",
				"rtrim(COALESCE(NULLIF(ended_at, ''), (SELECT m.timestamp FROM messages m WHERE m.session_id = sessions.id AND m.timestamp != '' ORDER BY rtrim(m.timestamp, 'Z0.') DESC, m.timestamp DESC LIMIT 1), NULLIF(started_at, ''), created_at), 'Z0.') >= rtrim(?, 'Z0.')",
				"message_count >= ?",
				"message_count <= ?",
				"user_message_count >= ?",
				"(termination_status = 'clean' OR termination_status = 'awaiting_user')",
				"(user_message_count > 1 OR is_automated = 1)",
				"AND is_automated = 1",
				"outcome IN (?,?)",
				"health_grade IN (?,?)",
				"tool_failure_signal_count >= ?",
				"secret_leak_count > 0 AND secrets_rules_version IN (?,?)",
			},
		},
		{
			name:    "postgres",
			dialect: db.PostgresQueryDialect(),
			wantParts: []string{
				"message_count > 0",
				"deleted_at IS NULL",
				"relationship_type NOT IN ('subagent', 'fork')",
				"project = $1",
				"project != $2",
				"machine IN ($3,$4)",
				"agent IN ($5,$6)",
				"COALESCE(ended_at, (SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = sessions.id AND m.timestamp IS NOT NULL), started_at, created_at) >= $7::timestamptz",
				"COALESCE(started_at, created_at) < $8::timestamptz",
				"COALESCE(ended_at, (SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = sessions.id AND m.timestamp IS NOT NULL), started_at, created_at) >= $9::timestamptz",
				"COALESCE(started_at, created_at) < $10::timestamptz",
				"COALESCE(ended_at, (SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = sessions.id AND m.timestamp IS NOT NULL), started_at, created_at) >= $11::timestamptz",
				"message_count >= $12",
				"message_count <= $13",
				"user_message_count >= $14",
				"(termination_status = 'clean' OR termination_status = 'awaiting_user')",
				"(user_message_count > 1 OR is_automated = TRUE)",
				"AND is_automated = TRUE",
				"outcome IN ($15,$16)",
				"health_grade IN ($17,$18)",
				"tool_failure_signal_count >= $19",
				"secret_leak_count > 0 AND secrets_rules_version IN ($20,$21)",
			},
		},
	}
	wantArgs := []any{
		"proj-a", "unknown", "laptop", "server", "claude", "codex",
		"2026-06-08T04:00:00Z", "2026-06-09T04:00:00Z",
		"2026-06-01T04:00:00Z", "2026-07-01T04:00:00Z",
		"2026-06-08T12:00:00Z", 3, 100, 2,
		"success", "failed", "A", "C", 2, "v1", "v2",
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, args := db.BuildSessionFilterSQL(filter, tt.dialect)
			normalized := coretest.NormalizeSQL(got)
			for _, part := range tt.wantParts {
				assert.Contains(t, normalized, coretest.NormalizeSQL(part))
			}
			assert.Equal(t, wantArgs, args)

			for _, value := range []string{
				"proj-a", "unknown", "laptop", "server", "claude",
				"codex", "success", "failed", "v1", "v2",
			} {
				assert.NotContains(t, normalized, "'"+value+"'")
			}
		})
	}
}

func TestBuildSessionFilterSQLResolvesDSTDateBounds(t *testing.T) {
	filter := db.SessionFilter{
		DateFrom: "2024-03-10",
		DateTo:   "2024-03-10",
		Timezone: "America/New_York",
	}

	tests := []struct {
		name    string
		dialect db.QueryDialect
	}{
		{name: "sqlite", dialect: db.SQLiteQueryDialect()},
		{name: "postgres", dialect: db.PostgresQueryDialect()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, args := db.BuildSessionFilterSQL(filter, tt.dialect)
			assert.Equal(t, []any{
				"2024-03-10T05:00:00Z",
				"2024-03-11T04:00:00Z",
			}, args)
		})
	}
}

func TestBuildSessionFilterSQLRendersIncludeChildrenCTE(t *testing.T) {
	filter := db.SessionFilter{
		IncludeChildren:  true,
		Machine:          "laptop,server",
		Agent:            "claude",
		ExcludeOneShot:   true,
		ExcludeAutomated: true,
	}

	tests := []struct {
		name     string
		dialect  db.QueryDialect
		wantArgs []any
		wantJoin string
	}{
		{"sqlite", db.SQLiteQueryDialect(), []any{"laptop", "server", "claude"}, ""},
		{"postgres", db.PostgresQueryDialect(), []any{"laptop", "server", "claude"}, "FROM sessions s JOIN tree t ON s.parent_session_id = t.id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, args := db.BuildSessionFilterSQL(filter, tt.dialect)
			normalized := coretest.NormalizeSQL(got)
			assert.Contains(t, normalized, "WITH RECURSIVE tree(id) AS")
			if tt.wantJoin != "" {
				assert.Contains(t, normalized, tt.wantJoin)
			}
			assert.Contains(t, normalized, "id IN (WITH RECURSIVE tree(id) AS")
			assert.Contains(t, normalized,
				"NOT (root_session.relationship_type IN ('subagent', 'fork', 'continuation'))")
			assert.NotContains(t, normalized,
				"relationship_type NOT IN ('subagent', 'fork') AND id IN")
			assert.Equal(t, tt.wantArgs, args)
		})
	}
}

func TestBuildSessionFilterSQLHandlesEmptyCSVFilters(t *testing.T) {
	t.Parallel()
	got, args := db.BuildSessionFilterSQL(db.SessionFilter{
		Machine: ",,",
		Agent:   "  ",
	}, db.SQLiteQueryDialect())

	assert.Contains(t, coretest.NormalizeSQL(got), "1 = 0")
	assert.Empty(t, args)
}

func TestBuildSessionFilterSQLRendersBranchPairs(t *testing.T) {
	filter := db.SessionFilter{
		Machine: "laptop",
		GitBranch: coretest.EncodeBranchFilterTokensForTest(
			db.BranchInfo{Project: "alpha", Branch: ""},
			db.BranchInfo{Project: "alpha", Branch: "unknown"},
		),
		Agent: "claude",
	}

	tests := []struct {
		name      string
		dialect   db.QueryDialect
		wantParts []string
	}{
		{
			name:    "sqlite",
			dialect: db.SQLiteQueryDialect(),
			wantParts: []string{
				"machine = ?",
				"((project = ? AND git_branch = ?) OR (project = ? AND git_branch = ?))",
				"agent = ?",
			},
		},
		{
			name:    "postgres",
			dialect: db.PostgresQueryDialect(),
			wantParts: []string{
				"machine = $1",
				"((project = $2 AND git_branch = $3) OR (project = $4 AND git_branch = $5))",
				"agent = $6",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, args := db.BuildSessionFilterSQL(filter, tt.dialect)
			normalized := coretest.NormalizeSQL(got)

			for _, part := range tt.wantParts {
				assert.Contains(t, normalized, coretest.NormalizeSQL(part))
			}
			assert.Equal(t, []any{"laptop", "alpha", "", "alpha", "unknown", "claude"}, args)
		})
	}
}

func TestBuildSessionFilterSQLPRHost(t *testing.T) {
	for _, dialect := range []db.QueryDialect{db.SQLiteQueryDialect(), db.PostgresQueryDialect(), db.ClickHouseQueryDialect()} {
		t.Run(dialect.Name, func(t *testing.T) {
			where, args := db.BuildSessionFilterSQL(db.SessionFilter{PR: db.PRFilter{Number: 12}}, dialect)
			assert.Equal(t, []any{12}, args)
			numberPredicate := map[string]string{
				"sqlite":     "id IN (SELECT session_id FROM session_pr_links WHERE 1=1 AND number = ?)",
				"postgres":   "EXISTS (SELECT 1 FROM jsonb_array_elements(NULLIF(pr_links, '')::jsonb) pl WHERE TRUE AND (pl->>'number')::bigint = $1)",
				"clickhouse": "arrayExists(pl -> true AND JSONExtractInt(pl, 'number') = ?, JSONExtractArrayRaw(pr_links))",
			}
			assert.Contains(t, where, numberPredicate[dialect.Name])
			for _, host := range []string{"", "GITHUB.COM"} {
				_, args := db.BuildSessionFilterSQL(db.SessionFilter{PR: db.PRFilter{Repository: "OWNER/REPO", Number: 12, Host: host}}, dialect)
				wantArgs := []any{"owner/repo", 12}
				if host != "" {
					wantArgs = append(wantArgs, "github.com")
				}
				assert.Equal(t, wantArgs, args)
			}
		})
	}
}

func TestSessionDateBoundaryCivilMidnights(t *testing.T) {
	for _, tc := range []struct{ zone, date, start, end string }{
		{"America/Santiago", "2026-09-06", "2026-09-06T04:00:00Z", "2026-09-07T03:00:00Z"},
		{"America/Havana", "2026-03-08", "2026-03-08T05:00:00Z", "2026-03-09T04:00:00Z"},
		{"Asia/Jerusalem", "2000-10-06", "2000-10-05T21:00:00Z", "2000-10-06T22:00:00Z"},
		{"Pacific/Apia", "2011-12-30", "2011-12-30T10:00:00Z", "2011-12-30T10:00:00Z"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			for _, dialect := range []db.QueryDialect{db.SQLiteQueryDialect(), db.PostgresQueryDialect(), db.ClickHouseQueryDialect()} {
				where, args := db.BuildSessionFilterSQL(db.SessionFilter{DateFrom: tc.date, DateTo: tc.date, Timezone: tc.zone}, dialect)
				if tc.start == tc.end {
					assert.Empty(t, args)
					assert.Contains(t, where, " AND "+dialect.FalseLiteral())
				} else {
					assert.Equal(t, []any{tc.start, tc.end}, args)
				}
			}
		})
	}
}

func TestSessionDateBoundarySkippedDateExcludesSpanningSessions(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "span", Project: "p", Machine: "test", Agent: "claude", RelationshipType: "root", MessageCount: 2, UserMessageCount: 2,
		StartedAt: new("2011-12-29T12:00:00Z"), EndedAt: new("2011-12-31T12:00:00Z"),
	}))
	for _, filter := range []db.SessionFilter{
		{Date: "2011-12-30", Timezone: "Pacific/Apia"},
		{DateFrom: "2011-12-30", DateTo: "2011-12-30", Timezone: "Pacific/Apia"},
	} {
		rows, err := d.ListSessions(t.Context(), filter)
		require.NoError(t, err)
		assert.Empty(t, rows.Sessions)
	}
	rows, err := d.ListSessions(t.Context(), db.SessionFilter{Date: "2011-12-31", Timezone: "Pacific/Apia"})
	require.NoError(t, err)
	require.Len(t, rows.Sessions, 1)
	assert.Equal(t, "span", rows.Sessions[0].ID)
}
