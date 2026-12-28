package coretest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func AssertFrictionRulesVersion(t *testing.T, d *db.DB, sessionID, want string) {
	t.Helper()
	session, err := d.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, want, session.FrictionRulesVersion)
}

// AsstMsg creates an assistant message with the given content.
func AsstMsg(sid string, ordinal int, content string) db.Message {
	return db.Message{
		SessionID:     sid,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     TsZero,
	}
}

func CreateClosedTestDB(
	t *testing.T,
	path string,
	seed func(*db.DB),
) string {
	t.Helper()
	d := OpenUnmanaged(t, path, "closed test db")
	if seed != nil {
		seed(d)
	}
	require.NoError(t, d.Close())
	return path
}

const DefaultAgent = "claude"

const DefaultMachine = "local"

func ExecRawSQLite(t *testing.T, path, query string, args ...any) {
	t.Helper()

	raw, err := sql.Open(db.SQLiteArchiveDriverName, path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
}

// ExplainQueryPlan returns the flattened EXPLAIN QUERY PLAN detail lines for
// query.
func ExplainQueryPlan(t *testing.T, d *db.DB, query string, args ...any) []string {
	t.Helper()

	rows, err := d.Reader().QueryContext(
		t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, details)
	return details
}

// ExplainQueryPlanDetails scans the detail column of an EXPLAIN QUERY PLAN
// result set.
func ExplainQueryPlanDetails(t *testing.T, rows *sql.Rows) []string {
	t.Helper()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return details
}

func FrictionFixture(sessionID string) []db.FrictionFinding {
	ord, call := 3, 0
	at := time.Date(2026, 9, 16, 1, 35, 0, 120000000, time.UTC)
	findings := []db.FrictionFinding{
		{
			SessionID: sessionID, Kind: "correction",
			Detector: "correction.coding", MessageOrdinal: &ord,
			Text: "no, use the other config file", OccurredAt: &at,
			Title:       "[friction/correction] " + sessionID + ": no, use the other config file",
			Fingerprint: "fl1:aa", Seq: 0,
		},
		{
			SessionID: sessionID, Kind: "error", Detector: "error",
			MessageOrdinal: &ord, CallIndex: &call, ToolName: "Bash",
			Text:  `{"error":"boom","success":false}`,
			Title: "[friction/error] Bash: boom", Fingerprint: "fl1:bb",
			Seq: 1,
		},
		{
			SessionID: sessionID, Kind: "pattern",
			Detector:    "pattern.iteration_runaway",
			Label:       "iteration_runaway",
			Text:        "iteration runaway: 150 tool calls with no intervening user message",
			Evidence:    "150 tool calls without a user message 09:00-09:40",
			Title:       "[friction/pattern] " + sessionID + ": iteration runaway",
			Fingerprint: "fl1:cc", Seq: 2,
		},
	}
	return findings
}

// InsertMessages is a helper that inserts messages and fails
// the test on error.
func InsertMessages(tb testing.TB, d *db.DB, msgs ...db.Message) {
	tb.Helper()
	require.NoError(tb, d.InsertMessages(tb.Context(), msgs), "insertMessages")
}

func InsertSession(
	tb testing.TB, d *db.DB, id, project string,
	opts ...func(*db.Session),
) {
	tb.Helper()
	s := db.Session{
		ID:           id,
		Project:      project,
		Machine:      DefaultMachine,
		Agent:        DefaultAgent,
		MessageCount: 1,
	}
	for _, opt := range opts {
		opt(&s)
	}
	require.NoError(tb, d.UpsertSession(tb.Context(), s), "insertSession %s", id)
}

func LegacyPageFile(rollout string) *string {
	p := "/sessions/rollout-2026-09-25T12-00-00-" + LegacyThread + "_" + rollout + ".jsonl"
	return &p
}

const LegacyRoll1 = "22222222-2222-4222-8222-222222222222"

const LegacyThread = "11111111-1111-4111-8111-111111111111"

func MessageCountWrite(id string, count int) db.SessionBatchWrite {
	messages := make([]db.Message, count)
	for i := range messages {
		content := fmt.Sprintf("message-%03d", i)
		messages[i] = db.Message{
			SessionID:     id,
			Ordinal:       i,
			Role:          "user",
			Content:       content,
			ContentLength: len(content),
			Timestamp:     time.Unix(int64(i), 0).UTC().Format(time.RFC3339),
		}
	}
	return db.SessionBatchWrite{
		Session: db.Session{
			ID: id, Project: "project", Machine: DefaultMachine,
			Agent: "claude", MessageCount: count, UserMessageCount: count,
		},
		Messages:        messages,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}
}

// Ptr returns a pointer to v.
func Ptr[T any](v T) *T { return new(v) }

func ReplaceSessionFriction(
	ctx context.Context, d *db.DB, sessionID string,
	findings []db.FrictionFinding, rulesVersion, hash string,
) error {
	return d.UpdateSessionSignals(ctx, sessionID, db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{
			Findings: findings, RulesVersion: rulesVersion, Hash: hash,
		},
	})
}

