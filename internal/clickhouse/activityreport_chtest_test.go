//go:build chtest

package clickhouse

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/storage"
)

func TestActivityReportParentlessAutomatedWorker(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	for _, tc := range []struct {
		id         string
		parent     *string
		automated  bool
		kind       string
		entrypoint string
		rel        string
	}{
		{"worker", nil, false, "", "", "subagent"},
		{"script", nil, true, "non-interactive", "", ""},
		{"claude-panel", nil, true, "", "sdk-cli", "subagent"},
		{"child", new("worker"), true, "", "", "subagent"},
	} {
		prompt := "Explain this function."
		if tc.automated {
			prompt = "You are a code reviewer. Review this function."
		}
		sess := fixtureSession(tc.id, "project-a", prompt, "2026-10-01T10:00:00Z", 2)
		sess.EndedAt = new("2026-10-01T10:01:00Z")
		sess.RelationshipType = tc.rel
		sess.ParentSessionID = tc.parent
		sess.IsAutomated = tc.automated
		sess.SessionKind = tc.kind
		sess.Entrypoint = tc.entrypoint
		_, err := local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: sess,
			Messages: []db.Message{
				fixtureMessage(tc.id, 0, "user", prompt, "2026-10-01T10:00:00Z"),
				fixtureMessage(tc.id, 1, "assistant", "The explanation.", "2026-10-01T10:01:00Z"),
			},
			DataVersion: db.CurrentDataVersion(), ReplaceMessages: true,
		}})
		require.NoError(t, err)
	}
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-10-01", Timezone: "UTC",
	}, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := store.GetActivityReport(t.Context(), db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true}, q)
	require.NoError(t, err)
	assert.Equal(t, 2, report.Totals.SubagentSessions)
	assert.Equal(t, 2, report.Totals.AutomatedSessions)
	assert.Zero(t, report.Totals.InteractiveSessions)
}

func TestStoreActivityReportAndRecentEdits(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	ctx := t.Context()
	fixedNow := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-01-10", Timezone: "UTC",
	}, fixedNow)
	require.NoError(t, err)

	report, err := store.GetActivityReport(ctx, db.AnalyticsFilter{
		Timezone:         "UTC",
		IncludeSubagents: true,
	}, q)
	require.NoError(t, err)
	assert.False(t, report.Partial)
	assert.Equal(t, 2, report.Totals.Sessions,
		"alpha root and its subagent child on 2026-01-10")

	edits, err := store.RecentFileActivity(ctx, db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, edits.Files, 1)
	assert.Equal(t, "alpha", edits.Files[0].Project)
	assert.Equal(t, "src/main.go", edits.Files[0].FilePath)
	assert.Equal(t, 1, edits.Files[0].CallCount)
	assert.Equal(t, fixtureAlphaID, edits.Files[0].LastSessionID)
}

func TestActivityReportIncludesSessionWithOnlyToolEventInWindow(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	const sessionID = "ch-tool-window"
	started := "2026-01-09T10:00:00.000Z"
	called := "2026-01-09T10:01:00.000Z"
	completed := "2026-01-10T12:00:00.000Z"
	sess := fixtureSession(sessionID, "tools", "run the sample", started, 2)
	sess.EndedAt = &started
	call := fixtureMessage(sessionID, 1, "assistant", "", called, db.ToolCall{
		ToolName:  "sample_tool",
		Category:  "Other",
		ToolUseID: "sample-call",
		ResultEvents: []db.ToolResultEvent{
			{
				ToolUseID: "sample-call", Source: "tool_execution",
				Status: "started", Timestamp: called, EventIndex: 0,
			},
			{
				ToolUseID: "sample-call", Source: "tool_execution",
				Status: "completed", Timestamp: completed, EventIndex: 1,
			},
		},
	})
	call.HasToolUse = true
	_, err := local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session: sess,
		Messages: []db.Message{
			fixtureMessage(sessionID, 0, "user", "run the sample", started),
			call,
		},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	fixedNow := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-01-10", Timezone: "UTC",
	}, fixedNow)
	require.NoError(t, err)
	report, err := store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, q)
	require.NoError(t, err)
	ids := make([]string, 0, len(report.BySession))
	for _, row := range report.BySession {
		ids = append(ids, row.SessionID)
	}
	assert.Contains(t, ids, sessionID,
		"a session whose only in-window activity is a tool_execution event must appear")
}

