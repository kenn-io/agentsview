package db

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type filterMatrixDialect struct {
	name                                      string
	dialect                                   QueryDialect
	trueSQL, falseSQL, activity, join, search string
}

var filterMatrixDialects = []filterMatrixDialect{
	{"sqlite", SQLiteQueryDialect(), "1", "0", sqliteInstant(sqliteLastActivity(func(col string) string { return "s." + col })) + " >= " + sqliteInstant("?"), "m.id = tc.message_id", `tc.file_path LIKE ? ESCAPE '\'`},
	{"postgres", PostgresQueryDialect(), "TRUE", "FALSE", "COALESCE(s.ended_at, (SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = s.id AND m.timestamp IS NOT NULL), s.started_at, s.created_at) >= ?::timestamptz", "m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal", `tc.file_path ILIKE ? ESCAPE E'\\'`},
	{"clickhouse", ClickHouseQueryDialect(), "true", "false", "COALESCE(s.ended_at, s.last_message_at, s.started_at, s.created_at) >= parseDateTime64BestEffort(?, 6, 'UTC')", "m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal", "tc.file_path ILIKE ?"},
}

func matrixSQL(d filterMatrixDialect, sql string, offset int) string {
	if d.name != "postgres" {
		return sql
	}
	for strings.Contains(sql, "?") {
		offset++
		sql = strings.Replace(sql, "?", fmt.Sprintf("$%d", offset), 1)
	}
	return sql
}

