package sync_test

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

const (
	wbFullRunnerParentID = "11111111-1111-4111-8111-111111111111"
	wbFullRunnerChildID  = "22222222-2222-4222-8222-222222222222"
	wbFullRunnerOtherID  = "33333333-3333-4333-8333-333333333333"
)

type wbFullRunnerEnv struct {
	root   string
	db     *db.DB
	engine *agentsync.Engine
}

func newWBFullRunnerEnv(t *testing.T, options ...func(*agentsync.EngineConfig)) *wbFullRunnerEnv {
	t.Helper()
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	_, err := database.EnsureConversationExportInitialized(t.Context())
	require.NoError(t, err, "initialize the same projection used by the SSE service")
	cfg := agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWorkBuddy: {root},
		},
		Machine:                    "local",
		DisableSignalRecomputation: true,
	}
	for _, option := range options {
		option(&cfg)
	}
	engine := agentsync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	return &wbFullRunnerEnv{root: root, db: database, engine: engine}
}

func (e *wbFullRunnerEnv) path(rawID string) string {
	return filepath.Join(e.root, "project", rawID+".jsonl")
}

func (e *wbFullRunnerEnv) subagentPath(parentID, name string) string {
	return filepath.Join(e.root, "project", parentID, "subagents", name+".jsonl")
}

func (e *wbFullRunnerEnv) sync(t *testing.T) agentsync.SyncStats {
	t.Helper()
	stats := e.engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "sync aborted: %+v", stats)
	require.Zero(t, stats.Failed, "sync failed: %+v", stats)
	return stats
}

func (e *wbFullRunnerEnv) reconcile(t *testing.T) {
	t.Helper()
	require.NoError(t, e.engine.ReconcileProviderRoots(t.Context(), parser.AgentWorkBuddy, []string{e.root}))
}

func (e *wbFullRunnerEnv) session(t *testing.T, id string) *db.Session {
	t.Helper()
	session, err := e.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session, "session %s", id)
	return session
}

func (e *wbFullRunnerEnv) messages(t *testing.T, id string) []db.Message {
	t.Helper()
	messages, err := e.db.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	return messages
}

