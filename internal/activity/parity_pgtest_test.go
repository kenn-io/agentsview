//go:build pgtest || chtest

// This parity test proves that GetActivityReport returns an identical
// activity.Report from the storage backends (SQLite, PostgreSQL, ClickHouse)
// given the same underlying data. One SQLite fixture is built, then pushed
// through the production push paths. Backends that are not configured for
// this run are skipped: PostgreSQL needs TEST_PG_URL, ClickHouse needs
// TEST_CLICKHOUSE_URL.
//
// It lives in internal/activity as an EXTERNAL test package
// (activity_test) rather than inside any backend package: postgres,
// clickhouse, and db all import activity, so an internal activity test that
// imported them would form an import cycle. An external _test package is
// compiled separately and may import all backends. The pgtest and chtest
// tags keep it out of the package's default, backend-free test runs.
package activity_test

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	clickhousestore "go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	postgresstore "go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/storage"
)

// parityDate is a calendar day safely in the past relative to any realistic
// test-run wall clock. A past full day makes activity.Aggregate treat the
// report as complete (partial=false, effective_end == day_end, as_of=nil),
// removing the only source of nondeterminism: each backend calls
// time.Now().UTC() independently, so a current-or-future day could yield
// microsecond-different as_of/effective_end values across the three reports.
const parityDate = "2026-06-14"

// paritySchema is dedicated to this test so it never collides with the shared
// "agentsview" schema that internal/postgres pgtests create and drop. Go runs
// package tests concurrently, so a shared-schema DROP here could wipe another
// package's active schema mid-run.
const paritySchema = "agentsview_daily_report_parity_test"

// parityFixtureSession describes one seeded session and its message stream for
// the parity fixture. Assistant messages carry token_usage JSON so cost is
// exercised through the message-source usage path (no usage_events needed).
type parityFixtureSession struct {
	id        string
	project   string
	gitBranch string
	model     string
	// events is an ordered (role, RFC3339-timestamp) list. Assistant rows get
	// token_usage with the given outputTokens so they contribute cost.
	events       []parityEvent
	outputTokens int
	// relationship overrides the session's relationship_type ("" means
	// "root"); parent sets parent_session_id when non-empty. Subagent and
	// fork sessions must count in every backend's report so the cost
	// totals match daily usage.
	relationship string
	parent       string
}

type parityEvent struct {
	role string
	ts   string
	// toolCompletedAt adds one tool execution whose start is this message's
	// timestamp and whose completion is a non-transcript activity event.
	toolCompletedAt string
	// model and outputTokens override the session defaults for this one
	// assistant message. They exist so the fixture can inject an
	// ineligible (synthetic-model) usage row that every backend must
	// exclude identically. Zero values mean "use the session defaults".
	model        string
	outputTokens int
	// claudeMessageID/claudeRequestID set the message's Claude dedup keys.
	// When the same pair recurs across sessions the usage union dedups to a
	// single first-seen-wins row, exercising the cross-backend ordering of
	// duplicate usage rows.
	claudeMessageID string
	claudeRequestID string
}