// TestActivityReportUsageHandlesOversizedClaudeSnapshotKeys pushes enough
// distinct Claude (message_id, request_id) pairs that inlining them into the
// peer query would exceed ClickHouse's default 256 KiB query size. The peer
// session outside the candidate set carries fuller snapshots for some of
// those pairs, so the report must both survive the key volume and still pick
// the peer token rows while attributing them to the earliest session.
func TestActivityReportUsageHandlesOversizedClaudeSnapshotKeys(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()

	const (
		candidateSessions   = 25
		messagesPerSession  = 60
		peerSnapshotCount   = 40
		idPadding           = 96
		clickHouseMaxQuery  = 262144
		candidateOutput     = 2
		peerOutput          = 5
		candidateTokenUsage = `{"input_tokens":1,"output_tokens":2}`
		peerTokenUsage      = `{"input_tokens":1,"output_tokens":5}`
	)
	pad := strings.Repeat("x", idPadding)
	messageID := func(session, ordinal int) string {
		return fmt.Sprintf("msg_%s_%03d_%03d", pad, session, ordinal)
	}
	requestID := func(session, ordinal int) string {
		return fmt.Sprintf("req_%s_%03d_%03d", pad, session, ordinal)
	}

	var writes []db.SessionBatchWrite
	inlinedPairBytes := 0
	for i := range candidateSessions {
		id := fmt.Sprintf("ch-snapshot-cand-%03d", i)
		started := time.Date(2026, 1, 10, 1, i, 0, 0, time.UTC)
		sess := fixtureSession(id, "snapshot", "candidate", started.Format(time.RFC3339Nano), messagesPerSession+1)
		msgs := []db.Message{fixtureMessage(id, 0, "user", "candidate", started.Format(time.RFC3339Nano))}
		for j := range messagesPerSession {
			ts := started.Add(time.Duration(j+1) * time.Second).Format(time.RFC3339Nano)
			m := fixtureMessage(id, j+1, "assistant", "reply", ts)
			m.ClaudeMessageID = messageID(i, j)
			m.ClaudeRequestID = requestID(i, j)
			m.TokenUsage = []byte(candidateTokenUsage)
			msgs = append(msgs, m)
			inlinedPairBytes += len("('" + m.ClaudeMessageID + "', '" + m.ClaudeRequestID + "'), ")
		}
		writes = append(writes, db.SessionBatchWrite{
			Session: sess, Messages: msgs, DataVersion: 1, ReplaceMessages: true,
		})
	}
	require.Greater(t, inlinedPairBytes, clickHouseMaxQuery,
		"fixture must exceed the ClickHouse query size limit when pairs are inlined")

	// The peer session ended before the report day, so it is not a candidate.
	// Its transcript copies the first candidate's snapshots one second later
	// with more output tokens, which is the fuller snapshot the survivor
	// selection must keep and attribute to the earlier candidate session.
	const peerID = "ch-snapshot-peer"
	peerStarted := time.Date(2026, 1, 9, 12, 0, 0, 0, time.UTC)
	peer := fixtureSession(peerID, "snapshot", "peer", peerStarted.Format(time.RFC3339Nano), peerSnapshotCount+1)
	peerMsgs := []db.Message{fixtureMessage(peerID, 0, "user", "peer", peerStarted.Format(time.RFC3339Nano))}
	candidateZeroStart := time.Date(2026, 1, 10, 1, 0, 0, 0, time.UTC)
	for j := range peerSnapshotCount {
		ts := candidateZeroStart.Add(time.Duration(j+1)*time.Second + time.Second).Format(time.RFC3339Nano)
		m := fixtureMessage(peerID, j+1, "assistant", "reply", ts)
		m.ClaudeMessageID = messageID(0, j)
		m.ClaudeRequestID = requestID(0, j)
		m.TokenUsage = []byte(peerTokenUsage)
		peerMsgs = append(peerMsgs, m)
	}
	writes = append(writes, db.SessionBatchWrite{
		Session: peer, Messages: peerMsgs, DataVersion: 1, ReplaceMessages: true,
	})
	_, err := local.WriteSessionBatchAtomic(ctx, writes)
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	fixedNow := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-01-10", Timezone: "UTC",
	}, fixedNow)
	require.NoError(t, err)
	filter := db.AnalyticsFilter{Timezone: "UTC", Project: "snapshot"}

	want, err := local.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)
	got, err := store.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)

	// Every fixture message, including the opening user message, reports
	// candidateOutput tokens; the peer snapshots replace that many pairs.
	wantOutput := candidateSessions*(messagesPerSession+1)*candidateOutput +
		peerSnapshotCount*(peerOutput-candidateOutput)
	assert.Equal(t, wantOutput, want.Totals.OutputTokens,
		"SQLite reference must count the fuller peer snapshots")
	assert.Equal(t, want.Totals.OutputTokens, got.Totals.OutputTokens)
	assert.Equal(t, want.Totals.Cost, got.Totals.Cost)
	assert.Equal(t, want.Totals.Sessions, got.Totals.Sessions)
	require.Len(t, got.BySession, candidateSessions)

	wantBySession := make(map[string]activity.SessionRow, len(want.BySession))
	for _, row := range want.BySession {
		wantBySession[row.SessionID] = row
	}
	for _, row := range got.BySession {
		ref, ok := wantBySession[row.SessionID]
		require.True(t, ok, "unexpected session %s in ClickHouse report", row.SessionID)
		assert.Equal(t, ref.OutputTokens, row.OutputTokens, row.SessionID)
		assert.Equal(t, ref.Cost, row.Cost, row.SessionID)
	}
	assert.NotContains(t, wantBySession, peerID)
}