// SavedTouchLabels returns the final touch label of each call with evidence,
// keyed by message ordinal.
func SavedTouchLabels(t *testing.T, d *db.DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := d.Reader().QueryContext(t.Context(), `SELECT m.ordinal,COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	labels := map[int]string{}
	for rows.Next() {
		var ordinal int
		var call db.ToolCall
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw))
		refs, err := db.DecodeRepositoryTouches(raw)
		require.NoError(t, err)
		if len(refs) > 0 {
			labels[ordinal] = refs[len(refs)-1].DisplayLabel
		}
	}
	require.NoError(t, rows.Err())
	return labels
}

func TempDBPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

// TestTouch returns a valid catalog-safe reference for a remote repository.
func TestTouch(name string) []export.ProjectReference {
	digest := sha256.Sum256([]byte(name))
	key := hex.EncodeToString(digest[:])
	return []export.ProjectReference{{DisplayLabel: name, Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + key, RepositoryKey: "repo1:sha256:" + key, Kind: export.ProjectKindGitRemote, NormalizedRemote: "example.com/" + name}}}
}

// Timestamp constants for test data.
const TsZero = "2024-01-01T00:00:00Z"

// UserMsg creates a user message with the given content.
func UserMsg(sid string, ordinal int, content string) db.Message {
	return db.Message{
		SessionID:     sid,
		Ordinal:       ordinal,
		Role:          "user",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     TsZero,
	}
}

// DayQuery resolves a single-day "day" Query for date/tz against a fixed
// far-future now, so the candidate range is the full local day and the
// report is never partial regardless of the wall clock.
func DayQuery(t *testing.T, date, tz string) activity.Query {
	t.Helper()
	now, err := time.Parse(time.RFC3339, "2030-01-01T00:00:00Z")
	require.NoError(t, err)
	q, err := activity.ResolveQuery(
		activity.QueryInput{Preset: "day", Date: date, Timezone: tz}, now)
	require.NoError(t, err)
	return q
}

func InsertExportSession(t *testing.T, d *db.DB, s db.Session) {
	t.Helper()
	if s.Machine == "" {
		s.Machine = DefaultMachine
	}
	if s.Agent == "" {
		s.Agent = DefaultAgent
	}
	if s.MessageCount == 0 {
		s.MessageCount = 1
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "upsert export session %s", s.ID)
}

func RemoveVisibleProjectionColumns(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER conversation_visible_revise;
ALTER TABLE conversation_messages DROP COLUMN visible_digest;
ALTER TABLE conversation_messages DROP COLUMN visible_text_bytes;
ALTER TABLE conversation_messages DROP COLUMN visible_gap;`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
}

// RepositoryTouchRefs resolves observations as sync does for this archive.
func RepositoryTouchRefs(t *testing.T, d *db.DB, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	refs := make([]export.ProjectReference, 0, len(observations))
	for _, obs := range observations {
		ref, ok := export.RepositoryTouchReference(obs, scope)
		require.True(t, ok)
		refs = append(refs, ref)
	}
	return refs
}

func RepositoryTouchRefsWithRoot(t *testing.T, d *db.DB, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	refs := RepositoryTouchRefs(t, d, observations...)
	for i, obs := range observations {
		if refs[i].Identity != nil && refs[i].Identity.Kind == export.ProjectKindGitRemote {
			if original := export.ResolveProjectReferenceFromObservation(obs, scope); original.Identity != nil {
				refs[i].Identity.RootKey = original.Identity.RootKey
			}
		}
	}
	return refs
}

// RootPlanUsage is a usage root with a final row, one group, a newer
// "left out" outcome, and live capture coverage.
func RootPlanUsage() *db.SessionPlanUsage {
	return &db.SessionPlanUsage{
		HasPlanUsage:    true,
		DataAsOf:        "2026-10-02T09:30:00Z",
		DataStatus:      "available",
		UsageSource:     "wham",
		WeeklyPercent:   new(2.25),
		FiveHourPercent: new(12.5),
		Credits:         new("0E-10"),
		Groups: []db.SessionPlanUsageGroup{{
			Model: "gpt-6", ReasoningEffort: "high", Speed: "standard", ProductExperience: "codex",
			WeeklyPercent: new(2.25), Credits: new("1.5"),
		}},
		Final:           true,
		OutcomeKind:     "left_out",
		OutcomeAt:       "2026-10-03T08:00:00Z",
		HasCoverage:     true,
		LastCaptureAt:   "2026-10-01T12:30:00Z",
		UncapturedTurns: 2,
	}
}

func SeedMessage(
	t *testing.T, d *db.DB, sid string, ordinal int, role, ts, model string,
) {
	t.Helper()
	InsertMessages(t, d, db.Message{
		SessionID: sid,
		Ordinal:   ordinal,
		Role:      role,
		Content:   "x",
		Timestamp: ts,
		Model:     model,
	})
}

// SeedPlanUsageCountSessions writes sessions that cover each plan usage
// count rule:
//
//   - codex-cloud:plan-a (project alpha, machine m1): plan-only, assistant
//     messages gpt-5-codex at 2026-09-10T10:01Z and gpt-5-mini at
//     2026-09-12T23:30Z; capture missed turns, which must not make it
//     partly captured.
//   - codex-cloud:plan-nomsg (project beta, machine m2): plan-only, no
//     assistant message, started 2026-09-11T05:00Z.
//   - codex-cloud:partly (project alpha): an assistant message and a
//     gpt-5-codex usage event at 2026-09-10T12:00Z, 2 turns not captured.
//   - codex-cloud:full (project alpha): an assistant message and a usage
//     event, every turn captured.
//   - claude-a (project alpha): token messages, no plan usage row.
//   - claude-idle (project alpha): no assistant message, no plan usage row.
func SeedPlanUsageCountSessions(t *testing.T, d *db.DB) {
	t.Helper()
	session := func(id, agent, project, machine, started string) db.Session {
		return db.Session{
			ID: id, Project: project, Machine: machine, Agent: agent,
			StartedAt: &started, EndedAt: &started, CreatedAt: started,
			MessageCount: 4, UserMessageCount: 2, DataVersion: 1,
		}
	}
	msg := func(id string, ordinal int, role, model, ts string) db.Message {
		return db.Message{SessionID: id, Ordinal: ordinal, Role: role, Content: role, Model: model, Timestamp: ts}
	}
	userTurns := func(id, ts string) []db.Message {
		return []db.Message{msg(id, 0, "user", "", ts), msg(id, 1, "user", "", ts)}
	}
	captured := func(id string) []db.Message {
		return append(userTurns(id, "2026-09-10T11:00:00Z"),
			msg(id, 2, "assistant", "gpt-5-codex", "2026-09-10T12:00:00Z"))
	}
	event := func(id, model, ts string) db.UsageEvent {
		return db.UsageEvent{
			SessionID: id, Source: "codex-cloud-request", Model: model,
			InputTokens: 100, OutputTokens: 10, OccurredAt: ts, DedupKey: id + ts,
		}
	}
	coverage := func(uncaptured int) *db.SessionPlanUsage {
		return &db.SessionPlanUsage{HasCoverage: true, LastCaptureAt: "2026-09-12T00:00:00Z", UncapturedTurns: uncaptured}
	}
	planA := append(userTurns("codex-cloud:plan-a", "2026-09-10T10:00:00Z"),
		msg("codex-cloud:plan-a", 2, "assistant", "gpt-5-codex", "2026-09-10T10:01:00Z"),
		msg("codex-cloud:plan-a", 3, "assistant", "gpt-5-mini", "2026-09-12T23:30:00Z"))
	planAUsage := RootPlanUsage()
	planAUsage.UncapturedTurns = 3
	claudeMessages := append(userTurns("claude-a", "2026-09-10T09:00:00Z"),
		msg("claude-a", 2, "assistant", "claude-sonnet-4", "2026-09-10T09:01:00Z"))
	claudeMessages[2].TokenUsage = []byte(`{"input_tokens":5,"output_tokens":7}`)

	_, err := d.WriteSessionBatch([]db.SessionBatchWrite{
		{
			Session:  session("codex-cloud:plan-a", "codex-cloud", "alpha", "m1", "2026-09-10T10:00:00Z"),
			Messages: planA, PlanUsage: planAUsage, ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:   session("codex-cloud:plan-nomsg", "codex-cloud", "beta", "m2", "2026-09-11T05:00:00Z"),
			Messages:  userTurns("codex-cloud:plan-nomsg", "2026-09-11T05:00:00Z"),
			PlanUsage: RootPlanUsage(), ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:     session("codex-cloud:partly", "codex-cloud", "alpha", "m1", "2026-09-10T11:00:00Z"),
			Messages:    captured("codex-cloud:partly"),
			UsageEvents: []db.UsageEvent{event("codex-cloud:partly", "gpt-5-codex", "2026-09-10T12:00:00Z")},
			PlanUsage:   coverage(2), ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:     session("codex-cloud:full", "codex-cloud", "alpha", "m1", "2026-09-10T11:00:00Z"),
			Messages:    captured("codex-cloud:full"),
			UsageEvents: []db.UsageEvent{event("codex-cloud:full", "gpt-5-codex", "2026-09-10T12:00:00Z")},
			PlanUsage:   coverage(0), ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:  session("claude-a", "claude", "alpha", "m1", "2026-09-10T09:00:00Z"),
			Messages: claudeMessages, ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:  session("claude-idle", "claude", "alpha", "m1", "2026-09-10T09:00:00Z"),
			Messages: userTurns("claude-idle", "2026-09-10T09:00:00Z"), ReplaceMessages: true, DataVersion: 1,
		},
	})
	require.NoError(t, err)
}

func SeedTouchSession(t *testing.T, d *db.DB, id, agent, project, cwd string, snap export.ProjectIdentityObservation, turns [][]export.ProjectReference) {
	t.Helper()
	ctx := t.Context()
	InsertSession(t, d, id, project, func(s *db.Session) {
		s.Agent, s.Machine, s.Cwd = agent, "local", cwd
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	snap.SessionID, snap.Machine = id, "local"
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, snap))
	msgs := make([]db.Message, 0, len(turns)*2)
	for i, touches := range turns {
		uOrd, aOrd := i*2, i*2+1
		uTS := fmt.Sprintf("2026-07-28T12:%02d:00Z", uOrd)
		aTS := fmt.Sprintf("2026-07-28T12:%02d:00Z", aOrd)
		msgs = append(msgs, db.Message{SessionID: id, Ordinal: uOrd, Role: "user", Timestamp: uTS})
		m := db.Message{
			SessionID: id, Ordinal: aOrd, Role: "assistant", Timestamp: aTS,
			Model: "model-a", TokenUsage: jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, (i+1)*10)),
		}
		if len(touches) > 0 {
			m.ToolCalls = []db.ToolCall{{ToolUseID: fmt.Sprintf("t%d", i), ToolName: "Edit", Category: "Edit", RepositoryTouches: touches}}
		}
		msgs = append(msgs, m)
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
}