// parityFixture returns the sessions seeded into every backend. Two sessions
// overlap on parityDate across two projects and two models (driving peak
// concurrency 2 and multi-key breakdowns); a third, non-overlapping session
// adds a second interval to the alpha/model-x rollups so the breakdowns are
// non-trivial. Three more untimed sessions exercise the usage edge cases the
// dedup/primary-model fixes touched: a resumed/forked pair (parity-d/parity-e)
// sharing one Claude dedup key in the same second (whole-second vs fractional),
// and a zero-cost known-model session (parity-f). All timestamps are well
// inside the day so the report is a full, non-partial day.
func parityFixture() []parityFixtureSession {
	return []parityFixtureSession{
		{
			id: "parity-a", project: "alpha", gitBranch: "main", model: "model-x",
			outputTokens: 1200,
			events: []parityEvent{
				{role: "user", ts: parityDate + "T10:00:00Z"},
				{role: "assistant", ts: parityDate + "T10:02:00Z"},
				{role: "user", ts: parityDate + "T10:05:00Z"},
				{role: "assistant", ts: parityDate + "T10:07:00Z"},
			},
		},
		{
			// Same branch name "main" as parity-a but a different project; the
			// (project, branch) grain must keep them in separate buckets.
			id: "parity-b", project: "beta", gitBranch: "main", model: "model-y",
			outputTokens: 800,
			events: []parityEvent{
				{role: "user", ts: parityDate + "T10:01:00Z"},
				{role: "assistant", ts: parityDate + "T10:03:00Z"},
				{role: "user", ts: parityDate + "T10:06:00Z"},
				{role: "assistant", ts: parityDate + "T10:08:00Z"},
			},
		},
		{
			// Second branch within alpha, so a project carries multiple branches.
			id: "parity-c", project: "alpha", gitBranch: "feature-x", model: "model-x",
			outputTokens: 300,
			events: []parityEvent{
				{role: "user", ts: parityDate + "T14:00:00Z"},
				{role: "assistant", ts: parityDate + "T14:04:00Z"},
				// Ineligible usage row: a synthetic-model assistant message
				// carrying real tokens. Every backend's usage union must drop
				// model == '<synthetic>', so it contributes no cost or output
				// tokens. If any backend failed to exclude it, that backend's
				// totals would diverge and the deep-compare below would fail.
				{
					role: "assistant", ts: parityDate + "T14:06:00Z",
					model: "<synthetic>", outputTokens: 9999,
				},
			},
		},
		{
			// Resumed/forked dedup pair: parity-d and parity-e share one
			// (claude_message_id, claude_request_id) in the same second, one
			// whole-second instant and one fractional. First-seen-wins dedup
			// keeps the earlier whole-second row (500 tokens) on every backend;
			// the later fractional duplicate (9000) is dropped. A text sort of
			// the timestamp would invert them ('.' < 'Z'), so this guards the
			// parsed-instant ordering across backends.
			id: "parity-d", project: "gamma", model: "model-x",
			outputTokens: 500,
			events: []parityEvent{
				{
					role: "assistant", ts: parityDate + "T11:00:00Z",
					claudeMessageID: "dup-m", claudeRequestID: "dup-r",
				},
			},
		},
		{
			id: "parity-e", project: "gamma", model: "model-x",
			outputTokens: 9000,
			events: []parityEvent{
				{
					role: "assistant", ts: parityDate + "T11:00:00.123Z",
					claudeMessageID: "dup-m", claudeRequestID: "dup-r",
				},
			},
		},
		{
			// Zero-cost usage-only session: a single known-model assistant
			// message with zero tokens (zero cost). Every backend must still
			// report model-x as the primary model rather than a blank one.
			id: "parity-f", project: "delta", model: "model-x",
			outputTokens: 0,
			events: []parityEvent{
				{role: "assistant", ts: parityDate + "T12:00:00Z"},
			},
		},
		{
			// Tool completion is stored outside the transcript. Every backend
			// must include it in activity without adding a message row.
			id: "parity-tool", project: "tools", model: "model-x",
			events: []parityEvent{
				{role: "user", ts: parityDate + "T15:00:00Z"},
				{
					role: "assistant", ts: parityDate + "T15:01:00Z",
					toolCompletedAt: parityDate + "T15:02:00Z",
				},
			},
		},
		{
			// A completion between transcript messages resets the gap cap before
			// the later message without double-counting the message interval.
			id: "parity-tool-inline", project: "tools", model: "model-x",
			events: []parityEvent{
				{role: "user", ts: parityDate + "T15:10:00Z"},
				{
					role: "assistant", ts: parityDate + "T15:11:00Z",
					toolCompletedAt: parityDate + "T15:20:00Z",
				},
				{role: "assistant", ts: parityDate + "T15:21:00Z"},
			},
		},
		{
			// A completion just after the report range closes the final message;
			// aggregation clips the interval at the range boundary. The session
			// summary predates the terminal event, as real provider metadata can.
			id: "parity-tool-boundary", project: "tools", model: "model-x",
			events: []parityEvent{
				{
					role: "assistant", ts: parityDate + "T23:59:00Z",
					toolCompletedAt: "2026-06-15T00:01:00Z",
				},
			},
		},
		{
			// Subagent of parity-a: a usage-only single message. Its tokens
			// must count in every backend (the report includes subagent
			// sessions so its cost matches daily usage) and its session row
			// must appear in BySession.
			id: "parity-sub", project: "alpha", model: "model-x",
			outputTokens: 250, relationship: "subagent", parent: "parity-a",
			events: []parityEvent{
				{role: "assistant", ts: parityDate + "T10:03:30Z"},
			},
		},
		{
			// Fork of parity-a with a unique-keyed usage row: a rewound
			// branch's messages are real spend that daily usage counts, so
			// every backend must count its tokens and list its session row.
			id: "parity-fork", project: "alpha", model: "model-x",
			outputTokens: 9000, relationship: "fork", parent: "parity-a",
			events: []parityEvent{
				{role: "assistant", ts: parityDate + "T10:09:00Z"},
			},
		},
		{
			// Fork replaying parity-a's dedup key (same Claude pair as the
			// parity-d/parity-e pair but scoped to this fork): its usage row
			// must collapse in every backend's dedup, contributing a session
			// row but no tokens or cost.
			id: "parity-fork-replay", project: "gamma", model: "model-x",
			outputTokens: 7777, relationship: "fork", parent: "parity-d",
			events: []parityEvent{
				{
					role: "assistant", ts: parityDate + "T11:00:02Z",
					claudeMessageID: "dup-m", claudeRequestID: "dup-r",
				},
			},
		},
		{
			// Candidate starts on both sides of the report boundary. The first
			// row is just outside the safe left pruning bound; the last successor
			// is beyond the right bound and must still close its predecessor.
			id: "parity-edge", project: "edges", model: "model-x",
			events: []parityEvent{
				{role: "user", ts: "2026-06-13T23:54:59Z"},
				{role: "assistant", ts: "2026-06-13T23:59:30Z"},
				{role: "user", ts: parityDate + "T00:00:30Z"},
				{role: "user", ts: parityDate + "T23:59:00Z"},
				{role: "assistant", ts: "2026-06-15T00:20:00Z"},
			},
		},
	}
}

