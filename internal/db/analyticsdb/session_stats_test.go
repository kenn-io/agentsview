package analyticsdb

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/agentsview/internal/timeutil"
)

// sessionFixture is a compact description of a seeded session used by
// session-stats tests. Fields mirror the subset of sessions-table
// columns the stats pipeline actually reads; extend in future tasks.
type sessionFixture struct {
	id           string
	project      string
	agent        string
	userMsgs     int
	messageCount int
	startedAt    string // RFC3339; required to place row in window
	endedAt      string // RFC3339 or ""
	// durationMin, when > 0 and endedAt is empty, derives endedAt as
	// startedAt + durationMin minutes. Ignored if endedAt is set.
	durationMin        float64
	peakContext        int
	hasPeakContext     bool
	totalOutputTok     int
	hasTotalOutputToks bool
	isAutomated        bool
	relationshipType   string
	// totalToolCalls seeds that many rows in the tool_calls table for
	// this session, each attached to a synthetic assistant message.
	totalToolCalls int
	// assistantTurns seeds that many assistant-role messages for this
	// session. Set alongside totalToolCalls so tests can control the
	// tools_per_turn denominator precisely.
	assistantTurns int
	// cwd is the working directory recorded on the session. Consumed by
	// outcome_stats tests that exercise git-repo discovery.
	cwd string
}

// hoursAgo returns an RFC3339 timestamp N hours before now in UTC.
// Used to place fixture rows safely inside the default 28-day window.
func hoursAgo(n int) string {
	return time.Now().UTC().Add(-time.Duration(n) * time.Hour).
		Format(time.RFC3339)
}

func Test_loadSessionsInWindow_isAutomated(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "auto", userMsgs: 5, startedAt: hoursAgo(1),
		isAutomated: true,
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "human", userMsgs: 1, startedAt: hoursAgo(1),
		isAutomated: false,
	})

	ctx := t.Context()
	from := time.Now().Add(-24 * time.Hour)
	to := time.Now().Add(1 * time.Hour)
	rows, err := loadSessionsInWindow(ctx, d.Reader(), StatsFilter{}, from, to, false)
	require.NoError(t, err, "loadSessionsInWindow")
	byID := map[string]bool{}
	for _, r := range rows {
		byID[r.id] = r.isAutomated
	}
	require.True(t, byID["auto"], "auto.isAutomated")
	require.False(t, byID["human"], "human.isAutomated")
}

func Test_loadSessionsInWindow_DateIndexWindow(t *testing.T) {
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "old", userMsgs: 5, startedAt: "2023-01-01T12:00:00Z",
	})

	// Observe date evaluations on the actual loader query. An indexed empty
	// window skips the old row; a scan evaluates its date predicate.
	d.RawReader().SetMaxOpenConns(1)
	conn, err := d.Reader().Conn(t.Context())
	require.NoError(t, err)
	var evaluations int
	require.NoError(t, conn.Raw(func(driverConn any) error {
		return driverConn.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("nullif", func(value, other string) any {
			evaluations++
			if value == other {
				return nil
			}
			return value
		}, true)
	}))
	require.NoError(t, conn.Close())

	from := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		days    int
		indexed bool
	}{
		{"2-day", 2, true},
		{"90-day", 90, true},
		{"91-day", 91, false},
		{"year", 365, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evaluations = 0
			rows, err := loadSessionsInWindow(t.Context(), d.Reader(), StatsFilter{}, from, from.AddDate(0, 0, tc.days), false)
			require.NoError(t, err)
			assert.Empty(t, rows)
			if tc.indexed {
				assert.Zero(t, evaluations, "short windows should seek the date index")
			} else {
				assert.Positive(t, evaluations, "wide windows should keep the scan plan")
			}
		})
	}
}

// insertSessionFixture inserts a sessionFixture via the standard
// UpsertSession path so triggers and defaults stay authoritative.
// Defaults mirror coretest.InsertSession (machine=local,
// agent=claude) but let tests override agent/project.
func insertSessionFixture(t *testing.T, d *Analytics, f sessionFixture) {
	t.Helper()
	project := f.project
	if project == "" {
		project = "proj"
	}
	agent := f.agent
	if agent == "" {
		agent = coretest.DefaultAgent
	}
	// message_count must be > 0 so analytics WHERE clauses don't skip
	// the row; default to userMsgs*2 when not set explicitly.
	mc := f.messageCount
	if mc == 0 {
		mc = f.userMsgs * 2
		if mc == 0 {
			mc = 1
		}
	}
	endedAt := f.endedAt
	if endedAt == "" && f.durationMin > 0 && f.startedAt != "" {
		start, err := time.Parse(time.RFC3339, f.startedAt)
		require.NoError(t, err,
			"insertSessionFixture %s: parsing startedAt %q",
			f.id, f.startedAt)
		dur := time.Duration(f.durationMin * float64(time.Minute))
		endedAt = start.Add(dur).UTC().Format(time.RFC3339Nano)
	}
	coretest.InsertSession(t, d.DB, f.id, project, func(s *db.Session) {
		s.Agent = agent
		s.UserMessageCount = f.userMsgs
		s.MessageCount = mc
		if f.startedAt != "" {
			s.StartedAt = new(f.startedAt)
		}
		if endedAt != "" {
			s.EndedAt = new(endedAt)
		}
		s.PeakContextTokens = f.peakContext
		s.HasPeakContextTokens = f.hasPeakContext
		s.TotalOutputTokens = f.totalOutputTok
		// Flip has_total_output_tokens whenever the fixture supplies a
		// non-zero token count; tests that explicitly want to leave the
		// flag false can override via hasTotalOutputToks.
		if f.hasTotalOutputToks || f.totalOutputTok > 0 {
			s.HasTotalOutputTokens = true
		}
		s.IsAutomated = f.isAutomated
		s.RelationshipType = f.relationshipType
		s.Cwd = f.cwd
	})
	seedAssistantActivity(t, d, f.id, f.assistantTurns, f.totalToolCalls)

	// UpsertSession recomputes is_automated from FirstMessage, so a
	// fixture's f.isAutomated alone would be silently clobbered when
	// no first message is set. Patch the column after the upsert so
	// f.isAutomated is the authoritative value the stats pipeline
	// reads. Test-only path; production ingest always flows through
	// UpsertSession's classifier.
	var want int
	if f.isAutomated {
		want = 1
	}
	_, err := d.Writer().Exec(t.Context(),
		"UPDATE sessions SET is_automated = ? WHERE id = ?",
		want, f.id,
	)
	require.NoError(t, err,
		"insertSessionFixture %s: patch is_automated", f.id)
}

// seedAssistantActivity inserts `turns` assistant messages and
// spreads `toolCalls` rows across them (or across a single synthetic
// message when turns==0 but toolCalls>0). Purpose: let stats tests
// control both the assistant-turn count (denominator of
// tools_per_turn) and the total tool-call count (numerator) without
// reaching into the full parser pipeline.
func seedAssistantActivity(
	t *testing.T, d *Analytics, sessionID string, turns, toolCalls int,
) {
	t.Helper()
	if turns == 0 && toolCalls == 0 {
		return
	}
	n := turns
	if n == 0 {
		n = 1 // need at least one host message for tool_calls FK
	}
	msgs := make([]db.Message, 0, n)
	for i := range n {
		msgs = append(msgs, coretest.AsstMsg(sessionID, i+1, "reply"))
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seedAssistantActivity %s: InsertMessages", sessionID)
	if toolCalls == 0 {
		return
	}
	// Distribute tool_calls round-robin across inserted messages so
	// they all attach to a real message row. Rely on the router-like
	// INSERT ... SELECT ordinal to find the message_id.
	for i := range toolCalls {
		ord := (i % n) + 1
		_, err := d.Writer().Exec(t.Context(), `
			INSERT INTO tool_calls
				(message_id, session_id, tool_name, category)
			SELECT id, session_id, 'Read', 'file'
			FROM messages
			WHERE session_id = ? AND ordinal = ?`,
			sessionID, ord,
		)
		require.NoError(t, err,
			"seedAssistantActivity %s: tool_call", sessionID)
	}
}

// seedToolCallsByCategory inserts one assistant message per entry in
// categories and a matching tool_calls row. Used by tool_mix tests
// that need precise control over category values (unlike
// seedAssistantActivity, which always writes category='file').
func seedToolCallsByCategory(
	t *testing.T, d *Analytics, sessionID string, categories []string,
) {
	t.Helper()
	if len(categories) == 0 {
		return
	}
	msgs := make([]db.Message, 0, len(categories))
	for i, cat := range categories {
		msgs = append(msgs, coretest.AsstMsg(sessionID, i+1, "reply-"+cat))
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seedToolCallsByCategory %s: InsertMessages", sessionID)
	for i, cat := range categories {
		ord := i + 1
		_, err := d.Writer().Exec(t.Context(), `
			INSERT INTO tool_calls
				(message_id, session_id, tool_name, category)
			SELECT id, session_id, ?, ?
			FROM messages
			WHERE session_id = ? AND ordinal = ?`,
			cat, cat, sessionID, ord,
		)
		require.NoError(t, err,
			"seedToolCallsByCategory %s: %q", sessionID, cat)
	}
}

// seedModelMessages inserts one assistant message per (model, tokens)
// pair so the model_mix query sees a stable per-message row with known
// output_tokens. Ordinals are taken relative to startOrd so callers can
// layer multiple seed passes onto the same session without colliding.
func seedModelMessages(
	t *testing.T, d *Analytics, sessionID string, startOrd int,
	pairs []struct {
		model  string
		tokens int
	},
) {
	t.Helper()
	if len(pairs) == 0 {
		return
	}
	msgs := make([]db.Message, 0, len(pairs))
	for i, p := range pairs {
		m := coretest.AsstMsg(sessionID, startOrd+i, "reply")
		m.Model = p.model
		m.OutputTokens = p.tokens
		m.HasOutputTokens = true
		// model_mix's eligibility filter (mirrors
		// UsageMessageEligibility) requires token_usage != ''. Stamp a
		// minimal JSON blob so these fixtures qualify; the contents
		// don't matter to model_mix, which sums output_tokens.
		m.TokenUsage = jsontext.Value(
			`{"output_tokens":` + strconv.Itoa(p.tokens) + `}`,
		)
		msgs = append(msgs, m)
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seedModelMessages %s: InsertMessages", sessionID)
}

func TestSessionShapeLabel(t *testing.T) {
	t.Parallel()
	// Automation is decided upstream via sessions.is_automated; this
	// helper classifies only non-automated sessions, so the lower band
	// starts at 0 and includes userMsgs=1.
	cases := []struct {
		userMsgs int
		want     string
	}{
		{0, "quick"},
		{1, "quick"},
		{2, "quick"},
		{5, "quick"},
		{6, "standard"},
		{15, "standard"},
		{16, "deep"},
		{50, "deep"},
		{51, "marathon"},
		{1000, "marathon"},
	}
	for _, c := range cases {
		got := sessionShapeLabel(c.userMsgs)
		assert.Equal(t, c.want, got,
			"sessionShapeLabel(%d)", c.userMsgs)
	}
}

func TestPickMaxLabel_TiesBreakByPriority(t *testing.T) {
	t.Parallel()
	// automation (2) vs deep (2) — priority says automation wins.
	counts := map[string]int{"automation": 2, "deep": 2, "quick": 1}
	priority := []string{
		"automation", "marathon", "deep", "standard", "quick",
	}
	assert.Equal(t, "automation", pickMaxLabel(counts, priority),
		"tie break")
	// PrimaryHuman excludes automation; marathon should win a 1/1/1
	// tie over deep/standard/quick.
	humanCounts := map[string]int{
		"quick": 1, "standard": 1, "deep": 1, "marathon": 1,
	}
	humanPriority := []string{"marathon", "deep", "standard", "quick"}
	assert.Equal(t, "marathon",
		pickMaxLabel(humanCounts, humanPriority),
		"human tie break")
	// Strictly greater wins regardless of priority.
	c2 := map[string]int{"quick": 5, "deep": 2}
	assert.Equal(t, "quick", pickMaxLabel(c2, priority),
		"strict max")
}

func TestGetSessionStats_TotalsAndArchetypes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// 5 sessions: 2 automation (is_automated=true),
	//             2 deep (userMsgs 20, 40),
	//             1 marathon (userMsgs 100).
	// Automation is now authoritative via sessions.is_automated; the
	// two short rows carry the flag so they flow through the automation
	// branch regardless of user_message_count.
	fixtures := []sessionFixture{
		{id: "s1", userMsgs: 0, startedAt: hoursAgo(5), isAutomated: true},
		{id: "s2", userMsgs: 1, startedAt: hoursAgo(5), isAutomated: true},
		{id: "s3", userMsgs: 20, startedAt: hoursAgo(5)},
		{id: "s4", userMsgs: 40, startedAt: hoursAgo(5)},
		{id: "s5", userMsgs: 100, startedAt: hoursAgo(5)},
	}
	for _, f := range fixtures {
		insertSessionFixture(t, d, f)
	}

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	assert.Equal(t, 2, stats.SchemaVersion, "schema_version: got")
	assert.Equal(t, 5, stats.Totals.SessionsAll, "sessions_all")
	assert.Equal(t, 2, stats.Totals.SessionsAutomation,
		"sessions_automation")
	assert.Equal(t, 3, stats.Totals.SessionsHuman, "sessions_human")
	// Invariant: human + automation + subagent must equal all. This
	// fixture has no subagents, so subagent is 0 and the partition still
	// reduces to human + automation.
	assert.Equal(t, 0, stats.Totals.SessionsSubagent,
		"sessions_subagent (no subagents seeded)")
	assert.Equal(t, stats.Totals.SessionsAll,
		stats.Totals.SessionsHuman+stats.Totals.SessionsAutomation+
			stats.Totals.SessionsSubagent,
		"invariant: human (%d) + automation (%d) + subagent (%d) != all (%d)",
		stats.Totals.SessionsHuman,
		stats.Totals.SessionsAutomation,
		stats.Totals.SessionsSubagent,
		stats.Totals.SessionsAll)
	assert.Equal(t, 161, stats.Totals.UserMessagesTotal,
		"user_messages_total")

	assert.Equal(t, 2, stats.Archetypes.Automation,
		"archetypes.automation")
	assert.Equal(t, 0, stats.Archetypes.Quick, "archetypes.quick")
	assert.Equal(t, 0, stats.Archetypes.Standard,
		"archetypes.standard")
	assert.Equal(t, 2, stats.Archetypes.Deep, "archetypes.deep")
	assert.Equal(t, 1, stats.Archetypes.Marathon,
		"archetypes.marathon")
	// 2 automation, 2 deep — tie broken by priority: automation first.
	assert.Equal(t, "automation", stats.Archetypes.Primary,
		"archetypes.primary")
	// Human subset: 2 deep, 1 marathon. Deep wins.
	assert.Equal(t, "deep", stats.Archetypes.PrimaryHuman,
		"archetypes.primary_human")

	// Window bookkeeping: Since = now-28d, Until = now, days = 28.
	assert.Equal(t, 28, stats.Window.Days, "window.days: got")
	assert.NotEmpty(t, stats.Window.Since,
		"window.since (until=%q)", stats.Window.Until)
	assert.NotEmpty(t, stats.Window.Until,
		"window.until (since=%q)", stats.Window.Since)
	_, errSince := time.Parse(time.RFC3339, stats.Window.Since)
	require.NoError(t, errSince, "window.since not RFC3339")
	_, errUntil := time.Parse(time.RFC3339, stats.Window.Until)
	require.NoError(t, errUntil, "window.until not RFC3339")

	// Filters echo the inputs and default Agent to "all".
	assert.Equal(t, "all", stats.Filters.Agent, "filters.agent")
	assert.Equal(t, "UTC", stats.Filters.Timezone,
		"filters.timezone")
	assert.NotNil(t, stats.Filters.ProjectsExcluded,
		"filters.projects_excluded must be non-nil slice")

	assert.NotEmpty(t, stats.GeneratedAt, "generated_at")
}

// TestGetSessionStats_SubagentTotals verifies the two-bucket split in
// the stats pipeline: subagent sessions (e.g. workflow subagents) count
// toward the additive token/session totals, but stay out of the
// distribution and human-vs-automation breakdowns so their short,
// signal-less shape does not skew those. The subagent here is one-shot
// (userMsgs 1) and short, like a real workflow subagent.
func TestGetSessionStats_SubagentTotals(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// One multi-turn root session (10 user msgs, 20 messages, ~100 min,
	// 1000 output tokens) and one one-shot subagent (1 user msg, 5
	// messages, ~8 min, 400 output tokens). Both agent "claude" so the
	// agent-portfolio assertions reconcile against the totals.
	insertSessionFixture(t, d, sessionFixture{
		id: "root", agent: "claude", userMsgs: 10, messageCount: 20,
		startedAt: hoursAgo(5), durationMin: 100,
		totalOutputTok: 1000, hasTotalOutputToks: true,
		assistantTurns: 1, totalToolCalls: 2,
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "agent-x", agent: "claude", userMsgs: 1, messageCount: 5,
		startedAt: hoursAgo(5), durationMin: 8,
		totalOutputTok: 400, hasTotalOutputToks: true,
		relationshipType: "subagent",
		assistantTurns:   1, totalToolCalls: 3,
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	assert.Equal(t, 5, stats.ToolMix.TotalCalls)
	assert.InDelta(t, 2.0, stats.Distributions.ToolsPerTurn.ScopeAll.Mean, 1e-9)
	// Additive totals include the subagent.
	assert.Equal(t, 2, stats.Totals.SessionsAll, "sessions_all")
	assert.Equal(t, 25, stats.Totals.MessagesTotal, "messages_total")
	assert.Equal(t, 11, stats.Totals.UserMessagesTotal,
		"user_messages_total")

	// SessionsHuman stays root-only: a subagent is not a human session.
	assert.Equal(t, 1, stats.Totals.SessionsHuman, "sessions_human")
	assert.Equal(t, 0, stats.Totals.SessionsAutomation,
		"sessions_automation")
	// The subagent lands in its own bucket so the partition holds.
	assert.Equal(t, 1, stats.Totals.SessionsSubagent, "sessions_subagent")
	assert.Equal(t, stats.Totals.SessionsAll,
		stats.Totals.SessionsHuman+stats.Totals.SessionsAutomation+
			stats.Totals.SessionsSubagent,
		"invariant: all == human + automation + subagent")

	// Distributions stay root-only: only the root session is in the
	// user-messages histogram, so its bucket counts sum to 1, not 2.
	gotN := 0
	for _, b := range stats.Distributions.UserMessages.ScopeAll.Buckets {
		gotN += b.Count
	}
	assert.Equal(t, 1, gotN,
		"user-messages distribution must exclude the subagent")

	// Duration distribution likewise root-only (subagent's 8 min absent).
	durN := 0
	for _, b := range stats.Distributions.DurationMinutes.ScopeAll.Buckets {
		durN += b.Count
	}
	assert.Equal(t, 1, durN,
		"duration distribution must exclude the subagent")

	// Agent portfolio all-session maps count the subagent so they
	// reconcile with the inclusive totals; the _human maps stay
	// root-only (a subagent is not human).
	ap := stats.AgentPortfolio
	assert.Equal(t, 2, ap.BySessions["claude"], "by_sessions counts subagent")
	assert.Equal(t, 25, ap.ByMessages["claude"], "by_messages counts subagent")
	assert.Equal(t, int64(1400), ap.ByTokens["claude"],
		"by_tokens counts subagent spend (1000 + 400)")
	assert.Equal(t, 1, ap.BySessionsHuman["claude"],
		"by_sessions_human stays root-only")
	assert.Equal(t, int64(1000), ap.ByTokensHuman["claude"],
		"by_tokens_human excludes the subagent")

	// Reconciliation: the all-session agent-portfolio sums must equal
	// the (subagent-inclusive) totals. These would have caught the
	// per-panel undercount.
	sumSessions, sumMessages := 0, 0
	for _, v := range ap.BySessions {
		sumSessions += v
	}
	for _, v := range ap.ByMessages {
		sumMessages += v
	}
	assert.Equal(t, stats.Totals.SessionsAll, sumSessions,
		"sum(by_sessions) must equal sessions_all")
	assert.Equal(t, stats.Totals.MessagesTotal, sumMessages,
		"sum(by_messages) must equal messages_total")
}

func Test_computeTotalsAndArchetypes_flagAuthority(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	// Short non-automated session — must count as human, bucket as "quick".
	insertSessionFixture(t, d, sessionFixture{
		id: "short-human", userMsgs: 1, startedAt: hoursAgo(1),
		isAutomated: false,
	})
	// Automated session — bucket as "automation" regardless of its
	// userMsgs shape. userMsgs=7 is chosen so that under the old
	// heuristic this row would have landed in "standard", making the
	// Archetypes.Quick == 1 assertion a real regression guard: old
	// code produces Quick=0, new code produces Quick=1 from the
	// short-human fixture.
	insertSessionFixture(t, d, sessionFixture{
		id: "auto", userMsgs: 7, startedAt: hoursAgo(1),
		isAutomated: true,
	})

	got, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "1d"})
	require.NoError(t, err, "GetSessionStats")
	require.Equal(t, 1, got.Totals.SessionsHuman, "SessionsHuman")
	require.Equal(t, 1, got.Totals.SessionsAutomation, "SessionsAutomation")
	require.Equal(t, 1, got.Archetypes.Quick, "Archetypes.Quick")
	require.Equal(t, 1, got.Archetypes.Automation, "Archetypes.Automation")
}

func TestGetSessionStats_FilterByAgent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertSessionFixture(t, d, sessionFixture{
		id: "c1", agent: "claude", userMsgs: 10,
		startedAt: hoursAgo(3),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "x1", agent: "codex", userMsgs: 10,
		startedAt: hoursAgo(3),
	})

	all, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats all")
	assert.Equal(t, 2, all.Totals.SessionsAll, "all agents")

	onlyClaude, err := d.GetSessionStats(
		ctx, StatsFilter{Since: "28d", Agent: "claude"},
	)
	require.NoError(t, err, "GetSessionStats claude")
	assert.Equal(t, 1, onlyClaude.Totals.SessionsAll, "agent=claude")
	assert.Equal(t, "claude", onlyClaude.Filters.Agent,
		"agent filter echoed")

	// Comma-separated agents with surrounding whitespace must match
	// every listed agent; the CSV values are trimmed before filtering.
	multi, err := d.GetSessionStats(
		ctx, StatsFilter{Since: "28d", Agent: "claude, codex"},
	)
	require.NoError(t, err, "GetSessionStats multi-agent")
	assert.Equal(t, 2, multi.Totals.SessionsAll,
		"comma-separated agents with whitespace match both")
}

func TestGetSessionStats_FilterByProject(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	for i, p := range []string{"alpha", "alpha", "beta", "gamma"} {
		insertSessionFixture(t, d, sessionFixture{
			id:        fmt.Sprintf("p%d", i),
			project:   p,
			userMsgs:  10,
			startedAt: hoursAgo(2),
		})
	}

	includeAlpha, err := d.GetSessionStats(ctx, StatsFilter{
		Since:           "28d",
		IncludeProjects: []string{"alpha"},
	})
	require.NoError(t, err, "include alpha")
	assert.Equal(t, 2, includeAlpha.Totals.SessionsAll,
		"include=alpha")

	excludeAlpha, err := d.GetSessionStats(ctx, StatsFilter{
		Since:           "28d",
		ExcludeProjects: []string{"alpha"},
	})
	require.NoError(t, err, "exclude alpha")
	assert.Equal(t, 2, excludeAlpha.Totals.SessionsAll,
		"exclude=alpha want 2 (beta + gamma)")
}

func TestWindowBounds(t *testing.T) {
	// Fixed reference time so the tests are deterministic.
	now := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)

	t.Run("until exceeds last full UTC day", func(t *testing.T) {
		_, _, _, err := windowBounds(StatsFilter{Until: "9999-12-31"}, now)
		require.ErrorContains(t, err, "until date must be before 9999-12-31")
	})

	t.Run("same UTC day", func(t *testing.T) {
		from, to, days, err := windowBounds(StatsFilter{Since: "2026-12-31", Until: "2026-12-31"}, now)
		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), from)
		assert.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), to)
		assert.Equal(t, 1, days)
	})

	t.Run("default 28d", func(t *testing.T) {
		from, to, days, err := windowBounds(StatsFilter{}, now)
		require.NoError(t, err, "windowBounds")
		assert.Equal(t, 28, days, "days: got")
		assert.True(t, to.Equal(now),
			"until: got %v want %v", to, now)
		wantFrom := now.Add(-28 * 24 * time.Hour)
		assert.True(t, from.Equal(wantFrom),
			"since: got %v want %v", from, wantFrom)
	})

	t.Run("Nd duration", func(t *testing.T) {
		_, _, days, err := windowBounds(
			StatsFilter{Since: "7d"}, now,
		)
		require.NoError(t, err, "windowBounds")
		assert.Equal(t, 7, days, "days: got")
	})

	t.Run("Nh duration", func(t *testing.T) {
		from, to, _, err := windowBounds(
			StatsFilter{Since: "48h"}, now,
		)
		require.NoError(t, err, "windowBounds")
		assert.Equal(t, 48*time.Hour, to.Sub(from), "span")
	})

	t.Run("bare date", func(t *testing.T) {
		from, _, _, err := windowBounds(
			StatsFilter{Since: "2026-04-01"}, now,
		)
		require.NoError(t, err, "windowBounds")
		assert.Equal(t, 2026, from.Year(),
			"since parsed: got %v want 2026-04-01", from)
		assert.Equal(t, time.April, from.Month(),
			"since parsed: got %v want 2026-04-01", from)
		assert.Equal(t, 1, from.Day(),
			"since parsed: got %v want 2026-04-01", from)
	})

	t.Run("invalid since", func(t *testing.T) {
		_, _, _, err := windowBounds(
			StatsFilter{Since: "bogus"}, now,
		)
		assert.Error(t, err, "expected error for invalid Since")
	})
}