func wbFullRunnerWrite(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func wbFullRunnerAppend(t *testing.T, path, content string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

func wbFullRunnerMessage(rawID, eventID, role, text string, timestamp int64, usage string) string {
	contentType := "input_text"
	if role == "assistant" {
		contentType = "output_text"
	}
	providerData := ""
	if usage != "" {
		providerData = `,"providerData":{"model":"gpt-5.5","usage":` + usage + `}`
	}
	return fmt.Sprintf(`{"sessionId":%q,"id":%q,"type":"message","role":%q,"content":[{"type":%q,"text":%q}],"timestamp":%d%s}`+"\n",
		rawID, eventID, role, contentType, text, timestamp, providerData)
}

func wbFullRunnerMessageCwd(rawID, eventID, role, text, cwd string, timestamp int64) string {
	contentType := "input_text"
	if role == "assistant" {
		contentType = "output_text"
	}
	return fmt.Sprintf(`{"sessionId":%q,"id":%q,"type":"message","role":%q,"content":[{"type":%q,"text":%q}],"cwd":%q,"timestamp":%d}`+"\n",
		rawID, eventID, role, contentType, text, cwd, timestamp)
}

func wbFullRunnerCall(rawID, eventID, callID, text string, timestamp int64, usage string) string {
	providerData := ""
	if usage != "" {
		providerData = `,"providerData":{"model":"gpt-5.5","usage":` + usage + `}`
	}
	return fmt.Sprintf(`{"sessionId":%q,"id":%q,"type":"function_call","callId":%q,"name":%q,"arguments":"{}","timestamp":%d%s}`+"\n",
		rawID, eventID, callID, text, timestamp, providerData)
}

func wbFullRunnerResult(rawID, eventID, callID, text string, timestamp int64) string {
	return fmt.Sprintf(`{"sessionId":%q,"id":%q,"type":"function_call_result","callId":%q,"name":"Read","status":"completed","output":{"type":"text","text":%q},"timestamp":%d}`+"\n",
		rawID, eventID, callID, text, timestamp)
}

func wbFullRunnerTitle(rawID, title string, timestamp int64) string {
	return fmt.Sprintf(`{"sessionId":%q,"type":"ai-title","aiTitle":%q,"timestamp":%d}`+"\n",
		rawID, title, timestamp)
}

func wbFullRunnerReadChanges(t *testing.T, database *db.DB, cursor string, cache *db.ChangeStreamUsageCache) db.ChangeStreamBatch {
	t.Helper()
	var combined db.ChangeStreamBatch
	current := cursor
	for page := 0; ; page++ {
		require.Less(t, page, 20, "change stream did not terminate")
		batch, err := database.ReadChangeStream(t.Context(), current, cache)
		require.NoError(t, err)
		if page == 0 {
			combined = batch
			combined.Sessions = nil
			combined.Messages = nil
		}
		combined.Reset = combined.Reset || batch.Reset
		combined.Sessions = append(combined.Sessions, batch.Sessions...)
		combined.Messages = append(combined.Messages, batch.Messages...)
		combined.To = batch.To
		combined.More = batch.More
		if !batch.More {
			return combined
		}
		current = batch.To
	}
}

func wbFullRunnerConversation(t *testing.T, database *db.DB, checkpoint string) db.ConversationExportResult {
	t.Helper()
	page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{
		Checkpoint: checkpoint, ToolSummaries: true,
	})
	require.NoError(t, err)
	require.Empty(t, page.NextCursor, "test fixture must fit in one page")
	return page
}

func wbFullRunnerToolSummary(changes []db.ConversationChange, sessionID string) *db.ConversationToolSummary {
	for _, change := range changes {
		if change.Type == "tool_summary" && change.SessionID == sessionID {
			return change.ToolSummary
		}
	}
	return nil
}

func wbFullRunnerObserved(summary *db.ConversationToolSummary) int {
	if summary == nil {
		return -1
	}
	total := 0
	for _, category := range summary.Categories {
		total += category.Observed
	}
	return total
}

func TestWBFullRunnerInitialAppendTitleAndChanges(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	id := "workbuddy:" + wbFullRunnerParentID
	path := env.path(wbFullRunnerParentID)
	wbFullRunnerWrite(t, path, wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, ""))
	require.Equal(t, 1, env.sync(t).Synced, "SYNC-001")

	initial := wbFullRunnerConversation(t, env.db, "")
	var initialMessages []db.ConversationChange
	for _, change := range initial.Changes {
		if change.Type == "message" {
			initialMessages = append(initialMessages, change)
		}
	}
	require.Len(t, initialMessages, 1, "CHG-001")
	assert.Equal(t, id, initialMessages[0].SessionID)
	assert.Equal(t, 0, initialMessages[0].Ordinal)
	assert.Equal(t, "user", initialMessages[0].Role)
	assert.NotEmpty(t, initialMessages[0].Revision)
	assert.False(t, initialMessages[0].Deleted)

	var usageCache db.ChangeStreamUsageCache
	streamInitial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)
	require.True(t, streamInitial.Reset)
	require.Len(t, streamInitial.Sessions, 1, "CHG-001 session change")
	assert.Equal(t, "workbuddy", streamInitial.Sessions[0].Agent)
	assert.Equal(t, "interactive", streamInitial.Sessions[0].Automation)
	assert.False(t, streamInitial.Sessions[0].Deleted)
	cursor := streamInitial.To

	env.sync(t)
	require.Len(t, env.messages(t, id), 1, "SYNC-003")
	quiet := wbFullRunnerReadChanges(t, env.db, cursor, &usageCache)
	assert.False(t, quiet.Reset)
	assert.Empty(t, quiet.Messages)
	assert.Empty(t, quiet.Sessions)
	assert.Equal(t, cursor, quiet.To, "CHG-023")
	cursor = quiet.To

	wbFullRunnerAppend(t, path, wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "appended", 1796083200001, ""))
	env.sync(t)
	env.sync(t)
	messages := env.messages(t, id)
	require.Len(t, messages, 2, "SYNC-004")
	assert.Equal(t, "appended", messages[1].Content)
	appended := wbFullRunnerReadChanges(t, env.db, cursor, &usageCache)
	require.Len(t, appended.Messages, 1, "CHG-003")
	assert.Equal(t, "assistant", appended.Messages[0].Role)
	assert.Equal(t, initialMessages[0].MessageID, streamInitial.Messages[0].MessageID)
	cursor = appended.To

	wbFullRunnerAppend(t, path, wbFullRunnerCall(wbFullRunnerParentID, "c1", "call-1", "Read", 1796083200002, ""))
	env.sync(t)
	messages = env.messages(t, id)
	require.Len(t, messages, 3, "SYNC-005")
	require.Len(t, messages[2].ToolCalls, 1)
	assert.Empty(t, messages[2].ToolCalls[0].ResultContent, "TOOL-027")
	callChange := wbFullRunnerReadChanges(t, env.db, cursor, &usageCache)
	require.Len(t, callChange.Messages, 1)
	cursor = callChange.To

	wbFullRunnerAppend(t, path, wbFullRunnerTitle(wbFullRunnerParentID, "Synthetic title", 1796083200003))
	env.sync(t)
	session := env.session(t, id)
	require.NotNil(t, session.SessionName)
	assert.Equal(t, "Synthetic title", *session.SessionName, "SYNC-006")
	titleChange := wbFullRunnerReadChanges(t, env.db, cursor, &usageCache)
	assert.Empty(t, titleChange.Messages, "CHG-004")
	require.NotEmpty(t, titleChange.Sessions, "title-only append must publish current session metadata")
	assert.Equal(t, id, titleChange.Sessions[0].SessionID)
}

