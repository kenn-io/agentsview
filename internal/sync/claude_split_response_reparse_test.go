package sync_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// claudeSplitResponseLines builds one Claude response whose usage is
// repeated across assistant records separated by a tool result: the same
// shape as TestClaudeSplitResponseUsageCountsOnce, which sums to 465.
func claudeSplitResponseLines(t *testing.T, sessionID string) []string {
	t.Helper()
	type record struct {
		kind, messageID string
		output          int
	}
	records := []record{
		{kind: "prompt"},
		{kind: "thinking", messageID: "msg_split", output: 460},
		{kind: "tool_a", messageID: "msg_split", output: 460},
		{kind: "result"},
		{kind: "tool_b", messageID: "msg_split", output: 460},
		{kind: "text", messageID: "msg_final", output: 5},
	}
	var lines []string
	parent := ""
	for i, r := range records {
		uuid := "c3000000-0000-4000-8000-00010100000" + string(rune('0'+i))
		line := map[string]any{
			"sessionId": sessionID, "cwd": "/synthetic/project",
			"isSidechain": false, "uuid": uuid,
			"timestamp": "2026-01-10T11:00:0" + string(rune('0'+i)) + "Z",
		}
		if parent != "" {
			line["parentUuid"] = parent
		}
		parent = uuid
		switch r.kind {
		case "prompt":
			line["type"] = "user"
			line["message"] = map[string]any{"role": "user", "content": "Synthetic prompt"}
		case "result":
			line["type"] = "user"
			line["message"] = map[string]any{"role": "user", "content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": "toolu_a", "content": "Synthetic",
			}}}
		default:
			var block map[string]any
			switch r.kind {
			case "thinking":
				block = map[string]any{"type": "thinking", "thinking": "Synthetic", "signature": "sig"}
			case "tool_a", "tool_b":
				id := "toolu_" + strings.TrimPrefix(r.kind, "tool_")
				block = map[string]any{
					"type": "tool_use", "id": id, "name": "Synthetic",
					"input": map[string]any{"text": id},
				}
			default:
				block = map[string]any{"type": "text", "text": "Synthetic"}
			}
			line["type"] = "assistant"
			line["message"] = map[string]any{
				"role": "assistant", "id": r.messageID, "model": "claude-sonnet-4-6",
				"content": []any{block},
				"usage": map[string]any{
					"input_tokens": 2, "output_tokens": r.output,
					"cache_creation_input_tokens": 100,
					"cache_read_input_tokens":     1000,
				},
			}
		}
		encoded, err := json.Marshal(line)
		require.NoError(t, err)
		lines = append(lines, string(encoded))
	}
	return lines
}

// TestClaudeSplitResponsePreservedRewriteKeepsUsageTotal covers the reparse
// marker: a torn rewrite keeps the stored split-response session and marks it
// for a full reparse, and that marker must not bring back duplicate-snapshot
// subtraction in session usage.
func TestClaudeSplitResponsePreservedRewriteKeepsUsageTotal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "b2000000-0000-4000-8000-000000000102"
	root := t.TempDir()
	projectDir := filepath.Join(root, "synthetic-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o700))
	path := filepath.Join(projectDir, sessionID+".jsonl")
	lines := claudeSplitResponseLines(t, sessionID)
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)

	usage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 465, usage.TotalOutputTokens)
	sess, err := database.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, db.CurrentDataVersion(), sess.DataVersion)

	// Rewrite the transcript in place with a torn third line, the watcher
	// case that keeps the stored session and marks it for a full reparse.
	torn := strings.Join(lines[:2], "\n") + "\n" + lines[2][:32]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o600))
	require.NoError(t, engine.SyncPathsContext(ctx, []string{path}))

	sess, err = database.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, db.ClaudeSplitResponseDataVersion, sess.DataVersion,
		"preserved session carries the reparse marker")
	assert.Less(t, sess.DataVersion, db.CurrentDataVersion())
	assert.Equal(t, 465, sess.TotalOutputTokens)

	usage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 465, usage.TotalOutputTokens,
		"reparse marker keeps the corrected split-response total")
}