func TestParseWindowPoint(t *testing.T) {
	now := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name             string
		in               string
		want             time.Time
		wantErrSubstring string
	}{
		{
			name: "Nd duration anchors at now", in: "7d",
			want: time.Date(2026, 4, 11, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "Nh duration", in: "48h",
			want: time.Date(2026, 4, 16, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "bare date is start of UTC day", in: "2026-04-01",
			want: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "RFC3339 UTC timestamp", in: "2026-04-01T12:30:00.123Z",
			want: time.Date(2026, 4, 1, 12, 30, 0, 123000000, time.UTC),
		},
		{
			name: "RFC3339 negative offset", in: "2026-04-01T00:00:00-05:00",
			want: time.Date(2026, 4, 1, 5, 0, 0, 0, time.UTC),
		},
		{
			name: "RFC3339 positive offset", in: "2026-04-01T00:00:00+09:30",
			want: time.Date(2026, 3, 31, 14, 30, 0, 0, time.UTC),
		},
		{
			name: "garbage is a hard error", in: "7x",
			wantErrSubstring: "expected Nd, Nh, YYYY-MM-DD, or RFC3339",
		},
		{
			name: "timestamp requires a timezone", in: "2026-04-01T00:00:00",
			wantErrSubstring: "expected Nd, Nh, YYYY-MM-DD, or RFC3339",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWindowPoint(tc.in, now)
			if tc.wantErrSubstring != "" {
				require.Error(t, err, "expected an error")
				assert.Contains(t, err.Error(), tc.wantErrSubstring)
				return
			}
			require.NoError(t, err)
			assert.True(t, got.Equal(tc.want), "got %v want %v", got, tc.want)
		})
	}
}

func TestGetSessionStats_WindowOffsets(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, fixture := range []sessionFixture{
		{id: "before", startedAt: "2026-03-08T04:59:59Z", userMsgs: 1},
		{id: "start", startedAt: "2026-03-08T05:00:00Z", userMsgs: 2},
		{id: "fraction", startedAt: "2026-03-08T05:00:00.25Z", userMsgs: 4},
		{id: "inside", startedAt: "2026-03-09T03:59:59Z", userMsgs: 9},
		{id: "end", startedAt: "2026-03-09T04:00:00Z", userMsgs: 32},
	} {
		insertSessionFixture(t, d, fixture)
	}

	// Local midnights span 23 hours when daylight saving time starts.
	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "2026-03-08T00:00:00-05:00",
		Until: "2026-03-09T00:00:00-04:00",
	})
	require.NoError(t, err)
	assert.Equal(t, StatsWindow{
		Since: "2026-03-08T05:00:00Z",
		Until: "2026-03-09T04:00:00Z",
		Days:  1,
	}, stats.Window)
	assert.Equal(t, 3, stats.Totals.SessionsAll)
	assert.Equal(t, 15, stats.Totals.UserMessagesTotal)
}

func TestGetSessionStats_Distributions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Seven sessions chosen to place rows in each interesting bucket
	// for duration and peak_context. is_automated drives the scope_human
	// filter: a,b,g → automation (isAutomated=true); c,d,e,f → human.
	// f is intentionally a short non-automated session: duration scope_human
	// includes it, while user_messages scope_human filters values below 2.
	// g is intentionally multi-turn automation so scope_human excludes it.
	fixtures := []struct {
		id             string
		userMsgs       int
		peakCtx        int
		durMin         float64
		toolCalls      int
		assistantTurns int
		isAutomated    bool
	}{
		{"a", 0, 2_000, 0.5, 0, 0, true},
		{"b", 1, 8_000, 0.9, 1, 1, true},
		{"c", 3, 25_000, 10.0, 6, 3, false},
		{"d", 10, 60_000, 25.0, 15, 10, false},
		{"e", 30, 150_000, 120.0, 30, 30, false},
		{"f", 1, 12_000, 3.0, 0, 0, false},
		{"g", 4, 75_000, 30.0, 0, 0, true},
	}
	for _, f := range fixtures {
		insertSessionFixture(t, d, sessionFixture{
			id:             f.id,
			agent:          "claude",
			userMsgs:       f.userMsgs,
			peakContext:    f.peakCtx,
			hasPeakContext: true,
			durationMin:    f.durMin,
			startedAt:      hoursAgo(10),
			totalToolCalls: f.toolCalls,
			assistantTurns: f.assistantTurns,
			isAutomated:    f.isAutomated,
		})
	}

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	// duration scope_all: 0.5→bucket0, 0.9→bucket0, 3→bucket1,
	// 10→bucket2, 25/30→bucket3, 120→bucket5 (top).
	gotAll := stats.Distributions.DurationMinutes.ScopeAll.Buckets
	wantCountsAll := []int{2, 1, 1, 2, 0, 1}
	require.Len(t, gotAll, len(wantCountsAll),
		"duration scope_all buckets")
	for i, w := range wantCountsAll {
		assert.Equal(t, w, gotAll[i].Count,
			"duration scope_all bucket %d", i)
	}
	// duration scope_human (c,d,e,f): bucket1=1, bucket2=1,
	// bucket3=1, bucket5=1.
	gotHuman := stats.Distributions.DurationMinutes.ScopeHuman.Buckets
	wantCountsHuman := []int{0, 1, 1, 1, 0, 1}
	require.Len(t, gotHuman, len(wantCountsHuman),
		"duration scope_human buckets")
	for i, w := range wantCountsHuman {
		assert.Equal(t, w, gotHuman[i].Count,
			"duration scope_human bucket %d", i)
	}

	// Means (arithmetic over included sessions).
	wantAllMean := (0.5 + 0.9 + 10 + 25 + 120 + 3 + 30) / 7.0
	gotAllMean := stats.Distributions.DurationMinutes.ScopeAll.Mean
	assert.InDelta(t, wantAllMean, gotAllMean, 0.01,
		"duration scope_all mean")
	wantHumanMean := (10.0 + 25.0 + 120.0 + 3.0) / 4.0
	gotHumanMean := stats.Distributions.DurationMinutes.ScopeHuman.Mean
	assert.InDelta(t, wantHumanMean, gotHumanMean, 0.01,
		"duration scope_human mean")

	// user_messages scope_all uses userMessagesEdgesAll
	// ([0,2),[2,6),[6,16),[16,31),[31,51),[51,inf)):
	// 0→0, 1→0, 3→1, 10→2, 30→3, 1→0, 4→1.
	gotUM := stats.Distributions.UserMessages.ScopeAll.Buckets
	wantUM := []int{3, 2, 1, 1, 0, 0}
	require.Len(t, gotUM, len(wantUM),
		"user_messages scope_all buckets")
	for i, w := range wantUM {
		assert.Equal(t, w, gotUM[i].Count,
			"user_messages scope_all bucket %d", i)
	}
	// user_messages scope_human uses userMessagesEdgesHuman (5 buckets,
	// dropping the automation band): 3→0, 10→1, 30→2. The short
	// non-automated session with userMsgs=1 is filtered out before
	// mean and bucket accumulation.
	gotUMH := stats.Distributions.UserMessages.ScopeHuman.Buckets
	wantUMH := []int{1, 1, 1, 0, 0}
	require.Len(t, gotUMH, len(wantUMH),
		"user_messages scope_human buckets")
	for i, w := range wantUMH {
		assert.Equal(t, w, gotUMH[i].Count,
			"user_messages scope_human bucket %d", i)
	}
	assert.InDelta(t, (3.0+10.0+30.0)/3.0,
		stats.Distributions.UserMessages.ScopeHuman.Mean, 0.01,
		"user_messages scope_human mean filters values below 2")

	// peak_context scope_all: 2k/8k→0, 12k/25k→1,
	// 60k/75k→2, 150k→4.
	gotPCAll := stats.Distributions.PeakContextTokens.ScopeAll.Buckets
	wantPCAll := []int{2, 2, 2, 0, 1, 0}
	for i, w := range wantPCAll {
		assert.Equal(t, w, gotPCAll[i].Count,
			"peak_context scope_all bucket %d", i)
	}
	// peak_context scope_human (c,d,e,f): 12k/25k→1,
	// 60k→2, 150k→4.
	gotPC := stats.Distributions.PeakContextTokens.ScopeHuman.Buckets
	assert.Equal(t, 2, gotPC[1].Count,
		"peak_context scope_human: %+v", gotPC)
	assert.Equal(t, 1, gotPC[2].Count,
		"peak_context scope_human: %+v", gotPC)
	assert.Equal(t, 1, gotPC[4].Count,
		"peak_context scope_human: %+v", gotPC)
	assert.False(t, stats.Distributions.PeakContextTokens.ClaudeOnly,
		"peak_context.claude_only is always false since #646")
	assert.Equal(t, 0,
		stats.Distributions.PeakContextTokens.NullCount,
		"peak_context.null_count")

	// tools_per_turn: a skipped (assistantTurns==0),
	// b=1/1=1, c=6/3=2, d=15/10=1.5, e=30/30=1.
	// toolsPerTurnEdges = [0,1,2,4,7,11,+Inf].
	gotTPT := stats.Distributions.ToolsPerTurn.ScopeAll.Buckets
	wantTPT := []int{0, 3, 1, 0, 0, 0}
	require.Len(t, gotTPT, len(wantTPT),
		"tools_per_turn scope_all buckets")
	for i, w := range wantTPT {
		assert.Equal(t, w, gotTPT[i].Count,
			"tools_per_turn scope_all bucket %d", i)
	}
}