// seedParitySQLite builds the SQLite fixture: pricing rows for the two models
// plus the sessions and messages from parityFixture, all written through the
// public WriteSessionBatchAtomic path so the data matches what a real sync
// would push.
func seedParitySQLite(t *testing.T) *archivedb.DB {
	t.Helper()
	local, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "parity.sqlite")))
	require.NoError(t, err, "opening sqlite fixture")
	t.Cleanup(func() { require.NoError(t, local.Close()) })

	// Explicit pricing for both models so all three backends price the same
	// token amounts identically (the syncs copy model_pricing to each replica).
	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern: "model-x", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"),
			CacheCreationPerMTok: money.MustParseDollars("3.75"), CacheReadPerMTok: money.MustParseDollars("0.3"),
		},
		{
			ModelPattern: "model-y", InputPerMTok: money.MustParseDollars("1"), OutputPerMTok: money.MustParseDollars("5"),
			CacheCreationPerMTok: money.MustParseDollars("1.25"), CacheReadPerMTok: money.MustParseDollars("0.1"),
		},
	}), "seeding pricing")

	var writes []db.SessionBatchWrite
	for _, fs := range parityFixture() {
		writes = append(writes, paritySessionWrite(fs))
	}
	_, err = local.WriteSessionBatchAtomic(t.Context(), writes)
	require.NoError(t, err, "writing fixture sessions")
	return local
}

// paritySessionWrite turns one fixture session into a SessionBatchWrite. The
// session window spans its first and last transcript event; assistant messages
// carry the model and token_usage so they feed the usage path.
func paritySessionWrite(fs parityFixtureSession) db.SessionBatchWrite {
	first := fs.events[0].ts
	last := fs.events[len(fs.events)-1].ts
	firstMsg := "parity " + fs.id
	relationship := fs.relationship
	if relationship == "" {
		relationship = "root"
	}
	sess := db.Session{
		ID:               fs.id,
		Project:          fs.project,
		GitBranch:        fs.gitBranch,
		Machine:          "local",
		Agent:            "claude",
		FirstMessage:     &firstMsg,
		StartedAt:        &first,
		EndedAt:          &last,
		CreatedAt:        first,
		LocalModifiedAt:  &first,
		MessageCount:     len(fs.events),
		UserMessageCount: 1,
		RelationshipType: relationship,
		DataVersion:      1,
	}
	if fs.parent != "" {
		parent := fs.parent
		sess.ParentSessionID = &parent
	}
	msgs := make([]db.Message, 0, len(fs.events))
	for i, ev := range fs.events {
		m := db.Message{
			SessionID:     fs.id,
			Ordinal:       i,
			Role:          ev.role,
			Content:       ev.role + " " + fs.id,
			Timestamp:     ev.ts,
			ContentLength: len(ev.role + " " + fs.id),
		}
		if ev.claudeMessageID != "" {
			m.ClaudeMessageID = ev.claudeMessageID
		}
		if ev.claudeRequestID != "" {
			m.ClaudeRequestID = ev.claudeRequestID
		}
		if ev.role == "assistant" {
			model := fs.model
			if ev.model != "" {
				model = ev.model
			}
			outputTokens := fs.outputTokens
			if ev.outputTokens != 0 {
				outputTokens = ev.outputTokens
			}
			m.Model = model
			usage, _ := json.Marshal(map[string]int{
				"input_tokens":  outputTokens / 2,
				"output_tokens": outputTokens,
			})
			m.TokenUsage = usage
			m.OutputTokens = outputTokens
			m.HasOutputTokens = true
		}
		if ev.toolCompletedAt != "" {
			m.HasToolUse = true
			m.ToolCalls = []db.ToolCall{{
				SessionID: fs.id,
				ToolName:  "sample_tool",
				Category:  "Other",
				ToolUseID: fs.id + "-tool",
				CallIndex: 0,
				ResultEvents: []db.ToolResultEvent{
					{
						ToolUseID: fs.id + "-tool", Source: "tool_execution",
						Status: "started", Timestamp: ev.ts, EventIndex: 0,
					},
					{
						ToolUseID: fs.id + "-tool", Source: "tool_execution",
						Status: "completed", Timestamp: ev.toolCompletedAt, EventIndex: 1,
					},
				},
			}}
		}
		msgs = append(msgs, m)
	}
	return db.SessionBatchWrite{
		Session:         sess,
		Messages:        msgs,
		DataVersion:     1,
		ReplaceMessages: true,
	}
}