func TestWBFullRunnerLateResultWithFollowingMessageAndForcedRepair(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	id := "workbuddy:" + wbFullRunnerParentID
	path := env.path(wbFullRunnerParentID)
	initialSource := wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "read", 1796083200000, "") +
		wbFullRunnerCall(wbFullRunnerParentID, "c1", "call-1", "Read", 1796083200001, "")
	wbFullRunnerWrite(t, path, initialSource)
	env.sync(t)
	initial := wbFullRunnerConversation(t, env.db, "")
	initialSummary := wbFullRunnerToolSummary(initial.Changes, id)
	require.Equal(t, 0, wbFullRunnerObserved(initialSummary))
	var initialToolRevision string
	for _, change := range initial.Changes {
		if change.Type == "tool_summary" && change.SessionID == id {
			initialToolRevision = change.Revision
		}
	}
	require.NotEmpty(t, initialToolRevision)

	wbFullRunnerAppend(t, path, wbFullRunnerResult(wbFullRunnerParentID, "r1", "call-1", "late", 1796083200002))
	env.sync(t)
	resultOnly := env.messages(t, id)
	require.Len(t, resultOnly, 2, "SYNC-007/TOOL-013: result carrier is filtered")
	assert.Empty(t, resultOnly[1].ToolCalls[0].ResultContent, "WB-1 ordinary late-result counterexample")

	wbFullRunnerAppend(t, path, wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "after result", 1796083200003, ""))
	env.sync(t)
	ordinary := env.messages(t, id)
	require.Len(t, ordinary, 3)
	require.Len(t, ordinary[1].ToolCalls, 1)
	assert.Empty(t, ordinary[1].ToolCalls[0].ResultContent,
		"WB-1 family: a following visible message must not hide the stale old call")
	assert.Equal(t, "after result", ordinary[2].Content, "SYNC-008/TOOL-015 counterexample")

	ordinaryChanges := wbFullRunnerConversation(t, env.db, initial.Checkpoint)
	var callID string
	for _, change := range initial.Changes {
		if change.Type == "message" && change.Ordinal == 1 {
			callID = change.MessageID
		}
	}
	require.NotEmpty(t, callID)
	for _, change := range ordinaryChanges.Changes {
		assert.NotEqual(t, callID, change.MessageID,
			"ordinary sync must not be reported as repairing the old call")
		if change.Type == "message" && change.Role == "user" {
			assert.Equal(t, 3, change.Ordinal, "CHG-035: filtered result carrier leaves an ordinal gap instead of renumbering")
		}
	}
	if summary := wbFullRunnerToolSummary(ordinaryChanges.Changes, id); summary != nil {
		assert.Equal(t, 0, wbFullRunnerObserved(summary), "ordinary tool summary remains pending")
	}

	require.NoError(t, env.engine.SyncSessionWithSubagentsContext(t.Context(), id), "SYNC-010")
	forced := env.messages(t, id)
	require.Len(t, forced, 3)
	require.Len(t, forced[1].ToolCalls, 1)
	assert.Equal(t, "late", forced[1].ToolCalls[0].ResultContent, "TOOL-014")
	require.NoError(t, env.engine.SyncSessionWithSubagentsContext(t.Context(), id), "SYNC-010 repeated forced reparse")
	forcedAgain := env.messages(t, id)
	require.Len(t, forcedAgain, 3, "SYNC-003/010 repeated reparse is idempotent")
	assert.Equal(t, "late", forcedAgain[1].ToolCalls[0].ResultContent)
	var stableCallID string
	require.NoError(t, env.db.Reader().QueryRowContext(t.Context(),
		`SELECT message_id FROM conversation_messages WHERE session_id=? AND ordinal=1 AND removed=0`, id).Scan(&stableCallID))
	assert.Equal(t, callID, stableCallID, "CHG-035 stable message identity survives result pairing")
	forcedChanges := wbFullRunnerConversation(t, env.db, ordinaryChanges.Checkpoint)
	summary := wbFullRunnerToolSummary(forcedChanges.Changes, id)
	require.NotNil(t, summary, "forced repair must publish a current tool summary")
	for _, change := range forcedChanges.Changes {
		if change.Type == "tool_summary" && change.SessionID == id {
			assert.NotEqual(t, initialToolRevision, change.Revision,
				"CHG-006/007: result repair publishes a tool-summary revision, not an assumed prose revision")
		}
	}
}