func TestGetSessionStats_Distributions_NullPeakContext(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// One Claude session lacks peak-context data; it must land in
	// NullCount rather than any peak_context bucket (including bucket 0).
	insertSessionFixture(t, d, sessionFixture{
		id: "np1", agent: "claude", userMsgs: 5,
		startedAt:   hoursAgo(5),
		durationMin: 3.0,
		// peakContext left at zero value AND hasPeakContext=false
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "wp1", agent: "claude", userMsgs: 5,
		startedAt:      hoursAgo(5),
		durationMin:    3.0,
		peakContext:    20_000,
		hasPeakContext: true,
	})
	// Session from an agent that never reports peak context in this
	// window must NOT increment NullCount: such agents are outside the
	// metric entirely, only data-less rows of peak-context-reporting
	// agents tally as null (#646).
	insertSessionFixture(t, d, sessionFixture{
		id: "cx1", agent: "codex", userMsgs: 5,
		startedAt:   hoursAgo(5),
		durationMin: 3.0,
		// hasPeakContext left at false
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	pc := stats.Distributions.PeakContextTokens
	assert.Equal(t, 1, pc.NullCount,
		"null_count want 1 (only np1; codex cx1 must not count)")
	total := 0
	for _, b := range pc.ScopeAll.Buckets {
		total += b.Count
	}
	assert.Equal(t, 1, total,
		"scope_all bucket total want 1 "+
			"(the one Claude session with hasPeakContext=true)")
}

func TestGetSessionStats_Distributions_PeakContextNonClaude(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Regression for #646: hermes (and kimi/forge/zed) sessions carry
	// peak_context_tokens, but the distribution only counted rows with
	// agent == "claude" — an agent-filtered stats run reported all-zero
	// buckets despite has_peak_context_tokens being true on every row.
	insertSessionFixture(t, d, sessionFixture{
		id: "h1", agent: "hermes", userMsgs: 5,
		startedAt:      hoursAgo(5),
		durationMin:    3.0,
		peakContext:    25_000,
		hasPeakContext: true,
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "h2", agent: "hermes", userMsgs: 5,
		startedAt:      hoursAgo(5),
		durationMin:    3.0,
		peakContext:    120_000,
		hasPeakContext: true,
	})
	// A hermes row without the data lands in NullCount, because hermes
	// demonstrably reports the metric in this window.
	insertSessionFixture(t, d, sessionFixture{
		id: "h3", agent: "hermes", userMsgs: 5,
		startedAt:   hoursAgo(5),
		durationMin: 3.0,
		// hasPeakContext left at false
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d", Agent: "hermes"})
	require.NoError(t, err, "GetSessionStats")

	pc := stats.Distributions.PeakContextTokens
	total := 0
	for _, b := range pc.ScopeAll.Buckets {
		total += b.Count
	}
	assert.Equal(t, 2, total,
		"scope_all bucket total want 2 (both hermes rows with data): %+v",
		pc.ScopeAll.Buckets)
	// peakContextEdges: 25k → [10k,50k) bucket 1; 120k → [100k,150k) bucket 3.
	assert.Equal(t, 1, pc.ScopeAll.Buckets[1].Count,
		"25k hermes session in bucket 1: %+v", pc.ScopeAll.Buckets)
	assert.Equal(t, 1, pc.ScopeAll.Buckets[3].Count,
		"120k hermes session in bucket 3: %+v", pc.ScopeAll.Buckets)
	assert.InDelta(t, (25_000.0+120_000.0)/2.0, pc.ScopeAll.Mean, 0.01,
		"scope_all mean over the two hermes rows with data")
	assert.Equal(t, 1, pc.NullCount,
		"null_count want 1 (h3: hermes reports the metric, h3 lacks it)")
	assert.False(t, pc.ClaudeOnly, "claude_only must be false")
}

// seedVelocityMessages inserts len(offsetsSec) messages for sessionID,
// alternating user/assistant starting at role[0], with timestamps at
// startedAt+offsetsSec[i]. Used by velocity tests that need precise
// intervals between adjacent messages. Returns nothing; panics via t
// on any insert error.
func seedVelocityMessages(
	t *testing.T, d *Analytics, sessionID, startedAt string,
	offsetsSec []int,
) {
	t.Helper()
	start, err := time.Parse(time.RFC3339, startedAt)
	require.NoError(t, err,
		"seedVelocityMessages %s: parse startedAt %q",
		sessionID, startedAt)
	msgs := make([]db.Message, 0, len(offsetsSec))
	for i, off := range offsetsSec {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		ts := start.Add(time.Duration(off) * time.Second).
			UTC().Format(time.RFC3339)
		msgs = append(msgs, db.Message{
			SessionID:     sessionID,
			Ordinal:       i,
			Role:          role,
			Content:       fmt.Sprintf("m%d", i),
			ContentLength: 5,
			Timestamp:     ts,
		})
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seedVelocityMessages %s: InsertMessages", sessionID)
}

func TestGetSessionStats_Velocity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Two sessions with carefully chosen per-message gaps so the
	// expected percentile/mean/hourly values are determined.
	//
	// Session v1: 6 msgs at offsets 0,10,20,25,35,50 (seconds).
	//   Turn cycles (user→assistant): 10, 5, 15.
	//   First response: 10.
	//   Adjacent gaps: 10,10,5,10,15 = 50s active.
	// Session v2: 4 msgs at offsets 0,30,60,80.
	//   Turn cycles: 30, 20.
	//   First response: 30.
	//   Adjacent gaps: 30,30,20 = 80s active.
	//
	// Combined: turn cycles=[5,10,15,20,30], first responses=[10,30],
	// active seconds=130, messages=10.
	start := time.Now().UTC().Add(-5 * time.Hour).
		Format(time.RFC3339)

	insertSessionFixture(t, d, sessionFixture{
		id: "v1", agent: "claude", userMsgs: 3,
		messageCount: 6, startedAt: start,
	})
	seedVelocityMessages(t, d, "v1", start,
		[]int{0, 10, 20, 25, 35, 50})

	insertSessionFixture(t, d, sessionFixture{
		id: "v2", agent: "claude", userMsgs: 2,
		messageCount: 4, startedAt: start,
	})
	seedVelocityMessages(t, d, "v2", start,
		[]int{0, 30, 60, 80})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	// Turn cycle seconds, sorted = [5,10,15,20,30].
	// PercentileFloat: P50 idx=int(5*0.5)=2 → 15, P90 idx=4 → 30.
	// Mean = (5+10+15+20+30)/5 = 16.
	tc := stats.Velocity.TurnCycleSeconds
	assert.InDelta(t, 15.0, tc.P50, 0, "TurnCycleSeconds.P50")
	assert.InDelta(t, 30.0, tc.P90, 0, "TurnCycleSeconds.P90")
	assert.InDelta(t, 16.0, tc.Mean, 0.001,
		"TurnCycleSeconds.Mean")

	// First response seconds, sorted = [10,30].
	// PercentileFloat: P50 idx=int(2*0.5)=1 → 30, P90 idx=1 → 30.
	// Mean = (10+30)/2 = 20.
	fr := stats.Velocity.FirstResponseSeconds
	assert.InDelta(t, 30.0, fr.P50, 0, "FirstResponseSeconds.P50")
	assert.InDelta(t, 30.0, fr.P90, 0, "FirstResponseSeconds.P90")
	assert.InDelta(t, 20.0, fr.Mean, 0.001,
		"FirstResponseSeconds.Mean")

	// MessagesPerActiveHour: active seconds=130, messages=10.
	// activeMinutes = 130/60, per-hour = 10 / (activeMinutes/60)
	//               = 10 * 60 / (130/60) = 36000/130 ≈ 276.923.
	want := 36000.0 / 130.0
	assert.InDelta(t, want, stats.Velocity.MessagesPerActiveHour,
		0.01, "MessagesPerActiveHour")
}

// Empty case: no sessions at all. The velocity accumulator stays zeroed
// and every output field must read as 0 rather than NaN / unset.
func TestGetSessionStats_Velocity_Empty(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	tc := stats.Velocity.TurnCycleSeconds
	assert.InDelta(t, 0.0, tc.P50, 0, "TurnCycleSeconds.P50 want zero: %+v", tc)
	assert.InDelta(t, 0.0, tc.P90, 0, "TurnCycleSeconds.P90 want zero: %+v", tc)
	assert.InDelta(t, 0.0, tc.Mean, 0, "TurnCycleSeconds.Mean want zero: %+v", tc)
	fr := stats.Velocity.FirstResponseSeconds
	assert.InDelta(t, 0.0, fr.P50, 0, "FirstResponseSeconds.P50 want zero: %+v", fr)
	assert.InDelta(t, 0.0, fr.P90, 0, "FirstResponseSeconds.P90 want zero: %+v", fr)
	assert.InDelta(t, 0.0, fr.Mean, 0, "FirstResponseSeconds.Mean want zero: %+v", fr)
	assert.InDelta(t, 0.0, stats.Velocity.MessagesPerActiveHour, 0,
		"MessagesPerActiveHour")
}

// Single session with one user→assistant turn. One sample point feeds
// both the turn-cycle and first-response series, so P50 / P90 / Mean
// must all collapse to the same value.
func TestGetSessionStats_Velocity_SingleTurn(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// 2 msgs at offsets 0,60 (seconds): user→assistant delta = 60s.
	// Adjacent gap = 60s → activeMinutes = 1, totalMsgs = 2,
	// MessagesPerActiveHour = 2 / (1/60) = 120.
	start := time.Now().UTC().Add(-3 * time.Hour).
		Format(time.RFC3339)
	insertSessionFixture(t, d, sessionFixture{
		id: "s1", agent: "claude", userMsgs: 1,
		messageCount: 2, startedAt: start,
	})
	seedVelocityMessages(t, d, "s1", start, []int{0, 60})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	tc := stats.Velocity.TurnCycleSeconds
	assert.InDelta(t, 60.0, tc.P50, 0, "TurnCycleSeconds.P50")
	assert.InDelta(t, 60.0, tc.P90, 0, "TurnCycleSeconds.P90")
	assert.InDelta(t, 60.0, tc.Mean, 0.001,
		"TurnCycleSeconds.Mean")
	fr := stats.Velocity.FirstResponseSeconds
	assert.InDelta(t, 60.0, fr.P50, 0, "FirstResponseSeconds.P50")
	assert.InDelta(t, 60.0, fr.P90, 0, "FirstResponseSeconds.P90")
	assert.InDelta(t, 60.0, fr.Mean, 0.001,
		"FirstResponseSeconds.Mean")
	assert.Greater(t, stats.Velocity.MessagesPerActiveHour, 0.0,
		"MessagesPerActiveHour want > 0")
	want := 120.0
	assert.InDelta(t, want, stats.Velocity.MessagesPerActiveHour,
		0.001, "MessagesPerActiveHour")
}

// Zero-active-minutes boundary: two messages share a timestamp so the
// only adjacent gap is 0 (failing the gap > 0 guard). activeMinutes
// stays 0, totalMsgs is never bumped, and MessagesPerActiveHour must
// remain 0 even though the session survived the len(msgs) >= 2 filter.
func TestGetSessionStats_Velocity_ZeroActive(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	start := time.Now().UTC().Add(-2 * time.Hour).
		Format(time.RFC3339)
	insertSessionFixture(t, d, sessionFixture{
		id: "z1", agent: "claude", userMsgs: 1,
		messageCount: 2, startedAt: start,
	})
	seedVelocityMessages(t, d, "z1", start, []int{0, 0})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	assert.InDelta(t, 0.0, stats.Velocity.MessagesPerActiveHour, 0,
		"MessagesPerActiveHour")
}

func TestGetSessionStats_ToolMixAndModelMix(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Session tm1: 4 tool_calls across 3 categories (Bash×2, Edit, Read).
	insertSessionFixture(t, d, sessionFixture{
		id: "tm1", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(4),
	})
	seedToolCallsByCategory(t, d, "tm1",
		[]string{"Bash", "Bash", "Edit", "Read"})

	// Session tm2: 2 tool_calls (Grep, Bash).
	insertSessionFixture(t, d, sessionFixture{
		id: "tm2", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(3),
	})
	seedToolCallsByCategory(t, d, "tm2",
		[]string{"Grep", "Bash"})

	// Session mm1: 2 claude-opus-4-7 assistant messages (1000 + 2000).
	insertSessionFixture(t, d, sessionFixture{
		id: "mm1", agent: "claude", userMsgs: 2,
		startedAt: hoursAgo(2),
	})
	seedModelMessages(t, d, "mm1", 1, []struct {
		model  string
		tokens int
	}{
		{"claude-opus-4-7", 1000},
		{"claude-opus-4-7", 2000},
	})

	// Session mm2: 1 claude-sonnet-4-6 assistant message (500 tokens).
	insertSessionFixture(t, d, sessionFixture{
		id: "mm2", agent: "claude", userMsgs: 2,
		startedAt: hoursAgo(2),
	})
	seedModelMessages(t, d, "mm2", 1, []struct {
		model  string
		tokens int
	}{
		{"claude-sonnet-4-6", 500},
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	wantCats := map[string]int{
		"Bash": 3,
		"Edit": 1,
		"Read": 1,
		"Grep": 1,
	}
	gotCats := stats.ToolMix.ByCategory
	assert.Len(t, gotCats, len(wantCats),
		"ToolMix.ByCategory len (got=%v)", gotCats)
	for cat, want := range wantCats {
		assert.Equal(t, want, gotCats[cat],
			"ToolMix.ByCategory[%q]", cat)
	}
	assert.Equal(t, 6, stats.ToolMix.TotalCalls, "ToolMix.TotalCalls")

	wantTokens := map[string]int64{
		"claude-opus-4-7":   3000,
		"claude-sonnet-4-6": 500,
	}
	gotTokens := stats.ModelMix.ByTokens
	assert.Len(t, gotTokens, len(wantTokens),
		"ModelMix.ByTokens len (got=%v)", gotTokens)
	for model, want := range wantTokens {
		assert.Equal(t, want, gotTokens[model],
			"ModelMix.ByTokens[%q]", model)
	}
}

// Window and agent filters must gate both mixes: tool_calls and
// messages attached to sessions outside the window or not matching
// the agent filter must not appear in ToolMix or ModelMix.
func TestGetSessionStats_ToolMixAndModelMix_Filters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// In-window claude session: should contribute to both mixes.
	// seedToolCallsByCategory uses ordinals 1..2; seedModelMessages
	// starts at 3 to avoid the UNIQUE(session_id, ordinal) collision.
	insertSessionFixture(t, d, sessionFixture{
		id: "in1", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedToolCallsByCategory(t, d, "in1", []string{"Bash", "Read"})
	seedModelMessages(t, d, "in1", 3, []struct {
		model  string
		tokens int
	}{
		{"claude-opus-4-7", 800},
	})

	// Out-of-window session (50 days old): must be excluded entirely.
	oldStart := time.Now().UTC().Add(-50 * 24 * time.Hour).
		Format(time.RFC3339)
	insertSessionFixture(t, d, sessionFixture{
		id: "old1", agent: "claude", userMsgs: 3,
		startedAt: oldStart,
	})
	seedToolCallsByCategory(t, d, "old1", []string{"Edit", "Edit"})
	seedModelMessages(t, d, "old1", 3, []struct {
		model  string
		tokens int
	}{
		{"claude-opus-4-7", 9000},
	})

	// Wrong-agent session inside the window: excluded by Agent=claude.
	insertSessionFixture(t, d, sessionFixture{
		id: "cx1", agent: "codex", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedToolCallsByCategory(t, d, "cx1", []string{"Grep"})
	seedModelMessages(t, d, "cx1", 2, []struct {
		model  string
		tokens int
	}{
		{"codex-gpt-5", 7000},
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{
		Since: "28d", Agent: "claude",
	})
	require.NoError(t, err, "GetSessionStats")

	// Only in1's 2 tool_calls survive.
	assert.Equal(t, 2, stats.ToolMix.TotalCalls, "ToolMix.TotalCalls")
	assert.Equal(t, 1, stats.ToolMix.ByCategory["Bash"],
		"ToolMix.ByCategory: want Bash=1 Read=1, got %v",
		stats.ToolMix.ByCategory)
	assert.Equal(t, 1, stats.ToolMix.ByCategory["Read"],
		"ToolMix.ByCategory: want Bash=1 Read=1, got %v",
		stats.ToolMix.ByCategory)
	assert.Equal(t, 0, stats.ToolMix.ByCategory["Edit"],
		"out-of-window Edit leaked")
	assert.Equal(t, 0, stats.ToolMix.ByCategory["Grep"],
		"wrong-agent Grep leaked")

	// Only in1's 800 tokens survive.
	assert.Equal(t, int64(800),
		stats.ModelMix.ByTokens["claude-opus-4-7"],
		"ModelMix.ByTokens[claude-opus-4-7]")
	assert.NotContains(t, stats.ModelMix.ByTokens, "codex-gpt-5",
		"wrong-agent model leaked")
}

// Empty-window case: no sessions → both mixes must serialize as empty
// maps (not nil) so the JSON output keeps stable keys.
func TestGetSessionStats_ToolMixAndModelMix_Empty(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	assert.NotNil(t, stats.ToolMix.ByCategory,
		"ToolMix.ByCategory: want non-nil map")
	assert.Equal(t, 0, stats.ToolMix.TotalCalls,
		"ToolMix.TotalCalls")
	assert.NotNil(t, stats.ModelMix.ByTokens,
		"ModelMix.ByTokens: want non-nil map")
}

// AgentPortfolio aggregates session, message, and output-token counts
// per agent across the window. Primary names the agent with the most
// sessions, with alphabetical tie-breaking for determinism.
func TestGetSessionStats_AgentPortfolio(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// 3 claude sessions: messages 5,7,10 → 22; tokens 100,200,300 → 600.
	claude := []struct {
		id     string
		msgs   int
		tokens int
	}{
		{"cl1", 5, 100},
		{"cl2", 7, 200},
		{"cl3", 10, 300},
	}
	for _, c := range claude {
		insertSessionFixture(t, d, sessionFixture{
			id: c.id, agent: "claude", userMsgs: 3,
			messageCount:   c.msgs,
			totalOutputTok: c.tokens,
			startedAt:      hoursAgo(5),
		})
	}
	// 2 codex sessions: messages 3,6 → 9; tokens 50,100 → 150.
	codex := []struct {
		id     string
		msgs   int
		tokens int
	}{
		{"cx1", 3, 50},
		{"cx2", 6, 100},
	}
	for _, c := range codex {
		insertSessionFixture(t, d, sessionFixture{
			id: c.id, agent: "codex", userMsgs: 3,
			messageCount:   c.msgs,
			totalOutputTok: c.tokens,
			startedAt:      hoursAgo(5),
		})
	}
	// 1 cursor session: messages 4; tokens 80.
	insertSessionFixture(t, d, sessionFixture{
		id: "cu1", agent: "cursor", userMsgs: 3,
		messageCount:   4,
		totalOutputTok: 80,
		startedAt:      hoursAgo(5),
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	ap := stats.AgentPortfolio
	wantSessions := map[string]int{"claude": 3, "codex": 2, "cursor": 1}
	assert.Len(t, ap.BySessions, len(wantSessions),
		"BySessions len (got=%v)", ap.BySessions)
	for k, v := range wantSessions {
		assert.Equal(t, v, ap.BySessions[k],
			"BySessions[%q]", k)
	}

	wantMessages := map[string]int{"claude": 22, "codex": 9, "cursor": 4}
	for k, v := range wantMessages {
		assert.Equal(t, v, ap.ByMessages[k],
			"ByMessages[%q]", k)
	}

	wantTokens := map[string]int64{"claude": 600, "codex": 150, "cursor": 80}
	for k, v := range wantTokens {
		assert.Equal(t, v, ap.ByTokens[k],
			"ByTokens[%q]", k)
	}

	assert.Equal(t, "claude", ap.Primary, "Primary")
}

// Tie-break: two agents at equal session counts must resolve to the
// lexicographically smallest agent name. claude vs codex both at 2 →
// claude wins because "claude" < "codex".
func TestGetSessionStats_AgentPortfolio_TieBreak(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	for _, id := range []string{"cl1", "cl2"} {
		insertSessionFixture(t, d, sessionFixture{
			id: id, agent: "claude", userMsgs: 3,
			messageCount: 4, totalOutputTok: 100,
			startedAt: hoursAgo(5),
		})
	}
	for _, id := range []string{"cx1", "cx2"} {
		insertSessionFixture(t, d, sessionFixture{
			id: id, agent: "codex", userMsgs: 3,
			messageCount: 4, totalOutputTok: 100,
			startedAt: hoursAgo(5),
		})
	}
	insertSessionFixture(t, d, sessionFixture{
		id: "cu1", agent: "cursor", userMsgs: 3,
		messageCount: 4, totalOutputTok: 100,
		startedAt: hoursAgo(5),
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	require.Equal(t, 2, stats.AgentPortfolio.BySessions["claude"],
		"precondition: claude/codex must tie at 2 (got %v)",
		stats.AgentPortfolio.BySessions)
	require.Equal(t, 2, stats.AgentPortfolio.BySessions["codex"],
		"precondition: claude/codex must tie at 2 (got %v)",
		stats.AgentPortfolio.BySessions)
	assert.Equal(t, "claude", stats.AgentPortfolio.Primary,
		"Primary under tie want claude (alphabetical tie-break)")
}

// Empty-window case: AgentPortfolio maps must be non-nil (JSON encodes
// {} not null) and Primary must be empty without crashing.
func TestGetSessionStats_AgentPortfolio_Empty(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	ap := stats.AgentPortfolio
	assert.NotNil(t, ap.BySessions,
		"BySessions: want non-nil map")
	assert.NotNil(t, ap.ByMessages,
		"ByMessages: want non-nil map")
	assert.NotNil(t, ap.ByTokens,
		"ByTokens: want non-nil map")
	assert.NotNil(t, ap.BySessionsHuman,
		"BySessionsHuman: want non-nil map")
	assert.NotNil(t, ap.ByMessagesHuman,
		"ByMessagesHuman: want non-nil map")
	assert.NotNil(t, ap.ByTokensHuman,
		"ByTokensHuman: want non-nil map")
	assert.Empty(t, ap.BySessions,
		"empty window: got non-empty maps %+v", ap)
	assert.Empty(t, ap.ByMessages,
		"empty window: got non-empty maps %+v", ap)
	assert.Empty(t, ap.ByTokens,
		"empty window: got non-empty maps %+v", ap)
	assert.Empty(t, ap.BySessionsHuman,
		"empty window: got non-empty human maps %+v", ap)
	assert.Empty(t, ap.ByMessagesHuman,
		"empty window: got non-empty human maps %+v", ap)
	assert.Empty(t, ap.ByTokensHuman,
		"empty window: got non-empty human maps %+v", ap)
	assert.Empty(t, ap.Primary, "Primary")
	assert.Empty(t, ap.PrimaryHuman, "PrimaryHuman")
}

func Test_computeAgentPortfolio_humanScoped(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "claude-human", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(1), totalOutputTok: 100,
		isAutomated: false,
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "codex-auto", agent: "codex", userMsgs: 1,
		startedAt: hoursAgo(1), totalOutputTok: 50,
		isAutomated: true,
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "gemini-auto", agent: "gemini", userMsgs: 1,
		startedAt: hoursAgo(1), totalOutputTok: 25,
		isAutomated: true,
	})

	got, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "1d"})
	require.NoError(t, err, "GetSessionStats")
	ap := got.AgentPortfolio

	// All-sessions view: every agent present.
	require.Equal(t, 1, ap.BySessions["claude"],
		"BySessions = %v, want claude=1,codex=1,gemini=1", ap.BySessions)
	require.Equal(t, 1, ap.BySessions["codex"],
		"BySessions = %v, want claude=1,codex=1,gemini=1", ap.BySessions)
	require.Equal(t, 1, ap.BySessions["gemini"],
		"BySessions = %v, want claude=1,codex=1,gemini=1", ap.BySessions)
	// primary ties on count; lexicographic min wins → claude.
	require.Equal(t, "claude", ap.Primary, "Primary")

	// Human-scoped view: only claude.
	require.NotContains(t, ap.BySessionsHuman, "codex",
		"BySessionsHuman must exclude codex: %v",
		ap.BySessionsHuman)
	require.NotContains(t, ap.BySessionsHuman, "gemini",
		"BySessionsHuman must exclude gemini: %v",
		ap.BySessionsHuman)
	require.Equal(t, 1, ap.BySessionsHuman["claude"], "BySessionsHuman[claude]")
	require.Equal(t, int64(100), ap.ByTokensHuman["claude"], "ByTokensHuman[claude]")
	require.Equal(t, "claude", ap.PrimaryHuman, "PrimaryHuman")
}

// cacheTokenBreakdown names the four token dimensions the cache
// economics section reads per assistant message.
type cacheTokenBreakdown struct {
	input         int
	output        int
	cacheCreation int
	cacheRead     int
}

// seedCacheEconomicsMessage inserts one assistant message whose
// token_usage JSON carries a full input/output/cache_* breakdown.
// The helper lives next to seedModelMessages so cache-economics tests
// can set the four cache-dimension counts directly without teaching
// seedModelMessages about fields it doesn't use.
func seedCacheEconomicsMessage(
	t *testing.T, d *Analytics, sessionID string, ordinal int,
	model string, b cacheTokenBreakdown,
) {
	t.Helper()
	payload := fmt.Sprintf(
		`{"input_tokens":%d,"output_tokens":%d,`+
			`"cache_creation_input_tokens":%d,`+
			`"cache_read_input_tokens":%d}`,
		b.input, b.output, b.cacheCreation, b.cacheRead,
	)
	m := coretest.AsstMsg(sessionID, ordinal, "reply")
	m.Timestamp = ""
	m.Model = model
	m.OutputTokens = b.output
	m.HasOutputTokens = true
	m.TokenUsage = jsontext.Value(payload)
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{m}),
		"seedCacheEconomicsMessage %s ord=%d", sessionID, ordinal)
}

// TestGetSessionStats_CacheEconomics exercises the cache-economics
// computation end-to-end: three Claude sessions with known token
// mixes across two models, a Codex session that contributes to the
// ratio and dollars like any other agent, and a Pi session without
// per-message token usage that contributes nothing. The test locks the
// weighted-mean overall rule, the bucket assignment, and the two
// dollar calculations against hand-computed values.
func TestGetSessionStats_CacheEconomics(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "claude-opus-4-7",
			InputPerMTok:         money.MustParseDollars("15.0"),
			OutputPerMTok:        money.MustParseDollars("75.0"),
			CacheCreationPerMTok: money.MustParseDollars("18.75"),
			CacheReadPerMTok:     money.MustParseDollars("1.5"),
		},
		{
			ModelPattern:         "claude-sonnet-4-6",
			InputPerMTok:         money.MustParseDollars("3.0"),
			OutputPerMTok:        money.MustParseDollars("15.0"),
			CacheCreationPerMTok: money.MustParseDollars("3.75"),
			CacheReadPerMTok:     money.MustParseDollars("0.3"),
		},
		{
			ModelPattern:     "gpt-5",
			InputPerMTok:     money.MustParseDollars("1.25"),
			OutputPerMTok:    money.MustParseDollars("10.0"),
			CacheReadPerMTok: money.MustParseDollars("0.125"),
		},
	}), "UpsertModelPricing")

	// ce1 (opus): ratio = 9000 / (1000+9000+100) = 9000/10100 ≈ 0.8911
	// → cacheHitRatioEdges bucket 3 ([0.75, 0.95)).
	insertSessionFixture(t, d, sessionFixture{
		id: "ce1", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(5),
	})
	seedCacheEconomicsMessage(t, d, "ce1", 1, "claude-opus-4-7",
		cacheTokenBreakdown{
			input: 1000, output: 500,
			cacheCreation: 100, cacheRead: 9000,
		})

	// ce2 (sonnet): ratio = 3000/(500+3000+50) = 3000/3550 ≈ 0.8451
	// → bucket 3.
	insertSessionFixture(t, d, sessionFixture{
		id: "ce2", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(4),
	})
	seedCacheEconomicsMessage(t, d, "ce2", 1, "claude-sonnet-4-6",
		cacheTokenBreakdown{
			input: 500, output: 200,
			cacheCreation: 50, cacheRead: 3000,
		})

	// ce3 (opus): ratio = 100/(100+100+0) = 0.5
	// → bucket 2 ([0.5, 0.75)).
	insertSessionFixture(t, d, sessionFixture{
		id: "ce3", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(3),
	})
	seedCacheEconomicsMessage(t, d, "ce3", 1, "claude-opus-4-7",
		cacheTokenBreakdown{
			input: 100, output: 50,
			cacheCreation: 0, cacheRead: 100,
		})

	// cx1 (codex, gpt-5): every agent counts, so its tokens join the
	// ratio and dollars. ratio = 3000/(1000+3000) = 0.75 → bucket 3.
	insertSessionFixture(t, d, sessionFixture{
		id: "cx1", agent: "codex", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedCacheEconomicsMessage(t, d, "cx1", 1, "gpt-5",
		cacheTokenBreakdown{
			input: 1000, output: 100,
			cacheCreation: 0, cacheRead: 3000,
		})

	// A session without per-message token usage contributes nothing.
	insertSessionFixture(t, d, sessionFixture{
		id: "pi1", agent: "pi", userMsgs: 3,
		startedAt: hoursAgo(1),
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")

	ce := stats.CacheEconomics
	require.NotNil(t, ce, "CacheEconomics: want populated")
	assert.False(t, ce.ClaudeOnly, "ClaudeOnly")

	// Overall = sum(cache_read) / sum(denominator) (weighted mean).
	// = (9000 + 3000 + 100 + 3000) / (10100 + 3550 + 200 + 4000)
	// = 15100 / 17850 ≈ 0.845938.
	wantOverall := 15100.0 / 17850.0
	assert.InDelta(t, wantOverall, ce.CacheHitRatio.Overall, 1e-6,
		"CacheHitRatio.Overall")

	wantBuckets := []int{0, 0, 1, 3, 0}
	require.Len(t, ce.CacheHitRatio.Buckets, len(wantBuckets),
		"CacheHitRatio.Buckets")
	for i, w := range wantBuckets {
		assert.Equal(t, w, ce.CacheHitRatio.Buckets[i].Count,
			"CacheHitRatio.Buckets[%d]", i)
	}

	// Per-message cost (rates in $/MTok, so divide by 1e6):
	//   ce1 opus = (1000*15 + 500*75 + 100*18.75 + 9000*1.5)/1e6
	//           = (15000 + 37500 + 1875 + 13500)/1e6 = 0.067875
	//   ce2 sonn = (500*3 + 200*15 + 50*3.75 + 3000*0.3)/1e6
	//           = (1500 + 3000 + 187.5 + 900)/1e6 = 0.0055875
	//   ce3 opus = (100*15 + 50*75 + 0 + 100*1.5)/1e6
	//           = (1500 + 3750 + 150)/1e6 = 0.0054
	//   cx1 gpt5 = (1000*1.25 + 100*10 + 3000*0.125)/1e6
	//           = (1250 + 1000 + 375)/1e6 = 0.002625
	wantSpent := money.MustParseDollars("0.081488")
	assert.Equal(t, wantSpent, ce.DollarsSpent, "DollarsSpent")

	// The saving reprices cache tokens at the input rate, the way
	// GetDailyUsage computes it, rounded per message: each cache_read
	// token saves (input - cache_read) and each cache_creation token
	// saves (input - cache_creation), which is negative here.
	//   ce1 opus = (9000*(15-1.5) + 100*(15-18.75))/1e6
	//           = (121500 - 375)/1e6 = 0.121125
	//   ce2 sonn = (3000*(3-0.3) + 50*(3-3.75))/1e6
	//           = (8100 - 37.5)/1e6 = 0.0080625 -> 0.008063
	//   ce3 opus = 100*(15-1.5)/1e6 = 0.00135
	//   cx1 gpt5 = 3000*(1.25-0.125)/1e6 = 0.003375
	assert.Equal(t, money.MustParseDollars("0.133913"),
		ce.DollarsSavedVsUncached, "DollarsSavedVsUncached")
}

func TestGetSessionStats_CacheEconomicsOneHour(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{id: "session", agent: "claude", startedAt: "2026-06-16T10:00:00Z", userMsgs: 2})
	require.NoError(t, d.InsertMessages(t.Context(), statsFactMessages("session", 30)))
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "test-model", InputPerMTok: money.MustParseDollars("1"), OutputPerMTok: money.MustParseDollars("2"), CacheCreationPerMTok: money.MustParseDollars("1.25"), CacheCreation1hPerMTok: money.MustParseDollars("2"), CacheReadPerMTok: money.MustParseDollars(".1")}}))
	got, err := d.GetSessionStats(t.Context(), factsFilter)
	require.NoError(t, err)
	require.NotNil(t, got.CacheEconomics)
	assert.Equal(t, int64(206), got.CacheEconomics.DollarsSpent.Microdollars)
	// GetDailyUsage rounds the saving per message, so the stats figure
	// must land on the same microdollar.
	daily, err := d.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2026-06-01", To: "2026-06-30", Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, daily.Totals.TotalCost, got.CacheEconomics.DollarsSpent)
	assert.Equal(t, daily.Totals.CacheSavings, got.CacheEconomics.DollarsSavedVsUncached)
	assert.Equal(t, int64(55), got.CacheEconomics.DollarsSavedVsUncached.Microdollars)
}

func TestGetSessionStats_CacheEconomicsUsesHistoricalRates(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "gpt-5.6-luna",
		InputPerMTok:         money.MustParseDollars("9"),
		OutputPerMTok:        money.MustParseDollars("9"),
		CacheCreationPerMTok: money.MustParseDollars("9"),
		CacheReadPerMTok:     money.MustParseDollars("9"),
	}}), "UpsertModelPricing")

	for i, fixture := range []struct {
		id        string
		timestamp string
	}{
		{id: "luna-before", timestamp: "2026-07-29T23:59:59Z"},
		{id: "luna-after", timestamp: "2026-07-30T00:00:00Z"},
	} {
		insertSessionFixture(t, d, sessionFixture{
			id: fixture.id, agent: "claude", userMsgs: 3,
			startedAt: hoursAgo(2 + i),
		})
		seedCacheEconomicsMessage(
			t, d, fixture.id, 1, "gpt-5.6-luna", cacheTokenBreakdown{
				input: 50_000, output: 50_000,
				cacheCreation: 50_000, cacheRead: 50_000,
			},
		)
		_, err := d.Writer().Exec(t.Context(),
			`UPDATE messages SET timestamp = ? WHERE session_id = ?`,
			fixture.timestamp, fixture.id,
		)
		require.NoError(t, err, "set historical message timestamp")
	}

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "28d"})
	require.NoError(t, err)
	require.NotNil(t, stats.CacheEconomics)
	assert.Equal(t, money.MustParseDollars("0.501"),
		stats.CacheEconomics.DollarsSpent)
	assert.Equal(t, money.MustParseDollars("0.039"),
		stats.CacheEconomics.DollarsSavedVsUncached)
}