// pushParityPostgres pushes the SQLite fixture to PostgreSQL via the production
// Sync and returns a read-only PG store over the same database. The schema is
// dropped before and after so the test is self-contained.
func pushParityPostgres(
	t *testing.T, ctx context.Context, local *archivedb.DB, sessions int,
) *postgresstore.Store {
	t.Helper()
	pgURL := os.Getenv("TEST_PG_URL")
	if pgURL == "" {
		t.Skip("TEST_PG_URL not set; skipping cross-backend parity test")
	}
	dropParitySchema(t, pgURL)
	t.Cleanup(func() { dropParitySchema(t, pgURL) })

	ps, err := postgresstore.New(
		t.Context(), pgURL, paritySchema, local, "parity-machine", true,
		storage.PusherOptions{},
	)
	require.NoError(t, err, "creating pg sync")
	t.Cleanup(func() { require.NoError(t, ps.Close()) })
	require.NoError(t, ps.EnsureSchema(ctx), "ensuring pg schema")

	res, err := ps.Push(ctx, false, nil)
	require.NoError(t, err, "pushing to pg")
	require.Equal(t, sessions, res.SessionsPushed,
		"pg sessions pushed")

	store, err := postgresstore.NewStore(t.Context(), pgURL, paritySchema, true)
	require.NoError(t, err, "opening pg store")
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

// dropParitySchema removes the PG schema so each run starts clean.
func dropParitySchema(t *testing.T, pgURL string) {
	t.Helper()
	// Also called from t.Cleanup, where t.Context() is already canceled.
	ctx := context.WithoutCancel(t.Context())
	store, err := postgresstore.NewStore(ctx, pgURL, paritySchema, true)
	require.NoError(t, err, "opening pg for schema drop")
	defer func() { require.NoError(t, store.Close()) }()
	_, _ = store.DB().ExecContext(ctx, "DROP SCHEMA IF EXISTS "+paritySchema+" CASCADE")
}

// pushParityClickHouse pushes the SQLite fixture to a fresh ClickHouse
// database via the production Sync and returns a read-only store. It
// returns nil when TEST_CLICKHOUSE_URL is unset so PostgreSQL-only runs
// do not skip.
func pushParityClickHouse(
	t *testing.T, ctx context.Context, local *archivedb.DB, sessions int,
) *clickhousestore.Store {
	t.Helper()
	if os.Getenv("TEST_CLICKHOUSE_URL") == "" {
		return nil
	}
	dsn, database := chtest.FreshDatabase(t)
	target := clickhousestore.Target{URL: dsn, Database: database}
	syncer, err := clickhousestore.New(
		ctx, target, local, "parity-machine", storage.PusherOptions{},
	)
	require.NoError(t, err, "creating clickhouse sync")
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	res, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err, "pushing to clickhouse")
	require.Equal(t, sessions, res.SessionsPushed,
		"clickhouse sessions pushed")
	store, err := clickhousestore.NewStore(ctx, target)
	require.NoError(t, err, "opening clickhouse store")
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

// canonicalizeReport sorts the report's order-unspecified slices by a stable
// key so the deep comparison is order-independent. ByProject/ByModel/ByAgent
// are already minutes-then-key sorted by the aggregator, but resorting purely
// by Key guards against any backend-introduced ordering difference among equal
// minutes. BySession is minutes-desc from the aggregator; we resort by
// SessionID so equal-minute ties cannot diverge across backends. Intervals
// needs no canonicalization: Aggregate already sorts it by (start, end,
// sessionID), a total order with no cross-backend ties to break.
func canonicalizeReport(r *activity.Report) {
	sort.Slice(r.ByProject, func(i, j int) bool {
		return r.ByProject[i].Key < r.ByProject[j].Key
	})
	sort.Slice(r.ByModel, func(i, j int) bool {
		return r.ByModel[i].Key < r.ByModel[j].Key
	})
	sort.Slice(r.ByAgent, func(i, j int) bool {
		return r.ByAgent[i].Key < r.ByAgent[j].Key
	})
	sort.Slice(r.ByBranch, func(i, j int) bool {
		if r.ByBranch[i].Project != r.ByBranch[j].Project {
			return r.ByBranch[i].Project < r.ByBranch[j].Project
		}
		return r.ByBranch[i].Branch < r.ByBranch[j].Branch
	})
	sort.Slice(r.BySession, func(i, j int) bool {
		return r.BySession[i].SessionID < r.BySession[j].SessionID
	})
}

// TestGetActivityReportParityAcrossBackends builds one fixture, loads it into
// all three backends through their production push paths, and asserts the three
// GetActivityReport results are byte-for-byte equal after canonicalizing the
// order-unspecified slices. It sweeps several ranges and bucket policies --
// minute, hourly, daily-calendar, a custom sub-day window, and a DST-spanning NY
// month -- so the parity guarantee covers every bucketing path, not just one
// day. Each case resolves against a fixed far-future now so the range is always
// complete (non-partial) and every backend's report is deterministic regardless
// of wall clock.
func TestGetActivityReportParityAcrossBackends(t *testing.T) {
	ctx := t.Context()
	local := seedParitySQLite(t)

	var pgStore *postgresstore.Store
	if os.Getenv("TEST_PG_URL") != "" {
		pgStore = pushParityPostgres(t, ctx, local, len(parityFixture()))
	}
	chStore := pushParityClickHouse(t, ctx, local, len(parityFixture()))
	if pgStore == nil && chStore == nil {
		t.Skip("TEST_PG_URL and TEST_CLICKHOUSE_URL are unset; skipping cross-backend parity")
	}
	assertCandidateParity(t, ctx, local, pgStore, chStore)

	fixedNow, err := time.Parse(time.RFC3339, "2030-01-01T00:00:00Z")
	require.NoError(t, err, "parsing fixed now")

	cases := []struct {
		name  string
		input activity.QueryInput
	}{
		// A single past day -> minute (5m) buckets; carries the full fixture
		// activity and the fixture-sanity assertions below.
		{"day-minute", activity.QueryInput{
			Preset: "day", Date: parityDate, Timezone: "UTC",
		}},
		// A 3-day range -> hourly buckets.
		{"three-day-hourly", activity.QueryInput{
			Preset: "custom", Timezone: "UTC",
			From: "2026-06-12T00:00:00Z", To: "2026-06-15T00:00:00Z",
		}},
		// A 30-day range -> daily calendar buckets.
		{"thirty-day-daily", activity.QueryInput{
			Preset: "custom", Timezone: "UTC",
			From: "2026-05-16T00:00:00Z", To: "2026-06-15T00:00:00Z",
		}},
		// A custom sub-day window that slices into the fixture's morning.
		{"custom-subday", activity.QueryInput{
			Preset: "custom", Timezone: "UTC",
			From: parityDate + "T09:30:00Z", To: parityDate + "T15:00:00Z",
		}},
		// A NY month spanning the March 8 2026 DST transition. The fixture has
		// no March activity, so this asserts every backend produces identical
		// empty aggregation over identical DST-aware calendar bucket boundaries.
		{"dst-month-ny", activity.QueryInput{
			Preset: "month", Date: "2026-03-14", Timezone: "America/New_York",
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := activity.ResolveQuery(tc.input, fixedNow)
			require.NoError(t, err, "resolving query")
			filter := db.AnalyticsFilter{Timezone: tc.input.Timezone}

			sqliteReport := assertParityForCase(t, ctx, q, filter,
				local, pgStore, chStore)

			if tc.name == "day-minute" {
				assertDayMinuteFixtureSanity(t, sqliteReport)
			}
		})
	}
}

func TestActivityReportMessageCountsAcrossBackends(t *testing.T) {
	ctx := t.Context()
	local := seedParitySQLite(t)
	for _, id := range []string{"parity-a", "parity-b", "parity-c", "parity-d"} {
		session, err := local.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)
		session.Project = "message-counts"
		session.StartedAt = new("2026-06-14T09:00:00Z")
		session.EndedAt = new("2026-06-14T11:00:00Z")
		session.IsAutomated = id == "parity-b"
		if id == "parity-c" {
			session.RelationshipType = "subagent"
		}
		messages := []db.Message{
			{Role: "user", Timestamp: "2026-06-14T10:00:00Z"},
			{Role: "assistant", Timestamp: "2026-06-14T10:00:00Z"},
		}
		if id == "parity-a" {
			messages = []db.Message{
				{Role: "user", Timestamp: "2026-06-14T09:59:59Z"},
				{Role: "user", Timestamp: "2026-06-14T12:00:00+02:00"},
				{Role: "assistant", Timestamp: "2026-06-14T10:04:59.999999Z"},
				{Role: "user", Timestamp: "2026-06-14T10:05:00Z"},
				{Role: "assistant", Timestamp: "2026-06-14T10:10:30.499Z"},
				{Role: "assistant", Timestamp: "2026-06-14T10:10:30.500Z"},
				{Role: "user"},
				{Role: "user", Timestamp: "2026-06-14T10:01:00Z", SourceSubtype: "tool_result"},
				{Role: "assistant", Timestamp: "2026-06-14T10:02:00Z", IsSystem: true},
				{Role: "user", Timestamp: "2026-06-14T10:03:00Z", IsSystem: true},
				{Role: "tool", Timestamp: "2026-06-14T10:04:00Z"},
			}
		}
		if id == "parity-d" {
			messages = []db.Message{{Role: "user", Timestamp: "2026-06-14T10:08:00Z"}}
		}
		for i := range messages {
			messages[i].SessionID, messages[i].Ordinal = id, i
			messages[i].Content = "message"
		}
		if id == "parity-b" {
			messages[0].Content = "You are a code reviewer. Review the code."
		}
		session.MessageCount = len(messages)
		_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: *session, Messages: messages, DataVersion: 1, ReplaceMessages: true,
		}})
		require.NoError(t, err)
		stored, err := local.GetSession(ctx, id)
		require.NoError(t, err)
		require.Equal(t, id == "parity-b", stored.IsAutomated)
	}
	stores := map[string]archivedb.ActivityReportArtifactStore{
		"sqlite": local,
	}
	if os.Getenv("TEST_PG_URL") != "" {
		stores["postgres"] = pushParityPostgres(t, ctx, local, len(parityFixture()))
	}
	if store := pushParityClickHouse(t, ctx, local, len(parityFixture())); store != nil {
		stores["clickhouse"] = store
	}
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "custom", Timezone: "UTC", BucketOverride: "5m",
		From: "2026-06-14T10:00:00Z", To: "2026-06-14T10:15:00Z",
	}, time.Date(2026, 6, 14, 10, 10, 30, 500_000_000, time.UTC))
	require.NoError(t, err)
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			// The second build counts messages from inputs a store kept from
			// the first.
			var artifacts activity.CandidateArtifacts
			for range 2 {
				var err error
				artifacts, err = store.BuildActivityReportArtifacts(ctx,
					db.AnalyticsFilter{Project: "message-counts"}, q, nil)
				require.NoError(t, err)
				var user, assistant []int
				for _, bucket := range artifacts.Report.Buckets {
					user = append(user, bucket.UserMessages)
					assistant = append(assistant, bucket.AssistantMessages)
				}
				assert.Equal(t, []int{1, 2, 0}, user)
				assert.Equal(t, []int{3, 0, 1}, assistant)
			}
			page, err := activity.PageSessions(artifacts.Sessions, artifacts.Membership,
				activity.SessionPageOptions{BucketRange: &activity.BucketRange{Start: 1, End: 2}})
			require.NoError(t, err)
			var ids []string
			for _, session := range page.Sessions {
				ids = append(ids, session.SessionID)
			}
			assert.ElementsMatch(t, []string{"parity-a", "parity-d"}, ids)
		})
	}
}