const TestLocalInstallation = "0123456789abcdef0123456789abcdef"

const TestRemoteInstallation = "fedcba9876543210fedcba9876543210"

func TestSessionExportDB(t *testing.T) *db.DB {
	t.Helper()
	d := Open(t)
	require.NoError(t, d.SetDatabaseIDForTest(
		t.Context(), "session-export-db"),
		"set session export database id")
	return d
}

func TimedCall(category, toolUseID, started, completed string) db.ToolCall {
	return db.ToolCall{ToolName: category, Category: category, ToolUseID: toolUseID, ResultEvents: []db.ToolResultEvent{
		{ToolUseID: toolUseID, Source: "tool_execution", Status: "started", Timestamp: started, EventIndex: 0},
		{ToolUseID: toolUseID, Source: "tool_execution", Status: "completed", Timestamp: completed, EventIndex: 1},
	}}
}

func TimingInsertToolResultEvent(
	t *testing.T, d *db.DB, sessionID string, messageOrdinal, callIndex int,
	toolUseID, status, timestamp string, eventIndex int,
) {
	t.Helper()
	_, err := d.Writer().ExecContext(t.Context(), `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index,
			 tool_use_id, source, status, content, timestamp, event_index)
		VALUES (?, ?, ?, ?, 'tool_execution', ?, '', ?, ?)
	`, sessionID, messageOrdinal, callIndex, toolUseID, status, timestamp,
		eventIndex)
	require.NoError(t, err, "timingInsertToolResultEvent %s/%d", sessionID,
		eventIndex)
}