func TestActivityReportWaitingLauncher(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	parent := fixtureSession("waiting-parent", "waiting", "question", "2026-06-13T10:00:00Z", 1)
	parent.Agent = "claude"
	parent.EndedAt = new("2026-06-13T10:00:00Z")
	child := fixtureSession("waiting-child", "waiting", "question", "2026-06-14T10:00:00Z", 2)
	child.Agent = "codex"
	child.EndedAt = new("2026-06-14T10:04:00Z")
	nested := fixtureSession("nested-child", "waiting", "question", "2026-06-14T10:01:00Z", 2)
	nested.Agent = "codex"
	nested.EndedAt = new("2026-06-14T10:03:00Z")
	native := fixtureSession("native-child", "waiting", "question", "2026-06-14T11:00:00Z", 2)
	native.Agent = "codex"
	native.EndedAt = new("2026-06-14T11:04:00Z")
	native.ParentSessionID = &parent.ID
	native.RelationshipType = "subagent"
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
		{Session: parent, Messages: []db.Message{fixtureMessage(parent.ID, 0, "user", "question", "2026-06-13T10:00:00Z")}, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true},
		{Session: child, Messages: []db.Message{fixtureMessage(child.ID, 0, "user", "question", "2026-06-14T10:00:00Z"), fixtureMessage(child.ID, 1, "assistant", "answer", "2026-06-14T10:04:00Z")}, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true},
		{Session: nested, Messages: []db.Message{fixtureMessage(nested.ID, 0, "user", "question", "2026-06-14T10:01:00Z"), fixtureMessage(nested.ID, 1, "assistant", "answer", "2026-06-14T10:03:00Z")}, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true},
		{Session: native, Messages: []db.Message{fixtureMessage(native.ID, 0, "user", "question", "2026-06-14T11:00:00Z"), fixtureMessage(native.ID, 1, "assistant", "answer", "2026-06-14T11:04:00Z")}, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true},
	})
	require.NoError(t, err)
	_, err = local.SetSessionExternalParent(ctx, child.ID, parent.ID)
	require.NoError(t, err)
	_, err = local.SetSessionExternalParent(ctx, nested.ID, child.ID)
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	before := readPushVersions(t, syncer.conn, child.ID)
	_, err = syncer.conn.ExecContext(ctx, "ALTER TABLE sessions UPDATE is_launched = NULL WHERE id = ? SETTINGS mutations_sync = 2", child.ID)
	require.NoError(t, err)
	require.NoError(t, writeMetadata(ctx, syncer.conn, map[string]string{syncer.archiveKey(launcherRowsReadyKeyBase): ""}))
	republished, err := syncer.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	assert.True(t, republished.Full)
	assert.Equal(t, before.messages, readPushVersions(t, syncer.conn, child.ID).messages)
	var launched bool
	require.NoError(t, syncer.conn.QueryRowContext(ctx, "SELECT is_launched FROM sessions WHERE id = ?", child.ID).Scan(&launched))
	assert.True(t, launched)
	q, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-06-14", Timezone: "UTC"}, time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	for _, agent := range []string{"", "claude"} {
		filter := db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: agent}
		want, err := local.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		got, err := store.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		assert.Equal(t, 1, want.InteractivePeak.Agents)
		assert.Equal(t, want.InteractivePeak.Agents, got.InteractivePeak.Agents, "agent filter %q", agent)
		assert.Equal(t, want.InteractivePeak.At, got.InteractivePeak.At)
	}
	call := fixtureMessage(parent.ID, 1, "assistant", "spawn", "2026-06-13T10:01:00Z", db.ToolCall{ToolName: "Task", Category: "Task", ToolUseID: "spawn", SubagentSessionID: child.ID})
	require.NoError(t, local.InsertMessages(ctx, []db.Message{call}))
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	filtered, err := store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: "claude"}, q)
	require.NoError(t, err)
	assert.Zero(t, filtered.InteractivePeak.Agents, "a native spawn edge supersedes the external link")
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: parent, Messages: []db.Message{fixtureMessage(parent.ID, 0, "user", "question", "2026-06-13T10:00:00Z")}, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	filtered, err = store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: "claude"}, q)
	require.NoError(t, err)
	assert.Equal(t, 1, filtered.InteractivePeak.Agents, "removing the spawn edge restores the external link")
	_, err = local.AssignSessionProject(ctx, parent.ID, "other")
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	filtered, err = store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: "claude"}, q)
	require.NoError(t, err)
	assert.Zero(t, filtered.InteractivePeak.Agents, "a changed out-of-range launcher must invalidate the report")
	_, err = local.AssignSessionProject(ctx, parent.ID, "waiting")
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	filtered, err = store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: "claude"}, q)
	require.NoError(t, err)
	assert.Equal(t, 1, filtered.InteractivePeak.Agents)
	_, err = local.ClearSessionExternalParent(ctx, child.ID)
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	for _, agent := range []string{"", "claude"} {
		filter := db.AnalyticsFilter{Timezone: "UTC", Project: "waiting", Agent: agent}
		want, err := local.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		got, err := store.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		assert.Equal(t, want.InteractivePeak.Agents, got.InteractivePeak.Agents, "cleared link with agent filter %q", agent)
		if agent == "claude" {
			assert.Zero(t, got.InteractivePeak.Agents, "native subagent must not extend the launcher")
		}
	}
}