func TestGetActivityReportIncludesTerminalAfterSessionEndAcrossBackends(
	t *testing.T,
) {
	ctx := t.Context()
	local := seedParitySQLite(t)
	var pgStore *postgresstore.Store
	if os.Getenv("TEST_PG_URL") != "" {
		pgStore = pushParityPostgres(t, ctx, local, len(parityFixture()))
	}
	chStore := pushParityClickHouse(t, ctx, local, len(parityFixture()))
	if pgStore == nil && chStore == nil {
		t.Skip("TEST_PG_URL and TEST_CLICKHOUSE_URL are unset; skipping cross-backend parity")
	}

	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-06-15", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	filter := db.AnalyticsFilter{Timezone: "UTC"}

	sqliteReport, err := local.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)

	reports := []struct {
		name   string
		report activity.Report
	}{
		{name: "sqlite", report: sqliteReport},
	}
	if pgStore != nil {
		pgReport, err := pgStore.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		reports = append(reports, struct {
			name   string
			report activity.Report
		}{name: "postgres", report: pgReport})
	}
	if chStore != nil {
		chReport, err := chStore.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		reports = append(reports, struct {
			name   string
			report activity.Report
		}{name: "clickhouse", report: chReport})
	}
	for _, backend := range reports {
		t.Run(backend.name, func(t *testing.T) {
			bySession := make(map[string]activity.SessionRow,
				len(backend.report.BySession))
			for _, session := range backend.report.BySession {
				bySession[session.SessionID] = session
			}
			require.Contains(t, bySession, "parity-tool-boundary")
			row := bySession["parity-tool-boundary"]
			require.NotNil(t, row.AgentMinutes)
			require.InDelta(t, 1.0, *row.AgentMinutes, 1e-9,
				"terminal completion after ended_at must close next-day activity")
		})
	}
}