func TestWBFullRunnerRewriteFreshnessCounterexamplesAndForcedRepair(t *testing.T) {
	for _, mode := range []string{
		"same_size_mtime_changed",
		"same_size_mtime_preserved",
		"shrink",
		"atomic_replace_same_size",
		"atomic_replace_longer",
		"prefix_rewrite_and_append",
	} {
		t.Run(mode, func(t *testing.T) {
			env := newWBFullRunnerEnv(t)
			id := "workbuddy:" + wbFullRunnerParentID
			path := env.path(wbFullRunnerParentID)
			initial := wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "start", 1796083200000, "") +
				wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "before", 1796083200001, "") +
				wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "finish", 1796083200002, "")
			wbFullRunnerWrite(t, path, initial)
			env.sync(t)
			beforeInfo, err := os.Stat(path)
			require.NoError(t, err)
			beforeMtime := beforeInfo.ModTime()
			var usageCache db.ChangeStreamUsageCache
			initialChanges := wbFullRunnerReadChanges(t, env.db, "", &usageCache)

			rewritten := wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "start", 1796083200000, "") +
				wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "after!", 1796083200001, "") +
				wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "finish", 1796083200002, "")
			switch mode {
			case "same_size_mtime_changed", "same_size_mtime_preserved":
				rewritten = strings.TrimSuffix(rewritten, wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "finish", 1796083200002, ""))
				require.Len(t, rewritten, len(strings.TrimSuffix(initial, wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "finish", 1796083200002, ""))))
				wbFullRunnerWrite(t, path, rewritten)
				mtime := beforeMtime.Add(2 * time.Second)
				if mode == "same_size_mtime_preserved" {
					mtime = beforeMtime
				}
				require.NoError(t, os.Chtimes(path, mtime, mtime))
			case "shrink":
				rewritten = wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "start", 1796083200000, "")
				wbFullRunnerWrite(t, path, rewritten)
			case "atomic_replace_same_size", "atomic_replace_longer":
				if mode == "atomic_replace_longer" {
					rewritten += wbFullRunnerMessage(wbFullRunnerParentID, "a2", "assistant", "tail", 1796083200003, "")
				}
				temporary := filepath.Join(filepath.Dir(path), "replacement.tmp")
				wbFullRunnerWrite(t, temporary, rewritten)
				require.NoError(t, os.Rename(temporary, path))
			case "prefix_rewrite_and_append":
				rewritten = strings.Replace(rewritten, `"text":"start"`, `"text":"BEGIN"`, 1) +
					wbFullRunnerMessage(wbFullRunnerParentID, "a2", "assistant", "tail", 1796083200003, "")
				wbFullRunnerWrite(t, path, rewritten)
			}

			env.sync(t)
			messages := env.messages(t, id)
			ordinaryDelta := wbFullRunnerReadChanges(t, env.db, initialChanges.To, &usageCache)
			switch mode {
			case "same_size_mtime_changed", "same_size_mtime_preserved":
				require.Len(t, messages, 3, "SYNC-012/013 counterexample: stale suffix remains")
				assert.Equal(t, "before", messages[1].Content)
				assert.Empty(t, ordinaryDelta.Messages, "CHG-016 counterexample: no current rewritten message")
				afterInfo, statErr := os.Stat(path)
				require.NoError(t, statErr)
				assert.True(t, os.SameFile(beforeInfo, afterInfo), "test requires the same inode")
			case "shrink":
				require.Len(t, messages, 3, "SYNC-014 counterexample: stale suffix remains")
				assert.Empty(t, ordinaryDelta.Messages, "no stale-row deletion was published")
			case "atomic_replace_same_size":
				require.Len(t, messages, 3, "SYNC-015 counterexample")
				assert.Equal(t, "before", messages[1].Content)
				afterInfo, statErr := os.Stat(path)
				require.NoError(t, statErr)
				assert.False(t, os.SameFile(beforeInfo, afterInfo), "test requires a new inode")
			case "atomic_replace_longer":
				require.Len(t, messages, 4, "SYNC-015 counterexample")
				assert.Equal(t, "before", messages[1].Content)
				assert.Equal(t, "tail", messages[3].Content)
			case "prefix_rewrite_and_append":
				require.Len(t, messages, 4, "SYNC-016 counterexample")
				assert.Equal(t, "start", messages[0].Content)
				assert.Equal(t, "before", messages[1].Content)
				assert.Equal(t, "tail", messages[3].Content)
			}

			require.NoError(t, env.engine.SyncSessionWithSubagentsContext(t.Context(), id))
			messages = env.messages(t, id)
			switch mode {
			case "same_size_mtime_changed", "same_size_mtime_preserved":
				require.Len(t, messages, 2, "forced repair replaces the stale suffix")
				assert.Equal(t, "after!", messages[1].Content)
				forcedDelta := wbFullRunnerReadChanges(t, env.db, ordinaryDelta.To, &usageCache)
				require.Len(t, forcedDelta.Messages, 3, "compressed current state: two deletions and one current assistant")
				assert.Equal(t, "assistant", forcedDelta.Messages[2].Role)
				assert.False(t, forcedDelta.Messages[2].Deleted)
				assert.True(t, forcedDelta.Messages[0].Deleted)
				assert.True(t, forcedDelta.Messages[1].Deleted)
			case "shrink":
				require.Len(t, messages, 1, "forced repair removes the stale suffix")
				assert.Equal(t, "start", messages[0].Content)
				forcedDelta := wbFullRunnerReadChanges(t, env.db, ordinaryDelta.To, &usageCache)
				assert.NotEmpty(t, forcedDelta.Messages)
			case "atomic_replace_same_size":
				require.Len(t, messages, 3)
				assert.Equal(t, "after!", messages[1].Content)
			case "atomic_replace_longer":
				require.Len(t, messages, 4)
				assert.Equal(t, "after!", messages[1].Content)
				assert.Equal(t, "tail", messages[3].Content)
			case "prefix_rewrite_and_append":
				require.Len(t, messages, 4)
				assert.Equal(t, "BEGIN", messages[0].Content)
				assert.Equal(t, "after!", messages[1].Content)
				assert.Equal(t, "tail", messages[3].Content)
			}
		})
	}
}

