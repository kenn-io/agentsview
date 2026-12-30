package analyticsdb

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

var matrixSQLToken = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|\bs\.[a-z_][a-z_0-9]*\b`)

func TestFilterMatrixAnalytics(t *testing.T) {
	for _, d := range coretest.FilterMatrixDialects {
		t.Run(d.Name, func(t *testing.T) {
			base := "s.message_count > 0 AND s.relationship_type NOT IN ('subagent', 'fork') AND s.deleted_at IS NULL"
			clean := "s.termination_status = 'clean'"
			model := "EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id AND m.model IN (?,?))"
			if d.Name == "clickhouse" {
				model = "s.id IN (SELECT m.session_id FROM messages m WHERE m.model IN (?,?))"
			}
			cases := []struct {
				name string
				f    db.AnalyticsFilter
				sql  string
				args []any
			}{
				{"empty", db.AnalyticsFilter{}, base, []any{}},
				{"clean", db.AnalyticsFilter{Termination: "clean"}, base + " AND " + clean, []any{}},
				{"machine", db.AnalyticsFilter{Machine: " laptop, server, "}, base + " AND s.machine IN (?,?)", []any{"laptop", "server"}},
				{"blank-csv", db.AnalyticsFilter{Machine: " , ", Agent: " , ", Model: " , "}, base, []any{}},
				{"project", db.AnalyticsFilter{Project: "team,tools"}, base + " AND (s.project = ? OR (s.project IN (?,?) AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = ? AND deleted_at IS NULL)))", []any{"team,tools", "team", "tools", "team,tools"}},
				{"branch", db.AnalyticsFilter{GitBranch: db.EncodeBranchFilterToken("team,tools", "topic")}, base + " AND (s.project = ? AND s.git_branch = ?)", []any{"team,tools", "topic"}},
				{"empty-branch", db.AnalyticsFilter{GitBranch: db.EncodeBranchFilterToken("alpha", "") + db.BranchListSep + db.EncodeBranchFilterToken("alpha", "unknown")}, base + " AND ((s.project = ? AND s.git_branch = ?) OR (s.project = ? AND s.git_branch = ?))", []any{"alpha", "", "alpha", "unknown"}},
				{"agent", db.AnalyticsFilter{Agent: "codex"}, base + " AND s.agent = ?", []any{"codex"}},
				{"model", db.AnalyticsFilter{Model: " a, b "}, base + " AND " + model, []any{"a", "b"}},
				{"minimum", db.AnalyticsFilter{MinUserMessages: 3}, base + " AND s.user_message_count >= ?", []any{3}},
				{"all-overrides-legacy", db.AnalyticsFilter{AutomatedScope: "all", ExcludeAutomated: true}, base, []any{}},
				{"human", db.AnalyticsFilter{AutomatedScope: "human"}, base + " AND s.is_automated = " + d.FalseSQL, []any{}},
				{"automated", db.AnalyticsFilter{AutomatedScope: "automated"}, base + " AND s.is_automated = " + d.TrueSQL, []any{}},
				{"human-one-shot", db.AnalyticsFilter{ExcludeAutomated: true, ExcludeOneShot: true}, base + " AND s.user_message_count > 1 AND s.is_automated = " + d.FalseSQL, []any{}},
				{"automated-one-shot", db.AnalyticsFilter{AutomatedScope: "automated", ExcludeOneShot: true}, base + " AND (s.user_message_count > 1 OR s.is_automated = " + d.TrueSQL + ") AND s.is_automated = " + d.TrueSQL, []any{}},
				{"subagents-one-shot", db.AnalyticsFilter{IncludeSubagents: true, ExcludeOneShot: true}, "s.message_count > 0 AND s.relationship_type NOT IN ('fork') AND s.deleted_at IS NULL AND ((s.user_message_count > 1 OR s.is_automated = " + d.TrueSQL + ") OR s.relationship_type = 'subagent')", []any{}},
				{"interactive", db.AnalyticsFilter{ExcludeInteractive: true}, base + " AND s.is_automated = " + d.TrueSQL, []any{}},
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					for _, prefix := range []string{"s.", ""} {
						b := db.NewQueryBuilder(d.Dialect, 2)
						got := db.BuildAnalyticsWhere(c.f, b, prefix, "", nil)
						want := c.sql
						if prefix == "" {
							want = matrixSQLToken.ReplaceAllStringFunc(want, func(token string) string {
								return strings.TrimPrefix(token, "s.")
							})
						}
						assert.Equal(t, coretest.MatrixSQL(d, want, 2), got, "prefix %q", prefix)
						assert.Equal(t, c.args, b.Args())
					}
				})
			}
			b := db.NewQueryBuilder(d.Dialect, 2)
			f := db.AnalyticsFilter{Machine: " laptop,server", Project: "team,tools", GitBranch: db.EncodeBranchFilterToken("team,tools", "main") + db.BranchListSep + db.EncodeBranchFilterToken("other", "topic"), Agent: "codex,claude", Model: "model-a, model-b", MinUserMessages: 2, IncludeSubagents: true, IncludeForks: true, ExcludeOneShot: true, ActiveSince: "2026-06-01T00:00:00Z", Termination: "clean,awaiting_user"}
			dates := []string{"s.started_at >= " + b.Add("from"), "s.started_at <= " + b.Add("to")}
			modelSQL := "EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id AND m.model IN (?,?))"
			term := "(s.termination_status = 'clean' OR s.termination_status = 'awaiting_user')"
			if d.Name == "clickhouse" {
				modelSQL = "s.id IN (SELECT m.session_id FROM messages m WHERE m.model IN (?,?))"
			}
			want := "s.message_count > 0 AND 1=1 AND s.deleted_at IS NULL AND s.started_at >= ? AND s.started_at <= ? AND s.machine IN (?,?) AND (s.project = ? OR (s.project IN (?,?) AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = ? AND deleted_at IS NULL))) AND ((s.project = ? AND s.git_branch = ?) OR (s.project = ? AND s.git_branch = ?)) AND s.agent IN (?,?) AND " + modelSQL + " AND s.user_message_count >= ? AND ((s.user_message_count > 1 OR s.is_automated = " + d.TrueSQL + ") OR s.relationship_type = 'subagent') AND " + d.Activity + " AND " + term
			assert.Equal(t, coretest.MatrixSQL(d, want, 2), db.BuildAnalyticsWhere(f, b, "s.", "", dates))
			assert.Equal(t, []any{"from", "to", "laptop", "server", "team,tools", "team", "tools", "team,tools", "team,tools", "main", "other", "topic", "codex", "claude", "model-a", "model-b", 2, f.ActiveSince}, b.Args())
		})
	}
}

func TestFilterMatrixTermination(t *testing.T) {
	for _, d := range coretest.FilterMatrixDialects {
		t.Run(d.Name, func(t *testing.T) {
			activity, ph := "COALESCE(s.ended_at, s.started_at, s.created_at)", "?"
			switch d.Name {
			case "sqlite":
				activity = "CAST(strftime('%s', COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at)) AS INTEGER)"
			case "clickhouse":
				ph = "parseDateTime64BestEffort(?, 6, 'UTC')"
			}
			flagged := "s.termination_status IN ('tool_call_pending', 'truncated')"
			active := activity + " > " + ph
			stale := "(" + active + " AND NOT (" + active + ") AND " + flagged + ")"
			unclean := "(" + active + " AND NOT (" + active + ") AND " + flagged + ")"
			for _, c := range []struct {
				status, sql string
				cutoffs     []time.Duration
			}{
				{"active", active, []time.Duration{10 * time.Minute}},
				{"stale", stale, []time.Duration{60 * time.Minute, 10 * time.Minute}},
				{"unclean", unclean, []time.Duration{24 * time.Hour, 60 * time.Minute}},
				{"active,stale,unclean", "(" + active + " OR " + stale + " OR " + unclean + ")", []time.Duration{10 * time.Minute, 60 * time.Minute, 10 * time.Minute, 24 * time.Hour, 60 * time.Minute}},
			} {
				for _, report := range []string{"usage", "analytics"} {
					t.Run(report+"/"+c.status, func(t *testing.T) {
						before := time.Now().UTC()
						b := db.NewQueryBuilder(d.Dialect, 4)
						want := coretest.MatrixSQL(d, c.sql, 4)
						if report == "usage" {
							assert.Equal(t, []string{want}, usagedb.BuildUsageSessionFilter(usagedb.UsageFilter{Termination: c.status}, b, ""))
						} else {
							base := "s.message_count > 0 AND s.relationship_type NOT IN ('subagent', 'fork') AND s.deleted_at IS NULL"
							assert.Equal(t, base+" AND "+want, db.BuildAnalyticsWhere(db.AnalyticsFilter{Termination: c.status}, b, "s.", "", nil))
						}
						args := b.Args()
						require.Len(t, args, len(c.cutoffs))
						for i, delta := range c.cutoffs {
							var cutoff time.Time
							switch d.Name {
							case "sqlite":
								v, ok := args[i].(int64)
								require.True(t, ok)
								cutoff = time.Unix(v, 0)
							case "postgres":
								v, ok := args[i].(time.Time)
								require.True(t, ok)
								cutoff = v
							default:
								v, ok := args[i].(string)
								require.True(t, ok)
								var err error
								cutoff, err = time.Parse(time.RFC3339, v)
								require.NoError(t, err)
							}
							assert.WithinDuration(t, before.Add(-delta), cutoff, 2*time.Second)
						}
					})
				}
			}
		})
	}
}

func TestFilterMatrixRecentFileActivity(t *testing.T) {
	normalize := func(sql string) string { return strings.Join(strings.Fields(sql), " ") }
	for _, d := range coretest.FilterMatrixDialects {
		t.Run(d.Name, func(t *testing.T) {
			for _, raw := range []RecentFileActivityParams{{}, {Project: "team,tools", Search: `  a%_\b  `, Limit: 5, Offset: 3, MaxCallsPerFile: 2}, {Limit: 201, Offset: -1, MaxCallsPerFile: -1}} {
				p := NormalizeRecentFileActivityParams(raw)
				b := db.NewQueryBuilder(d.Dialect, 2)
				got := normalize(BuildRecentFileActivityQuery(p, b, "activity_paths AS paths"))
				filters, wantArgs := "", []any{}
				if raw.Project != "" {
					filters += " AND (s.project = ? OR (s.project IN (?,?) AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = ? AND deleted_at IS NULL)))"
					wantArgs = append(wantArgs, raw.Project, "team", "tools", raw.Project)
				}
				if raw.Limit != 5 {
					wantArgs = append(wantArgs, 50, 0, 20)
				} else {
					wantArgs = append(wantArgs, 5, 3, 2)
				}
				if d.Name == "clickhouse" {
					wantArgs = append(wantArgs, p.MaxCallsPerFile)
				}
				if filters != "" {
					assert.Contains(t, got, "AND s.deleted_at IS NULL "+normalize(coretest.MatrixSQL(d, filters, 2))+" ),")
				}
				assert.Equal(t, wantArgs, b.Args())
			}
		})
	}
}

func TestActiveSinceInstant(t *testing.T) {
	d := testDB(t)
	ts := "2026-06-01T11:00:00.123Z"
	coretest.InsertSession(t, d.DB, "s", "demo", func(s *db.Session) {
		s.StartedAt = new("2026-06-01T10:00:00Z")
		s.EndedAt = &ts
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Role: "assistant", Timestamp: ts, Model: "claude-sonnet", TokenUsage: []byte(`{"input_tokens":100}`)})
	for _, tc := range []struct {
		cutoff string
		want   int
	}{
		{"11:00:00Z", 1}, {"13:00:00+02:00", 1}, {"06:00:00-05:00", 1}, {"13:00:01+02:00", 0}, {"06:00:01-05:00", 0}, {"13:00:00.123000+02:00", 1},
	} {
		since := "2026-06-01T" + tc.cutoff
		summary, err := d.GetAnalyticsSummary(t.Context(), db.AnalyticsFilter{From: "2026-06-01", To: "2026-06-01", Timezone: "UTC", ActiveSince: since})
		require.NoError(t, err)
		assert.Equal(t, tc.want, summary.TotalSessions, since)
		counts, err := d.GetUsageSessionCounts(t.Context(), usagedb.UsageFilter{Timezone: "UTC", ActiveSince: since})
		require.NoError(t, err)
		assert.Equal(t, tc.want, counts.Total, since)
	}
}