func ToolSession(t *testing.T, d *db.DB, id string, calls ...db.ToolCall) {
	t.Helper()
	started, ended := "2026-03-01T10:00:00Z", "2026-03-01T11:00:00Z"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: id, Project: "sample", Machine: "local", Agent: "claude", StartedAt: &started, EndedAt: &ended,
	}))
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "Run the checks.", SourceUUID: id + "-ask", Timestamp: started},
		{
			SessionID: id, Ordinal: 1, Role: "assistant", Content: "Running them.", SourceUUID: id + "-reply",
			Timestamp: "2026-03-01T10:00:05Z", HasToolUse: true, ToolCalls: calls,
		},
	}))
}

// ToolSummaryChanges walks to the checkpoint in pages of limit and returns the
// tool summary changes by session, failing on a session listed twice.
func ToolSummaryChanges(t *testing.T, d *db.DB, opts db.ConversationExportOptions) (map[string]db.ConversationChange, []db.ConversationChange, string) {
	t.Helper()
	summaries := map[string]db.ConversationChange{}
	var others []db.ConversationChange
	for {
		page, err := d.ExportConversationChanges(t.Context(), opts)
		require.NoError(t, err)
		if opts.Limit > 0 {
			require.LessOrEqual(t, len(page.Changes), opts.Limit, "summaries count toward the page limit")
		}
		for _, change := range page.Changes {
			if change.Type != "tool_summary" {
				others = append(others, change)
				continue
			}
			require.NotContains(t, summaries, change.SessionID, "one walk lists a session's summary once")
			summaries[change.SessionID] = change
		}
		if page.Checkpoint != "" {
			return summaries, others, page.Checkpoint
		}
		require.NotEmpty(t, page.NextCursor)
		opts.Checkpoint, opts.Cursor = "", page.NextCursor
	}
}