func assertCandidateParity(
	t *testing.T, ctx context.Context,
	local *archivedb.DB, pgStore *postgresstore.Store, chStore *clickhousestore.Store,
) {
	t.Helper()
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: parityDate, Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)

	fixture := parityFixture()
	ids := make([]string, 0, len(fixture))
	events := make([]activity.ActivityEvent, 0)
	for _, session := range fixture {
		ids = append(ids, session.id)
		for ordinal, event := range session.events {
			model := ""
			if event.role == "assistant" {
				model = session.model
				if event.model != "" {
					model = event.model
				}
			}
			events = append(events, activity.ActivityEvent{
				SessionID: session.id, Ordinal: ordinal, Role: event.role,
				Timestamp: event.ts, Model: model,
			})
		}
	}
	want := activity.PairActivityEvents(
		events, q.RangeStart, q.EffectiveEnd,
		time.Duration(q.GapCapSeconds)*time.Second,
	)
	want = append(want, activity.IntervalCandidate{
		SessionID:    "parity-tool",
		StartOrdinal: 1,
		EndOrdinal:   1,
		Start:        time.Date(2026, 6, 14, 15, 1, 0, 0, time.UTC),
		End:          time.Date(2026, 6, 14, 15, 2, 0, 0, time.UTC),
		ClosingRole:  "tool",
		PriorModel:   "model-x",
	}, activity.IntervalCandidate{
		SessionID:    "parity-tool-inline",
		StartOrdinal: 1,
		EndOrdinal:   2,
		Start:        time.Date(2026, 6, 14, 15, 20, 0, 0, time.UTC),
		End:          time.Date(2026, 6, 14, 15, 21, 0, 0, time.UTC),
		ClosingRole:  "assistant",
		ClosingModel: "model-x",
		PriorModel:   "model-x",
	}, activity.IntervalCandidate{
		SessionID:    "parity-tool-boundary",
		StartOrdinal: 0,
		EndOrdinal:   0,
		Start:        time.Date(2026, 6, 14, 23, 59, 0, 0, time.UTC),
		End:          time.Date(2026, 6, 15, 0, 1, 0, 0, time.UTC),
		ClosingRole:  "tool",
		PriorModel:   "model-x",
	})
	sort.Slice(want, func(i, j int) bool {
		if !want[i].Start.Equal(want[j].Start) {
			return want[i].Start.Before(want[j].Start)
		}
		if want[i].SessionID != want[j].SessionID {
			return want[i].SessionID < want[j].SessionID
		}
		return want[i].StartOrdinal < want[j].StartOrdinal
	})
	collect := func(source activity.CandidateSource) []activity.IntervalCandidate {
		t.Helper()
		var candidates []activity.IntervalCandidate
		require.NoError(t, source(ctx, func(candidate activity.IntervalCandidate) error {
			candidates = append(candidates, candidate)
			return nil
		}))
		return candidates
	}

	require.Equal(t, want, collect(local.ActivityReportCandidateSource(ids, q)))
	if pgStore != nil {
		require.Equal(t, want, collect(pgStore.ActivityReportCandidateSource(ids, q)))
	}
	if chStore != nil {
		require.Equal(t, want, collect(chStore.ActivityReportCandidateSource(ids, q)))
	}
}