var matrixSQLToken = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|\bs\.[a-z_][a-z_0-9]*\b`)

func TestFilterMatrixAnalytics(t *testing.T) {
	for _, d := range filterMatrixDialects {
		t.Run(d.name, func(t *testing.T) {
			base := "s.message_count > 0 AND s.relationship_type NOT IN ('subagent', 'fork') AND s.deleted_at IS NULL"
			clean := "s.termination_status = 'clean'"
			model := "EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id AND m.model IN (?,?))"
			if d.name == "clickhouse" {
				model = "s.id IN (SELECT m.session_id FROM messages m WHERE m.model IN (?,?))"
			}
			cases := []struct {
				name string
				f    AnalyticsFilter
				sql  string
				args []any
			}{
				{"empty", AnalyticsFilter{}, base, []any{}},
				{"clean", AnalyticsFilter{Termination: "clean"}, base + " AND " + clean, []any{}},
				{"machine", AnalyticsFilter{Machine: " laptop, server, "}, base + " AND s.machine IN (?,?)", []any{"laptop", "server"}},
				{"blank-csv", AnalyticsFilter{Machine: " , ", Agent: " , ", Model: " , "}, base, []any{}},
				{"project", AnalyticsFilter{Project: "team,tools"}, base + " AND (s.project = ? OR (s.project IN (?,?) AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = ? AND deleted_at IS NULL)))", []any{"team,tools", "team", "tools", "team,tools"}},
				{"branch", AnalyticsFilter{GitBranch: EncodeBranchFilterToken("team,tools", "topic")}, base + " AND (s.project = ? AND s.git_branch = ?)", []any{"team,tools", "topic"}},
				{"empty-branch", AnalyticsFilter{GitBranch: EncodeBranchFilterToken("alpha", "") + branchListSep + EncodeBranchFilterToken("alpha", "unknown")}, base + " AND ((s.project = ? AND s.git_branch = ?) OR (s.project = ? AND s.git_branch = ?))", []any{"alpha", "", "alpha", "unknown"}},
				{"agent", AnalyticsFilter{Agent: "codex"}, base + " AND s.agent = ?", []any{"codex"}},
				{"model", AnalyticsFilter{Model: " a, b "}, base + " AND " + model, []any{"a", "b"}},
				{"minimum", AnalyticsFilter{MinUserMessages: 3}, base + " AND s.user_message_count >= ?", []any{3}},
				{"all-overrides-legacy", AnalyticsFilter{AutomatedScope: "all", ExcludeAutomated: true}, base, []any{}},
				{"human", AnalyticsFilter{AutomatedScope: "human"}, base + " AND s.is_automated = " + d.falseSQL, []any{}},
				{"automated", AnalyticsFilter{AutomatedScope: "automated"}, base + " AND s.is_automated = " + d.trueSQL, []any{}},
				{"human-one-shot", AnalyticsFilter{ExcludeAutomated: true, ExcludeOneShot: true}, base + " AND s.user_message_count > 1 AND s.is_automated = " + d.falseSQL, []any{}},
				{"automated-one-shot", AnalyticsFilter{AutomatedScope: "automated", ExcludeOneShot: true}, base + " AND (s.user_message_count > 1 OR s.is_automated = " + d.trueSQL + ") AND s.is_automated = " + d.trueSQL, []any{}},
				{"subagents-one-shot", AnalyticsFilter{IncludeSubagents: true, ExcludeOneShot: true}, "s.message_count > 0 AND s.relationship_type NOT IN ('fork') AND s.deleted_at IS NULL AND ((s.user_message_count > 1 OR s.is_automated = " + d.trueSQL + ") OR s.relationship_type = 'subagent')", []any{}},
				{"interactive", AnalyticsFilter{ExcludeInteractive: true}, base + " AND s.is_automated = " + d.trueSQL, []any{}},
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					for _, prefix := range []string{"s.", ""} {
						b := NewQueryBuilder(d.dialect, 2)
						got := BuildAnalyticsWhere(c.f, b, prefix, "", nil)
						want := c.sql
						if prefix == "" {
							want = matrixSQLToken.ReplaceAllStringFunc(want, func(token string) string {
								return strings.TrimPrefix(token, "s.")
							})
						}
						assert.Equal(t, matrixSQL(d, want, 2), got, "prefix %q", prefix)
						assert.Equal(t, c.args, b.Args())
					}
				})
			}
			b := NewQueryBuilder(d.dialect, 2)
			f := AnalyticsFilter{Machine: " laptop,server", Project: "team,tools", GitBranch: EncodeBranchFilterToken("team,tools", "main") + branchListSep + EncodeBranchFilterToken("other", "topic"), Agent: "codex,claude", Model: "model-a, model-b", MinUserMessages: 2, IncludeSubagents: true, IncludeForks: true, ExcludeOneShot: true, ActiveSince: "2026-06-01T00:00:00Z", Termination: "clean,awaiting_user"}
			dates := []string{"s.started_at >= " + b.Add("from"), "s.started_at <= " + b.Add("to")}
			modelSQL := "EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id AND m.model IN (?,?))"
			term := "(s.termination_status = 'clean' OR s.termination_status = 'awaiting_user')"
			if d.name == "clickhouse" {
				modelSQL = "s.id IN (SELECT m.session_id FROM messages m WHERE m.model IN (?,?))"
			}
			want := "s.message_count > 0 AND 1=1 AND s.deleted_at IS NULL AND s.started_at >= ? AND s.started_at <= ? AND s.machine IN (?,?) AND (s.project = ? OR (s.project IN (?,?) AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = ? AND deleted_at IS NULL))) AND ((s.project = ? AND s.git_branch = ?) OR (s.project = ? AND s.git_branch = ?)) AND s.agent IN (?,?) AND " + modelSQL + " AND s.user_message_count >= ? AND ((s.user_message_count > 1 OR s.is_automated = " + d.trueSQL + ") OR s.relationship_type = 'subagent') AND " + d.activity + " AND " + term
			assert.Equal(t, matrixSQL(d, want, 2), BuildAnalyticsWhere(f, b, "s.", "", dates))
			assert.Equal(t, []any{"from", "to", "laptop", "server", "team,tools", "team", "tools", "team,tools", "team,tools", "main", "other", "topic", "codex", "claude", "model-a", "model-b", 2, f.ActiveSince}, b.Args())
		})
	}
}

func TestFilterMatrixUsage(t *testing.T) {
	for _, d := range filterMatrixDialects {
		t.Run(d.name, func(t *testing.T) {
			b := NewQueryBuilder(d.dialect, 3)
			assert.Empty(t, BuildUsageSourceFilter(UsageFilter{}, b, "ue.model"))
			assert.Empty(t, BuildUsageSessionFilter(UsageFilter{}, b, ""))
			assert.Empty(t, b.Args())
			f := UsageFilter{Model: " a, b, ", ExcludeModel: " c, ", Agent: " codex, claude, ", ProjectLabels: []string{"team,tools", "other"}, Machine: " laptop, ", GitBranch: EncodeBranchFilterToken("team,tools", "topic"), ExcludeProjectLabels: []string{"excluded,tools"}, ExcludeAgent: " cursor, ", MinUserMessages: 2, ExcludeAutomated: true, ActiveSince: "2026-06-01T00:00:00Z", Termination: "clean,awaiting_user"}
			source := BuildUsageSourceFilter(f, b, "ue.model")
			assert.Equal(t, matrixSQL(d, "ue.model IN (?,?) AND ue.model != ?", 3), strings.Join(source, " AND "))
			session := BuildUsageSessionFilter(f, b, "session-1")
			want := "s.agent IN (?,?) AND s.project IN (?,?) AND s.machine = ? AND (s.project = ? AND s.git_branch = ?) AND s.project != ? AND s.agent != ? AND s.id = ? AND s.user_message_count >= ? AND COALESCE(s.is_automated, " + d.falseSQL + ") = " + d.falseSQL + " AND " + d.activity + " AND (s.termination_status = 'clean' OR s.termination_status = 'awaiting_user')"
			assert.Equal(t, matrixSQL(d, want, 6), strings.Join(session, " AND "))
			assert.Equal(t, []any{"a", "b", "c", "codex", "claude", "team,tools", "other", "laptop", "team,tools", "topic", "excluded,tools", "cursor", "session-1", 2, f.ActiveSince}, b.Args())
			t.Run("blank model", func(t *testing.T) {
				b := NewQueryBuilder(d.dialect, 0)
				assert.Empty(t, BuildUsageSourceFilter(UsageFilter{Model: " , "}, b, "m.model"))
				assert.Empty(t, b.Args())
			})
			b = NewQueryBuilder(d.dialect, 0)
			assert.Empty(t, BuildUsageSessionFilter(UsageFilter{Agent: " , ", ExcludeAgent: " , ", Machine: " , ", Project: " , ", ExcludeProject: " , "}, b, ""))
			assert.Empty(t, b.Args())
			b = NewQueryBuilder(d.dialect, 2)
			assert.Equal(t, matrixSQL(d, "s.project IN (?,?) AND s.project NOT IN (?,?)", 2), strings.Join(BuildUsageSessionFilter(UsageFilter{Project: " a, b, ", ExcludeProject: " c, d, "}, b, ""), " AND "))
			assert.Equal(t, []any{"a", "b", "c", "d"}, b.Args())
			b = NewQueryBuilder(d.dialect, 0)
			assert.Empty(t, BuildUsageSessionFilter(UsageFilter{AutomatedScope: "all", ExcludeAutomated: true}, b, ""))
			assert.Empty(t, b.Args())
			b = NewQueryBuilder(d.dialect, 0)
			preds := BuildUsageSessionFilter(UsageFilter{ExcludeOneShot: true, AutomatedScope: "human"}, b, "")
			automated := "COALESCE(s.is_automated, " + d.falseSQL + ")"
			assert.Equal(t, "s.user_message_count > 1 AND "+automated+" = "+d.falseSQL, strings.Join(preds, " AND "))
			assert.Empty(t, b.Args())
			b = NewQueryBuilder(d.dialect, 0)
			preds = BuildUsageSessionFilter(UsageFilter{ExcludeOneShot: true, AutomatedScope: "automated"}, b, "")
			assert.Equal(t, "(s.user_message_count > 1 OR "+automated+" = "+d.trueSQL+") AND "+automated+" = "+d.trueSQL, strings.Join(preds, " AND "))
		})
	}
}

func TestFilterMatrixTermination(t *testing.T) {
	for _, d := range filterMatrixDialects {
		t.Run(d.name, func(t *testing.T) {
			activity, ph := "COALESCE(s.ended_at, s.started_at, s.created_at)", "?"
			switch d.name {
			case "sqlite":
				activity = "CAST(strftime('%s', COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at)) AS INTEGER)"
			case "clickhouse":
				ph = "parseDateTime64BestEffort(?, 6, 'UTC')"
			}
			flagged := "s.termination_status IN ('tool_call_pending', 'truncated')"
			active := activity + " > " + ph
			stale := "(" + activity + " > " + ph + " AND " + activity + " <= " + ph + " AND " + flagged + ")"
			unclean := "(" + activity + " <= " + ph + " AND " + flagged + ")"
			for _, c := range []struct {
				status, sql string
				cutoffs     []time.Duration
			}{
				{"active", active, []time.Duration{10 * time.Minute}},
				{"stale", stale, []time.Duration{60 * time.Minute, 10 * time.Minute}},
				{"unclean", unclean, []time.Duration{60 * time.Minute}},
				{"active,stale,unclean", "(" + active + " OR " + stale + " OR " + unclean + ")", []time.Duration{10 * time.Minute, 60 * time.Minute, 10 * time.Minute, 60 * time.Minute}},
			} {
				for _, report := range []string{"usage", "analytics"} {
					t.Run(report+"/"+c.status, func(t *testing.T) {
						before := time.Now().UTC()
						b := NewQueryBuilder(d.dialect, 4)
						want := matrixSQL(d, c.sql, 4)
						if report == "usage" {
							assert.Equal(t, []string{want}, BuildUsageSessionFilter(UsageFilter{Termination: c.status}, b, ""))
						} else {
							base := "s.message_count > 0 AND s.relationship_type NOT IN ('subagent', 'fork') AND s.deleted_at IS NULL"
							assert.Equal(t, base+" AND "+want, BuildAnalyticsWhere(AnalyticsFilter{Termination: c.status}, b, "s.", "", nil))
						}
						args := b.Args()
						require.Len(t, args, len(c.cutoffs))
						for i, delta := range c.cutoffs {
							var cutoff time.Time
							switch d.name {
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
	for _, d := range filterMatrixDialects {
		t.Run(d.name, func(t *testing.T) {
			for _, raw := range []RecentFileActivityParams{{}, {Project: "team,tools", Search: `  a%_\b  `, Limit: 5, Offset: 3, MaxCallsPerFile: 2}, {Limit: 201, Offset: -1, MaxCallsPerFile: -1}} {
				p := NormalizeRecentFileActivityParams(raw)
				b := NewQueryBuilder(d.dialect, 2)
				got := normalize(BuildRecentFileActivityQuery(p, b, d.join, "tc.session_id", "input_tc.session_id = r.session_id"))
				filters, wantArgs := "", []any{}
				if raw.Project != "" {
					filters += " AND (s.project = ? OR (s.project IN (?,?) AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = ? AND deleted_at IS NULL)))"
					wantArgs = append(wantArgs, raw.Project, "team", "tools", raw.Project)
				}
				if raw.Search != "" {
					filters += " AND " + d.search
					wantArgs = append(wantArgs, `%a\%\_\\b%`)
				}
				if raw.Limit != 5 {
					wantArgs = append(wantArgs, 51, 0, 20)
				} else {
					wantArgs = append(wantArgs, 6, 3, 2)
				}
				if filters != "" {
					assert.Contains(t, got, "AND s.deleted_at IS NULL "+normalize(matrixSQL(d, filters, 2))+" ),")
				}
				assert.Equal(t, wantArgs, b.Args())
			}
		})
	}
}

func TestActiveSinceInstant(t *testing.T) {
	d := testDB(t)
	ts := "2026-06-01T11:00:00.123Z"
	insertSession(t, d, "s", "demo", func(s *Session) {
		s.StartedAt = new("2026-06-01T10:00:00Z")
		s.EndedAt = nil
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	insertMessages(t, d, Message{SessionID: "s", Role: "assistant", Timestamp: ts, Model: "claude-sonnet", TokenUsage: []byte(`{"input_tokens":100}`)})
	for _, tc := range []struct {
		cutoff string
		want   int
	}{
		{"11:00:00Z", 1}, {"13:00:00+02:00", 1}, {"06:00:00-05:00", 1}, {"13:00:01+02:00", 0}, {"06:00:01-05:00", 0}, {"13:00:00.123000+02:00", 1},
	} {
		since := "2026-06-01T" + tc.cutoff
		page, err := d.ListSessions(t.Context(), SessionFilter{ActiveSince: since})
		require.NoError(t, err)
		assert.Len(t, page.Sessions, tc.want, since)
		summary, err := d.GetAnalyticsSummary(t.Context(), AnalyticsFilter{From: "2026-06-01", To: "2026-06-01", Timezone: "UTC", ActiveSince: since})
		require.NoError(t, err)
		assert.Equal(t, tc.want, summary.TotalSessions, since)
		counts, err := d.GetUsageSessionCounts(t.Context(), UsageFilter{Timezone: "UTC", ActiveSince: since})
		require.NoError(t, err)
		assert.Equal(t, tc.want, counts.Total, since)
	}
}