func TestWBFullRunnerHalfLineCompletion(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	id := "workbuddy:" + wbFullRunnerParentID
	path := env.path(wbFullRunnerParentID)
	complete := wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "completed", 1796083200001, "")
	partial := strings.TrimSuffix(complete, "\n")
	split := len(partial) / 2
	wbFullRunnerWrite(t, path,
		wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, "")+partial[:split])
	env.sync(t)
	messages := env.messages(t, id)
	require.Len(t, messages, 1)
	assert.Equal(t, 1, env.session(t, id).ParserMalformedLines)

	wbFullRunnerAppend(t, path, partial[split:]+"\n")
	env.sync(t)
	env.sync(t)
	messages = env.messages(t, id)
	require.Len(t, messages, 2, "SYNC-017 must not lose or duplicate the completed event")
	assert.Equal(t, "initial", messages[0].Content)
	assert.Equal(t, "completed", messages[1].Content)
	assert.Zero(t, env.session(t, id).ParserMalformedLines)
}

func TestWBFullRunnerMainDeleteReviveAndRenameChanges(t *testing.T) {
	t.Run("delete_revive", func(t *testing.T) {
		env := newWBFullRunnerEnv(t)
		id := "workbuddy:" + wbFullRunnerParentID
		path := env.path(wbFullRunnerParentID)
		source := wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, "")
		wbFullRunnerWrite(t, path, source)
		env.sync(t)
		var usageCache db.ChangeStreamUsageCache
		initial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)

		require.NoError(t, os.Remove(path))
		env.reconcile(t)
		missing := env.session(t, id)
		assert.NotNil(t, missing.SourceMissingAt, "SYNC-019 source-missing tombstone")
		assert.Nil(t, missing.DeletedAt, "source loss does not change user-owned deletion state")
		deleted := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
		assert.Empty(t, deleted.Messages, "CHG-013 boundary: delete branch checks no deleted message tombstone; session tombstone is only checked in rename")
		for _, message := range deleted.Messages {
			assert.False(t, message.Deleted)
		}

		wbFullRunnerWrite(t, path, source+wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "revived", 1796083200001, ""))
		env.sync(t)
		assert.Nil(t, env.session(t, id).SourceMissingAt, "revive must clear source-missing tombstone")
		assert.Nil(t, env.session(t, id).DeletedAt)
		require.Len(t, env.messages(t, id), 2)
		revived := wbFullRunnerReadChanges(t, env.db, deleted.To, &usageCache)
		require.NotEmpty(t, revived.Messages, "CHG-015")
		for _, message := range revived.Messages {
			if message.SessionID == id {
				assert.False(t, message.Deleted)
			}
		}
		var rows int
		require.NoError(t, env.db.Reader().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM sessions WHERE id=?`, id).Scan(&rows))
		assert.Equal(t, 1, rows, "revive must not duplicate identity")
	})

	t.Run("rename_new_identity", func(t *testing.T) {
		env := newWBFullRunnerEnv(t)
		oldID := "workbuddy:" + wbFullRunnerParentID
		newID := "workbuddy:" + wbFullRunnerChildID
		oldPath := env.path(wbFullRunnerParentID)
		newPath := env.path(wbFullRunnerChildID)
		wbFullRunnerWrite(t, oldPath, wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "same bytes", 1796083200000, ""))
		env.sync(t)
		var usageCache db.ChangeStreamUsageCache
		initial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)
		require.NoError(t, os.Rename(oldPath, newPath))
		env.sync(t)
		env.reconcile(t)
		assert.NotNil(t, env.session(t, oldID).SourceMissingAt, "SYNC-020 old identity must be source-missing")
		assert.Nil(t, env.session(t, oldID).DeletedAt)
		assert.Nil(t, env.session(t, newID).DeletedAt, "SYNC-020 new identity must be imported")
		require.Len(t, env.messages(t, newID), 1)
		changes := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
		var oldDeleted, newLive bool
		for _, session := range changes.Sessions {
			oldDeleted = oldDeleted || session.SessionID == oldID && session.Deleted
			newLive = newLive || session.SessionID == newID && !session.Deleted
		}
		assert.False(t, oldDeleted, "CHG-013 boundary: rename emits no old deleted session tombstone")
		assert.True(t, newLive)
	})
}

func TestWBFullRunnerSubagentDiscoveryBatchDeleteAndChanges(t *testing.T) {
	t.Run("initial_and_same_batch", func(t *testing.T) {
		env := newWBFullRunnerEnv(t)
		parentID := "workbuddy:" + wbFullRunnerParentID
		childID := parentID + ":subagent:agent-one"
		parentPath := env.path(wbFullRunnerParentID)
		childPath := env.subagentPath(wbFullRunnerParentID, "agent-one")
		wbFullRunnerWrite(t, parentPath, wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "parent", 1796083200000, ""))
		wbFullRunnerWrite(t, childPath, wbFullRunnerMessage("ignored-inline-child", "u1", "user", "child", 1796083200000, ""))
		stats := env.sync(t)
		assert.Equal(t, 2, stats.Synced, "SYNC-002")
		child := env.session(t, childID)
		require.NotNil(t, child.ParentSessionID)
		assert.Equal(t, parentID, *child.ParentSessionID)
		assert.Equal(t, "subagent", child.RelationshipType)

		wbFullRunnerAppend(t, parentPath, wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "parent new", 1796083200001, ""))
		wbFullRunnerAppend(t, childPath, wbFullRunnerMessage("ignored-inline-child", "a1", "assistant", "child new", 1796083200001, ""))
		env.sync(t)
		require.Len(t, env.messages(t, parentID), 2, "SYNC-023")
		require.Len(t, env.messages(t, childID), 2, "SYNC-023")
		assert.Equal(t, parentID, *env.session(t, childID).ParentSessionID)
	})

	t.Run("late_discovery_delete_revive", func(t *testing.T) {
		env := newWBFullRunnerEnv(t)
		parentID := "workbuddy:" + wbFullRunnerParentID
		childID := parentID + ":subagent:agent-late"
		parentPath := env.path(wbFullRunnerParentID)
		childPath := env.subagentPath(wbFullRunnerParentID, "agent-late")
		wbFullRunnerWrite(t, parentPath, wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "parent", 1796083200000, ""))
		env.sync(t)
		var usageCache db.ChangeStreamUsageCache
		initial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)

		wbFullRunnerWrite(t, childPath, wbFullRunnerMessage("ignored-inline-child", "u1", "user", "child", 1796083200000, ""))
		env.sync(t)
		child := env.session(t, childID)
		require.NotNil(t, child.ParentSessionID, "SYNC-021")
		assert.Equal(t, parentID, *child.ParentSessionID)
		discovered := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
		var childChange *db.ChangeStreamSession
		for i := range discovered.Sessions {
			if discovered.Sessions[i].SessionID == childID {
				childChange = &discovered.Sessions[i]
			}
		}
		require.NotNil(t, childChange, "CHG-002")
		assert.Equal(t, "subagent", childChange.Automation)
		assert.False(t, childChange.Deleted)

		require.NoError(t, os.Remove(childPath))
		env.reconcile(t)
		assert.NotNil(t, env.session(t, childID).SourceMissingAt, "SYNC-022")
		assert.Nil(t, env.session(t, childID).DeletedAt, "CHG-014 boundary: source missing preserves user deletion state")
		assert.Nil(t, env.session(t, parentID).DeletedAt)
		deleted := wbFullRunnerReadChanges(t, env.db, discovered.To, &usageCache)
		assert.Empty(t, deleted.Messages, "CHG-014 boundary: no child deleted message tombstone")
		for _, session := range deleted.Sessions {
			if session.SessionID == parentID {
				assert.False(t, session.Deleted, "CHG-014 parent must remain live")
			}
			if session.SessionID == childID {
				assert.False(t, session.Deleted)
			}
		}

		wbFullRunnerWrite(t, childPath, wbFullRunnerMessage("ignored-inline-child", "u1", "user", "child revived", 1796083200001, ""))
		env.sync(t)
		assert.Nil(t, env.session(t, childID).SourceMissingAt, "SYNC-022 revival")
		assert.Nil(t, env.session(t, childID).DeletedAt)
		assert.Nil(t, env.session(t, parentID).DeletedAt)
		require.Len(t, env.messages(t, childID), 1)
	})
}

func TestWBFullRunnerFailedWriteRestoresCheckpointAndRetryRepairs(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	id := "workbuddy:" + wbFullRunnerParentID
	path := env.path(wbFullRunnerParentID)
	wbFullRunnerWrite(t, path, wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, ""))
	env.sync(t)
	var usageCache db.ChangeStreamUsageCache
	initial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)
	before := env.session(t, id)
	beforeSize, beforeMtime, ok := env.db.GetSessionFileInfo(t.Context(), id)
	require.True(t, ok)

	wbFullRunnerAppend(t, path, wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "must commit later", 1796083200001, ""))
	require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER wb_full_fail_insert BEFORE INSERT ON messages
			WHEN NEW.session_id = %q AND NEW.ordinal = 1
			BEGIN SELECT RAISE(ABORT, 'wb_full_injected'); END`, id))
		return err
	}))
	t.Cleanup(func() {
		_ = env.db.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS wb_full_fail_insert`)
			return err
		})
	})
	stats := env.engine.SyncAll(t.Context(), nil)
	require.Positive(t, stats.Failed, "SYNC-031 injected write must fail")
	require.Len(t, env.messages(t, id), 1, "previous browsable archive must remain")
	after := env.session(t, id)
	assert.Equal(t, before.NextOrdinal, after.NextOrdinal,
		"SYNC-031 fixed: ordinal checkpoint must not advance on failed write")
	assert.Equal(t, before.FileSize, after.FileSize,
		"SYNC-031 fixed: file checkpoint must not advance on failed write")
	assert.Equal(t, before.FileMtime, after.FileMtime,
		"SYNC-031 fixed: file mtime checkpoint must not advance on failed write")
	actualInfo, err := os.Stat(path)
	require.NoError(t, err)
	_ = actualInfo
	afterSize, afterMtime, ok := env.db.GetSessionFileInfo(t.Context(), id)
	require.True(t, ok)
	assert.Equal(t, beforeSize, afterSize, "SYNC-031 fixed: stored size matches the pre-write checkpoint")
	assert.Equal(t, beforeMtime, afterMtime, "SYNC-031 fixed: stored mtime matches the pre-write checkpoint")
	failedChanges := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
	assert.Empty(t, failedChanges.Messages, "CHG-034")
	if len(failedChanges.Sessions) > 0 {
		assert.Equal(t, 1, failedChanges.Sessions[0].MessageCount,
			"SYNC-031 fixed: republished session state must not claim unwritten messages")
	}
	_ = initial.To

	require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TRIGGER wb_full_fail_insert`)
		return err
	}))
	env.sync(t)
	messages := env.messages(t, id)
	require.Len(t, messages, 2,
		"SYNC-031 fixed: ordinary retry re-attempts the append once the checkpoint is restored")
	assert.Equal(t, "must commit later", messages[1].Content)
	recovered := wbFullRunnerReadChanges(t, env.db, failedChanges.To, &usageCache)
	require.Len(t, recovered.Messages, 1)
	assert.Equal(t, "assistant", recovered.Messages[0].Role)
}