// AsstMsgAt creates an assistant message with the given content
// and timestamp.
func AsstMsgAt(
	sid string, ordinal int, content, ts string,
) db.Message {
	m := AsstMsg(sid, ordinal, content)
	m.Timestamp = ts
	return m
}

// CanceledCtx returns an already-canceled context.
func CanceledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func CopyTemplateDBFile(src, dst string, required bool) error {
	data, err := os.ReadFile(src)
	if err != nil {
		if !required && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reading test db template %s: %w", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return fmt.Errorf("writing test db copy %s: %w", dst, err)
	}
	return nil
}

// EmptyDataVersionScopesAfterForTest keeps the real scopes and conditions but
// makes every version after the given one reparse nothing, so a test of one
// version's scope does not break when a later version is added.
func EmptyDataVersionScopesAfterForTest(version int) func() {
	previous, previousUsageOnlyProviders := db.DataVersionScopes, db.DataVersionUsageOnlyProviders
	scopes := maps.Clone(db.DataVersionScopes)
	usageOnlyProviders := maps.Clone(db.DataVersionUsageOnlyProviders)
	for later := version + 1; later <= db.DataVersion; later++ {
		scopes[later] = []parser.AgentType{}
		delete(usageOnlyProviders, later)
	}
	db.DataVersionScopes = scopes
	db.DataVersionUsageOnlyProviders = usageOnlyProviders
	return func() {
		db.DataVersionScopes = previous
		db.DataVersionUsageOnlyProviders = previousUsageOnlyProviders
	}
}