func TestClickHouseGetActivityReportSubagentFallsBackToParentTitle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)

	parent := fixtureSession("parent-named", "parent-proj", "parent prompt", "2026-06-14T09:00:00Z", 2)
	parent.EndedAt = new("2026-06-14T10:00:00Z")
	parent.SessionName = new("auth-refactor")
	midDeleted := fixtureSession("mid-deleted", "mid-proj", "mid prompt", "2026-06-15T09:00:00Z", 2)
	midDeleted.EndedAt = new("2026-06-15T10:00:00Z")
	midDeleted.RelationshipType = "subagent"
	midDeleted.ParentSessionID = &parent.ID
	midDeleted.SessionName = new("deleted-mid-title")
	childUnnamed := fixtureSession("child-unnamed", "child-proj", "private child prompt", "2026-06-16T10:00:00Z", 2)
	childUnnamed.EndedAt = new("2026-06-16T10:05:00Z")
	childUnnamed.RelationshipType = "subagent"
	childUnnamed.ParentSessionID = &parent.ID
	childThroughDeleted := fixtureSession("child-through-deleted", "child-proj", "private leaf prompt", "2026-06-16T10:06:00Z", 2)
	childThroughDeleted.EndedAt = new("2026-06-16T10:09:00Z")
	childThroughDeleted.RelationshipType = "subagent"
	childThroughDeleted.ParentSessionID = &midDeleted.ID
	childNamed := fixtureSession("child-named", "child-proj", "private child prompt", "2026-06-16T10:10:00Z", 2)
	childNamed.EndedAt = new("2026-06-16T10:15:00Z")
	childNamed.RelationshipType = "subagent"
	childNamed.ParentSessionID = &parent.ID
	childNamed.SessionName = new("Audit auth handler: token checks")

	for _, sess := range []db.Session{parent, midDeleted, childUnnamed, childThroughDeleted, childNamed} {
		msgs := []db.Message{
			fixtureMessage(sess.ID, 0, "user", "go", *sess.StartedAt),
			fixtureMessage(sess.ID, 1, "assistant", "done", *sess.EndedAt),
		}
		_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: sess, Messages: msgs, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true,
		}})
		require.NoError(t, err)
		if sess.ID == midDeleted.ID {
			// Its own subagent syncs later, so it stays out of Trash.
			require.NoError(t, local.SoftDeleteSession(ctx, midDeleted.ID))
		}
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-06-16", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	filter := db.AnalyticsFilter{Timezone: "UTC"}
	want, err := local.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)
	got, err := store.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)

	titles := make(map[string]string, len(got.BySession))
	for _, row := range got.BySession {
		titles[row.SessionID] = row.Title
	}
	assert.Equal(t, "auth-refactor", titles[childUnnamed.ID])
	assert.Equal(t, "auth-refactor", titles[childThroughDeleted.ID])
	assert.Equal(t, "Audit auth handler: token checks", titles[childNamed.ID])
	assert.Equal(t, want.BySession, got.BySession)
}