func TestGetSessionStats_CacheEconomicsClampsRawTokenUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const maxTokens = db.MaxPlausibleTokens

	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "claude-sonnet-4-6",
		InputPerMTok:         money.MustParseDollars("1.0"),
		OutputPerMTok:        money.MustParseDollars("2.0"),
		CacheCreationPerMTok: money.MustParseDollars("3.0"),
		CacheReadPerMTok:     money.MustParseDollars("4.0"),
	}}), "UpsertModelPricing")

	insertSessionFixture(t, d, sessionFixture{
		id: "ce-clamp", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedCacheEconomicsMessage(t, d, "ce-clamp", 1, "claude-sonnet-4-6",
		cacheTokenBreakdown{
			input:         9_999_999_999,
			output:        9_999_999_999,
			cacheCreation: 9_999_999_999,
			cacheRead:     9_999_999_999,
		})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	ce := stats.CacheEconomics
	require.NotNil(t, ce, "CacheEconomics: want populated")

	assert.InDelta(t, 1.0/3.0, ce.CacheHitRatio.Overall, 1e-9,
		"CacheHitRatio.Overall")
	assert.Equal(t, 1, ce.CacheHitRatio.Buckets[1].Count,
		"clamped ratio 1/3 should land in bucket [0.25,0.5)")
	wantSpent, err := money.CostPerMillion([]money.RatedTokens{
		{Tokens: maxTokens, Rate: money.MustParseDollars("1")},
		{Tokens: maxTokens, Rate: money.MustParseDollars("2")},
		{Tokens: maxTokens, Rate: money.MustParseDollars("3")},
		{Tokens: maxTokens, Rate: money.MustParseDollars("4")},
	})
	require.NoError(t, err)
	assert.Equal(t, wantSpent, ce.DollarsSpent, "DollarsSpent")
	wantWithoutCache, err := money.CostPerMillion([]money.RatedTokens{
		{Tokens: maxTokens, Rate: money.MustParseDollars("1")},
		{Tokens: maxTokens, Rate: money.MustParseDollars("2")},
		{Tokens: maxTokens, Rate: money.MustParseDollars("1")},
		{Tokens: maxTokens, Rate: money.MustParseDollars("1")},
	})
	require.NoError(t, err)
	assert.Equal(t, wantWithoutCache,
		money.MustAdd(ce.DollarsSavedVsUncached, ce.DollarsSpent), "DollarsWithoutCache")
	assert.Equal(t, money.MustSub(wantWithoutCache, wantSpent),
		ce.DollarsSavedVsUncached, "DollarsSavedVsUncached")
}

// TestGetSessionStats_CacheEconomicsMatchesDailyUsage pins cache
// economics to the prices GetDailyUsage charges for the same messages.
// Codex records a priority service tier as a provider ID and can report
// reasoning tokens with zero output tokens; both change the bill, so a
// stats figure that ignored them would disagree with `usage daily`.
func TestGetSessionStats_CacheEconomicsMatchesDailyUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	d.SetEffectivePricing(map[string]export.ModelRates{
		"tier-model": {
			InputPerMTok:     money.MustParseDollars("1"),
			OutputPerMTok:    money.MustParseDollars("2"),
			CacheReadPerMTok: money.MustParseDollars("0.1"),
			Source:           export.PricingRowSourceFetched,
		},
		"tier-model@priority": {
			InputPerMTok:     money.MustParseDollars("2"),
			OutputPerMTok:    money.MustParseDollars("4"),
			CacheReadPerMTok: money.MustParseDollars("0.2"),
			Source:           export.PricingRowSourceFetched,
		},
	})
	for _, id := range []string{"priority", "reasoning"} {
		insertSessionFixture(t, d, sessionFixture{
			id: id, agent: "codex", userMsgs: 3,
			startedAt: "2026-08-10T08:00:00Z",
		})
	}
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "priority", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "tier-model",
			ProviderID: pricing.OpenAIPriorityProviderID,
			TokenUsage: jsontext.Value(
				`{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":4000}`),
		},
		db.Message{
			SessionID: "reasoning", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "tier-model",
			TokenUsage: jsontext.Value(
				`{"input_tokens":1000,"output_tokens":0,"reasoning_tokens":500,"cache_read_input_tokens":1000}`),
		},
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{
		Since: "2026-08-10", Until: "2026-08-11", Timezone: "UTC",
	})
	require.NoError(t, err)
	ce := stats.CacheEconomics
	require.NotNil(t, ce, "CacheEconomics")

	// priority at priority rates: 1000*2 + 100*4 + 4000*0.2 = 3200
	// reasoning-only output bills at the output rate:
	//   1000*1 + 500*2 + 1000*0.1 = 2100
	assert.Equal(t, money.MustParseDollars("0.0053"), ce.DollarsSpent,
		"DollarsSpent")
	// Saving per cache-read token is input rate minus cache-read rate:
	//   priority 4000*(2-0.2) = 7200, reasoning 1000*(1-0.1) = 900
	assert.Equal(t, money.MustParseDollars("0.0081"),
		ce.DollarsSavedVsUncached, "DollarsSavedVsUncached")

	daily, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, daily.Totals.TotalCost, ce.DollarsSpent,
		"spent matches usage daily")
	assert.Equal(t, daily.Totals.CacheSavings, ce.DollarsSavedVsUncached,
		"saving matches usage daily")
}