// assertParityForCase queries every configured backend with the resolved query
// and filter, asserts the range is complete, deep-compares the canonicalized
// reports against SQLite, and returns the canonicalized SQLite
// report so the caller can run case-specific fixture assertions on it.
func assertParityForCase(
	t *testing.T, ctx context.Context, q activity.Query,
	filter db.AnalyticsFilter,
	local *archivedb.DB, pgStore *postgresstore.Store, chStore *clickhousestore.Store,
) activity.Report {
	t.Helper()

	sqliteReport, err := local.GetActivityReport(ctx, filter, q)
	require.NoError(t, err, "sqlite GetActivityReport")

	require.False(t, sqliteReport.Partial, "past range must be complete")

	canonicalizeReport(&sqliteReport)
	if pgStore != nil {
		pgReport, err := pgStore.GetActivityReport(ctx, filter, q)
		require.NoError(t, err, "pg GetActivityReport")
		canonicalizeReport(&pgReport)
		require.Equal(t, sqliteReport, pgReport,
			"SQLite and PostgreSQL activity reports diverge")
	}
	if chStore != nil {
		chReport, err := chStore.GetActivityReport(ctx, filter, q)
		require.NoError(t, err, "clickhouse GetActivityReport")
		canonicalizeReport(&chReport)
		require.Equal(t, sqliteReport, chReport,
			"SQLite and ClickHouse activity reports diverge")
	}
	return sqliteReport
}

// assertDayMinuteFixtureSanity checks the day-minute report actually exercises
// the fixture: a full day with peak concurrency 2, thirteen sessions, non-zero
// cost, and exactly 22550 output tokens. The token total proves the
// synthetic-model usage row (9999 tokens) is excluded, the dedup pair
// keeps its complete 9000-token snapshot with earlier attribution, the
// subagent's and unique fork's tokens count, and the replaying fork's do not --
// not merely that the backends agree on a wrong number. The deep-compare above
// extends those guarantees, plus the zero-cost primary-model fallback, to PG
// and ClickHouse.
func assertDayMinuteFixtureSanity(t *testing.T, r activity.Report) {
	t.Helper()
	require.False(t, r.Partial, "fixture day must be a full day")
	require.Equal(t, 2, r.Peak.Agents, "fixture must reach peak concurrency 2")
	require.Equal(t, 13, r.Totals.Sessions, "fixture session count")
	require.Positive(t, r.Totals.Cost.Microdollars, "fixture must exercise cost")
	// 2400 (parity-a) + 1600 (parity-b) + 300 (parity-c; synthetic 9999 row
	// excluded) + 9000 (parity-d receives parity-e's complete snapshot) +
	// 0 (parity-e deduped away;
	// parity-f zero-cost) + 250 (parity-sub) + 9000 (parity-fork, unique)
	// + 0 (parity-fork-replay deduped away) = 22550.
	require.Equal(t, 22550, r.Totals.OutputTokens,
		"synthetic row excluded, dedup collapses, subagent and unique fork count")

	bySession := map[string]activity.SessionRow{}
	for _, s := range r.BySession {
		bySession[s.SessionID] = s
	}
	require.Contains(t, bySession, "parity-sub",
		"subagent session must appear in the report")
	require.Contains(t, bySession, "parity-fork",
		"fork session must appear in the report")
	require.Equal(t, 9000, bySession["parity-fork"].OutputTokens,
		"unique fork usage counts toward the report")
	require.Contains(t, bySession, "parity-fork-replay",
		"replaying fork still appears as a session row")
	require.Equal(t, 0, bySession["parity-fork-replay"].OutputTokens,
		"replayed fork usage dedups away")
	require.Contains(t, bySession, "parity-d")
	require.Contains(t, bySession, "parity-e")
	require.Contains(t, bySession, "parity-f")
	require.Equal(t, 9000, bySession["parity-d"].OutputTokens,
		"complete snapshot is attributed to the earlier session")
	require.Equal(t, 0, bySession["parity-e"].OutputTokens,
		"the later fractional duplicate is dropped")
	require.Equal(t, "model-x", bySession["parity-f"].PrimaryModel,
		"zero-cost usage still reports its known model as primary")
	require.NotNil(t, bySession["parity-tool-inline"].AgentMinutes)
	require.InDelta(t, 7.0, *bySession["parity-tool-inline"].AgentMinutes, 1e-9,
		"inline completion resets the gap cap before the final message")
	require.NotNil(t, bySession["parity-tool-boundary"].AgentMinutes)
	require.InDelta(t, 1.0, *bySession["parity-tool-boundary"].AgentMinutes, 1e-9,
		"post-range completion closes the final in-range message")

	// Empty branches survive only when they carry minutes or cost.
	type branchKey struct{ project, branch string }
	byBranch := map[branchKey]activity.BranchKeyMinutes{}
	for _, b := range r.ByBranch {
		byBranch[branchKey{b.Project, b.Branch}] = b
	}
	require.Contains(t, byBranch, branchKey{"alpha", "main"},
		"alpha/main bucket")
	require.Contains(t, byBranch, branchKey{"beta", "main"},
		"beta/main is distinct from alpha/main under the (project, branch) grain")
	require.Contains(t, byBranch, branchKey{"alpha", "feature-x"},
		"a project can carry multiple branches")
	require.Contains(t, byBranch, branchKey{"gamma", ""},
		"empty branch bucket")
	require.NotContains(t, byBranch, branchKey{"delta", ""},
		"zero-cost zero-minute branch bucket is dropped like any zero row")
}

