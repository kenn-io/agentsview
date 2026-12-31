//go:build pgtest

package postgres

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/storage"
)

// TestAnalyticsToolsSkillsSQLiteParity pushes one SQLite fixture to
// PostgreSQL and requires both stores to return identical tool and skill
// analytics. The fixture crosses the America/New_York spring-forward
// boundary, a local-versus-UTC month edge, and a session whose calls span
// several days, and it carries blank tool names, timestamp-less messages,
// a session with no timestamp at all, and sessions each default filter
// must exclude.
func TestAnalyticsToolsSkillsSQLiteParity(t *testing.T) {
	const schema = usageTestSchema
	pgURL := testPGSchemaURL(t, schema)

	local := testDB(t)
	seedToolsSkillsParityFixture(t, local)

	syncer, err := New(
		t.Context(), pgURL, schema, local, "parity-machine", true, storage.PusherOptions{},
	)
	require.NoError(t, err, "create PostgreSQL sync")
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err, "push parity fixture")

	remote, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "open PostgreSQL store")
	t.Cleanup(func() { require.NoError(t, remote.Close()) })

	// Mark the pushed copy deleted so PostgreSQL's own deleted-session
	// exclusion is exercised however push mirrors soft deletion.
	res, err := remote.DB().ExecContext(t.Context(),
		`UPDATE sessions SET deleted_at = NOW() WHERE id = 'deleted'`)
	require.NoError(t, err, "soft-delete remote session")
	deleted, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted, "deleted session was pushed")

	// Push requires a created_at, so clear the no-time session's timestamps
	// in both stores after the push. SQLite stores a missing created_at as
	// an empty string and PostgreSQL as NULL.
	require.NoError(t, local.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE sessions SET started_at = NULL, created_at = '' WHERE id = 'no-time'`)
		return err
	}), "clear SQLite session timestamps")
	res, err = remote.DB().ExecContext(t.Context(),
		`UPDATE sessions SET started_at = NULL, created_at = NULL WHERE id = 'no-time'`)
	require.NoError(t, err, "clear PostgreSQL session timestamps")
	cleared, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, cleared, "no-time session was pushed")

	hour3, monday := 3, 0
	weekHours, err := db.ParseWeekHours("147,9")
	require.NoError(t, err)
	march := func(tz string) db.AnalyticsFilter {
		return db.AnalyticsFilter{
			From: "2024-03-01", To: "2024-03-31", Timezone: tz,
			ExcludeOneShot: true, ExcludeAutomated: true,
		}
	}
	cases := []struct {
		name      string
		wantCalls int
		filter    func() db.AnalyticsFilter
	}{
		{"new-york-march", 10, func() db.AnalyticsFilter { return march("America/New_York") }},
		{"utc-march", 9, func() db.AnalyticsFilter { return march("UTC") }},
		{"tokyo-march", 9, func() db.AnalyticsFilter { return march("Asia/Tokyo") }},
		{"new-york-spring-forward-day", 4, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.From, f.To = "2024-03-10", "2024-03-10"
			return f
		}},
		{"model", 7, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.Model = "model-a"
			return f
		}},
		{"multi-model", 10, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.Model = "model-a, model-b"
			return f
		}},
		{"hour-after-dst", 1, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.Hour = &hour3
			return f
		}},
		// Sunday 03:00 and Monday 09:00, which no single day and hour covers.
		{"week-hours", 2, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.WeekHours = weekHours
			return f
		}},
		{"monday-model", 2, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.DayOfWeek = &monday
			f.Model = "model-a"
			return f
		}},
		{"project", 2, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.Project = "beta"
			return f
		}},
		{"subagents-and-automated", 11, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.IncludeSubagents = true
			f.AutomatedScope = "all"
			return f
		}},
		{"automated-only", 1, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.AutomatedScope = "automated"
			return f
		}},
		{"include-one-shot", 11, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.ExcludeOneShot = false
			return f
		}},
		// The no-time session's call has an empty date. SQLite keeps it
		// under an upper bound alone and drops it under a lower bound.
		{"upper-bound-only", 12, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.From = ""
			return f
		}},
		{"lower-bound-only", 10, func() db.AnalyticsFilter {
			f := march("America/New_York")
			f.To = ""
			return f
		}},
		{"all-time", 14, func() db.AnalyticsFilter {
			return db.AnalyticsFilter{Timezone: "UTC"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filter()
			wantTools, err := local.GetAnalyticsTools(t.Context(), f)
			require.NoError(t, err, "SQLite tools")
			gotTools, err := remote.GetAnalyticsTools(t.Context(), f)
			require.NoError(t, err, "PostgreSQL tools")
			assert.Equal(t, wantTools, gotTools, "tools parity")
			assert.Equal(t, tc.wantCalls, gotTools.TotalCalls, "total calls")
			for _, granularity := range []string{"day", "week", "month", ""} {
				wantSkills, err := local.GetAnalyticsSkills(t.Context(), f, granularity)
				require.NoError(t, err, "SQLite skills %q", granularity)
				gotSkills, err := remote.GetAnalyticsSkills(t.Context(), f, granularity)
				require.NoError(t, err, "PostgreSQL skills %q", granularity)
				assert.Equal(t, wantSkills, gotSkills, "skills parity %q", granularity)
			}
		})
	}

	t.Run("week-hours-panels", func(t *testing.T) {
		f := march("America/New_York")
		f.WeekHours = weekHours
		assertWeekHoursParity(t, local, remote, f)
		f.Model = "model-a"
		assertWeekHoursParity(t, local, remote, f)
	})

	t.Run("new-york-literal", func(t *testing.T) {
		f := march("America/New_York")
		tools, err := remote.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err)
		assert.Equal(t, 10, tools.TotalCalls)
		assert.Equal(t, []analyticsdb.ToolUsageAnalysis{
			{ToolName: "Read", Category: "Read", CallCount: 6, SessionCount: 4, Pct: 60, MissingCalls: 6},
			{ToolName: "Bash", Category: "Bash", CallCount: 1, SessionCount: 1, Pct: 10, MissingCalls: 1},
			{ToolName: "Edit", Category: "Edit", CallCount: 1, SessionCount: 1, Pct: 10, MissingCalls: 1},
			{ToolName: "Grep", Category: "Grep", CallCount: 1, SessionCount: 1, Pct: 10, MissingCalls: 1},
			{ToolName: "Unknown", Category: "Other", CallCount: 1, SessionCount: 1, Pct: 10, MissingCalls: 1},
		}, tools.ByTool)
		assert.Equal(t, []analyticsdb.ToolTrendEntry{
			{Date: "2024-03-04", ByCat: map[string]int{"Read": 4, "Bash": 1, "Other": 1, "Grep": 1}},
			{Date: "2024-03-11", ByCat: map[string]int{"Read": 2}},
			{Date: "2024-03-25", ByCat: map[string]int{"Edit": 1}},
		}, tools.Trend)

		skills, err := remote.GetAnalyticsSkills(t.Context(), f, "month")
		require.NoError(t, err)
		assert.Equal(t, 7, skills.TotalSkillCalls)
		assert.Equal(t, []analyticsdb.SkillUsage{
			{
				SkillName: "review-code", CallCount: 5, SessionCount: 3,
				AgentBreakdown: []analyticsdb.SkillAgentBreakdown{
					{Agent: "claude", Count: 4}, {Agent: "codex", Count: 1},
				},
				ProjectBreakdown: []analyticsdb.SkillProjectBreakdown{
					{Project: "alpha", Count: 4}, {Project: "beta", Count: 1},
				},
				LastUsedAt: "2024-03-11T13:00:00Z", Pct: 71.4,
			},
			{
				SkillName: "write-tests", CallCount: 2, SessionCount: 2,
				AgentBreakdown: []analyticsdb.SkillAgentBreakdown{
					{Agent: "claude", Count: 1}, {Agent: "codex", Count: 1},
				},
				ProjectBreakdown: []analyticsdb.SkillProjectBreakdown{
					{Project: "alpha", Count: 1}, {Project: "beta", Count: 1},
				},
				LastUsedAt: "2024-04-01T03:30:00Z", Pct: 28.6,
			},
		}, skills.BySkill)
		assert.Equal(t, []analyticsdb.SkillTrendEntry{
			{Date: "2024-03-01", BySkill: map[string]int{"review-code": 5, "write-tests": 2}},
		}, skills.Trend)
	})

	t.Run("local-timezone", func(t *testing.T) {
		newYork, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		t.Setenv("TZ", "America/New_York")
		origLocal := time.Local                      //nolint:forbidigo // "Local" analytics follow the process timezone.
		t.Cleanup(func() { time.Local = origLocal }) //nolint:forbidigo // "Local" analytics follow the process timezone.
		// Resolve Local before switching zones to reproduce an earlier test
		// warming the shared timezone cache while the process still uses UTC.
		time.Local = time.UTC //nolint:forbidigo // Warm the resolver in a different process timezone.
		db.LoadLocationOr("Local", time.UTC)
		time.Local = newYork //nolint:forbidigo // "Local" analytics follow the process timezone.

		f := march("Local")
		wantTools, err := local.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err, "SQLite tools")
		gotTools, err := remote.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err, "PostgreSQL tools")
		assert.Equal(t, wantTools, gotTools, "tools parity")
		assert.Equal(t, 10, gotTools.TotalCalls,
			"New York places the 23:30 EST March 9 calls in March; UTC has 9")
		wantSkills, err := local.GetAnalyticsSkills(t.Context(), f, "day")
		require.NoError(t, err, "SQLite skills")
		gotSkills, err := remote.GetAnalyticsSkills(t.Context(), f, "day")
		require.NoError(t, err, "PostgreSQL skills")
		assert.Equal(t, wantSkills, gotSkills, "skills parity")
	})

	t.Run("spring-forward-literal", func(t *testing.T) {
		f := march("America/New_York")
		f.From, f.To = "2024-03-10", "2024-03-10"
		tools, err := remote.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err)
		assert.Equal(t, 4, tools.TotalCalls,
			"00:30 EST, 03:30 EDT, the subagent, and the late-start call; the 23:30 EST "+
				"call and the timestamp-less fallback fall on March 9")

		f.From, f.To = "2024-03-01", "2024-03-31"
		f.Hour = &hour3
		tools, err = remote.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err)
		assert.Equal(t, []analyticsdb.ToolUsageAnalysis{
			{ToolName: "Unknown", Category: "Other", CallCount: 1, SessionCount: 1, Pct: 100, MissingCalls: 1},
		}, tools.ByTool, "07:30Z is 03:30 EDT after the spring-forward jump")
	})

	t.Run("direct and tool skills", func(t *testing.T) {
		ctx := t.Context()
		const id = "mixed-skills"
		const start = "2024-12-01T00:00:00Z"
		require.NoError(t, local.UpsertSession(ctx, db.Session{ID: id, Agent: "pi", Project: "skills", Machine: "parity-machine", StartedAt: new(start), MessageCount: 2, UserMessageCount: 1}))
		require.NoError(t, local.InsertMessages(ctx, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Timestamp: start, Content: "review", ContentLength: 6, DirectSkills: db.SkillInvocations{{SkillName: "review"}, {SkillName: "review"}}},
			{SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: "2024-12-01T00:00:05Z", HasToolUse: true, Model: "model-a", ToolCalls: []db.ToolCall{{SessionID: id, ToolName: "Read", SkillName: "test", Category: "Read"}}},
		}))
		_, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		f := db.AnalyticsFilter{From: "2024-12-01", To: "2024-12-01", Timezone: "UTC"}
		got, err := remote.GetAnalyticsSkills(ctx, f, "day")
		require.NoError(t, err)
		assert.Equal(t, 3, got.TotalSkillCalls)
		want, err := local.GetAnalyticsSkills(ctx, f, "day")
		require.NoError(t, err)
		assert.Equal(t, want, got)
		f.Model = "model-a"
		got, err = remote.GetAnalyticsSkills(ctx, f, "day")
		require.NoError(t, err)
		assert.Equal(t, 1, got.TotalSkillCalls)
		timing, err := remote.GetSessionTiming(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, timing)
		require.Len(t, timing.PromptSkills, 1)
		require.Len(t, timing.PromptSkills[0].Skills, 3)
		assert.Equal(t, 1, timing.ToolCallCount)
	})
	t.Run("fall-and-fractional-offset", func(t *testing.T) {
		started := "2024-11-03T05:30:00Z"
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: "fall", Project: "gamma", Machine: "parity-machine", Agent: "codex",
			StartedAt: &started, MessageCount: 4, UserMessageCount: 3,
		}))
		var messages []db.Message
		for i, timestamp := range []string{"2024-11-03T05:30:00Z", "2024-11-03T06:30:00Z", "2024-11-03T20:00:00Z", "2024-11-04T05:30:00Z"} {
			messages = append(messages, db.Message{
				SessionID: "fall", Ordinal: i, Role: "assistant", Content: "call", Timestamp: timestamp,
				Model: "model-a", HasToolUse: true,
				ToolCalls: []db.ToolCall{{SessionID: "fall", ToolName: "Read", Category: "Read"}},
			})
		}
		require.NoError(t, local.InsertMessages(t.Context(), messages))
		_, err := syncer.Push(t.Context(), false, nil)
		require.NoError(t, err)
		for _, tc := range []struct {
			zone                  string
			firstWeek, secondWeek int
		}{
			{"America/New_York", 3, 1},
			{"Asia/Kathmandu", 2, 2},
		} {
			f := db.AnalyticsFilter{From: "2024-11-03", To: "2024-11-04", Timezone: tc.zone, Project: "gamma"}
			want, err := local.GetAnalyticsTools(t.Context(), f)
			require.NoError(t, err)
			got, err := remote.GetAnalyticsTools(t.Context(), f)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, 4, got.TotalCalls)
			assert.Equal(t, []analyticsdb.ToolTrendEntry{
				{Date: "2024-10-28", ByCat: map[string]int{"Read": tc.firstWeek}},
				{Date: "2024-11-04", ByCat: map[string]int{"Read": tc.secondWeek}},
			}, got.Trend)
		}
	})
}

func seedToolsSkillsParityFixture(t *testing.T, local *archivedb.DB) {
	t.Helper()
	type call struct{ tool, category, skill string }
	type msg struct {
		ts, model string
		calls     []call
	}
	type session struct {
		id, agent, project, startedAt, relationship string
		automated                                   bool
		// userMessages defaults to 3, which every one-shot filter keeps.
		userMessages int
		msgs         []msg
	}
	read := call{tool: "Read", category: "Read"}
	sessions := []session{
		{
			id: "dst-span", agent: "claude", project: "alpha",
			startedAt: "2024-03-09T23:00:00Z",
			msgs: []msg{
				// 23:30 EST on Saturday March 9; already March 10 in UTC.
				{ts: "2024-03-10T04:30:00Z", model: "model-a", calls: []call{
					read, {tool: "Read", category: "Read", skill: "review-code"},
				}},
				{ts: "2024-03-10T05:30:00Z", model: "model-a", calls: []call{
					{tool: "Bash", category: "Bash"},
				}},
				// 03:30 EDT, just after the 02:00 spring-forward jump.
				{ts: "2024-03-10T07:30:00Z", model: "model-b", calls: []call{
					{tool: "  ", category: "Other", skill: "write-tests"},
				}},
				// Monday in the next ISO week.
				{ts: "2024-03-11T13:00:00Z", model: "model-a", calls: []call{
					{tool: "Read", category: "Read", skill: "review-code"},
				}},
				// No timestamp: falls back to the session start.
				{model: "model-b", calls: []call{
					{tool: "Grep", category: "Grep", skill: "review-code"},
				}},
			},
		},
		{
			id: "second", agent: "codex", project: "beta",
			startedAt: "2024-03-11T12:00:00Z",
			msgs: []msg{
				{ts: "2024-03-11T12:05:00Z", model: "model-a", calls: []call{
					{tool: "Read", category: "Read", skill: "review-code"},
				}},
				// 23:30 EDT on March 31; April in UTC.
				{ts: "2024-04-01T03:30:00Z", model: "model-b", calls: []call{
					{tool: "Edit", category: "Edit", skill: "write-tests"},
				}},
			},
		},
		{
			// Started before the range; its call is inside it.
			id: "late-start", agent: "claude", project: "alpha",
			startedAt: "2024-02-28T12:00:00Z",
			msgs:      []msg{{ts: "2024-03-10T14:00:00Z", model: "model-a", calls: []call{read}}},
		},
		{
			id: "subagent", agent: "claude", project: "alpha",
			startedAt: "2024-03-10T15:00:00Z", relationship: "subagent",
			msgs: []msg{{ts: "2024-03-10T15:01:00Z", model: "model-a", calls: []call{
				{tool: "Read", category: "Read", skill: "review-code"},
			}}},
		},
		{
			id: "automated", agent: "codex", project: "beta",
			startedAt: "2024-03-12T15:00:00Z", automated: true,
			msgs: []msg{{ts: "2024-03-12T15:01:00Z", model: "model-b", calls: []call{
				{tool: "Write", category: "Write", skill: "write-tests"},
			}}},
		},
		{
			id: "deleted", agent: "claude", project: "alpha",
			startedAt: "2024-03-12T16:00:00Z",
			msgs: []msg{{ts: "2024-03-12T16:01:00Z", model: "model-a", calls: []call{
				{tool: "Read", category: "Read", skill: "review-code"},
			}}},
		},
		{
			id: "one-shot", agent: "claude", project: "alpha",
			startedAt: "2024-03-13T15:00:00Z", userMessages: 1,
			msgs: []msg{{ts: "2024-03-13T15:01:00Z", model: "model-a", calls: []call{
				{tool: "Glob", category: "Glob", skill: "review-code"},
			}}},
		},
		{
			// Neither the session nor its message has a timestamp; the
			// test clears the session's timestamps after the push.
			id: "no-time", agent: "codex", project: "beta",
			startedAt: "2024-03-14T15:00:00Z",
			msgs: []msg{{model: "model-b", calls: []call{
				{tool: "Task", category: "Task", skill: "write-tests"},
			}}},
		},
		{
			id: "february", agent: "claude", project: "alpha",
			startedAt: "2024-02-01T12:00:00Z",
			msgs: []msg{{ts: "2024-02-01T12:01:00Z", model: "model-a", calls: []call{
				{tool: "Read", category: "Read", skill: "review-code"},
			}}},
		},
	}
	for _, s := range sessions {
		startedAt := s.startedAt
		userMessages := s.userMessages
		if userMessages == 0 {
			userMessages = 3
		}
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: s.id, Project: s.project, Machine: "parity-machine",
			Agent: s.agent, StartedAt: &startedAt,
			MessageCount: len(s.msgs), UserMessageCount: userMessages,
			RelationshipType: s.relationship, IsAutomated: s.automated,
		}), "seed session %s", s.id)
		msgs := make([]db.Message, len(s.msgs))
		for i, m := range s.msgs {
			calls := make([]db.ToolCall, len(m.calls))
			for j, c := range m.calls {
				calls[j] = db.ToolCall{
					SessionID: s.id, ToolName: c.tool, Category: c.category,
					SkillName: c.skill, CallIndex: j,
				}
			}
			msgs[i] = db.Message{
				SessionID: s.id, Ordinal: i, Role: "assistant",
				Content: "call", Timestamp: m.ts, Model: m.model,
				HasToolUse: true, ToolCalls: calls,
			}
		}
		require.NoError(t, local.InsertMessages(t.Context(), msgs),
			"seed messages %s", s.id)
	}
	require.NoError(t, local.SoftDeleteSession(t.Context(), "deleted"))
}

func TestToolEffectivenessSQLitePGParity(t *testing.T) {
	t.Parallel()
	const schema = usageTestSchema
	url := testPGSchemaURL(t, schema)
	local := testDB(t)
	call := func(id string, ordinal int, ts, tool, model, input, result string) db.Message {
		return db.Message{SessionID: id, Ordinal: ordinal, Timestamp: ts, Role: "assistant", Model: model, HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: id, ToolName: tool, Category: tool, InputJSON: input, ResultContent: result}}}
	}
	data, err := os.ReadFile("../db/coretest/testdata/tool_effectiveness.json")
	require.NoError(t, err)
	var cases []db.SessionBatchWrite
	require.NoError(t, json.Unmarshal(data, &cases))
	cases = append(cases, db.SessionBatchWrite{Session: db.Session{ID: "successful", Project: "project-a", StartedAt: new("2025-06-01T23:59:00Z"), TerminationStatus: new("clean"), UserMessageCount: 2}, Messages: []db.Message{call("successful", 0, "2025-06-02T05:00:00Z", "Grep", "model-a", `{"pattern":"alpha"}`, "matches"), call("successful", 1, "2025-06-02T05:01:00Z", "Grep", "model-a", `{"pattern":"alpha"}`, "matches"), call("successful", 2, "2025-06-02T05:02:00Z", "Grep", "model-a", `{ "pattern": "alpha" }`, "matches"), call("successful", 3, "2025-06-02T05:03:00Z", "Grep", "model-a", `{"pattern":"beta"}`, "No matches found"), call("successful", 4, "2025-06-02T05:04:00Z", "Grep", "model-a", `{"pattern":"beta"}`, "No matches found"), call("successful", 5, "2025-06-02T05:05:00Z", "Read", "model-a", `{}`, "content")}})
	cases = append(cases, db.SessionBatchWrite{
		Session:  db.Session{ID: "subagent", Project: "project-a", RelationshipType: "subagent", StartedAt: new("2025-06-02T05:00:00Z"), UserMessageCount: 1},
		Messages: []db.Message{call("subagent", 0, "2025-06-02T05:00:00Z", "Grep", "model-a", `{"pattern":"missing"}`, "No matches found")},
	})
	for _, fixture := range cases {
		session := fixture.Session
		session.Agent, session.Machine, session.MessageCount = "claude", "fixture", len(fixture.Messages)
		for i := range fixture.Messages {
			for j := range fixture.Messages[i].ToolCalls {
				fixture.Messages[i].ToolCalls[j].SessionID = session.ID
			}
		}
		require.NoError(t, local.UpsertSession(t.Context(), session))
		if session.ID == "legacy" {
			require.NoError(t, local.InsertMessages(t.Context(), fixture.Messages))
			continue
		}
		update, findings := ingest.ComputeSignalsAndSecrets(session, fixture.Messages)
		require.NoError(t, local.ReplaceSessionContent(t.Context(), session.ID, fixture.Messages, update, findings))
	}
	for _, fixture := range []struct {
		id, category, model string
		empty               bool
	}{{"ordinary-a", "Read", "model-a", true}, {"ordinary-b", "Read", "model-b", true}, {"mcp", "MCP", "model-a", false}} {
		session := db.Session{ID: fixture.id, Project: "project-a", Agent: "claude", Machine: "fixture", StartedAt: new("2025-06-01T12:00:00Z"), TerminationStatus: new("clean"), UserMessageCount: 2}
		calls := []db.Message{{SessionID: fixture.id, Ordinal: 0, Role: "assistant", Timestamp: "2025-06-01T12:00:00Z", Model: fixture.model, ToolCalls: []db.ToolCall{{SessionID: fixture.id, ToolName: "readFile", Category: fixture.category, ResultContent: "content"}}}}
		if fixture.empty {
			calls = append(calls, db.Message{SessionID: fixture.id, Ordinal: 4, Role: "assistant", Timestamp: "2025-06-02T12:00:00Z", Model: fixture.model, ToolCalls: []db.ToolCall{{SessionID: fixture.id, ToolName: "readFile", Category: fixture.category, ResultEvents: []db.ToolResultEvent{{Status: "completed"}}}}})
		}
		if fixture.id == "ordinary-a" {
			calls[1].ToolCalls[0].ToolName = "\treadFile\u2002"
		}
		session.MessageCount = len(calls)
		require.NoError(t, local.UpsertSession(t.Context(), session))
		update, findings := ingest.ComputeSignalsAndSecrets(session, calls)
		require.NoError(t, local.ReplaceSessionContent(t.Context(), session.ID, calls, update, findings))
	}
	syncer, err := New(t.Context(), url, schema, local, "fixture", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	remote, err := NewStore(t.Context(), url, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	for _, f := range []db.AnalyticsFilter{
		{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", Project: "project-a"},
		{From: "2025-06-02", To: "2025-06-02", Timezone: "UTC", Project: "project-a"},
		{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", Model: "model-a"},
		{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", Model: "model-b"},
	} {
		want, err := local.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err)
		got, err := remote.GetAnalyticsTools(t.Context(), f)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		f.ToolName = "Grep"
		f.ToolCategory = "Grep"
		for _, metric := range []string{"tool_empty_rate", "tool_repeat_rate", "tool_recovery_rate"} {
			first, err := local.GetAnalyticsSignalSessions(t.Context(), f, metric, 1)
			require.NoError(t, err)
			actual, err := remote.GetAnalyticsSignalSessions(t.Context(), f, metric, 1)
			require.NoError(t, err)
			assert.Equal(t, first, actual)
			if first.NextOffset != nil {
				f.EvidenceOffset = *first.NextOffset
				second, err := local.GetAnalyticsSignalSessions(t.Context(), f, metric, 1)
				require.NoError(t, err)
				actual, err = remote.GetAnalyticsSignalSessions(t.Context(), f, metric, 1)
				require.NoError(t, err)
				assert.Equal(t, second, actual)
				f.EvidenceOffset = 0
			}
		}
	}
	for _, filter := range []db.AnalyticsFilter{{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", Project: "project-a"}, {From: "2025-06-02", To: "2025-06-02", Timezone: "UTC", Model: "model-a"}} {
		want, err := local.GetAnalyticsTools(t.Context(), filter)
		require.NoError(t, err)
		got, err := remote.GetAnalyticsTools(t.Context(), filter)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		filter.ToolName = "readFile"
		filter.ToolCategory = "Read"
		first, err := local.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 1)
		require.NoError(t, err)
		actual, err := remote.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 1)
		require.NoError(t, err)
		assert.Equal(t, first, actual)
		filter.EvidenceOffset = 0
		filter.ToolCategory = "MCP"
		none, err := local.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 10)
		require.NoError(t, err)
		actual, err = remote.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 10)
		require.NoError(t, err)
		assert.Equal(t, none, actual)
		filter.ToolCategory = ""
		allCategories, err := local.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 0)
		require.NoError(t, err)
		actual, err = remote.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 0)
		require.NoError(t, err)
		assert.Equal(t, allCategories, actual)
		filter.ToolName, filter.ToolCategory = "absent", ""
		none, err = local.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 10)
		require.NoError(t, err)
		actual, err = remote.GetAnalyticsSignalSessions(t.Context(), filter, "tool_empty_rate", 10)
		require.NoError(t, err)
		assert.Equal(t, none, actual)
	}
	f := db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC"}
	examples, err := local.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 100)
	require.NoError(t, err)
	var ids []string
	for _, example := range examples.Sessions {
		ids = append(ids, example.SessionID)
	}
	require.Contains(t, ids, "subagent")
	remoteExamples, err := remote.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 100)
	require.NoError(t, err)
	assert.Equal(t, examples, remoteExamples)
	rates, err := remote.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, rates.ByTool, 4)
	require.Positive(t, rates.ByTool[0].AnalyzedCalls)
	session, err := local.GetSessionFull(t.Context(), "abandoned")
	require.NoError(t, err)
	messages, err := local.GetAllMessages(t.Context(), "abandoned")
	require.NoError(t, err)
	revision := session.TranscriptRevision
	session.TerminationStatus = nil
	update := ingest.ComputeSignalsFromMessages(*session, messages)
	require.NoError(t, local.UpdateSessionSignals(t.Context(), "abandoned", update))
	after, err := local.GetSessionFull(t.Context(), "abandoned")
	require.NoError(t, err)
	assert.Equal(t, revision, after.TranscriptRevision)
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	want, err := local.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	got, err := remote.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	require.NotNil(t, got.ByTool[0].RecoveryRate)
	assert.Equal(t, 1.0, *got.ByTool[0].RecoveryRate)
}

// assertWeekHoursParity requires every dashboard panel to match SQLite for a
// week-hours filter, and the heatmap itself to ignore the filter.
func assertWeekHoursParity(t *testing.T, local *archivedb.DB, remote *Store, f db.AnalyticsFilter) {
	t.Helper()
	ctx := t.Context()
	compare := func(panel string, read func(archivedb.Store) (any, error)) {
		want, err := read(local)
		require.NoError(t, err, "SQLite %s", panel)
		got, err := read(remote)
		require.NoError(t, err, "replica %s", panel)
		assert.Equal(t, want, got, panel)
	}
	compare("summary", func(s archivedb.Store) (any, error) { return s.GetAnalyticsSummary(ctx, f) })
	compare("activity", func(s archivedb.Store) (any, error) { return s.GetAnalyticsActivity(ctx, f, "day") })
	compare("heatmap", func(s archivedb.Store) (any, error) { return s.GetAnalyticsHeatmap(ctx, f, "messages") })
	compare("projects", func(s archivedb.Store) (any, error) { return s.GetAnalyticsProjects(ctx, f) })
	compare("session shape", func(s archivedb.Store) (any, error) { return s.GetAnalyticsSessionShape(ctx, f) })
	compare("velocity", func(s archivedb.Store) (any, error) { return s.GetAnalyticsVelocity(ctx, f) })
	compare("tools", func(s archivedb.Store) (any, error) { return s.GetAnalyticsTools(ctx, f) })
	compare("skills", func(s archivedb.Store) (any, error) { return s.GetAnalyticsSkills(ctx, f, "week") })
	compare("top sessions", func(s archivedb.Store) (any, error) {
		top, err := s.GetAnalyticsTopSessions(ctx, f, "messages")
		ids := make([]string, 0, len(top.Sessions))
		for _, session := range top.Sessions {
			ids = append(ids, session.ID)
		}
		return ids, err
	})

	unfiltered := f
	unfiltered.WeekHours = db.WeekHours{}
	want, err := remote.GetAnalyticsHourOfWeek(ctx, unfiltered)
	require.NoError(t, err)
	got, err := remote.GetAnalyticsHourOfWeek(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, want, got, "hour of week keeps the full grid")
}