func TestRecentFileActivityFingerprint(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	sess := fixtureSession("fingerprints", "project", "test", "2026-10-01T10:00:00Z", 2)
	sess.Cwd = "/project/sub"
	edit := func(input string) db.ToolCall {
		return db.ToolCall{ToolName: "Edit", Category: "Edit", ToolUseID: "same", FilePath: "a.go", InputJSON: input}
	}
	messages := []db.Message{
		fixtureMessage("fingerprints", 0, "assistant", "", "2026-10-01T10:00:00Z", edit(`{"text":"one"}`), edit(`{"text":"two"}`)),
		fixtureMessage("fingerprints", 1, "assistant", "", "2026-10-01T11:00:00Z", edit(`{"text":"three"}`)),
	}
	messages[1].ToolCalls[0].FilePath = "/project/sub/a.go"
	_, err := local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{Session: sess, Messages: messages, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	res, err := store.RecentFileActivity(t.Context(), db.RecentFileActivityParams{Project: "project"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "/project/sub/a.go", res.Files[0].FilePath)
	require.Len(t, res.Files[0].Calls, 3)
	calls := res.Files[0].Calls
	assert.Equal(t, "same", calls[0].ToolUseID)
	assert.Equal(t, calls[0].ToolUseID, calls[1].ToolUseID)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"three"}`}).Fingerprint(), calls[0].CallFingerprint)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"two"}`}).Fingerprint(), calls[1].CallFingerprint)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"one"}`}).Fingerprint(), calls[2].CallFingerprint)
	assert.NotEqual(t, calls[0].CallFingerprint, calls[1].CallFingerprint)
}

func TestRecentFileActivityPagePaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	var messages []db.Message
	for i, edit := range []struct{ path, ts string }{
		{"../a.go", "2026-06-24T10:00:00Z"},
		{"/proj/a.go", "2026-06-24T12:00:00Z"},
		{"../b.go", "2026-06-24T11:00:00.31Z"},
		{"../c.go", "2026-06-24T11:00:00.310Z"},
		{"../d.go", "2026-06-24T11:00:00Z"},
		{"../e.go", ""},
	} {
		call := db.ToolCall{ToolName: "Edit", Category: "Edit", FilePath: edit.path}
		messages = append(messages, fixtureMessage("edits", i, "assistant", "", edit.ts, call))
	}
	sess := fixtureSession("edits", "proj", "test", "2026-06-24T10:00:00Z", len(messages))
	sess.Cwd = "/proj/sub"
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: sess, Messages: messages, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		offset int
		want   []string
	}{
		{0, []string{"../a.go", "/proj/a.go", "../b.go", "../c.go"}},
		{1, []string{"../b.go", "../c.go"}},
	} {
		var paths []string
		offset, hasMore, err := db.ResolveActivityPaths(ctx, db.RecentFileActivityParams{Limit: 1, Offset: tc.offset}, db.ClickHouseQueryDialect(), store.queryContext, func(_, _, recorded, _, _ string) error {
			paths = append(paths, recorded)
			return nil
		})
		require.NoError(t, err)
		assert.True(t, hasMore)
		assert.Zero(t, offset)
		assert.ElementsMatch(t, tc.want, paths)
	}

	for _, search := range []string{"", "../"} {
		p := db.RecentFileActivityParams{Project: "proj", Limit: 200, Search: search}
		all, err := store.RecentFileActivity(ctx, p)
		require.NoError(t, err)
		require.Len(t, all.Files, 5)
		assert.Equal(t, "/proj/a.go", all.Files[0].FilePath)
		assert.Len(t, all.Files[0].Calls, 2)
		assert.Equal(t, "/proj/e.go", all.Files[4].FilePath)

		p.Limit = 2
		var files []db.FileActivity
		for p.Offset = 0; p.Offset < len(all.Files); p.Offset += p.Limit {
			page, err := store.RecentFileActivity(ctx, p)
			require.NoError(t, err)
			assert.Equal(t, p.Offset+p.Limit < len(all.Files), page.HasMore)
			files = append(files, page.Files...)
		}
		assert.Equal(t, all.Files, files, "search %q", search)
	}
}