func TestWaitingLauncherParityAcrossBackends(t *testing.T) {
	ctx := t.Context()
	local := seedParitySQLite(t)
	child := paritySessionWrite(parityFixtureSession{id: "linked-run", project: "waiting", events: []parityEvent{{role: "user", ts: "2026-06-14T10:00:00Z"}, {role: "assistant", ts: "2026-06-14T10:04:00Z"}}})
	child.Session.Agent = "codex"
	nativeRoot := paritySessionWrite(parityFixtureSession{id: "native-root", project: "native", events: []parityEvent{{role: "user", ts: "2026-06-13T10:00:00Z"}, {role: "assistant", ts: "2026-06-13T10:02:00Z"}}})
	native := paritySessionWrite(parityFixtureSession{id: "native-middle", project: "native", parent: "native-root", relationship: "subagent", events: []parityEvent{{role: "user", ts: "2026-06-13T10:00:00Z"}, {role: "assistant", ts: "2026-06-13T10:02:00Z"}}})
	nativeRun := paritySessionWrite(parityFixtureSession{id: "native-run", project: "native", events: []parityEvent{{role: "user", ts: "2026-06-14T10:00:00Z"}, {role: "assistant", ts: "2026-06-14T10:04:00Z"}}})
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
		paritySessionWrite(parityFixtureSession{id: "quiet-launcher", project: "waiting", events: []parityEvent{{role: "user", ts: "2026-06-13T10:00:00Z"}, {role: "assistant", ts: "2026-06-13T10:02:00Z"}}}),
		child, nativeRoot, native, nativeRun,
	})
	require.NoError(t, err)
	_, err = local.SetSessionExternalParent(ctx, "linked-run", "quiet-launcher")
	require.NoError(t, err)
	_, err = local.SetSessionExternalParent(ctx, "native-run", "native-middle")
	require.NoError(t, err)
	var pgStore *postgresstore.Store
	if os.Getenv("TEST_PG_URL") != "" {
		pgStore = pushParityPostgres(t, ctx, local, len(parityFixture())+5)
	}
	chStore := pushParityClickHouse(t, ctx, local, len(parityFixture())+5)
	if pgStore == nil && chStore == nil {
		t.Skip("no replica configured")
	}
	q, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: parityDate, Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report := assertParityForCase(t, ctx, q, db.AnalyticsFilter{Timezone: "UTC", Project: "waiting"}, local, pgStore, chStore)
	assert.Equal(t, 1, report.InteractivePeak.Agents)
	assert.Equal(t, 2, report.Peak.Agents)
	assert.Equal(t, 1, report.Totals.Sessions)
	filtered := assertParityForCase(t, ctx, q, db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: "claude"}, local, pgStore, chStore)
	assert.Equal(t, 1, filtered.InteractivePeak.Agents)
	nativeReport := assertParityForCase(t, ctx, q, db.AnalyticsFilter{Timezone: "UTC", Project: "native"}, local, pgStore, chStore)
	assert.Zero(t, nativeReport.InteractivePeak.Agents)
}