// TestClaudeSplitResponseFailedFinalizeKeepsUsageTotal covers a failed
// reparse of a session stored before the split-response version, with the
// response token count changed in the file: messages, events, the corrected
// total and the new data_version commit together, so a failed write leaves
// the old messages, total and version paired instead of letting readers
// subtract the new duplicate snapshot from the old total (925-600=325).
func TestClaudeSplitResponseFailedFinalizeKeepsUsageTotal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "b2000000-0000-4000-8000-000000000103"
	root := t.TempDir()
	projectDir := filepath.Join(root, "synthetic-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o700))
	path := filepath.Join(projectDir, sessionID+".jsonl")
	lines := claudeSplitResponseLines(t, sessionID)
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, `
		UPDATE sessions
		   SET total_output_tokens = 925, has_total_output_tokens = 1,
		       data_version = ?
		 WHERE id = ?`, db.ClaudeSplitResponseDataVersion-1, sessionID)
	require.NoError(t, err)
	usage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 465, usage.TotalOutputTokens,
		"precondition: readers remove the duplicate snapshot")

	// The file's response now reports 600 instead of 460, so a rewrite that
	// leaves the new snapshots beside the old total shows 925-600=325.
	for i, line := range lines {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		message, ok := record["message"].(map[string]any)
		if !ok || message["id"] != "msg_split" {
			continue
		}
		message["usage"].(map[string]any)["output_tokens"] = 600
		changed, err := json.Marshal(record)
		require.NoError(t, err)
		lines[i] = string(changed)
	}
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_claude_split_version_write
		BEFORE UPDATE OF data_version ON sessions
		WHEN OLD.id = '%s' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected Claude data version write failure');
		END`, sessionID, db.CurrentDataVersion()))
	require.NoError(t, err)

	failed := engine.SyncAllForceParse(ctx, nil)
	assert.Positive(t, failed.Failed, "the injected failure must fail the rewrite")
	assert.Equal(t, db.ClaudeSplitResponseDataVersion-1,
		database.GetSessionDataVersion(ctx, sessionID),
		"the failed rewrite keeps the old parser version")
	usage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 465, usage.TotalOutputTokens,
		"the old total and old version stay paired, so readers still show 465")

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_claude_split_version_write`)
	require.NoError(t, err)
	retried := engine.SyncAllForceParse(ctx, nil)
	require.Zero(t, retried.Failed, strings.Join(retried.Warnings, "; "))
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID),
		"a successful rewrite promotes the session")
	usage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 605, usage.TotalOutputTokens,
		"the successful rewrite publishes the new 600-token response once")
}

