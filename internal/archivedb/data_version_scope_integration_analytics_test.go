package archivedb_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestPiSkillExpansionUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(187, 188)
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode,
		parser.AgentDirectAPI, parser.AgentPrimeAgent,
	}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(188))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	source := filepath.Join(root, "encoded-cwd", "2026-11-01T10-00-00-000Z_skill-session.jsonl")
	dbtest.WriteTestFile(t, source, []byte(
		`{"type":"session","version":3,"id":"skill-session","timestamp":"2026-11-01T10:00:00Z","cwd":"/work/project"}`+"\n"+
			`{"type":"message","id":"entry-1","parentId":null,"timestamp":"2026-11-01T10:00:01Z","message":{"role":"user","content":"<skill name=\"review\" location=\"/skills/review/SKILL.md\">\nCheck the diff.\n</skill>\n\nreview the auth module"}}`+"\n"+
			`{"type":"message","id":"entry-2","parentId":"entry-1","timestamp":"2026-11-01T10:00:02Z","message":{"role":"assistant","content":"ok"}}`+"\n"))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "pi:skill-session"

	// Reproduce the version-187 archive: the parser stored the whole
	// expansion as one user message and the typed prompt did not exist.
	const expansion = `<skill name="review" location="/skills/review/SKILL.md">
Check the diff.
</skill>

review the auth module`
	msgs, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	oldUser := msgs[1]
	oldUser.Ordinal = 0
	oldUser.Content = expansion
	oldUser.ContentLength = len(expansion)
	oldUser.SourceParentUUID = ""
	oldAssistant := msgs[2]
	oldAssistant.Ordinal = 1
	oldAssistant.SourceParentUUID = oldUser.SourceUUID
	require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{oldUser, oldAssistant}))

	// Pin the archived user prompt so the upgrade has a pin to carry over.
	oldMsgs, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, oldMsgs, 2)
	require.Equal(t, "user", oldMsgs[0].Role)
	note := "keep this prompt"
	pinID, err := database.PinMessage(ctx, id, oldMsgs[0].ID, &note)
	require.NoError(t, err)
	require.NotZero(t, pinID)

	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version=187; PRAGMA user_version=187")
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild, "the Pi skill expansion upgrade must reparse in place")

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	var sessions int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
	assert.Equal(t, 1, sessions, "the upgrade must not duplicate the session")
	assert.Equal(t, source, database.GetSessionFilePath(ctx, id), "source path is unchanged")
	assert.Equal(t, version, database.GetSessionDataVersion(ctx, id))

	msgs, err = database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	for i, msg := range msgs {
		assert.Equal(t, i, msg.Ordinal, "ordinals must stay contiguous")
	}
	skillRow := msgs[0]
	assert.Equal(t, "user", skillRow.Role)
	assert.True(t, skillRow.IsSystem)
	assert.Equal(t, "system", skillRow.SourceType)
	assert.Equal(t, "skill_invocation", skillRow.SourceSubtype)
	assert.Equal(t, "[Skill: review]\nCheck the diff.\n[/Skill]", skillRow.Content)
	assert.Equal(t, "entry-1:skill@2026-11-01T10:00:01Z", skillRow.SourceUUID)
	assert.Empty(t, skillRow.SourceParentUUID)
	userRow := msgs[1]
	assert.Equal(t, "user", userRow.Role)
	assert.False(t, userRow.IsSystem)
	assert.Equal(t, "review the auth module", userRow.Content)
	assert.Equal(t, "entry-1@2026-11-01T10:00:01Z", userRow.SourceUUID)
	assert.Equal(t, skillRow.SourceUUID, userRow.SourceParentUUID)
	skills, err := database.GetAnalyticsSkills(ctx, db.AnalyticsFilter{From: "2026-11-01", To: "2026-11-01"}, "day")
	require.NoError(t, err)
	require.Len(t, skills.BySkill, 1)
	assert.Equal(t, "review", skills.BySkill[0].SkillName)
	assert.Equal(t, 1, skills.BySkill[0].CallCount)
	assert.Empty(t, userRow.ToolCalls)
	assert.Equal(t, "ok", msgs[2].Content)

	// The pin on the original user message survives on the user row.
	pins, err := database.ListPinnedMessages(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, id, pins[0].SessionID)
	assert.Equal(t, userRow.ID, pins[0].MessageID)
	assert.Equal(t, &note, pins[0].Note)
	assert.Equal(t, &userRow.Content, pins[0].Content)
}

func TestCopilotSkillUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(root, "session-state", "skills.jsonl")
	fullBody := strings.Join([]string{
		`{"type":"session.start","id":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"sessionId":"skills-up"}}`,
		// User-invoked skill 8s before first prompt must leave ordinals unchanged.
		`{"type":"skill.invoked","id":"e1","parentId":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"name":"triage-mail","source":"custom","trigger":"user-invoked","content":"Body"}}`,
		`{"type":"user.message","id":"e2","parentId":"e1","timestamp":"2026-12-02T10:00:08Z","data":{"content":"Continue"}}`,
		`{"type":"assistant.message","id":"e3","parentId":"e2","timestamp":"2026-12-02T10:00:10Z","data":{"model":"gpt-5.4","outputTokens":8,"toolRequests":[{"toolCallId":"tc-s1","name":"skill","arguments":{"skill":"plan-check"}}]}}`,
		`{"type":"tool.execution_start","id":"e4","parentId":"e3","timestamp":"2026-12-02T10:00:10.100Z","data":{"toolCallId":"tc-s1","toolName":"skill"}}`,
		`{"type":"tool.execution_complete","id":"e5","parentId":"e4","timestamp":"2026-12-02T10:00:10.200Z","data":{"toolCallId":"tc-s1","success":true,"result":{"content":"loaded"}}}`,
		`{"type":"skill.invoked","id":"e5b","parentId":"e5","timestamp":"2026-12-02T10:00:10.250Z","data":{"name":"plan-check","source":"project","trigger":"agent-invoked","content":"Body"}}`,
		`{"type":"skill.context_delivered_ref","id":"e5c","parentId":"e5b","timestamp":"2026-12-02T10:00:10.260Z","data":{"contentId":"cid-1","source":"skill-plan-check"}}`,
		`{"type":"assistant.message","id":"e6","parentId":"e5c","timestamp":"2026-12-02T10:00:11Z","data":{"model":"gpt-5.4","outputTokens":5,"toolRequests":[{"toolCallId":"tc-task","name":"task"}]}}`,
		`{"type":"subagent.started","agentId":"worker","id":"e7","parentId":"e6","timestamp":"2026-12-02T10:00:11.100Z","data":{"toolCallId":"tc-task","model":"gpt-5.4"}}`,
		`{"type":"assistant.message","agentId":"worker","id":"e8","parentId":"e7","timestamp":"2026-12-02T10:00:12Z","data":{"model":"gpt-5.4","outputTokens":4,"toolRequests":[{"toolCallId":"tc-c1","name":"skill","arguments":{"skill":"review-helper"}}]}}`,
		`{"type":"tool.execution_complete","agentId":"worker","id":"e9","parentId":"e8","timestamp":"2026-12-02T10:00:12.100Z","data":{"toolCallId":"tc-c1","success":true,"result":{"content":"loaded"}}}`,
		`{"type":"skill.invoked_ref","agentId":"worker","id":"e9b","parentId":"e9","timestamp":"2026-12-02T10:00:12.150Z","data":{"name":"review-helper","source":"plugin","trigger":"agent-invoked","contentId":"cid-2","contentLength":40}}`,
		`{"type":"assistant.message","agentId":"worker","id":"e10","parentId":"e9b","timestamp":"2026-12-02T10:00:13Z","data":{"model":"gpt-5.4","outputTokens":3,"content":"Checked"}}`,
		`{"type":"tool.execution_complete","id":"e11","parentId":"e10","timestamp":"2026-12-02T10:00:13.500Z","data":{"toolCallId":"tc-task","success":true,"result":"Checked"}}`,
		`{"type":"user.message","id":"e12","parentId":"e11","timestamp":"2026-12-02T10:00:14Z","data":{"content":"Continue"}}`,
		`{"type":"assistant.message","id":"e13","parentId":"e12","timestamp":"2026-12-02T10:00:16Z","data":{"model":"gpt-5.4","outputTokens":4,"content":"Done"}}`,
	}, "\n") + "\n"

	dbtest.WriteTestFile(t, source, []byte(fullBody))
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	const parent = "copilot:skills-up"
	const child = "copilot:skills-up:subagent:worker"
	before, err := database.GetAllMessages(ctx, parent)
	require.NoError(t, err)
	var secondContinue db.Message
	seenContinue := 0
	for _, m := range before {
		if m.Role == "user" && m.Content == "Continue" {
			seenContinue++
			if seenContinue == 2 {
				secondContinue = m
			}
		}
	}
	require.NotZero(t, secondContinue.ID, "expected second Continue prompt")
	_, err = database.PinMessage(ctx, parent, secondContinue.ID, new("Pinned second prompt"))
	require.NoError(t, err)

	// Version 236 kept these messages and calls at the same ordinals,
	// but lacked both skill facts. Leave the source fingerprint intact.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET skill_name = NULL`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET direct_skills = ''`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 236`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 236`)
		return err
	}))

	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync())
	assert.Equal(t, 236, database.GetSessionDataVersion(ctx, parent))

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)

	// Pin stays on the exact second "Continue" message.
	pins, err := database.ListPinnedMessages(ctx, parent, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, new("Pinned second prompt"), pins[0].Note)
	assert.Equal(t, secondContinue.Ordinal, pins[0].Ordinal)

	// Dashboard skills include both parent and child invocations by default.
	allSkills, err := database.GetAnalyticsSkills(ctx, db.AnalyticsFilter{From: "2026-12-01", To: "2026-12-03"}, "day")
	require.NoError(t, err)
	allCounts := make(map[string]int, len(allSkills.BySkill))
	for _, s := range allSkills.BySkill {
		allCounts[s.SkillName] = s.CallCount
	}
	assert.Equal(t, map[string]int{"plan-check": 1, "review-helper": 1, "triage-mail": 1}, allCounts)

	// Direct use at 10:00:00Z must NOT distort velocity (first response
	// is 10:00:08Z -> 10:00:10Z = 2s, not 10s; 2 real tool calls in 8s active =
	// 15.0 calls/min, not 22.5), activity report duration (8s, not 16s),
	// timing tool counts, or hourly_utc.
	vel, err := database.GetAnalyticsVelocity(ctx, db.AnalyticsFilter{From: "2026-12-01", To: "2026-12-03"})
	require.NoError(t, err)
	assert.InDelta(t, 2.0, vel.Overall.FirstResponseSec.P50, 0.01)
	assert.InDelta(t, 15.0, vel.Overall.ToolCallsPerActiveMin, 0.01)

	actQuery, err := activity.ResolveQuery(activity.QueryInput{
		Preset:   "day",
		Date:     "2026-12-02",
		Timezone: "UTC",
	}, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	actReport, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, actQuery)
	require.NoError(t, err)
	assert.InDelta(t, 8.0/60.0, actReport.Totals.ActiveMinutes, 0.001, "direct use before first prompt must not add 8s of activity")

	timing, err := database.GetSessionTiming(ctx, parent)
	require.NoError(t, err)
	require.NotNil(t, timing)
	assert.Equal(t, 2, timing.ToolCallCount, "only real skill + task calls count in timing")
	require.Len(t, timing.PromptSkills, 1)
	assert.Equal(t, new(0), timing.PromptSkills[0].PromptOrdinal)
	assert.Equal(t, db.SkillInvocations{
		{SkillName: "triage-mail", Timestamp: "2026-12-02T10:00:00Z"},
		{SkillName: "plan-check", Timestamp: "2026-12-02T10:00:10Z", ToolCall: &parser.SkillToolCall{MessageOrdinal: 1, CallIndex: 0, ToolUseID: "tc-s1"}},
	}, timing.PromptSkills[0].Skills)
	byCat := make(map[string]int, len(timing.ByCategory))
	for _, c := range timing.ByCategory {
		byCat[c.Category] = c.CallCount
	}
	assert.Equal(t, map[string]int{"Task": 1, "Tool": 1}, byCat, "direct use must not inflate ByCategory")

	stats, err := database.GetSessionStats(ctx, analyticsdb.StatsFilter{
		Since: "2026-12-02",
		Until: "2026-12-03",
		Agent: "copilot",
	})
	require.NoError(t, err)
	require.Len(t, stats.Temporal.HourlyUTC, 1)
	assert.Equal(t, 2, stats.Temporal.HourlyUTC[0].UserMessages, "direct use must not inflate hourly_utc user prompts")
	assert.Equal(t, 3, stats.ToolMix.TotalCalls, "tool_mix counts parent skill+task + child skill, excluding direct uses")
	assert.Equal(t, map[string]int{"Task": 1, "Tool": 2}, stats.ToolMix.ByCategory)

	// Tool Usage excludes direct use (2 parent calls and 1 child call).
	tools, err := database.GetAnalyticsTools(ctx, db.AnalyticsFilter{From: "2026-12-01", To: "2026-12-03"})
	require.NoError(t, err)
	assert.Equal(t, 3, tools.TotalCalls)

	// Child session retains its identity and second sync is idempotent.
	childSess, err := database.GetSessionFull(ctx, child)
	require.NoError(t, err)
	require.NotNil(t, childSess)
	childTiming, err := database.GetSessionTiming(ctx, child)
	require.NoError(t, err)
	require.NotNil(t, childTiming)
	require.Len(t, childTiming.PromptSkills, 1)
	assert.Nil(t, childTiming.PromptSkills[0].PromptOrdinal)
	require.Len(t, childTiming.PromptSkills[0].Skills, 1)
	assert.Equal(t, "review-helper", childTiming.PromptSkills[0].Skills[0].SkillName)
	assert.Zero(t, engine.SyncAll(ctx, nil).Synced)
}