func TestGetSessionStats_BillableResponses(t *testing.T) {
	const ts = "2026-08-10T09:00:00Z"
	const model = "claude-sonnet-4-5"
	for _, tc := range []struct {
		name, agent string
		cost        string
		output      int64
	}{
		{"mixed", "gptme", "0.0132", 400},
		{"event only", "gptme", "0.0066", 200},
		{"claude", "claude", "0.056", 200},
		{"copilot", "copilot", "0.40", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			d.SetEffectivePricing(map[string]export.ModelRates{model: {
				InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"), CacheReadPerMTok: money.MustParseDollars("0.30"), Source: export.PricingRowSourceFetched,
			}})
			insertSessionFixture(t, d, sessionFixture{id: "s", agent: tc.agent, userMsgs: 3, startedAt: ts})
			msg := db.Message{SessionID: "s", Role: "assistant", Timestamp: ts, Model: model, OutputTokens: 200, TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":2000}`)}
			var events []db.UsageEvent
			switch tc.agent {
			case "gptme":
				events = []db.UsageEvent{{
					SessionID: "s", MessageOrdinal: coretest.Ptr(0), Source: "provider_event", OccurredAt: ts, Model: model, DedupKey: "0",
					InputTokens: 1000, OutputTokens: 200, CacheReadInputTokens: 2000, Cost: coretest.Ptr(money.MustParseDollars("0.0066")),
				}}
				eventMsg := msg
				eventMsg.TokenUsage = nil
				coretest.InsertMessages(t, d.DB, eventMsg)
				if tc.name == "mixed" {
					msg.Ordinal = 1
					coretest.InsertMessages(t, d.DB, msg)
				}
			case "claude":
				msg.ClaudeMessageID = "response"
				msg.ClaudeRequestID = "request"
				msg.TokenUsage = jsontext.Value(`{"input_tokens":1000,"output_tokens":200,"server_tool_use":{"web_search_requests":5}}`)
				second := msg
				second.Ordinal = 1
				coretest.InsertMessages(t, d.DB, msg, second)
			case "copilot":
				coretest.InsertMessages(t, d.DB, msg)
				events = []db.UsageEvent{{SessionID: "s", Source: "copilot_usage", OccurredAt: ts, Model: model, CostSource: usagedb.CopilotReportedCostSource, Cost: coretest.Ptr(money.MustParseDollars("0.40"))}}
			}
			require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "s", events))
			stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "2026-08-10", Until: "2026-08-11", Timezone: "UTC"})
			require.NoError(t, err)
			require.NotNil(t, stats.CacheEconomics)
			daily, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"})
			require.NoError(t, err)
			assert.Equal(t, money.MustParseDollars(tc.cost), stats.CacheEconomics.DollarsSpent)
			assert.Equal(t, daily.Totals.TotalCost, stats.CacheEconomics.DollarsSpent)
			assert.Equal(t, daily.Totals.CacheSavings, stats.CacheEconomics.DollarsSavedVsUncached)
			assert.Equal(t, tc.output, stats.ModelMix.ByTokens[model])
			if tc.agent == "gptme" {
				assert.InDelta(t, 2.0/3, stats.CacheEconomics.CacheHitRatio.Overall, 1e-9)
			}
		})
	}
}

func TestGetSessionStats_SharedResponseWindow(t *testing.T) {
	for _, tc := range []struct {
		agent      string
		ids, since []string
	}{
		{"pi", []string{"original", "fork"}, []string{"2026-08-10"}},
		{"claude", []string{"first", "child", "resume"}, []string{"2026-08-10", "2026-08-11", "2026-08-12", "2026-08-10"}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			d := testDB(t)
			d.SetEffectivePricing(map[string]export.ModelRates{"test-model": {OutputPerMTok: money.MustParseDollars("15"), Source: export.PricingRowSourceFetched}})
			for i, id := range tc.ids {
				ts := fmt.Sprintf("2026-08-%02dT09:00:00Z", 10+i)
				f := sessionFixture{id: id, agent: tc.agent, userMsgs: 3, startedAt: ts}
				if id == "child" {
					f.relationshipType = "subagent"
				}
				insertSessionFixture(t, d, f)
				msg := db.Message{SessionID: id, Role: "assistant", Timestamp: ts, Model: "test-model", OutputTokens: 200, TokenUsage: jsontext.Value(`{"output_tokens":200}`)}
				if tc.agent == "pi" {
					msg.SourceUUID = "reply"
					if id == "fork" {
						msg.OutputTokens = 300
						msg.TokenUsage = jsontext.Value(`{"output_tokens":300}`)
					}
				} else {
					msg.TokenUsage = jsontext.Value(`{"input_tokens":10,"output_tokens":200}`)
					msg.ClaudeMessageID = "response"
					msg.ClaudeRequestID = "request"
				}
				coretest.InsertMessages(t, d.DB, msg)
			}
			for _, since := range tc.since {
				stats, err := d.GetSessionStats(t.Context(), StatsFilter{Since: since, Until: "2026-08-13", Timezone: "UTC"})
				require.NoError(t, err)
				require.NotNil(t, stats.CacheEconomics)
				assert.Equal(t, money.MustParseDollars("0.003"), stats.CacheEconomics.DollarsSpent)
				assert.Equal(t, int64(200), stats.ModelMix.ByTokens["test-model"])
				if tc.agent == "claude" {
					assert.Equal(t, 1, stats.CacheEconomics.CacheHitRatio.Buckets[0].Count)
				}
			}
		})
	}
}

// TestGetSessionStats_CacheEconomics_NoTokenUsage verifies that the
// pointer remains nil when no session in the window records per-message
// token usage. A zero-valued *StatsCacheEconomics would emit
// "overall":0, "saved_vs_uncached":0, etc. — false negatives the profile
// page would render as a legitimate empty cache-economics section.
func TestGetSessionStats_CacheEconomics_NoTokenUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Pricing is present so the nil result isn't an artifact of a
	// missing pricing map.
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "claude-sonnet-4-6",
		InputPerMTok: money.MustParseDollars("3.0"), OutputPerMTok: money.MustParseDollars("15.0"),
		CacheCreationPerMTok: money.MustParseDollars("3.75"), CacheReadPerMTok: money.MustParseDollars("0.3"),
	}}), "UpsertModelPricing")

	insertSessionFixture(t, d, sessionFixture{
		id: "s1", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "pi1", agent: "pi", userMsgs: 3,
		startedAt: hoursAgo(1),
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	require.Equal(t, 2, stats.Totals.SessionsAll, "window holds both sessions")
	assert.Nil(t, stats.CacheEconomics, "CacheEconomics")
}

// TestGetSessionStats_CacheEconomics_ZeroDenominatorSkipped seeds one
// Claude session whose only message has zero input/cache tokens. The
// per-session ratio denominator is zero so the session must be
// skipped from both the histogram and the overall weighted mean,
// without tripping the nil-vs-populated rule.
func TestGetSessionStats_CacheEconomics_ZeroDenominatorSkipped(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "claude-opus-4-7",
		InputPerMTok: money.MustParseDollars("15.0"), OutputPerMTok: money.MustParseDollars("75.0"),
		CacheCreationPerMTok: money.MustParseDollars("18.75"), CacheReadPerMTok: money.MustParseDollars("1.5"),
	}}), "UpsertModelPricing")

	// Session with a contributing denominator.
	insertSessionFixture(t, d, sessionFixture{
		id: "ok", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(3),
	})
	seedCacheEconomicsMessage(t, d, "ok", 1, "claude-opus-4-7",
		cacheTokenBreakdown{
			input: 100, output: 50, cacheRead: 300,
		})

	// Session with zero denominator — must be skipped from the
	// histogram, not crash on divide-by-zero.
	insertSessionFixture(t, d, sessionFixture{
		id: "z", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedCacheEconomicsMessage(t, d, "z", 1, "claude-opus-4-7",
		cacheTokenBreakdown{input: 0, output: 10, cacheRead: 0})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	ce := stats.CacheEconomics
	require.NotNil(t, ce, "CacheEconomics: want populated")
	// Only "ok" contributes: ratio = 300 / (100+300) = 0.75 → bucket 3.
	total := 0
	for _, b := range ce.CacheHitRatio.Buckets {
		total += b.Count
	}
	assert.Equal(t, 1, total,
		"histogram total want 1 (zero-denom skipped)")
	assert.Equal(t, 1, ce.CacheHitRatio.Buckets[3].Count,
		"bucket 3 [0.75,0.95)")
	// Overall = 300/400 = 0.75 exactly (zero-denom session excluded
	// from both numerator and denominator).
	assert.InDelta(t, 0.75, ce.CacheHitRatio.Overall, 1e-9, "Overall")
}

func TestPickPrimaryAgent(t *testing.T) {
	cases := []struct {
		name  string
		input map[string]int
		want  string
	}{
		{
			name:  "empty map",
			input: map[string]int{},
			want:  "",
		},
		{
			name:  "single agent",
			input: map[string]int{"claude": 5},
			want:  "claude",
		},
		{
			name:  "strict max wins",
			input: map[string]int{"claude": 3, "codex": 2, "cursor": 1},
			want:  "claude",
		},
		{
			name:  "alphabetical tie-break across two",
			input: map[string]int{"codex": 2, "claude": 2},
			want:  "claude",
		},
		{
			name: "alphabetical tie-break across three",
			input: map[string]int{
				"codex": 2, "claude": 2, "cursor": 2,
			},
			want: "claude",
		},
		{
			name:  "tie below max ignored",
			input: map[string]int{"codex": 3, "claude": 2, "cursor": 2},
			want:  "codex",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, pickPrimaryAgent(c.input),
				"pickPrimaryAgent(%v)", c.input)
		})
	}
}

// hoursAgoAt places a timestamp within a UTC hour relative to one test anchor.
func hoursAgoAt(now time.Time, hours, minute, second int) string {
	t := now.UTC().
		Add(-time.Duration(hours) * time.Hour).
		Truncate(time.Hour).
		Add(time.Duration(minute) * time.Minute).
		Add(time.Duration(second) * time.Second)
	return t.Format(time.RFC3339)
}

// utcHourBoundary returns the UTC hour relative to the same test anchor.
func utcHourBoundary(now time.Time, hours int) string {
	t := now.UTC().
		Add(-time.Duration(hours) * time.Hour).
		Truncate(time.Hour)
	return t.Format("2006-01-02T15:00:00Z")
}

// findHourlyUTC returns the entry matching ts, or nil when absent.
// Shared by every temporal test that checks per-hour numbers.
func findHourlyUTC(
	entries []TemporalHourlyUTCEntry, ts string,
) *TemporalHourlyUTCEntry {
	for i := range entries {
		if entries[i].TS == ts {
			return &entries[i]
		}
	}
	return nil
}