func TestWBFullRunnerLateUsageRewriteCounterexampleAndForcedRepair(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	id := "workbuddy:" + wbFullRunnerParentID
	path := env.path(wbFullRunnerParentID)
	initial := wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, "") +
		wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "answer", 1796083200001,
			`{"inputTokens":10,"outputTokens":1}`)
	wbFullRunnerWrite(t, path, initial)
	env.sync(t)
	var usageCache db.ChangeStreamUsageCache
	initialChanges := wbFullRunnerReadChanges(t, env.db, "", &usageCache)
	require.Len(t, initialChanges.Messages, 2)
	require.NotNil(t, initialChanges.Messages[1].Usage)
	assert.Equal(t, 1, initialChanges.Messages[1].Usage.OutputTokens)
	beforeInfo, err := os.Stat(path)
	require.NoError(t, err)

	updated := wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, "") +
		wbFullRunnerMessage(wbFullRunnerParentID, "a1", "assistant", "answer", 1796083200001,
			`{"inputTokens":20,"outputTokens":2}`) +
		wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "later", 1796083200002, "")
	require.Len(t, strings.TrimSuffix(updated, wbFullRunnerMessage(wbFullRunnerParentID, "u2", "user", "later", 1796083200002, "")), len(initial))
	wbFullRunnerWrite(t, path, updated)
	require.NoError(t, os.Chtimes(path, beforeInfo.ModTime(), beforeInfo.ModTime()))
	env.sync(t)
	messages := env.messages(t, id)
	require.Len(t, messages, 3, "SYNC-009/USE-032 counterexample")
	assert.Equal(t, 1, messages[1].OutputTokens, "old ordinal usage remains stale")
	assert.Contains(t, string(messages[1].TokenUsage), `"input_tokens":10`)

	changes := wbFullRunnerReadChanges(t, env.db, initialChanges.To, &usageCache)
	for _, change := range changes.Messages {
		assert.NotEqual(t, "assistant", change.Role, "CHG-009 counterexample: old message usage is not resent")
	}

	require.NoError(t, env.engine.SyncSessionWithSubagentsContext(t.Context(), id))
	messages = env.messages(t, id)
	require.Len(t, messages, 3)
	assert.Equal(t, 2, messages[1].OutputTokens)
	assert.Contains(t, string(messages[1].TokenUsage), `"input_tokens":20`)
	env.sync(t)
	messages = env.messages(t, id)
	require.Len(t, messages, 3, "USE-031 repeated ordinary sync remains idempotent")
	assert.Equal(t, 2, messages[1].OutputTokens)
	assert.Contains(t, string(messages[1].TokenUsage), `"input_tokens":20`)
	changes = wbFullRunnerReadChanges(t, env.db, changes.To, &usageCache)
	var assistant *db.ChangeStreamMessage
	for i := range changes.Messages {
		if changes.Messages[i].Role == "assistant" {
			assistant = &changes.Messages[i]
		}
	}
	require.NotNil(t, assistant, "CHG-009 must resend old message usage")
	require.NotNil(t, assistant.Usage)
	assert.Equal(t, 20, assistant.Usage.InputTokens)
	assert.Equal(t, 2, assistant.Usage.OutputTokens)
	var session *db.ChangeStreamSession
	for i := range changes.Sessions {
		if changes.Sessions[i].SessionID == id {
			session = &changes.Sessions[i]
		}
	}
	require.NotNil(t, session, "session usage must be current")
	require.NotNil(t, session.Usage)
	assert.Equal(t, 20, session.Usage.InputTokens)
	assert.Equal(t, 2, session.Usage.OutputTokens)
}