func TestCopilotStandaloneSkillCountsOneSkillZeroToolExecutions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(root, "session-state", "slash-only.jsonl")
	body := strings.Join([]string{
		`{"type":"session.start","id":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"sessionId":"slash-only"}}`,
		`{"type":"skill.invoked","id":"e1","parentId":"e0","timestamp":"2026-12-02T10:00:01Z","data":{"name":"triage-mail","source":"custom","trigger":"user-invoked","content":"Body"}}`,
		`{"type":"user.message","id":"e2","parentId":"e1","timestamp":"2026-12-02T10:00:02Z","data":{"content":"Summarize inbox"}}`,
		`{"type":"assistant.message","id":"e3","parentId":"e2","timestamp":"2026-12-02T10:00:04Z","data":{"model":"gpt-5.4","outputTokens":4,"content":"All clear."}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, source, []byte(body))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	skills, err := database.GetAnalyticsSkills(ctx, db.AnalyticsFilter{From: "2026-12-01", To: "2026-12-03"}, "day")
	require.NoError(t, err)
	require.Len(t, skills.BySkill, 1)
	assert.Equal(t, "triage-mail", skills.BySkill[0].SkillName)
	assert.Equal(t, 1, skills.BySkill[0].CallCount)

	// Tool Usage (both cold and cached tools-parts), ToolMix, and Timing all report 0 executions.
	for range 2 {
		tools, err := database.GetAnalyticsTools(ctx, db.AnalyticsFilter{From: "2026-12-01", To: "2026-12-03"})
		require.NoError(t, err)
		assert.Zero(t, tools.TotalCalls)
		assert.Empty(t, tools.ByCategory)
	}

	stats, err := database.GetSessionStats(ctx, analyticsdb.StatsFilter{Since: "2026-12-02", Until: "2026-12-03", Agent: "copilot"})
	require.NoError(t, err)
	assert.Zero(t, stats.ToolMix.TotalCalls)
	assert.Empty(t, stats.ToolMix.ByCategory)

	timing, err := database.GetSessionTiming(ctx, "copilot:slash-only")
	require.NoError(t, err)
	require.NotNil(t, timing)
	assert.Zero(t, timing.ToolCallCount)
	assert.Empty(t, timing.ByCategory)

	// ConversationToolSummary preserves the skill use while reporting 0 execution categories.
	exported, err := database.ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{ToolSummaries: true})
	require.NoError(t, err)
	var toolSummary *db.ConversationToolSummary
	for _, change := range exported.Changes {
		if change.SessionID == "copilot:slash-only" && change.ToolSummary != nil {
			toolSummary = change.ToolSummary
		}
	}
	require.NotNil(t, toolSummary)
	assert.Empty(t, toolSummary.Categories)
	assert.Equal(t, []db.ConversationSkillUse{{Name: "triage-mail", Calls: 1}}, toolSummary.Skills)
}

func TestCopilotSkillLiveGrowthNoDuplicateCount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(root, "session-state", "live-skill.jsonl")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}})
	t.Cleanup(engine.Close)

	stage1 := strings.Join([]string{
		`{"type":"session.start","id":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"sessionId":"live-skill"}}`,
		`{"type":"user.message","id":"e1","parentId":"e0","timestamp":"2026-12-02T10:00:01Z","data":{"content":"Check plan"}}`,
		`{"type":"assistant.message","id":"e2","parentId":"e1","timestamp":"2026-12-02T10:00:02Z","data":{"model":"gpt-5.4","toolRequests":[{"toolCallId":"tc-1","name":"skill","arguments":{"skill":"plan-check"}},{"toolCallId":"tc-2","name":"skill","arguments":{"server":"mcp-srv","uri":"skill://docs/SKILL.md"}}]}}`,
	}, "\n") + "\n"
	stage2 := stage1 +
		`{"type":"tool.execution_complete","id":"e3","parentId":"e2","timestamp":"2026-12-02T10:00:03Z","data":{"toolCallId":"tc-1","success":true,"result":{"content":"loaded"}}}` + "\n" +
		`{"type":"tool.execution_complete","id":"e3b","parentId":"e3","timestamp":"2026-12-02T10:00:03.050Z","data":{"toolCallId":"tc-2","success":true,"result":{"content":"loaded"}}}` + "\n"
	stage3 := stage2 +
		`{"type":"skill.invoked","id":"e4","parentId":"e3","timestamp":"2026-12-02T10:00:03.100Z","data":{"name":"plan-check","trigger":"agent-invoked","content":"Body"}}` + "\n" +
		`{"type":"skill.invoked","id":"e5","parentId":"e3b","timestamp":"2026-12-02T10:00:03.150Z","data":{"name":"mcp-docs","trigger":"agent-invoked","content":"Body"}}` + "\n"

	skillCounts := func() map[string]int {
		skills, err := database.GetAnalyticsSkills(ctx, db.AnalyticsFilter{From: "2026-12-01", To: "2026-12-03"}, "day")
		require.NoError(t, err)
		counts := make(map[string]int, len(skills.BySkill))
		for _, s := range skills.BySkill {
			counts[s.SkillName] = s.CallCount
		}
		return counts
	}

	dbtest.WriteTestFile(t, source, []byte(stage1))
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, map[string]int{"plan-check": 1}, skillCounts())

	dbtest.WriteTestFile(t, source, []byte(stage2))
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	msgs2, err := database.GetAllMessages(ctx, "copilot:live-skill")
	require.NoError(t, err)
	require.Len(t, msgs2[1].ToolCalls, 2)
	require.Len(t, msgs2[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "completed", msgs2[1].ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, map[string]int{"plan-check": 1}, skillCounts())

	dbtest.WriteTestFile(t, source, []byte(stage3))
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, map[string]int{"mcp-docs": 1, "plan-check": 1}, skillCounts())
	msgs3, err := database.GetAllMessages(ctx, "copilot:live-skill")
	require.NoError(t, err)
	assert.Equal(t, "mcp-docs", msgs3[1].ToolCalls[1].SkillName)

	// A live transcript can stop at a slash command, after the tool results.
	stage4 := stage3 + `{"type":"skill.invoked","id":"e6","parentId":"e5","timestamp":"2026-12-03T00:00:01Z","data":{"name":"publish","trigger":"user-invoked"}}` + "\n"
	dbtest.WriteTestFile(t, source, []byte(stage4))
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, map[string]int{"mcp-docs": 1, "plan-check": 1, "publish": 1}, skillCounts())
	timing, err := database.GetSessionTiming(ctx, "copilot:live-skill")
	require.NoError(t, err)
	require.NotNil(t, timing)
	assert.Equal(t, 2, timing.ToolCallCount)
	require.Len(t, timing.PromptSkills, 1)
	uses := timing.PromptSkills[0].Skills
	require.Len(t, uses, 3)
	assert.Equal(t, "plan-check", uses[0].SkillName)
	assert.Equal(t, "mcp-docs", uses[1].SkillName)
	assert.Equal(t, parser.SkillInvocation{SkillName: "publish", Timestamp: "2026-12-03T00:00:01Z"}, uses[2])
	messages, err := database.GetAllMessages(ctx, "copilot:live-skill")
	require.NoError(t, err)
	assert.Len(t, messages, 2, "the empty tool result messages stay hidden")
}

func TestCodeModePatchUpgradeAddsRecentEdits(t *testing.T) {
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(228))
	ctx := t.Context()
	root := t.TempDir()
	const patched = "eeeeeeee-1111-4111-8111-111111111111"
	const plain = "eeeeeeee-2222-4222-8222-222222222222"
	const splitItem = "eeeeeeee-3333-4333-8333-333333333333"
	const splitLegacy = "eeeeeeee-4444-4444-8444-444444444444"
	script := `const patch = "*** Begin Patch\n*** Update File: a.go\n@@\n-old\n+new\n*** Add File: b.go\n+package b\n*** End Patch"; await tools.exec_command({cmd: "go test ./..."}); await tools.apply_patch(patch);`
	splitScript := `await tools["apply" + "_patch"](patch);`
	for id, fixture := range map[string]struct{ input, event string }{
		patched:     {script, `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"patch1","status":"completed","stdout":"applied","changes":{"a.go":{"type":"update","unified_diff":"@@"},"b.go":{"type":"add","content":"package b"}}}}}`},
		plain:       {`await tools.exec_command({cmd: "ls"});`, ""},
		splitItem:   {splitScript, `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"patch2","status":"completed","changes":{"c.go":{"type":"add","content":"package c"}}}}}`},
		splitLegacy: {splitScript, `{"type":"event_msg","payload":{"type":"patch_apply_end","call_id":"patch3","success":true,"changes":{"d.go":{"type":"add","content":"package d"}}}}`},
	} {
		encoded, err := json.Marshal(fixture.input)
		require.NoError(t, err)
		dbtest.WriteTestFile(t, filepath.Join(root, "rollout-2026-12-01T10-00-00-"+id+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-12-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "test and patch", "2026-12-01T10:00:01Z"),
			`{"timestamp":"2026-12-01T10:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_exec","name":"exec","input":`+string(encoded)+`}}`,
			fixture.event,
		)))
	}
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 4, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Put the archive back in the state the version 227 parser left.
	previous := 227
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tool_calls WHERE category = 'Edit'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE source_subtype = 'codex_patch_event'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", previous, previous))
		return err
	}))
	dbPath := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 3, stats.Synced)
	assert.Equal(t, 1, stats.Skipped)

	edits, err := database.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{})
	require.NoError(t, err)
	files := make(map[string]string)
	for _, file := range edits.Files {
		require.NotEmpty(t, file.Calls)
		rel, err := filepath.Rel(root, filepath.FromSlash(file.FilePath))
		require.NoError(t, err)
		files[rel] = file.Calls[0].SessionID
	}
	assert.Equal(t, map[string]string{"a.go": "codex:" + patched, "b.go": "codex:" + patched, "c.go": "codex:" + splitItem, "d.go": "codex:" + splitLegacy}, files)
}