func TestGetSessionStats_Temporal_HourlyGrouping(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	// Three hours of activity: H-5 (2 user msgs in one session),
	// H-4 (1 user msg in a different session), H-3 (2 user msgs
	// across two sessions). Assistant messages are ignored.
	insertSessionFixture(t, d, sessionFixture{
		id: "s1", userMsgs: 2, startedAt: hoursAgo(6),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "s2", userMsgs: 1, startedAt: hoursAgo(5),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "s3", userMsgs: 1, startedAt: hoursAgo(4),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "s4", userMsgs: 1, startedAt: hoursAgo(4),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsgAt("s1", 0, "a", hoursAgoAt(now, 5, 5, 0)),
		coretest.UserMsgAt("s1", 1, "b", hoursAgoAt(now, 5, 45, 0)),
		coretest.AsstMsgAt("s1", 2, "ignored", hoursAgoAt(now, 5, 50, 0)),
		coretest.UserMsgAt("s2", 0, "c", hoursAgoAt(now, 4, 10, 0)),
		coretest.UserMsgAt("s3", 0, "d", hoursAgoAt(now, 3, 30, 0)),
		coretest.UserMsgAt("s4", 0, "e", hoursAgoAt(now, 3, 45, 0)),
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	hours := stats.Temporal.HourlyUTC
	require.Len(t, hours, 3,
		"hourly_utc want 3 entries: %+v", hours)

	// Entries must be sorted by TS ascending.
	for i := 1; i < len(hours); i++ {
		assert.Less(t, hours[i-1].TS, hours[i].TS,
			"hourly_utc not ascending")
	}

	// H-5: 2 user messages, 1 distinct session.
	if e := findHourlyUTC(hours, utcHourBoundary(now, 5)); assert.NotNilf(t, e,
		"missing hour entry %q", utcHourBoundary(now, 5)) {
		assert.Equal(t, 2, e.UserMessages, "H-5 user_messages")
		assert.Equal(t, 1, e.Sessions, "H-5 sessions: got")
	}
	// H-4: 1 user message, 1 session.
	if e := findHourlyUTC(hours, utcHourBoundary(now, 4)); assert.NotNilf(t, e,
		"missing hour entry %q", utcHourBoundary(now, 4)) {
		assert.Equal(t, 1, e.UserMessages, "H-4 user_messages")
		assert.Equal(t, 1, e.Sessions, "H-4 sessions: got")
	}
	// H-3: 2 user messages from 2 distinct sessions.
	if e := findHourlyUTC(hours, utcHourBoundary(now, 3)); assert.NotNilf(t, e,
		"missing hour entry %q", utcHourBoundary(now, 3)) {
		assert.Equal(t, 2, e.UserMessages, "H-3 user_messages")
		assert.Equal(t, 2, e.Sessions, "H-3 sessions: got")
	}
}

func TestGetSessionStats_Temporal_MidnightBoundary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Pick a fixed day inside the default 28d window and seed one
	// message 1 second before midnight UTC and one 1 second after.
	// They MUST land in different hour entries.
	day := time.Now().UTC().
		Add(-5 * 24 * time.Hour).Truncate(24 * time.Hour)
	before := day.Add(23*time.Hour + 59*time.Minute + 59*time.Second)
	after := day.Add(24 * time.Hour).Add(1 * time.Second)

	insertSessionFixture(t, d, sessionFixture{
		id: "s1", userMsgs: 2,
		startedAt: before.Format(time.RFC3339),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsgAt("s1", 0, "late", before.Format(time.RFC3339)),
		coretest.UserMsgAt("s1", 1, "early", after.Format(time.RFC3339)),
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	beforeTS := before.Truncate(time.Hour).
		Format("2006-01-02T15:00:00Z")
	afterTS := after.Truncate(time.Hour).
		Format("2006-01-02T15:00:00Z")
	require.NotEqual(t, afterTS, beforeTS,
		"test setup: before %q and after %q collapsed to "+
			"the same hour", beforeTS, afterTS)
	if e := findHourlyUTC(stats.Temporal.HourlyUTC, beforeTS); assert.NotNilf(t, e,
		"missing before-midnight hour %q", beforeTS) {
		assert.Equal(t, 1, e.UserMessages,
			"before-midnight user_messages")
	}
	if e := findHourlyUTC(stats.Temporal.HourlyUTC, afterTS); assert.NotNilf(t, e,
		"missing after-midnight hour %q", afterTS) {
		assert.Equal(t, 1, e.UserMessages,
			"after-midnight user_messages")
	}
}

func TestGetSessionStats_Temporal_OutOfWindowExcluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	// One session inside the window, one outside. With Since=2d, the
	// out-of-window session should not contribute sessionIDs, so its
	// messages are absent from hourly_utc even if their timestamps
	// fall within the window-viewed hours.
	insertSessionFixture(t, d, sessionFixture{
		id: "in", userMsgs: 1, startedAt: hoursAgo(10),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "out", userMsgs: 1,
		// 40 days ago, well past Since=2d.
		startedAt: time.Now().UTC().
			Add(-40 * 24 * time.Hour).Format(time.RFC3339),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsgAt("in", 0, "ok", hoursAgoAt(now, 10, 0, 0)),
		coretest.UserMsgAt("out", 0, "nope",
			hoursAgoAt(now, 10, 30, 0)), // same hour as "in"
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "2d"})
	require.NoError(t, err, "GetSessionStats")
	// Exactly one hour bucket, with a single user message (from "in").
	require.Len(t, stats.Temporal.HourlyUTC, 1,
		"hourly_utc want 1 entry: %+v", stats.Temporal.HourlyUTC)
	got := stats.Temporal.HourlyUTC[0]
	assert.Equal(t, 1, got.UserMessages, "in-window user_messages")
	assert.Equal(t, 1, got.Sessions, "in-window sessions: got")
}

func TestGetSessionStats_Temporal_SessionsDistinctPerHour(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	// Same session sends 3 user messages in H-6 (counts as 1 session,
	// 3 user_messages) and 1 user message in H-5 (counts as 1 session,
	// 1 user_message). The session appears in both hour entries.
	insertSessionFixture(t, d, sessionFixture{
		id: "s1", userMsgs: 4, startedAt: hoursAgo(7),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsgAt("s1", 0, "a", hoursAgoAt(now, 6, 5, 0)),
		coretest.UserMsgAt("s1", 1, "b", hoursAgoAt(now, 6, 25, 0)),
		coretest.UserMsgAt("s1", 2, "c", hoursAgoAt(now, 6, 55, 0)),
		coretest.UserMsgAt("s1", 3, "d", hoursAgoAt(now, 5, 15, 0)),
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	if e := findHourlyUTC(
		stats.Temporal.HourlyUTC, utcHourBoundary(now, 6),
	); assert.NotNil(t, e, "missing H-6 entry") {
		assert.Equal(t, 3, e.UserMessages, "H-6 user_messages")
		assert.Equal(t, 1, e.Sessions,
			"H-6 sessions (same session 3 msgs)")
	}
	if e := findHourlyUTC(
		stats.Temporal.HourlyUTC, utcHourBoundary(now, 5),
	); assert.NotNil(t, e, "missing H-5 entry") {
		assert.Equal(t, 1, e.UserMessages, "H-5 user_messages")
		assert.Equal(t, 1, e.Sessions, "H-5 sessions: got")
	}
}

func TestGetSessionStats_Temporal_EmptyWindowEmptySlice(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	assert.NotNil(t, stats.Temporal.HourlyUTC,
		"hourly_utc must be a non-nil empty slice, got nil")
	assert.Empty(t, stats.Temporal.HourlyUTC, "hourly_utc: got len")
	// Reporter timezone may now be empty when the host only exposes the
	// Local sentinel; otherwise it must still be a loadable IANA name.
	if stats.Temporal.ReporterTimezone != "" {
		_, tzErr := time.LoadLocation(stats.Temporal.ReporterTimezone)
		require.NoError(t, tzErr,
			"reporter_timezone must stay loadable when populated")
	}
	// JSON encoding must emit [] not null.
	raw, err := json.Marshal(stats.Temporal.HourlyUTC)
	require.NoError(t, err, "json.Marshal")
	assert.Equal(t, "[]", string(raw), "hourly_utc JSON")
}

func TestGetSessionStats_Temporal_ReporterTimezone_FilterWins(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	stats, err := d.GetSessionStats(ctx, StatsFilter{
		Since:    "28d",
		Timezone: "America/New_York",
	})
	require.NoError(t, err, "GetSessionStats")
	assert.Equal(t, "America/New_York", stats.Temporal.ReporterTimezone,
		"reporter_timezone")
}

func TestReporterTimezone_Precedence(t *testing.T) {
	t.Setenv("TZ", "Europe/Berlin")
	assert.Equal(t, "Asia/Tokyo", reporterTimezone(StatsFilter{Timezone: "Asia/Tokyo"}))
	assert.Equal(t, "Europe/Berlin", reporterTimezone(StatsFilter{}))
}

func TestGetSessionStatsReportsLocalTimezone(t *testing.T) {
	t.Parallel()
	stats, err := testDB(t).GetSessionStats(t.Context(), StatsFilter{Since: "28d"})
	require.NoError(t, err)
	assert.Equal(t, timeutil.BestEffortLocalTimezone(), stats.Temporal.ReporterTimezone)
}

func TestGetSessionStats_Temporal_FilterByAgentFlowsThrough(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	// Two sessions, same hour, different agents. Filter=claude must
	// leave the codex session's messages out of hourly_utc.
	insertSessionFixture(t, d, sessionFixture{
		id: "c1", agent: "claude", userMsgs: 1,
		startedAt: hoursAgo(4),
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "x1", agent: "codex", userMsgs: 1,
		startedAt: hoursAgo(4),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsgAt("c1", 0, "hi", hoursAgoAt(now, 3, 10, 0)),
		coretest.UserMsgAt("x1", 0, "hi", hoursAgoAt(now, 3, 20, 0)),
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{
		Since: "28d", Agent: "claude",
	})
	require.NoError(t, err, "GetSessionStats")
	if e := findHourlyUTC(
		stats.Temporal.HourlyUTC, utcHourBoundary(now, 3),
	); assert.NotNil(t, e, "missing H-3 entry") {
		assert.Equal(t, 1, e.UserMessages,
			"filter=claude user_messages")
		assert.Equal(t, 1, e.Sessions, "filter=claude sessions")
	}
}

func TestGetSessionStats_Temporal_IgnoresAssistantMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	// Only assistant messages in a session — hourly_utc must be empty.
	insertSessionFixture(t, d, sessionFixture{
		id: "only-asst", userMsgs: 0, messageCount: 2,
		startedAt: hoursAgo(3),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.AsstMsgAt("only-asst", 0, "a", hoursAgoAt(now, 2, 5, 0)),
		coretest.AsstMsgAt("only-asst", 1, "b", hoursAgoAt(now, 2, 10, 0)),
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	assert.Empty(t, stats.Temporal.HourlyUTC,
		"hourly_utc should be empty when only assistant msgs")
}

// Hooks don't create an hour of their own.
// Ordinary queued prompts still count as user activity.
func TestGetSessionStats_Temporal_HookRowsExcluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	insertSessionFixture(t, d, sessionFixture{
		id: "s1", userMsgs: 2, startedAt: hoursAgo(6),
	})

	realPrompt := coretest.UserMsgAt("s1", 0, "real prompt", hoursAgoAt(now, 5, 5, 0))
	queued := coretest.UserMsgAt("s1", 1, "queued prompt", hoursAgoAt(now, 5, 45, 0))
	queued.SourceType = "user"
	queued.SourceSubtype = "queued_command"
	queued.IsSystem = false

	hookOtherHour := coretest.UserMsgAt("s1", 2, "hook context", hoursAgoAt(now, 4, 10, 0))
	hookOtherHour.SourceType = "attachment"
	hookOtherHour.SourceSubtype = "hook_additional_context"
	hookOtherHour.IsSystem = true
	notification := coretest.UserMsgAt("s1", 3, "task finished", hoursAgoAt(now, 5, 50, 0))
	notification.SourceSubtype = "task_notification"
	notification.IsSystem = true

	coretest.InsertMessages(t, d.DB,
		realPrompt, queued, hookOtherHour, notification,
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	require.Len(t, stats.Temporal.HourlyUTC, 1,
		"hourly_utc want 1 entry: %+v", stats.Temporal.HourlyUTC)
	got := stats.Temporal.HourlyUTC[0]
	assert.Equal(t, utcHourBoundary(now, 5), got.TS, "hourly_utc TS")
	assert.Equal(t, 2, got.UserMessages, "only the real prompt and queued command count")
	assert.Equal(t, 1, got.Sessions, "sessions want 1")
}

func TestGetSessionStats_Temporal_InterruptionsExcluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	now := time.Now()
	insertSessionFixture(t, d, sessionFixture{
		id: "s1", userMsgs: 1, startedAt: hoursAgo(6),
	})
	prompt := coretest.UserMsgAt("s1", 0, "Explain this function", hoursAgoAt(now, 5, 5, 0))
	stop := coretest.UserMsgAt("s1", 1, "[Request interrupted by user]", hoursAgoAt(now, 5, 6, 0))
	stop.SourceSubtype = "interrupted"
	stop.IsSystem = true
	delivery := coretest.UserMsgAt("s1", 2, "Background task completed", hoursAgoAt(now, 5, 7, 0))
	delivery.SourceSubtype = "harness_message"
	coretest.InsertMessages(t, d.DB, prompt, stop, delivery)

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "28d"})
	require.NoError(t, err)
	require.Len(t, stats.Temporal.HourlyUTC, 1)
	assert.Equal(t, 1, stats.Temporal.HourlyUTC[0].UserMessages)
}

func TestGetSessionStats_Temporal_SkipsEmptyTimestamps(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	now := time.Now()

	// User message with empty timestamp must not bucket to epoch or
	// anywhere else — strftime returns NULL for empty strings and we
	// drop the row.
	insertSessionFixture(t, d, sessionFixture{
		id: "s1", userMsgs: 2, startedAt: hoursAgo(3),
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsgAt("s1", 0, "good", hoursAgoAt(now, 2, 15, 0)),
		coretest.UserMsgAt("s1", 1, "blank", ""),
	)

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	require.Len(t, stats.Temporal.HourlyUTC, 1,
		"hourly_utc want 1 entry: %+v", stats.Temporal.HourlyUTC)
	assert.Equal(t, 1, stats.Temporal.HourlyUTC[0].UserMessages,
		"user_messages want 1 (blank skipped)")
}

// TestGetSessionStats_Outcomes_Happy seeds five sessions from three agents
// (Claude, Codex, Pi) spanning the full outcome vocabulary that agentsview actually stores
// ("completed", "abandoned", "errored", "unknown" — see
// internal/signals/outcome.go) and asserts every field on StatsOutcomes.
// Per-row tool/retry/compaction/churn values are deliberately asymmetric
// (distinct sums: retries=7, compactions=10, churn=15) so a field-swap
// regression in the loader or aggregator would be caught. Every agent
// counts, so dropping the non-Claude rows would change every figure.
func TestGetSessionStats_Outcomes_Happy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// s-a: completed / grade A / 2 tools / 1 retry / 3 compactions / 5 churn
	insertSessionFixture(t, d, sessionFixture{
		id: "s-a", userMsgs: 4, startedAt: hoursAgo(6),
		totalToolCalls: 2, assistantTurns: 2,
	})
	coretest.UpdateSignals(t, d.DB, "s-a", db.SessionSignalUpdate{
		Outcome:         "completed",
		HealthGrade:     new("A"),
		ToolRetryCount:  1,
		CompactionCount: 3,
		EditChurnCount:  5,
	})

	// s-b: completed / grade B / 4 tools / 0 retries / 1 compaction / 0 churn
	insertSessionFixture(t, d, sessionFixture{
		id: "s-b", userMsgs: 3, startedAt: hoursAgo(5),
		totalToolCalls: 4, assistantTurns: 3,
	})
	coretest.UpdateSignals(t, d.DB, "s-b", db.SessionSignalUpdate{
		Outcome:         "completed",
		HealthGrade:     new("B"),
		ToolRetryCount:  0,
		CompactionCount: 1,
		EditChurnCount:  0,
	})

	// s-c: abandoned / grade C / 6 tools / 3 retries / 0 compactions / 4 churn
	insertSessionFixture(t, d, sessionFixture{
		id: "s-c", userMsgs: 6, startedAt: hoursAgo(4),
		totalToolCalls: 6, assistantTurns: 4,
	})
	coretest.UpdateSignals(t, d.DB, "s-c", db.SessionSignalUpdate{
		Outcome:         "abandoned",
		HealthGrade:     new("C"),
		ToolRetryCount:  3,
		CompactionCount: 0,
		EditChurnCount:  4,
	})

	// s-d: errored / grade D / 8 tools / 2 retries / 2 compactions / 6 churn
	insertSessionFixture(t, d, sessionFixture{
		id: "s-d", agent: "codex", userMsgs: 5, startedAt: hoursAgo(3),
		totalToolCalls: 8, assistantTurns: 5,
	})
	coretest.UpdateSignals(t, d.DB, "s-d", db.SessionSignalUpdate{
		Outcome:         "errored",
		HealthGrade:     new("D"),
		ToolRetryCount:  2,
		CompactionCount: 2,
		EditChurnCount:  6,
	})

	// s-e: unknown / no grade / 5 tools / 1 retry / 4 compactions / 0 churn.
	// Explicit "unknown" exercises the default branch; the nil HealthGrade
	// pointer must NOT add an entry to GradeDistribution.
	insertSessionFixture(t, d, sessionFixture{
		id: "s-e", agent: "pi", userMsgs: 2, startedAt: hoursAgo(2),
		totalToolCalls: 5, assistantTurns: 2,
	})
	coretest.UpdateSignals(t, d.DB, "s-e", db.SessionSignalUpdate{
		Outcome:         "unknown",
		HealthGrade:     nil,
		ToolRetryCount:  1,
		CompactionCount: 4,
		EditChurnCount:  0,
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	out := stats.Outcomes
	require.NotNil(t, out, "Outcomes: want populated")
	assert.False(t, out.ClaudeOnly, "ClaudeOnly")
	// Two "completed" -> Success.
	assert.Equal(t, 2, out.Success, "Success: got")
	// One "abandoned" + one "errored" -> Failure.
	assert.Equal(t, 2, out.Failure, "Failure: got")
	// One explicit "unknown" -> Unknown.
	assert.Equal(t, 1, out.Unknown, "Unknown: got")
	require.NotNil(t, out.GradeDistribution,
		"GradeDistribution: want non-nil")
	wantGrades := map[string]int{"A": 1, "B": 1, "C": 1, "D": 1}
	assert.Len(t, out.GradeDistribution, len(wantGrades),
		"GradeDistribution size (%+v)", out.GradeDistribution)
	for grade, want := range wantGrades {
		assert.Equal(t, want, out.GradeDistribution[grade],
			"GradeDistribution[%q]", grade)
	}
	assert.NotContains(t, out.GradeDistribution, "",
		"GradeDistribution: empty-string key present (%+v)",
		out.GradeDistribution)
	// ToolRetryRate = (1+0+3+2+1) / (2+4+6+8+5) = 7/25 = 0.28
	assert.InDelta(t, 0.28, out.ToolRetryRate, 1e-9,
		"ToolRetryRate")
	// CompactionsPerSession = (3+1+0+2+4) / 5 = 10/5 = 2.0
	assert.InDelta(t, 2.0, out.CompactionsPerSession, 1e-9,
		"CompactionsPerSession")
	// AvgEditChurn = (5+0+4+6+0) / 5 = 15/5 = 3.0
	assert.InDelta(t, 3.0, out.AvgEditChurn, 1e-9, "AvgEditChurn")
}

// TestGetSessionStats_Outcomes_EmptyWindow verifies that Outcomes stays
// nil — NOT zero-valued — when the window contains no sessions. A
// zero-valued *StatsOutcomes would misrepresent an empty window as
// having an outcome signal of all-zeroes.
func TestGetSessionStats_Outcomes_EmptyWindow(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertSessionFixture(t, d, sessionFixture{
		id: "old", agent: "codex", userMsgs: 3, startedAt: hoursAgo(24 * 60),
	})
	coretest.UpdateSignals(t, d.DB, "old", db.SessionSignalUpdate{
		Outcome:        "completed",
		HealthGrade:    new("A"),
		ToolRetryCount: 5,
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	require.Zero(t, stats.Totals.SessionsAll, "window holds no sessions")
	assert.Nil(t, stats.Outcomes, "Outcomes")
}

// TestGetSessionStats_Outcomes_NoGrade verifies that a Claude session
// with an empty health_grade still produces a populated Outcomes
// pointer, with a non-nil empty GradeDistribution map (not nil) and
// zeroed rates when no tools were recorded.
func TestGetSessionStats_Outcomes_NoGrade(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertSessionFixture(t, d, sessionFixture{
		id: "ng", userMsgs: 2, startedAt: hoursAgo(2),
	})
	coretest.UpdateSignals(t, d.DB, "ng", db.SessionSignalUpdate{
		Outcome: "completed",
		// HealthGrade left nil — stored as NULL, loaded as "".
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	out := stats.Outcomes
	require.NotNil(t, out, "Outcomes: want populated")
	assert.NotNil(t, out.GradeDistribution,
		"GradeDistribution: want empty map")
	assert.Empty(t, out.GradeDistribution, "GradeDistribution")
	assert.InDelta(t, 0.0, out.ToolRetryRate, 0,
		"ToolRetryRate want 0 (no tools)")
	assert.Equal(t, 1, out.Success, "Success: got")
}

// seedToolCallsByName inserts one assistant message per entry in calls and
// a matching tool_calls row with the requested tool_name and skill_name.
// Used by the adoption tests, which key off tool_name (not category) and
// need to populate skill_name for the Skill tool.
func seedToolCallsByName(
	t *testing.T, d *Analytics, sessionID string, calls []toolCallSeed,
) {
	t.Helper()
	if len(calls) == 0 {
		return
	}
	msgs := make([]db.Message, 0, len(calls))
	for i, c := range calls {
		msgs = append(msgs, coretest.AsstMsg(sessionID, i+1, "reply-"+c.toolName))
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seedToolCallsByName %s: InsertMessages", sessionID)
	for i, c := range calls {
		ord := i + 1
		var skill any
		if c.skillName != "" {
			skill = c.skillName
		}
		_, err := d.Writer().Exec(t.Context(), `
			INSERT INTO tool_calls
				(message_id, session_id, tool_name, category, skill_name)
			SELECT id, session_id, ?, ?, ?
			FROM messages
			WHERE session_id = ? AND ordinal = ?`,
			c.toolName, c.toolName, skill, sessionID, ord,
		)
		require.NoError(t, err,
			"seedToolCallsByName %s: %q", sessionID, c.toolName)
	}
}

// toolCallSeed describes one tool_calls row for seedToolCallsByName.
// skillName is written only for tool_name = "Skill"; other rows leave
// the column NULL.
type toolCallSeed struct {
	toolName  string
	skillName string
}

// TestGetSessionStats_Adoption_Happy seeds four Claude sessions with
// deliberately asymmetric adoption signals and asserts every field on
// StatsAdoption. A fifth codex session must not influence any number
// (adoption is Claude-only).
//
// Rates are hand-computed against the seed:
//   - PlanModeRate: 2 of 4 Claude sessions have >=1 ExitPlanMode -> 0.5
//   - SubagentsPerSession: 3 Task calls across 4 sessions -> 0.75
//   - DistinctSkills: {"brainstorm", "writing-plans", "brainstorm"}
//     -> 2 distinct names
func TestGetSessionStats_Adoption_Happy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// ad1: one ExitPlanMode, zero Task, one Skill("brainstorm").
	insertSessionFixture(t, d, sessionFixture{
		id: "ad1", agent: "claude", userMsgs: 4,
		startedAt: hoursAgo(6),
	})
	seedToolCallsByName(t, d, "ad1", []toolCallSeed{
		{toolName: "ExitPlanMode"},
		{toolName: "Skill", skillName: "brainstorm"},
	})

	// ad2: zero ExitPlanMode, two Task calls, one Skill("writing-plans").
	insertSessionFixture(t, d, sessionFixture{
		id: "ad2", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5),
	})
	seedToolCallsByName(t, d, "ad2", []toolCallSeed{
		{toolName: "Task"},
		{toolName: "Task"},
		{toolName: "Skill", skillName: "writing-plans"},
	})

	// ad3: one ExitPlanMode, one Task, one Skill("brainstorm") —
	// duplicate skill name must collapse in DistinctSkills.
	insertSessionFixture(t, d, sessionFixture{
		id: "ad3", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(4),
	})
	seedToolCallsByName(t, d, "ad3", []toolCallSeed{
		{toolName: "ExitPlanMode"},
		{toolName: "Task"},
		{toolName: "Skill", skillName: "brainstorm"},
	})

	// ad4: nothing interesting — exercises the denominator.
	insertSessionFixture(t, d, sessionFixture{
		id: "ad4", agent: "claude", userMsgs: 3,
		startedAt: hoursAgo(3),
	})
	seedToolCallsByName(t, d, "ad4", []toolCallSeed{
		{toolName: "Read"},
	})

	// cx1 (codex) with matching tool names — must be excluded.
	insertSessionFixture(t, d, sessionFixture{
		id: "cx1", agent: "codex", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedToolCallsByName(t, d, "cx1", []toolCallSeed{
		{toolName: "ExitPlanMode"},
		{toolName: "Task"},
		{toolName: "Skill", skillName: "codex-only"},
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	ad := stats.Adoption
	require.NotNil(t, ad, "Adoption: want populated")
	assert.True(t, ad.ClaudeOnly, "ClaudeOnly")
	// 2 of 4 Claude sessions have ExitPlanMode -> 0.5.
	assert.InDelta(t, 0.5, ad.PlanModeRate, 1e-9, "PlanModeRate")
	assert.GreaterOrEqual(t, ad.PlanModeRate, 0.0,
		"PlanModeRate out of [0,1]")
	assert.LessOrEqual(t, ad.PlanModeRate, 1.0,
		"PlanModeRate out of [0,1]")
	// 3 Task calls across 4 Claude sessions -> 0.75.
	assert.InDelta(t, 0.75, ad.SubagentsPerSession, 1e-9,
		"SubagentsPerSession")
	// {"brainstorm","writing-plans","brainstorm"} -> 2 distinct.
	assert.Equal(t, 2, ad.DistinctSkills, "DistinctSkills: got")
}

// TestGetSessionStats_Adoption_NoClaude verifies that Adoption stays
// nil — NOT zero-valued — when the window has no Claude sessions. A
// *StatsAdoption with ClaudeOnly=false would misrepresent a pure codex
// workload as having legitimate all-zero adoption signal.
func TestGetSessionStats_Adoption_NoClaude(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertSessionFixture(t, d, sessionFixture{
		id: "cx1", agent: "codex", userMsgs: 3,
		startedAt: hoursAgo(2),
	})
	seedToolCallsByName(t, d, "cx1", []toolCallSeed{
		{toolName: "ExitPlanMode"},
		{toolName: "Task"},
		{toolName: "Skill", skillName: "brainstorm"},
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	assert.Nil(t, stats.Adoption, "Adoption")
}

// skipIfNoGit lets CI environments without git on PATH pass cleanly
// instead of failing the outcome_stats suite. The stats pipeline
// tolerates missing git (computeOutcomeStats silently leaves the field
// nil when the exec fails), but tests that seed a real fixture repo
// require the binary.
func skipIfNoGit(t *testing.T) {
	t.Helper()
	testutil.IsolateGit(t)
}

// statsRunGit executes a git subcommand inside repo and fails the test
// on error. Kept local to the stats_test file because the git package
// test helpers are unexported.
func statsRunGit(t *testing.T, repo string, env []string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s\n%s",
		strings.Join(args, " "), out)
}

func statsInitRepoAt(t *testing.T, repo string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(repo, 0o755), "mkdir repo")
	statsRunGit(t, repo, nil, "init", "-q", "-b", "main")
	statsRunGit(t, repo, nil, "config", "user.email", "test@example.com")
	statsRunGit(t, repo, nil, "config", "user.name", "Test User")
	statsRunGit(t, repo, nil, "config", "commit.gpgsign", "false")
}

// statsCommitFile writes content into repo/relpath, stages it, and
// commits as test@example.com with message. Used by outcome_stats tests
// that need a handful of commits with known LOC footprints.
func statsCommitFile(
	t *testing.T, repo, relpath, content, message string,
) {
	t.Helper()
	p := filepath.Join(repo, relpath)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755),
		"mkdir %s", filepath.Dir(p))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644),
		"write %s", p)
	env := []string{
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	}
	statsRunGit(t, repo, nil, "add", "-A")
	statsRunGit(t, repo, env, "commit", "-q", "-m", message)
}

func statsIsolateGit(t *testing.T) {
	t.Helper()
	// Keep fixture commands and outcome lookups independent of host Git state.
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(name), "GIT_") {
			t.Setenv(name, "")
			require.NoError(t, os.Unsetenv(name))
		}
	}
	globalConfig := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(globalConfig, nil, 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

var (
	statsOutcomeRepoOnce sync.Once
	statsOutcomeRepoPath string
)

func statsOutcomeRepo(t *testing.T) string {
	t.Helper()
	statsIsolateGit(t)
	statsOutcomeRepoOnce.Do(func() {
		dir := filepath.Join(coretest.FixtureDir, "stats-outcome")
		require.NoError(t, os.MkdirAll(dir, 0o700), "create stats outcome repo dir")
		statsOutcomeRepoPath = filepath.Join(dir, "repo")
		statsInitRepoAt(t, statsOutcomeRepoPath)
		// Three commits by test@example.com with known LOC counts.
		//   c1 a.txt:      +3 -0 (new file, 3 lines)
		//   c2 a.txt:      +2 -0 (append 2 lines)
		//   c3 b.txt:      +4 -0 (new file, 4 lines)
		statsCommitFile(t, statsOutcomeRepoPath,
			"a.txt", "a1\na2\na3\n", "c1")
		statsCommitFile(t, statsOutcomeRepoPath,
			"a.txt", "a1\na2\na3\na4\na5\n", "c2")
		statsCommitFile(t, statsOutcomeRepoPath,
			"b.txt", "b1\nb2\nb3\nb4\n", "c3")
		require.NoError(t, os.MkdirAll(
			filepath.Join(statsOutcomeRepoPath, "subdir"), 0o755,
		), "mkdir stats outcome subdir")
	})

	return statsOutcomeRepoPath
}

func TestOutcomeCacheSurvivesArchiveSwap(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	cache := d.outcomeCache()
	calls := 0
	load := func() {
		t.Helper()
		got, err := cache.GetOrCompute(ctx, "key", "git", time.Hour, func() ([]byte, error) {
			calls++
			return []byte("{}"), nil
		})
		require.NoError(t, err)
		assert.Equal(t, "{}", string(got))
	}
	load()
	require.NoError(t, d.WithArchiveSwap(ctx, func(swap *db.ArchiveSwap) error {
		if err := swap.Close(ctx); err != nil {
			return err
		}
		return swap.Reopen()
	}))
	load()
	assert.Equal(t, 1, calls)
}

func TestOutcomeStatsWithBusyWriter(t *testing.T) {
	skipIfNoGit(t)
	oldWait := db.CacheWriteWait
	db.CacheWriteWait = 50 * time.Millisecond
	t.Cleanup(func() { db.CacheWriteWait = oldWait })

	now := time.Now().UTC()
	filter := StatsFilter{
		Since:        now.AddDate(0, 0, -1).Format(time.DateOnly),
		Until:        now.AddDate(0, 0, 1).Format(time.DateOnly),
		OutcomesOnly: true, IncludeGitOutcomes: true,
	}
	for _, tc := range []struct {
		name             string
		saved, holdMutex bool
	}{
		{"saved", true, false},
		{"connection", false, false},
		{"mutex", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSessionFixture(t, d, sessionFixture{
				id: "busy-writer", agent: "claude", userMsgs: 5,
				startedAt: hoursAgo(5), cwd: statsOutcomeRepo(t),
			})
			check := func(stats *SessionStats, err error) {
				t.Helper()
				require.NoError(t, err)
				require.NotNil(t, stats.OutcomeStats)
				assert.Equal(t, 3, stats.OutcomeStats.Commits)
				assert.Empty(t, stats.OutcomeStats.Skipped)
			}
			rows := func() int {
				t.Helper()
				var n int
				require.NoError(t, d.RawReader().QueryRowContext(ctx, "SELECT count(*) FROM git_cache").Scan(&n))
				return n
			}
			if tc.saved {
				check(d.GetSessionStats(ctx, filter))
				require.Equal(t, 1, rows())
			}
			writer := d.RawWriter()
			var release func()
			if tc.holdMutex {
				d.Mu.Lock()
				release = d.Mu.Unlock
			} else {
				conn, err := writer.Conn(ctx)
				require.NoError(t, err)
				release = func() { _ = conn.Close() }
			}
			release = sync.OnceFunc(release)
			defer release()
			waits := writer.Stats().WaitCount
			var stats *SessionStats
			var err error
			done := make(chan struct{})
			go func() {
				stats, err = d.GetSessionStats(ctx, filter)
				close(done)
			}()
			select {
			case <-done:
				check(stats, err)
			case <-time.After(5 * time.Second):
				release()
				<-done
				require.FailNow(t, "Git totals waited for the writer")
			}
			if tc.saved {
				assert.Equal(t, waits, writer.Stats().WaitCount)
				return
			}
			assert.Zero(t, rows())
			release()
			check(d.GetSessionStats(ctx, filter))
			assert.Equal(t, 1, rows())
		})
	}
}

func TestGetSessionStatsReleasesBulkLaneBeforeOutcomeLookups(t *testing.T) {
	oldWait := db.CacheWriteWait
	db.CacheWriteWait = 10 * time.Second
	t.Cleanup(func() { db.CacheWriteWait = oldWait })
	for _, outcomesOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("outcomesOnly=%t", outcomesOnly), func(t *testing.T) {
			skipIfNoGit(t)
			statsIsolateGit(t)
			d := testDB(t)
			insertSessionFixture(t, d, sessionFixture{
				id: "outcome-lane", agent: "claude", userMsgs: 5,
				startedAt: hoursAgo(5), cwd: statsOutcomeRepo(t),
			})
			writer := d.RawWriter()
			conn, err := writer.Conn(t.Context())
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			result := make(chan error, 1)
			done := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				_ = conn.Close()
				<-done
			})
			waits := writer.Stats().WaitCount
			go func() {
				defer close(done)
				stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d", IncludeGitOutcomes: true, OutcomesOnly: outcomesOnly})
				if err == nil {
					assert.NotNil(t, stats.OutcomeStats)
				}
				result <- err
			}()
			// The Git cache waits for the writer only when saving the result.
			require.Eventually(t, func() bool {
				return writer.Stats().WaitCount > waits
			}, 10*time.Second, 10*time.Millisecond)
			assert.Zero(t, d.RawReader().Stats().InUse)
			for range db.BulkReadSlots {
				release, err := d.AcquireBulkRead(ctx)
				require.NoError(t, err)
				defer release()
			}
			require.NoError(t, conn.Close())
			require.NoError(t, <-result)
		})
	}
}

func TestGetSessionStats_OutcomesOnly(t *testing.T) {
	skipIfNoGit(t)
	d := testDB(t)
	repo := statsOutcomeRepo(t)
	excluded := t.TempDir()
	statsInitRepoAt(t, excluded)
	statsCommitFile(t, excluded, "file.txt", "excluded\n", "excluded")
	for _, fixture := range []sessionFixture{
		{id: "root", userMsgs: 5, cwd: repo},
		{id: "child", userMsgs: 5, cwd: excluded, relationshipType: "subagent"},
		{id: "fork", userMsgs: 5, cwd: excluded, relationshipType: "fork"},
		{id: "one-shot", userMsgs: 1, cwd: excluded},
		{id: "automated", userMsgs: 5, cwd: excluded, isAutomated: true},
	} {
		fixture.startedAt = hoursAgo(1)
		insertSessionFixture(t, d, fixture)
	}
	now := time.Now().UTC()
	filter := StatsFilter{
		Since:                  now.AddDate(0, 0, -28).Format(time.RFC3339),
		Until:                  now.AddDate(0, 0, 1).Format(time.RFC3339),
		ApplyDefaultVisibility: true, IncludeGitOutcomes: true,
	}
	full, err := d.GetSessionStats(t.Context(), filter)
	require.NoError(t, err)
	require.NotNil(t, full.OutcomeStats)
	assert.Equal(t, 3, full.OutcomeStats.Commits)
	filter.OutcomesOnly = true
	outcomes, err := d.GetSessionStats(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, full.OutcomeStats, outcomes.OutcomeStats)
	assert.Equal(t, full.Window, outcomes.Window)
	assert.Equal(t, full.Filters, outcomes.Filters)
	assert.Equal(t, 2, outcomes.SchemaVersion)
	outcomes.Window = StatsWindow{}
	outcomes.Filters = StatsFilters{}
	outcomes.GeneratedAt = ""
	outcomes.SchemaVersion = 0
	outcomes.OutcomeStats = nil
	assert.Equal(t, &SessionStats{}, outcomes)
}

func TestGetSessionStats_OutcomeStats_ExclusiveEnd(t *testing.T) {
	skipIfNoGit(t)
	statsIsolateGit(t)
	repo := t.TempDir()
	statsInitRepoAt(t, repo)
	// The selected local day spans 23 hours across the spring DST change.
	for _, stamp := range []string{
		"2026-03-08T04:59:59Z", // before the selected day
		"2026-03-08T05:00:00Z", // first included second
		"2026-03-09T03:59:59Z", // last included second
		"2026-03-09T04:00:00Z", // next midnight
	} {
		statsRunGit(t, repo, []string{
			"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp,
		}, "commit", "--allow-empty", "-q", "-m", "boundary fixture")
	}
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "boundary", agent: "claude", userMsgs: 5,
		startedAt: "2026-03-08T12:00:00Z", cwd: repo,
	})
	for _, tc := range []struct {
		until   string
		commits int
	}{
		{"2026-03-09T00:00:00-04:00", 2},
		{"2026-03-09T00:00:00.5-04:00", 3},
	} {
		t.Run(tc.until, func(t *testing.T) {
			stats, err := d.GetSessionStats(t.Context(), StatsFilter{
				Since: "2026-03-08T00:00:00-05:00", Until: tc.until,
				IncludeGitOutcomes: true,
			})
			require.NoError(t, err)
			require.NotNil(t, stats.OutcomeStats)
			assert.Equal(t, tc.commits, stats.OutcomeStats.Commits)
		})
	}
}

// TestGetSessionStats_OutcomeStats_Happy seeds sessions whose cwd
// points inside a real fixture repo, verifies outcome_stats is off by
// default, and asserts that enabling it surfaces the author-filtered
// commit totals. PRsOpened /
// PRsMerged must stay nil because no GHToken is supplied — the JSON
// contract distinguishes "gh not configured" (nil) from "gh configured,
// zero PRs" (pointer to 0).
func TestGetSessionStats_OutcomeStats_Happy(t *testing.T) {
	skipIfNoGit(t)
	d := testDB(t)
	ctx := t.Context()

	repo := statsOutcomeRepo(t)

	// Two Claude sessions with cwds inside the repo — one at the root,
	// one in a subdirectory. Both should collapse to the same repo and
	// counted once in ReposActive.
	sub := filepath.Join(repo, "subdir")
	insertSessionFixture(t, d, sessionFixture{
		id: "os1", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: repo,
	})
	insertSessionFixture(t, d, sessionFixture{
		id: "os2", agent: "claude", userMsgs: 4,
		startedAt: hoursAgo(4), cwd: sub,
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats without git outcomes")
	require.Nil(t, stats.OutcomeStats, "OutcomeStats")

	stats, err = d.GetSessionStats(ctx, StatsFilter{
		Since: "28d", IncludeGitOutcomes: true,
	})
	require.NoError(t, err, "GetSessionStats")
	out := stats.OutcomeStats
	require.NotNil(t, out, "OutcomeStats: want populated")
	assert.Equal(t, 1, out.ReposActive, "ReposActive: got")
	assert.Equal(t, 3, out.Commits, "Commits: got")
	assert.Equal(t, 9, out.LOCAdded, "LOCAdded: got")
	assert.Equal(t, 0, out.LOCRemoved, "LOCRemoved: got")
	// Each commit touches one file: c1 a.txt, c2 a.txt, c3 b.txt -> 3.
	assert.Equal(t, 3, out.FilesChanged, "FilesChanged: got")
	assert.Nil(t, out.PRsOpened, "PRsOpened want nil (no GHToken)")
	assert.Nil(t, out.PRsMerged, "PRsMerged want nil (no GHToken)")
}

// A maintenance pass can close the writer while Git totals are requested.
func TestOutcomeStatsClosedWriterReturnsTotals(t *testing.T) {
	skipIfNoGit(t)
	d := testDB(t)
	ctx := t.Context()
	repo := statsOutcomeRepo(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "closed-writer", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: repo,
	})

	require.NoError(t, d.CloseWriter(), "close writer")
	stats, err := d.GetSessionStats(ctx, StatsFilter{
		Since: "28d", IncludeGitOutcomes: true,
	})
	require.NoError(t, err, "GetSessionStats with closed writer")
	require.NotNil(t, stats.OutcomeStats, "OutcomeStats")
	assert.Equal(t, 1, stats.OutcomeStats.ReposActive, "ReposActive")
	assert.Equal(t, 3, stats.OutcomeStats.Commits, "Commits")
}

// TestGetSessionStats_OutcomeStats_NoCwd verifies that sessions without
// a recorded cwd leave OutcomeStats nil — a pure non-git workload must
// not surface a fabricated all-zero outcome row. The JSON contract uses
// omitempty + nil pointer so the section is absent entirely rather than
// serialising as {"repos_active":0,...}.
func TestGetSessionStats_OutcomeStats_NoCwd(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertSessionFixture(t, d, sessionFixture{
		id: "nc1", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(3),
		// cwd intentionally empty
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	assert.Nil(t, stats.OutcomeStats, "OutcomeStats")
}

// TestGetSessionStats_OutcomeStats_CwdOutsideRepo verifies that a cwd
// pointing at a non-git directory (no .git anywhere up the tree) is
// treated the same as an empty cwd: DiscoverRepos returns nothing and
// OutcomeStats stays nil. Guards against silently reporting zeros for
// non-git workflows that happen to record a cwd.
func TestGetSessionStats_OutcomeStats_CwdOutsideRepo(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// t.TempDir() is nested under Go's test temp root, which is not
	// itself inside a git repo on any supported platform.
	nonRepo := t.TempDir()
	insertSessionFixture(t, d, sessionFixture{
		id: "nr1", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(3), cwd: nonRepo,
	})

	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err, "GetSessionStats")
	assert.Nil(t, stats.OutcomeStats, "OutcomeStats")
}

// statsCanonPath resolves symlinks so a fixture path compares equal to the
// canonical path `git rev-parse --show-toplevel` prints. On macOS the test
// temp root lives under /var, which is a symlink to /private/var.
func statsCanonPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err, "EvalSymlinks %s", path)
	return resolved
}

// TestOutcomeStatsNamesRepoWhoseGHLookupFailed pins that a pull-request
// lookup which fails is reported rather than dropped. Before this, the
// failure went to the daemon log and the response was an ordinary-looking
// block, so a caller reading prs_opened could not tell a genuine count from
// one missing an unknown number of repositories.
func TestOutcomeStatsNamesRepoWhoseGHLookupFailed(t *testing.T) {
	skipIfNoGit(t)
	if _, err := exec.LookPath("gh"); err != nil {
		t.Skipf("gh not available on PATH: %v", err)
	}
	t.Setenv("GH_REPO", "")
	// This repository has no remotes, so gh fails before any network lookup.
	repo := statsOutcomeRepo(t)
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "gh-failed", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: repo,
	})

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "28d", IncludeGitOutcomes: true, GHToken: "test-token",
	})
	require.NoError(t, err, "GetSessionStats")
	out := stats.OutcomeStats
	require.NotNil(t, out, "OutcomeStats")
	assert.Equal(t, 3, out.Commits,
		"the git side of the repository still contributes")
	require.Len(t, out.Skipped, 1,
		"the repository whose gh lookup failed must be named")
	assert.Equal(t, statsCanonPath(t, repo), out.Skipped[0].Repo, "Skipped[0].Repo")
	assert.Equal(t, "pr", out.Skipped[0].Op, "Skipped[0].Op")
	assert.Contains(t, out.Skipped[0].Reason, "no git remotes found",
		"Skipped[0].Reason must carry why the lookup failed")
}