func TestWBFullRunnerLateForkMarkerRemainsKnownRelationshipGap(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	parentID := "workbuddy:" + wbFullRunnerParentID
	childID := "workbuddy:" + wbFullRunnerChildID
	wbFullRunnerWrite(t, env.path(wbFullRunnerParentID), wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "parent", 1796083200000, ""))
	childPath := env.path(wbFullRunnerChildID)
	wbFullRunnerWrite(t, childPath, wbFullRunnerMessage(wbFullRunnerChildID, "u1", "user", "child", 1796083200000, ""))
	env.sync(t)
	var usageCache db.ChangeStreamUsageCache
	initial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)
	wbFullRunnerAppend(t, childPath, fmt.Sprintf(`{"type":"session-meta","meta":{"forkedFrom":%q},"timestamp":1796083200001}`+"\n", wbFullRunnerParentID))
	env.sync(t)

	child := env.session(t, childID)
	assert.Nil(t, child.ParentSessionID, "REL-007/WB-3 known counterexample")
	assert.NotEqual(t, "fork", child.RelationshipType, "SYNC-024 must not turn the known gap into PASS")
	assert.Equal(t, parentID, "workbuddy:"+wbFullRunnerParentID)
	changes := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
	assert.Empty(t, changes.Messages, "marker has no visible message")
	childEventSeen := false
	for _, session := range changes.Sessions {
		if session.SessionID == childID {
			childEventSeen = true
			assert.NotEqual(t, "fork", session.Automation,
				"CHG-011 product gap: change stream schema has no RelFork representation")
		}
	}
	if !childEventSeen {
		t.Log("CHG-011: no child session event; notification behavior is unproven")
	}
}