// RequireCanceledErr asserts that err is context.Canceled.
func RequireCanceledErr(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, context.Canceled,
		"expected context.Canceled")
}

// RequireNoError fails the test if err is not nil. Wraps testify's
// require.NoError to preserve the legacy helper signature used throughout
// the package.
func RequireNoError(t *testing.T, err error, msg string) {
	t.Helper()
	require.NoError(t, err, msg)
}

// RequireSessionExists asserts that a session exists and returns it.
func RequireSessionExists(t *testing.T, d *db.DB, id string) *db.Session {
	t.Helper()
	s, err := d.GetSession(t.Context(), id)
	require.NoError(t, err, "GetSession %q", id)
	require.NotNil(t, s, "session %q should exist", id)
	return s
}

// RequireSessionGone asserts that a session does not exist.
func RequireSessionGone(tb testing.TB, d *db.DB, id string) {
	tb.Helper()
	s, err := d.GetSession(tb.Context(), id)
	require.NoError(tb, err, "GetSession %q", id)
	require.Nil(tb, s, "session %q should be gone", id)
}

const TsMidYear = "2024-06-01T10:00:00Z"

const TsZeroS1 = "2024-01-01T00:00:01Z"

// UpdateSignals is a helper that updates session signal columns
// and fails the test on error.
func UpdateSignals(
	t *testing.T, d *db.DB, id string, u db.SessionSignalUpdate,
) {
	t.Helper()
	require.NoError(t, d.UpdateSessionSignals(t.Context(), id, u),
		"updateSignals %s", id)
}

// UserMsgAt creates a user message with the given content and
// timestamp.
func UserMsgAt(
	sid string, ordinal int, content, ts string,
) db.Message {
	m := UserMsg(sid, ordinal, content)
	m.Timestamp = ts
	return m
}

// CollectIDs extracts session IDs for error messages.
func CollectIDs(sessions []db.Session) []string {
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

// InstallDataVersionScopesForTest replaces every version's scope until the
// returned function runs.
func InstallDataVersionScopesForTest(scopes map[int][]parser.AgentType) func() {
	previous, previousSession, previousUsageOnly, previousUsageOnlyProviders := db.DataVersionScopes, db.DataVersionSessionScopes, db.DataVersionUsageOnlyScopes, db.DataVersionUsageOnlyProviders
	db.DataVersionScopes = scopes
	db.DataVersionSessionScopes = nil
	db.DataVersionUsageOnlyScopes = nil
	db.DataVersionUsageOnlyProviders = nil
	return func() {
		db.DataVersionScopes, db.DataVersionSessionScopes, db.DataVersionUsageOnlyScopes, db.DataVersionUsageOnlyProviders = previous, previousSession, previousUsageOnly, previousUsageOnlyProviders
	}
}

const TsHour1 = "2024-01-01T01:00:00Z"

// InstallDataVersionSessionScopesForTest replaces the per-session conditions
// until the returned function runs.
func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := db.DataVersionSessionScopes
	db.DataVersionSessionScopes = scopes
	return func() { db.DataVersionSessionScopes = previous }
}

// FilterWith returns a SessionFilter with Limit defaulted to 100.
func FilterWith(fn func(*db.SessionFilter)) db.SessionFilter {
	f := db.SessionFilter{Limit: 100}
	fn(&f)
	return f
}

// RequireFTS skips the test if FTS is not available.
func RequireFTS(tb testing.TB, d *db.DB) {
	tb.Helper()
	if !d.HasFTS(tb.Context()) {
		tb.Skip("no FTS support")
	}
}

func CancelWriterTransaction(t *testing.T, d *db.DB) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	tx, err := d.Writer().BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "CREATE TEMP TABLE canceled_write_test (value INTEGER)")
	require.NoError(t, err)
	cancel()
}