// TestOutcomeStatsNamesRepoWhoseGitLogFailed pins the same contract for the
// commit side: a `git log` that fails drops the repository's commits, and the
// response has to say so.
func TestOutcomeStatsNamesRepoWhoseGitLogFailed(t *testing.T) {
	skipIfNoGit(t)
	repo := t.TempDir()
	statsInitRepoAt(t, repo)
	// This log-only setting fails on every platform while repository
	// discovery and author lookup still work.
	statsRunGit(t, repo, nil, "config", "log.showSignature", "invalid")
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "log-failed", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: repo,
	})

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "28d", IncludeGitOutcomes: true,
	})
	require.NoError(t, err, "GetSessionStats")
	require.NotNil(t, stats.OutcomeStats,
		"a block that reports the skip must be returned, not nil")
	out := stats.OutcomeStats
	assert.Zero(t, out.ReposActive,
		"a repository whose log failed is not active")
	require.Len(t, out.Skipped, 1,
		"the repository whose git log failed must be named")
	assert.Equal(t, statsCanonPath(t, repo), out.Skipped[0].Repo, "Skipped[0].Repo")
	assert.Equal(t, "log", out.Skipped[0].Op, "Skipped[0].Op")
	assert.Contains(t, out.Skipped[0].Reason, "bad boolean config value",
		"Skipped[0].Reason must carry why the lookup failed")
}