func TestWBFullRunnerChangeStreamCursorResetAndResume(t *testing.T) {
	env := newWBFullRunnerEnv(t)
	wbFullRunnerWrite(t, env.path(wbFullRunnerParentID), wbFullRunnerMessage(wbFullRunnerParentID, "u1", "user", "initial", 1796083200000, ""))
	env.sync(t)
	var usageCache db.ChangeStreamUsageCache
	initial := wbFullRunnerReadChanges(t, env.db, "", &usageCache)
	require.True(t, initial.Reset, "empty cursor resets")
	require.NotEmpty(t, initial.To)

	quiet := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
	assert.False(t, quiet.Reset)
	assert.Equal(t, initial.To, quiet.From)
	assert.Equal(t, initial.To, quiet.To)
	assert.Empty(t, quiet.Messages)

	foreign := base64.RawURLEncoding.EncodeToString([]byte(
		`{"version":1,"kind":"changes","database_id":"foreign-generation","conversation":"0","usage":"0","message_usage":"0"}`))
	future := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil,
		`{"version":1,"kind":"changes","database_id":%q,"conversation":"999999","usage":"999999","message_usage":"999999"}`,
		initial.DatabaseID))
	for name, cursor := range map[string]string{
		"malformed": "not-a-cursor",
		"foreign":   foreign,
		"future":    future,
	} {
		t.Run(name, func(t *testing.T) {
			batch := wbFullRunnerReadChanges(t, env.db, cursor, &usageCache)
			assert.True(t, batch.Reset, "CHG-024")
			assert.Empty(t, batch.From)
			assert.NotEmpty(t, batch.Messages)
		})
	}

	resync := env.engine.ResyncAll(t.Context(), nil)
	require.False(t, resync.Aborted, "resync warnings: %v", resync.Warnings)
	require.Zero(t, resync.Failed)
	rebuilt := wbFullRunnerReadChanges(t, env.db, initial.To, &usageCache)
	assert.True(t, rebuilt.Reset, "CHG-025 old generation cursor must reset")
	assert.NotEqual(t, initial.DatabaseID, rebuilt.DatabaseID)
	assert.NotEmpty(t, rebuilt.Messages, "reset replaces local state with a full current replay")
}