// TestClaudeSplitResponseFailedFinalizeRetriesOnOrdinarySync starts from an
// up-to-date session: a changed Claude file whose finalize fails rolls the
// whole rewrite back, so messages, usage events, totals and the version stay
// at their previous values, and the next ordinary sync retries the rewrite.
func TestClaudeSplitResponseFailedFinalizeRetriesOnOrdinarySync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "b2000000-0000-4000-8000-000000000104"
	root := t.TempDir()
	projectDir := filepath.Join(root, "synthetic-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o700))
	path := filepath.Join(projectDir, sessionID+".jsonl")
	lines := claudeSplitResponseLines(t, sessionID)
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	beforeMsgs, err := database.GetMessages(ctx, sessionID, 0, 100, true)
	require.NoError(t, err)
	// Claude keeps usage on messages, so seed a stored usage event; otherwise
	// the before/after comparison below would only ever compare empty lists.
	require.NoError(t, database.ReplaceSessionUsageEvents(ctx, sessionID, []db.UsageEvent{{
		Source: "synthetic", Model: "claude-sonnet-4-6", OutputTokens: 0,
		OccurredAt: "2026-01-10T11:00:00Z",
	}}))
	beforeEvents, err := database.GetUsageEvents(ctx, sessionID)
	require.NoError(t, err)
	require.NotEmpty(t, beforeEvents)

	var last map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &last))
	message := last["message"].(map[string]any)
	message["usage"].(map[string]any)["output_tokens"] = 8
	message["content"] = []any{map[string]any{"type": "text", "text": "Synthetic updated"}}
	changed, err := json.Marshal(last)
	require.NoError(t, err)
	lines[len(lines)-1] = string(changed)
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_claude_split_finalize
		BEFORE UPDATE OF data_version ON sessions
		WHEN OLD.id = '%s' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected Claude finalize failure');
		END`, sessionID, db.CurrentDataVersion()))
	require.NoError(t, err)

	failed := engine.SyncAll(ctx, nil)
	assert.Positive(t, failed.Failed, "the finalize failure must fail the rewrite")
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID),
		"the failed rewrite rolls back to the previous version")
	usage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 465, usage.TotalOutputTokens,
		"the previous total stays visible")
	afterMsgs, err := database.GetMessages(ctx, sessionID, 0, 100, true)
	require.NoError(t, err)
	assert.Equal(t, beforeMsgs, afterMsgs,
		"the failed rewrite keeps the stored messages")
	afterEvents, err := database.GetUsageEvents(ctx, sessionID)
	require.NoError(t, err)
	assert.Equal(t, beforeEvents, afterEvents,
		"the failed rewrite keeps the stored usage events")

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_claude_split_finalize`)
	require.NoError(t, err)
	retried := engine.SyncAll(ctx, nil)
	require.Zero(t, retried.Failed, strings.Join(retried.Warnings, "; "))
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID),
		"an ordinary sync retries the failed rewrite")
	usage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 468, usage.TotalOutputTokens,
		"the retried rewrite publishes the changed output total")
}

// TestCoworkFailedSingleSessionRefreshKeepsStoredUsage refreshes one stored
// Cowork session through the single-session path. The parser now scopes this
// agent, and a full replacement can change a total while keeping every
// message, so the rewrite has to commit messages, totals and data version
// together: a failed finalize must leave the previous messages and total in
// place, and the retry publishes the new output total once.
func TestCoworkFailedSingleSessionRefreshKeepsStoredUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const cliID = "b2000000-0000-4000-8000-000000000105"
	root := t.TempDir()
	_, path := writeCoworkSyncFixture(t, root, coworkSyncFixture{
		sessionUUID: "0b4eea33-12a0-42ac-856b-98d61a4717c3",
		cliID:       cliID,
		title:       "Cowork refresh",
	})

	database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.SyncPathsContext(ctx, []string{path}))
	sessionID := "cowork:" + cliID
	require.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, sessionID))
	beforeMsgs, err := database.GetMessages(ctx, sessionID, 0, 100, true)
	require.NoError(t, err)
	require.NotEmpty(t, beforeMsgs)
	beforeUsage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, beforeUsage)

	transcript, err := os.ReadFile(path)
	require.NoError(t, err)
	changed := strings.Replace(string(transcript), `"output_tokens":5`, `"output_tokens":8`, 1)
	require.NotEqual(t, string(transcript), changed)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o644))

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_cowork_refresh_finalize
		BEFORE UPDATE OF data_version ON sessions
		WHEN OLD.id = '%s' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected Cowork finalize failure');
		END`, sessionID, db.CurrentDataVersion()))
	require.NoError(t, err)

	err = engine.RefreshSessionByIDContext(ctx, sessionID)
	require.Error(t, err, "the injected finalize failure fails the refresh")
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, sessionID),
		"the failed refresh keeps the previous version")
	afterMsgs, err := database.GetMessages(ctx, sessionID, 0, 100, true)
	require.NoError(t, err)
	assert.Equal(t, beforeMsgs, afterMsgs,
		"the failed refresh keeps the stored messages beside the old total")
	afterUsage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, afterUsage)
	assert.Equal(t, beforeUsage.TotalOutputTokens, afterUsage.TotalOutputTokens)

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_cowork_refresh_finalize`)
	require.NoError(t, err)
	require.NoError(t, engine.RefreshSessionByIDContext(ctx, sessionID))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, sessionID))
	afterUsage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, afterUsage)
	assert.Equal(t, 8, afterUsage.TotalOutputTokens,
		"the retried refresh publishes the changed output total")
}