// TestOutcomeStatsSkippedEmptyWhenNothingFailed pins that the new field stays
// empty on the ordinary path, so its presence means something really was
// missed.
func TestOutcomeStatsSkippedEmptyWhenNothingFailed(t *testing.T) {
	skipIfNoGit(t)
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "nothing-failed", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: statsOutcomeRepo(t),
	})

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "28d", IncludeGitOutcomes: true,
	})
	require.NoError(t, err, "GetSessionStats")
	require.NotNil(t, stats.OutcomeStats, "OutcomeStats")
	assert.Empty(t, stats.OutcomeStats.Skipped, "Skipped")
}

// TestOutcomeStatsNamesRepoWithoutAuthorEmail verifies that a missing author
// is reported while another repository still contributes its commit counts.
func TestOutcomeStatsNamesRepoWithoutAuthorEmail(t *testing.T) {
	skipIfNoGit(t)
	repo := statsOutcomeRepo(t)
	// AuthorEmail's runner strips GIT_CONFIG_GLOBAL and reads global config,
	// so isolate HOME and XDG_CONFIG_HOME as well as the fixture commands.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	missingAuthor := t.TempDir()
	statsInitRepoAt(t, missingAuthor)
	statsCommitFile(t, missingAuthor, "a.txt", "one line\n", "initial commit")
	statsRunGit(t, missingAuthor, nil, "config", "--unset", "user.email")

	d := testDB(t)
	for i, cwd := range []string{repo, missingAuthor} {
		insertSessionFixture(t, d, sessionFixture{
			id: "author-" + strconv.Itoa(i), agent: "claude", userMsgs: 5,
			startedAt: hoursAgo(5), cwd: cwd,
		})
	}

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "28d", IncludeGitOutcomes: true,
	})
	require.NoError(t, err, "GetSessionStats")
	require.NotNil(t, stats.OutcomeStats, "OutcomeStats")
	out := stats.OutcomeStats
	assert.Equal(t, 1, out.ReposActive)
	assert.Equal(t, 3, out.Commits, "the configured repository still contributes")
	require.Len(t, out.Skipped, 1)
	assert.Equal(t, statsCanonPath(t, missingAuthor), out.Skipped[0].Repo)
	assert.Equal(t, "author", out.Skipped[0].Op)
	assert.Equal(t, "no author email configured", out.Skipped[0].Reason)
}

func TestGetSessionStats_OutcomeStatsUnionsCheckouts(t *testing.T) {
	skipIfNoGit(t)
	for _, tc := range []struct {
		name             string
		linked, noOrigin bool
		active           int
	}{
		{name: "clones", active: 1},
		{name: "distinct origins", noOrigin: true, active: 2},
		{name: "linked", linked: true, active: 1},
		{name: "linked without origin", linked: true, noOrigin: true, active: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			main := filepath.Join(t.TempDir(), "main")
			statsInitRepoAt(t, main)
			statsCommitFile(t, main, "base.txt", "base\n", "base")
			other := filepath.Join(t.TempDir(), "feature")
			if tc.linked {
				statsRunGit(t, main, nil, "worktree", "add", "-b", "feature", other)
			} else {
				statsRunGit(t, main, nil, "clone", "--quiet", main, other)
				statsRunGit(t, other, nil, "config", "user.email", "test@example.com")
				statsRunGit(t, other, nil, "config", "commit.gpgsign", "false")
			}
			statsCommitFile(t, main, "main.txt", "one\ntwo\n", "main work")
			statsCommitFile(t, other, "feature.txt", "feature\n", "feature work")
			for i, repo := range []string{main, other} {
				if !tc.noOrigin {
					statsRunGit(t, repo, nil, "config", "remote.origin.url", "https://example.com/team/repo.git")
				}
				insertSessionFixture(t, d, sessionFixture{
					id: fmt.Sprintf("checkout-%d", i), agent: "claude", userMsgs: 1,
					startedAt: hoursAgo(1), cwd: repo,
				})
			}
			filter := StatsFilter{
				Since:              time.Now().Add(-24 * time.Hour).UTC().Format(time.DateOnly),
				Until:              time.Now().Add(24 * time.Hour).UTC().Format(time.DateOnly),
				IncludeGitOutcomes: true,
			}
			for range 2 { // Check both fresh computation and cached commit data.
				stats, err := d.GetSessionStats(t.Context(), filter)
				require.NoError(t, err)
				require.NotNil(t, stats.OutcomeStats)
				assert.Equal(t, &StatsOutcomeStats{ReposActive: tc.active, Commits: 3, LOCAdded: 4, FilesChanged: 3}, stats.OutcomeStats)
			}
			var entries int
			require.NoError(t, d.RawReader().QueryRowContext(t.Context(), "SELECT count(*) FROM git_cache").Scan(&entries))
			wantLogs := 2
			if tc.linked {
				wantLogs = 1
			}
			assert.Equal(t, wantLogs, entries, "one branch log per clone")
		})
	}
}

func TestGetSessionStats_ArchiveOnlySkipsHostOutcomes(t *testing.T) {
	skipIfNoGit(t)
	d := testDB(t)
	repo := statsOutcomeRepo(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "archived-outcomes", agent: "claude", userMsgs: 5, startedAt: hoursAgo(5), cwd: repo,
	})
	ordinary, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "28d", IncludeGitOutcomes: true})
	require.NoError(t, err)
	require.NotNil(t, ordinary.OutcomeStats)
	require.Equal(t, 3, ordinary.OutcomeStats.Commits)
	require.NoError(t, d.EnableArchiveOnly(t.Context()))
	archived, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "28d", IncludeGitOutcomes: true, IncludeGitHubOutcomes: true, GHToken: "unused-token",
	})
	require.NoError(t, err)
	assert.Nil(t, archived.OutcomeStats)
}

func TestGetSessionStats_QwenRequests(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSessionFixture(t, d, sessionFixture{id: "qwen:turn", agent: "qwen", userMsgs: 3, startedAt: hoursAgo(1)})
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "qwen:turn", []db.UsageEvent{
		{Source: "qwen", Model: "flash", InputTokens: 19000, OutputTokens: 200},
		{Source: "qwen", Model: "flash", InputTokens: 5000, CacheReadInputTokens: 16000, OutputTokens: 400},
	}))
	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "28d"})
	require.NoError(t, err)
	assert.EqualValues(t, 600, stats.ModelMix.ByTokens["flash"])
	require.NotNil(t, stats.CacheEconomics)
	assert.InDelta(t, 0.4, stats.CacheEconomics.CacheHitRatio.Overall, 1e-6)
}

func TestStatsUsageCrossSessionKeys(t *testing.T) {
	d := testDB(t)
	const ts = "2026-08-10T09:00:00Z"
	insertSessionFixture(t, d, sessionFixture{id: "s", agent: "claude", userMsgs: 3, startedAt: ts})
	for i := range 2 {
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Ordinal: i, Role: "assistant", Timestamp: ts, Model: "test", ClaudeMessageID: "reply", ClaudeRequestID: "request", TokenUsage: jsontext.Value(`{"output_tokens":200}`), OutputTokens: 200})
	}
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "s", []db.UsageEvent{{SessionID: "s", Source: "provider_event", OccurredAt: ts, Model: "test", DedupKey: "local", OutputTokens: 100}}))
	from, err := time.Parse(time.RFC3339, ts)
	require.NoError(t, err)
	_, _, facts, err := d.readSessionStatsFacts(t.Context(), StatsFilter{Timezone: "UTC"}, from.Add(-time.Hour), from.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, facts.session("s").usageKeys, 1)
}

func TestGetSessionStats_CacheEconomics_Subagent(t *testing.T) {
	d := testDB(t)
	const model = "claude-test-subagent"
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: model, InputPerMTok: money.MustParseDollars("10"),
		CacheReadPerMTok: money.MustParseDollars("1"),
	}}))
	insertSessionFixture(t, d, sessionFixture{id: "parent", agent: "claude", userMsgs: 3, startedAt: hoursAgo(3)})
	insertSessionFixture(t, d, sessionFixture{id: "child", agent: "claude", userMsgs: 1, startedAt: hoursAgo(2), relationshipType: "subagent"})
	seedCacheEconomicsMessage(t, d, "parent", 1, model, cacheTokenBreakdown{input: 10})
	seedCacheEconomicsMessage(t, d, "child", 1, model, cacheTokenBreakdown{input: 990, cacheRead: 9000})

	stats, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "28d", ApplyDefaultVisibility: true})
	require.NoError(t, err)
	ce := stats.CacheEconomics
	require.NotNil(t, ce)
	assert.Equal(t, int64(19000), ce.DollarsSpent.Microdollars)
	assert.Equal(t, int64(81000), ce.DollarsSavedVsUncached.Microdollars)
	assert.InDelta(t, 0.9, ce.CacheHitRatio.Overall, 1e-9)
	assert.Equal(t, 1, ce.CacheHitRatio.Buckets[0].Count)
	assert.Zero(t, ce.CacheHitRatio.Buckets[3].Count)
}

func TestOutcomeStatsRetriesLinkedCheckoutAfterLogFailure(t *testing.T) {
	skipIfNoGit(t)
	d := testDB(t)
	main := t.TempDir()
	statsInitRepoAt(t, main)
	statsCommitFile(t, main, "base.txt", "base\n", "base")
	other := filepath.Join(t.TempDir(), "other")
	statsRunGit(t, main, nil, "worktree", "add", "--detach", other)
	statsRunGit(t, main, nil, "config", "remote.origin.url", "https://example.com/team/repo.git")
	statsRunGit(t, main, nil, "config", "extensions.worktreeConfig", "true")
	statsRunGit(t, main, nil, "config", "--worktree", "log.showSignature", "invalid")
	var stats SessionStats
	now := time.Now()
	require.NoError(t, d.computeOutcomeStats(t.Context(), &stats, StatsFilter{}, now.AddDate(-1, 0, 0), now.AddDate(0, 0, 1), []string{main, other}))
	out := stats.OutcomeStats
	require.NotNil(t, out)
	require.Len(t, out.Skipped, 1)
	assert.Equal(t, statsCanonPath(t, main), out.Skipped[0].Repo)
	assert.Equal(t, "log", out.Skipped[0].Op)
	assert.Equal(t, 1, out.ReposActive)
	assert.Equal(t, 1, out.Commits)
}

func TestGetSessionStatsExcludesWithdrawnCalls(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "rewind", agent: "codex", userMsgs: 2, messageCount: 4,
		startedAt: hoursAgo(5), durationMin: 10,
	})
	kept := coretest.AsstMsg("rewind", 1, "edited two files")
	kept.ToolCalls = []db.ToolCall{
		{ToolName: "apply_patch", ToolUseID: "edit#0", Category: "Edit"},
		{ToolName: "apply_patch", ToolUseID: "edit#1", Category: "Edit"},
	}
	undone := coretest.AsstMsg("rewind", 3, "read file")
	undone.IsSystem, undone.SourceSubtype = true, "withdrawn"
	read := db.ToolCall{ToolName: "Read", Category: "Read", InputJSON: `{"path":"a.go"}`}
	undone.ToolCalls = []db.ToolCall{read, read, read}
	messages := []db.Message{kept, undone}
	coretest.InsertMessages(t, d.DB, messages...)
	health := signals.ComputeToolHealth(db.ExtractToolCallRows(messages))
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "rewind", db.SessionSignalUpdate{ToolRetryCount: health.RetryCount}))
	stats, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "28d"})
	require.NoError(t, err)
	assert.Equal(t, 1, stats.ToolMix.TotalCalls)
	assert.Equal(t, map[string]int{"Edit": 1}, stats.ToolMix.ByCategory)
	assert.InDelta(t, 1, stats.Distributions.ToolsPerTurn.ScopeAll.Mean, 1e-9)
	require.NotNil(t, stats.Outcomes)
	assert.Zero(t, stats.Outcomes.ToolRetryRate)
}

func TestAccumulateToolMixBindsEachSessionOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	start := hoursAgo(1)
	ids := []string{"a", "b", "c"}
	facts := sessionStatsFactsByID{}
	for _, id := range ids {
		facts[id] = &sessionStatsFacts{id: id, tools: map[string]int{}}
		insertSessionFixture(t, d, sessionFixture{
			id: id, agent: "claude", userMsgs: 1, startedAt: start,
		})
		seedToolCallsByCategory(t, d, id, []string{"Read"})
	}
	coretest.ForceReaderVarLimit(t, d.DB, len(ids))

	require.NoError(t, accumulateToolMix(t.Context(), d.RawReader(), facts, ids))
	for _, id := range ids {
		assert.Equal(t, 1, facts.session(id).tools["Read"], id)
	}
}
