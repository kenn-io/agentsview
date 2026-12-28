package db_test

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/codexcloud/mirror"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/evener"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestImageTextCompatibilityUpgradeKeepsStrippedImagesRemoved(t *testing.T) {
	ctx := t.Context()
	version := db.ImageTextDataVersion
	// Isolate the image-text version: a later version that reparses Codex
	// rebuilds results from the source, which this test is not about.
	scopes := map[int][]parser.AgentType{}
	for v := version; v <= db.CurrentDataVersion(); v++ {
		scopes[v] = []parser.AgentType{}
	}
	t.Cleanup(db.InstallDataVersionScopesForTest(scopes))
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "019eb791-cf7d-75c1-8439-9ed74c122b06"
	const image = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "user", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "show image", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call", `{}`, "2024-01-01T10:00:02Z"),
		testjsonl.CodexFunctionCallOutputJSON("call", json.RawMessage(image), "2024-01-01T10:00:03Z"),
	)
	dbtest.WriteTestFile(t, filepath.Join(root, "rollout-2024-01-01T10-00-00-"+id+".jsonl"), []byte(body))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, ToolResultImages: config.ToolResultImagesKeep, DisableFilesystemProjectDiscovery: true}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	_, err := database.StripToolImages(ctx, db.StripImagesFilter{})
	require.NoError(t, err)
	require.NoError(t, database.SetSessionDataVersion(ctx, "codex:"+id, version-1))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	_, full, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	require.False(t, full)
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	engine.SyncAll(ctx, nil)
	messages, err := database.GetAllMessages(ctx, "codex:"+id)
	require.NoError(t, err)
	calls := 0
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			calls++
			assert.Contains(t, call.ResultContent, "agentsview_image")
			assert.NotContains(t, call.ResultContent, "data:image")
			for _, event := range call.ResultEvents {
				assert.NotContains(t, event.Content, "data:image")
			}
		}
	}
	require.Equal(t, 1, calls)
}

func TestLegacyUpgradePreservesIncompleteRetry(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	id := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	body := testjsonl.CodexForkedSessionMetaJSON(id, "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", root, "codex_cli_rs", "2026-10-08T12:00:00Z") + "\n" + testjsonl.CodexMsgJSON("user", "child without parent turns", "2026-10-08T12:00:01Z") + "\n"
	dbtest.WriteTestFile(t, filepath.Join(root, "rollout-"+id+".jsonl"), []byte(body))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "PRAGMA user_version=129")
		return err
	}))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}})
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.Equal(t, db.CurrentDataVersion()-1, database.GetSessionDataVersion(t.Context(), "codex:"+id), "missing parent output must remain retryable")
	// Reproduce the retry stamp written by the legacy parser before reopening.
	require.NoError(t, database.SetSessionDataVersion(t.Context(), "codex:"+id, 129))
	path := database.Path()
	require.NoError(t, database.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	assert.True(t, reopened.NeedsResync())
	assert.Equal(t, 129, reopened.GetSessionDataVersion(t.Context(), "codex:"+id))
	require.NoError(t, reopened.Close())
}

func TestSimulatedScopedUpgradeReparsesUnchangedFreebuffSource(t *testing.T) {
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: {parser.AgentCodebuff}}))
	database := dbtest.OpenTestDB(t)
	root, unaffected := t.TempDir(), t.TempDir()
	source := filepath.Join(root, "project", "chats", "2026-09-15T10-00-00.000Z", "chat-messages.json")
	dbtest.WriteTestFile(t, source, []byte(`[{"id":"user-1","variant":"user","content":"hello","timestamp":"10:00 AM"}]`))
	dbtest.WriteTestFile(t, filepath.Join(filepath.Dir(source), "run-state.json"), []byte(`{"sessionState":{"mainAgentState":{"agentType":"base2-free-minimax-m3"}}}`))
	dbtest.WriteTestFile(t, filepath.Join(unaffected, "project", "unchanged.jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-10-08T12:00:00Z", "unaffected").String()))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodebuff: {root}, parser.AgentClaude: {unaffected}}}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	var id string
	require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT id FROM sessions WHERE agent='freebuff'").Scan(&id))
	messages, err := database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	messages[0].Content = "obsolete parser output"
	messages[0].ContentLength = len(messages[0].Content)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), id, messages))
	_, found, err := database.GetProviderStatHash(t.Context(), parser.AgentCodebuff, source)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	needsSync, _, _, err := db.ArchiveResyncState(t.Context(), path)
	require.NoError(t, err)
	require.True(t, needsSync)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	cfg.AgentDirs[parser.AgentCodebuff] = []string{root, unaffected}
	dbtest.WriteTestFile(t, filepath.Join(unaffected, "project", "chats", "broken", "chat-messages.json"), []byte("{"))
	engine = sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 1, stats.Skipped)
	assert.Equal(t, 1, stats.Failed)
	needsSync, _, _, err = db.ArchiveResyncState(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, needsSync)
	assert.Equal(t, source, database.GetSessionFilePath(t.Context(), id))
	messages, err = database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "hello", messages[0].Content)
}

func TestClaudeFormatPRLinkUpgradePreservesSessionIdentity(t *testing.T) {
	providers := []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}
	scope := db.ScopedDataVersionProviders(131, 132)
	assert.ElementsMatch(t, append(providers, parser.AgentGrok), scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	for _, provider := range providers {
		t.Run(string(provider), func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			sessionID := "c0000000-0000-4000-8000-000000000101"
			source := filepath.Join(root, "project", sessionID+".jsonl")
			if provider == parser.AgentCowork {
				workspace := filepath.Join(root, "org", "workspace")
				localID := "local_50000000-0000-4000-8000-000000000101"
				dbtest.WriteTestFile(t, filepath.Join(workspace, localID+".json"), []byte(`{"sessionId":"`+localID+`","cliSessionId":"`+sessionID+`"}`))
				source = filepath.Join(workspace, localID, ".claude", "projects", "project", sessionID+".jsonl")
			}
			body := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-10-08T12:00:00Z", "hello", sessionID).String() + "\n" + `{"type":"pr-link","prNumber":7,"prUrl":"https://github.com/owner/repo/pull/7","prRepository":"owner/repo"}` + "\n"
			dbtest.WriteTestFile(t, source, []byte(body))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{provider: {root}}}
			engine := sync.NewEngine(t.Context(), database, cfg)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			var id string
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT id FROM sessions").Scan(&id))
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), fmt.Sprintf("UPDATE sessions SET data_version=%d, pr_links=''; PRAGMA user_version=%d", version-1, version-1))
				return err
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			assert.False(t, database.NeedsResync(), "Claude upgrade must reparse in place")
			engine = sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			session, err := database.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, source, database.GetSessionFilePath(t.Context(), id))
			require.Len(t, session.PRLinks, 1)
			assert.Equal(t, 7, session.PRLinks[0].Number)
			var count int
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestClaudeFormatCommandArgsUpgradeReparsesInPlace(t *testing.T) {
	providers := []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}
	scope := db.ScopedDataVersionProviders(164, 165)
	assert.ElementsMatch(t, append(providers, parser.AgentGrok, parser.AgentIflow), scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	const envelope = "<command-message>explain</command-message>\n<command-name>/explain</command-name>\n<command-args>how app.<zone> gets its cert</command-args>"
	for _, provider := range providers {
		t.Run(string(provider), func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			sessionID := "c0000000-0000-4000-8000-000000000165"
			source := filepath.Join(root, "project", sessionID+".jsonl")
			if provider == parser.AgentCowork {
				workspace := filepath.Join(root, "org", "workspace")
				localID := "local_50000000-0000-4000-8000-000000000165"
				dbtest.WriteTestFile(t, filepath.Join(workspace, localID+".json"), []byte(`{"sessionId":"`+localID+`","cliSessionId":"`+sessionID+`"}`))
				source = filepath.Join(workspace, localID, ".claude", "projects", "project", sessionID+".jsonl")
			}
			body := testjsonl.NewSessionBuilder().
				AddClaudeUserWithSessionID("2026-11-04T12:00:00Z", envelope, sessionID).
				AddClaudeAssistant("2026-11-04T12:00:05Z", "It is DNS-validated.").
				String()
			dbtest.WriteTestFile(t, source, []byte(body))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{provider: {root}}}
			engine := sync.NewEngine(t.Context(), database, cfg)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			var id string
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT id FROM sessions").Scan(&id))
			// Model the archive the previous parser wrote: the envelope stored raw.
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(t.Context(), "UPDATE messages SET content = ? WHERE session_id = ? AND ordinal = 0", envelope, id); err != nil {
					return err
				}
				_, err := tx.ExecContext(t.Context(), fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
				return err
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			assert.False(t, database.NeedsResync(), "Claude upgrade must reparse in place")
			engine = sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			assert.Equal(t, source, database.GetSessionFilePath(t.Context(), id))
			var content string
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT content FROM messages WHERE session_id = ? AND ordinal = 0", id).Scan(&content))
			assert.Equal(t, "/explain how app.<zone> gets its cert", content)
			var count int
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestClaudePeerMessageUpgradeReparsesInPlace(t *testing.T) {
	providers := []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}
	scope := db.ScopedDataVersionProviders(165, 166)
	assert.ElementsMatch(t, providers, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	const peerText = "Another Claude session sent a message: PING"
	for _, provider := range providers {
		t.Run(string(provider), func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			sessionID := "c0000000-0000-4000-8000-000000000166"
			source := filepath.Join(root, "project", sessionID+".jsonl")
			if provider == parser.AgentCowork {
				workspace := filepath.Join(root, "org", "workspace")
				localID := "local_50000000-0000-4000-8000-000000000166"
				dbtest.WriteTestFile(t, filepath.Join(workspace, localID+".json"), []byte(`{"sessionId":"`+localID+`","cliSessionId":"`+sessionID+`"}`))
				source = filepath.Join(workspace, localID, ".claude", "projects", "project", sessionID+".jsonl")
			}
			body := testjsonl.NewSessionBuilder().
				AddClaudeUserWithSessionID("2026-11-04T12:00:00Z", "hello", sessionID).
				AddClaudeAssistant("2026-11-04T12:00:05Z", "It is DNS-validated.").
				String() + "\n" + fmt.Sprintf(`{"type":"user","uuid":"peer","isMeta":true,"origin":{"kind":"peer"},"message":{"content":%q}}`, peerText) + "\n"
			dbtest.WriteTestFile(t, source, []byte(body))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{provider: {root}}}
			engine := sync.NewEngine(t.Context(), database, cfg)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			var id string
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT id FROM sessions").Scan(&id))
			// Model the previous parser output without changing the source fingerprint.
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(t.Context(), "DELETE FROM messages WHERE session_id = ? AND source_uuid = ?", id, "peer"); err != nil {
					return err
				}
				_, err := tx.ExecContext(t.Context(), fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
				return err
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			assert.False(t, database.NeedsResync(), "Claude upgrade must reparse in place")
			engine = sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			assert.Equal(t, source, database.GetSessionFilePath(t.Context(), id))
			messages, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, peerText, messages[2].Content)
			assert.True(t, messages[2].IsSystem)
			assert.Equal(t, "peer_message", messages[2].SourceSubtype)
			session, err := database.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
			require.NotNil(t, session.FirstMessage)
			assert.Equal(t, "hello", *session.FirstMessage)
			assert.Equal(t, 1, session.UserMessageCount)
			assert.Equal(t, version, database.GetSessionDataVersion(t.Context(), id))
			var count int
			require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestGrokUpgradePreservesParserRelationship(t *testing.T) {
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: db.ScopedDataVersionProviders(131, 132)}))
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	id := "grok:019f6000-0000-7000-8000-000000000011"
	source := filepath.Join(root, "cwd-key", "019f6000-0000-7000-8000-000000000011", "summary.json")
	dbtest.WriteTestFile(t, source, []byte(`{"session_kind":"subagent","session_summary":"Review this change","created_at":"2026-07-18T10:01:00Z","num_messages":1}`))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("UPDATE sessions SET data_version=%d, parser_relationship_type=NULL; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	session, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Empty(t, session.SessionKind)
	assert.Nil(t, session.ParentSessionID)
	assert.Equal(t, "subagent", session.RelationshipType)
	assert.Equal(t, source, database.GetSessionFilePath(t.Context(), id))
	var relationship string
	require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT parser_relationship_type FROM sessions WHERE id=?", id).Scan(&relationship))
	assert.Equal(t, "subagent", relationship)
}

func TestClaudeRecordedForkUpgradeLinksParentInPlace(t *testing.T) {
	assert.Equal(t, []parser.AgentType{parser.AgentClaude}, db.ScopedDataVersionProviders(193, 194))
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: db.ScopedDataVersionProviders(193, 194)}))
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const origID = "c0000000-0000-4000-8000-000000000193"
	const forkID = "c0000000-0000-4000-8000-000000001193"
	line := func(kind, uuid, parent, text string) string {
		return testjsonl.ClaudeEntryJSON(kind, text, "2026-11-27T12:00:00Z", uuid, parent, "/work")
	}
	// The fork replays the original's post-compaction chain from c1,
	// which is not the original's root.
	orig := line("user", "u1", "", "first") + "\n" +
		line("assistant", "a1", "u1", "first answer") + "\n" +
		line("user", "c1", "", "summary") + "\n" +
		line("assistant", "a2", "c1", "summary answer") + "\n"
	fork := `{"type":"derived-from","v":1,"sessionId":"` + forkID + `","sessions":[{"type":"claude_code_session","id":"` + origID + `","via":"fork"}]}` + "\n" +
		line("user", "c1", "", "summary") + "\n" +
		line("assistant", "a2", "c1", "summary answer") + "\n" +
		line("user", "f1", "a2", "fork question") + "\n" +
		line("assistant", "f2", "f1", "fork answer") + "\n"
	forkSource := filepath.Join(root, "project", forkID+".jsonl")
	dbtest.WriteTestFile(t, filepath.Join(root, "project", origID+".jsonl"), []byte(orig))
	dbtest.WriteTestFile(t, forkSource, []byte(fork))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	// Model the archive the previous parser wrote: the fork unlinked.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), "UPDATE sessions SET parent_session_id=NULL, relationship_type='' WHERE id=?", forkID); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync(), "Claude upgrade must reparse in place")
	engine = sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	session, err := database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.ParentSessionID)
	assert.Equal(t, origID, *session.ParentSessionID)
	assert.Equal(t, "continuation", session.RelationshipType)
	assert.Equal(t, forkSource, database.GetSessionFilePath(t.Context(), forkID))
	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&count))
	assert.Equal(t, 2, count)
}

func TestFxRetryEvidenceUpgradePreservesSessionIdentity(t *testing.T) {
	t.Parallel()
	const oldVersion, newVersion = 221, 222
	const sessionID = "fx:retry-session"
	ctx := t.Context()
	assert.Equal(t, []parser.AgentType{parser.AgentFx}, db.ScopedDataVersionProviders(oldVersion, newVersion))
	database := dbtest.OpenTestDB(t)
	root := filepath.Join("..", "parser", "testdata", "fx-retry")
	cfg := sync.EngineConfig{
		Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, FrictionEnabled: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	_, err := engine.BackfillFriction(ctx)
	require.NoError(t, err)
	engine.Close()
	source := database.GetSessionFilePath(ctx, sessionID)
	require.NotEmpty(t, source)

	// Model a 221 archive of the same unchanged transcript without the parser's
	// file-result evidence. Keep its source freshness and session identity.
	require.NoError(t, database.SetSessionDataVersion(ctx, sessionID, oldVersion))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_result_events SET source = 'tool_result'
			WHERE session_id = ? AND source IN (?, ?)`, sessionID,
			parser.FXCompleteFileResultSourcePrefix+"read_file", parser.FXCompleteFileResultSourcePrefix+"edit_file"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", oldVersion))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.False(t, reopened.NeedsResync(), "fx must reparse in place")
	assert.Equal(t, oldVersion, reopened.GetSessionDataVersion(ctx, sessionID))
	filter := db.FrictionFindingFilter{SessionID: sessionID, Kind: "error"}
	before, _, err := reopened.ListFrictionFindings(ctx, filter)
	require.NoError(t, err)
	require.Len(t, before, 3)
	assert.Nil(t, before[0].Retry)
	engine = sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	_, err = engine.BackfillFriction(ctx)
	require.NoError(t, err)
	assert.Equal(t, source, reopened.GetSessionFilePath(ctx, sessionID))
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(ctx, sessionID))
	findings, _, err := reopened.ListFrictionFindings(ctx, filter)
	require.NoError(t, err)
	require.Len(t, findings, 3)
	assert.Equal(t, &db.FrictionRetry{MessageOrdinal: 11, CallIndex: 1}, findings[0].Retry)
	assert.Nil(t, findings[2].Retry)
}

func TestScopedUpgradeWaitsForAuthoritativeFullPass(t *testing.T) {
	for _, tc := range []struct {
		name            string
		version, marker int
		wantResync      bool
		emptyCurrent    bool
	}{
		{"full rebuild with marker", 133, 133, true, false},
		{"unpromoted version 188", 188, 0, true, false}, // Version 189 reparses Claude sessions.
		{"unpromoted version 204", 204, 0, true, false},
		{"unpromoted version 208", 208, 0, true, false}, // Version 209 reparses Codex-family sessions with token_usage_record.
		{"unpromoted version 218", 218, 0, true, false}, // Version 219 reparses Claude sessions.
		{"unpromoted version 219", 219, 0, true, false}, // Version 220 reparses Claude and Codex family sessions.
		{"unpromoted version 220", 220, 0, true, false}, // Version 221 reparses Claude sessions.
		{"unpromoted version 221", 221, 0, true, false}, // Version 222 reparses fx sessions.
		{"unpromoted empty scope", db.CurrentDataVersion() - 1, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.emptyCurrent {
				t.Cleanup(db.InstallDataVersionScopesForTest(
					map[int][]parser.AgentType{db.CurrentDataVersion(): {}},
				))
			}
			database := dbtest.OpenTestDB(t)
			path := database.Path()
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", tc.version)); err != nil {
					return err
				}
				if tc.marker > 0 {
					_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)", tc.marker)
					return err
				}
				return nil
			}))
			require.NoError(t, database.Close())
			reader, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), path))
			require.NoError(t, err)
			defer reader.Close()
			assert.Equal(t, tc.wantResync, reader.NeedsResync())
			assert.False(t, reader.ScopedUpgradeReadable())
		})
	}
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(
		map[int][]parser.AgentType{version: {parser.AgentCodebuff}},
	))
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version=%d", version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync(), "a scoped upgrade must not force a rebuild")

	waiting := func() (startup, coldRead bool) {
		t.Helper()
		startup, _, _, err := db.ArchiveResyncState(t.Context(), path)
		require.NoError(t, err)
		reader, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), path))
		require.NoError(t, err)
		defer func() { require.NoError(t, reader.Close()) }()
		assert.Equal(t, startup, reader.ScopedUpgradeReadable())
		return startup, reader.NeedsResync()
	}
	startup, coldRead := waiting()
	assert.True(t, startup)
	assert.True(t, coldRead, "cold reads must wait for affected sources")

	clean := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{
		parser.AgentCodebuff: {t.TempDir()},
	}}
	broken := t.TempDir()
	dbtest.WriteTestFile(t, filepath.Join(broken, "opencode.db"), []byte("not a database"))
	failing := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{
		parser.AgentOpenCode: {broken},
	}}
	passes := []struct {
		name string
		cfg  sync.EngineConfig
		run  func(*sync.Engine) sync.SyncStats
		done bool
	}{
		{
			name: "incremental pass",
			cfg:  clean,
			run: func(e *sync.Engine) sync.SyncStats {
				return e.SyncAllSince(t.Context(), time.Now(), nil)
			},
		},
		{
			name: "full pass with provider failure",
			cfg:  failing,
			run: func(e *sync.Engine) sync.SyncStats {
				return e.SyncAll(t.Context(), nil)
			},
		},
		{
			name: "authoritative full pass",
			cfg:  clean,
			run: func(e *sync.Engine) sync.SyncStats {
				return e.SyncAll(t.Context(), nil)
			},
			done: true,
		},
	}
	for _, pass := range passes {
		engine := sync.NewEngine(t.Context(), database, pass.cfg)
		pass.run(engine)
		engine.Close()
		startup, coldRead := waiting()
		assert.Equal(t, !pass.done, startup, pass.name)
		assert.Equal(t, !pass.done, coldRead, pass.name)
	}
}

func TestCodexGitBranchUpgradeReparsesCodexInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(132, 133)
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	codexRoot, claudeRoot := t.TempDir(), t.TempDir()
	codexID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	codexSource := filepath.Join(codexRoot, "rollout-"+codexID+".jsonl")
	meta := testjsonl.CodexSessionMetaWithFieldsJSON(
		codexID, codexRoot, "codex_cli_rs", "2026-10-08T12:00:00Z",
		map[string]any{"git": map[string]any{"branch": "feat/rate-limit"}},
	)
	body := meta + "\n" +
		testjsonl.CodexMsgJSON("user", "add rate limiting", "2026-10-08T12:00:01Z") + "\n"
	dbtest.WriteTestFile(t, codexSource, []byte(body))
	dbtest.WriteTestFile(t, filepath.Join(claudeRoot, "project", "unchanged.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-10-08T12:00:00Z", "unaffected").String()))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{
		parser.AgentCodex: {codexRoot}, parser.AgentClaude: {claudeRoot},
	}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	var claudeID string
	require.NoError(t, database.Reader().QueryRow(ctx,
		"SELECT id FROM sessions WHERE agent='claude'").Scan(&claudeID))

	// Reproduce an archive from the version before the Codex branch upgrade.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			"UPDATE sessions SET git_branch='', data_version=%d; PRAGMA user_version=%d",
			version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild, "the Codex branch upgrade must not rebuild the archive")
	assert.Equal(t, version, database.GetSessionDataVersion(ctx, claudeID))
	assert.Equal(t, version-1, database.GetSessionDataVersion(ctx, "codex:"+codexID))

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	assert.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	needsSync, _, _, err = db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, needsSync)
	codex, err := database.GetSessionFull(ctx, "codex:"+codexID)
	require.NoError(t, err)
	require.NotNil(t, codex)
	require.NotNil(t, codex.FilePath)
	assert.Equal(t, codexSource, *codex.FilePath)
	assert.Equal(t, "feat/rate-limit", codex.GitBranch)
	assert.Equal(t, version, codex.DataVersion)
	var sessions int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
	assert.Equal(t, 2, sessions, "the reparse must keep the existing session identities")
}

func TestCodexParentInventoryUpgradeRepairsUnchangedForks(t *testing.T) {
	version := db.CurrentDataVersion()
	oldVersion := version - 1
	agents := []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode}
	require.ElementsMatch(t, agents, db.ScopedDataVersionProviders(161, 162))
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: agents}))
	for _, agent := range agents {
		t.Run(string(agent), func(t *testing.T) {
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			const parent = "11111111-1111-4111-8111-111111111111"
			const child = "22222222-2222-4222-8222-222222222222"
			const page = "44444444-4444-4444-8444-444444444444"
			const stamp = "2026-09-01T10:00:00Z"
			source := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
			body := testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", stamp),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", stamp),
				testjsonl.CodexMsgJSON("assistant", "copied page", stamp),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", stamp),
				testjsonl.CodexMsgJSON("assistant", "new answer", stamp),
			)
			dbtest.WriteTestFile(t, source, []byte(body))
			dbtest.WriteTestFile(t, filepath.Join(root, "rollout-2026-09-01T10-00-00-"+parent+".jsonl"), []byte(testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(parent, "/work/project", "user", stamp),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", stamp),
			)))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{agent: {root}}}
			engine := sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			require.Zero(t, engine.SyncAll(ctx, nil).Failed)
			engine.Close()
			id := string(agent) + ":" + child
			messages, err := database.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Equal(t, "new answer", messages[1].Content)
			note := "Keep the child answer"
			_, err = database.PinMessage(ctx, id, messages[1].ID, &note)
			require.NoError(t, err)
			before, err := database.GetSessionFull(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, before)
			digest, found, err := database.GetProviderStatHash(ctx, agent, source)
			require.NoError(t, err)
			require.True(t, found, "the persisted stat gate must be populated")

			// Reproduce an old archive that missed this page while retaining
			// its fork's current version, unchanged bytes and freshness digest.
			dbtest.WriteTestFile(t, filepath.Join(root, "rollout-2026-09-01T12-00-00-"+parent+"_"+page+".jsonl"), []byte(testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", stamp),
			)))
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version=?", oldVersion); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", oldVersion))
				return err
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
			require.NoError(t, err)
			require.True(t, needsSync)
			require.False(t, fullRebuild)
			require.Equal(t, oldVersion, database.GetSessionDataVersion(ctx, id))
			afterDigest, found, err := database.GetProviderStatHash(ctx, agent, source)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, digest, afterDigest, "repair must bypass an unchanged persisted digest")
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			after, err := database.GetSessionFull(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, before.ID, after.ID)
			assert.Equal(t, before.SourceSessionID, after.SourceSessionID)
			assert.Equal(t, before.FilePath, after.FilePath)
			assert.Equal(t, before.FileHash, after.FileHash)
			assert.Equal(t, db.CurrentDataVersion(), after.DataVersion)
			messages, err = database.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "new answer", messages[0].Content)
			pins, err := database.ListPinnedMessages(ctx, "", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, messages[0].ID, pins[0].MessageID)
			assert.Equal(t, &note, pins[0].Note)
			assert.Equal(t, &messages[0].Content, pins[0].Content)
			needsSync, _, _, err = db.ArchiveResyncState(ctx, path)
			require.NoError(t, err)
			assert.False(t, needsSync)
		})
	}
}

func TestCodexServiceTierUpgradeReparsesCodexInPlace(t *testing.T) {
	version := db.CurrentDataVersion()
	scope := db.ScopedDataVersionProviders(154, 155)
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode}, scope)
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	sessionID := "codex:" + id
	source := filepath.Join(root, "rollout-"+id+".jsonl")
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-10-08T12:00:00Z"),
		`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model_provider_id":"openai","service_tier":"priority"}}}`,
		testjsonl.CodexTurnContextJSON("gpt-5.3-chat-latest", "2026-10-08T12:00:01Z"),
		testjsonl.CodexMsgJSON("assistant", "answer", "2026-10-08T12:00:02Z"),
	)
	dbtest.WriteTestFile(t, source, []byte(body))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	_, found, err := database.GetProviderStatHash(ctx, parser.AgentCodex, source)
	require.NoError(t, err)
	require.True(t, found)

	// Simulate an archive that does not yet have the billing identity.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			"UPDATE messages SET provider_id=''; UPDATE sessions SET data_version=%d; PRAGMA user_version=%d",
			version-1, version-1,
		))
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
	assert.False(t, fullRebuild)
	assert.Equal(t, version-1, database.GetSessionDataVersion(ctx, sessionID))
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	assert.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after, err := database.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, version, after.DataVersion)
	messages, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, pricing.OpenAIPriorityProviderID, messages[0].ProviderID)
	needsSync, _, _, err = db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, needsSync)
}

func TestCodexHostedToolCallUpgradeScope(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "12345678-1234-4234-8234-123456789abd"
	data, err := os.ReadFile("../parser/testdata/data-version-corpus/codex/2026/12/21/rollout-2026-12-21T01-00-00-" + id + ".jsonl")
	require.NoError(t, err)
	dbtest.WriteTestFile(t, filepath.Join(root, "rollout-"+id+".jsonl"), data)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Version 243 saw only the user message in this rollout.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM tool_calls; DELETE FROM messages WHERE ordinal > 0; UPDATE sessions SET message_count=1, data_version=243; PRAGMA user_version=243")
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	messages, err := database.GetAllMessages(ctx, "codex:"+id)
	require.NoError(t, err)
	require.Len(t, messages, 4)
	for i, name := range []string{"web_search", "local_shell", "tool_search"} {
		require.Len(t, messages[i+1].ToolCalls, 1)
		assert.Equal(t, name, messages[i+1].ToolCalls[0].ToolName)
	}
}

func TestCodexCodeModeWaitOutputUpgradeReparsesInPlace(t *testing.T) {
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
		db.ScopedDataVersionProviders(239, 240))
	scope := db.ScopedDataVersionProviders(163, 164)
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
		scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	const output = testjsonl.CodexCodeModeWaitOutput
	sessionID := "codex:" + id
	source := filepath.Join(root, "rollout-"+id+".jsonl")
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-10-08T12:00:00Z"),
		testjsonl.CodexMsgJSON("user", "wait for the script", "2026-10-08T12:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
			"cell_id": "6", "yield_time_ms": 30000, "max_tokens": 5000,
		}, "2026-10-08T12:00:02Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_wait", jsontext.Value(output), "2026-10-08T12:00:03Z"),
	)
	dbtest.WriteTestFile(t, source, []byte(body))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Simulate the previous parser, which dropped code-mode wait results.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			"DELETE FROM tool_result_events; UPDATE tool_calls SET result_content='', result_content_length=0; UPDATE sessions SET data_version=%d; PRAGMA user_version=%d",
			version-1, version-1,
		))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	messages, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	var resultContent string
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			if call.ToolUseID == "call_wait" {
				resultContent = call.ResultContent
			}
		}
	}
	assert.Equal(t, output, resultContent)
}

func TestCodexTranscriptFidelityUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(173, 174)
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentCodexCloud},
		scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	sessionID := "codex:" + id
	tokenCount := func(ts string, call int) string {
		return fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":50,"total_tokens":1050},"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`,
			ts, 1000*call, 400*call, 50*call, 1050*call)
	}
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-11-01T12:00:00Z"),
		testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-11-01T12:00:01Z"),
		testjsonl.CodexMsgJSON("user", "keep going", "2026-11-01T12:00:01Z"),
		`{"type":"response_item","timestamp":"2026-11-01T12:00:02Z","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Reading the parser."}],"encrypted_content":"gAAAAopaque"}}`,
		testjsonl.CodexFunctionCallJSON("exec_command", "ls", "2026-11-01T12:00:02Z"),
		tokenCount("2026-11-01T12:00:02Z", 1),
		testjsonl.CodexMsgJSON("assistant", "listed", "2026-11-01T12:00:03Z"),
		tokenCount("2026-11-01T12:00:03Z", 2),
		`{"type":"compacted","timestamp":"2026-11-01T12:00:04Z","payload":{"message":"Summary of earlier work.","replacement_history":[]}}`,
	)
	dbtest.WriteTestFile(t, filepath.Join(root, "rollout-"+id+".jsonl"), []byte(body))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Simulate the previous parser: no reasoning or compaction rows, and the
	// second call's equal per-call counts collapsed into the first.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			"DELETE FROM messages WHERE has_thinking = 1 OR is_compact_boundary = 1; UPDATE messages SET token_usage = '', output_tokens = 0, has_output_tokens = 0 WHERE content = 'listed'; UPDATE sessions SET data_version=%d; PRAGMA user_version=%d",
			version-1, version-1,
		))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	sessions, err := database.ListSessions(ctx, db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 1)
	assert.Equal(t, sessionID, sessions.Sessions[0].ID)
	messages, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	var thinking, boundary string
	outputs := 0
	for _, message := range messages {
		if message.HasThinking {
			thinking = message.ThinkingText
		}
		if message.IsCompactBoundary {
			boundary = message.Content
		}
		outputs += message.OutputTokens
	}
	assert.Equal(t, "Reading the parser.", thinking)
	assert.Equal(t, "Summary of earlier work.", boundary)
	assert.Equal(t, 100, outputs)
	assert.Equal(t, version, database.GetSessionDataVersion(ctx, sessionID))
}

func TestCodexRepositoryUpgradeRepairsExistingIdentity(t *testing.T) {
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
		db.ScopedDataVersionProviders(137, 138))
	const recorded = "example.com/team/api"
	for _, tc := range []struct {
		name                         string
		resolution                   export.ProjectResolution
		remote, remoteName           string
		wantNormalized               string
		fullRebuild                  bool
		otherUnresolved              bool
		mapped, nested               bool
		otherAssigned, otherRootOnly bool
		additionalAmbiguous          bool
	}{
		{name: "reassigned sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherAssigned: true},
		{name: "full rebuild reassigned sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherAssigned: true, fullRebuild: true},
		{name: "root-only sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherRootOnly: true},
		{name: "full rebuild root-only sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherRootOnly: true, fullRebuild: true},
		{name: "mapped project reassigned sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherAssigned: true, mapped: true},
		{name: "full rebuild nested reassigned sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherAssigned: true, nested: true, fullRebuild: true},
		{name: "nested mixed sibling evidence", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherRootOnly: true, additionalAmbiguous: true, nested: true},
		{name: "full rebuild nested mixed sibling evidence", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherRootOnly: true, additionalAmbiguous: true, nested: true, fullRebuild: true},
		{name: "nested root-only sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherRootOnly: true, nested: true},
		{name: "full rebuild nested root-only sibling", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true, otherRootOnly: true, nested: true, fullRebuild: true},
		{name: "mapped nested checkout", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, mapped: true, nested: true},
		{name: "full rebuild mapped nested checkout", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, fullRebuild: true, mapped: true, nested: true},
		{name: "full rebuild retains mapped nested ambiguity", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, fullRebuild: true, mapped: true, nested: true, otherUnresolved: true},
		{name: "mapped project retains another ambiguous session", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, mapped: true, otherUnresolved: true},
		{name: "scoped removed nested checkout", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, nested: true},
		{name: "scoped removed root-only checkout", resolution: export.ProjectResolutionResolved, wantNormalized: recorded, nested: true},
		{name: "full rebuild removed root-only checkout", resolution: export.ProjectResolutionResolved, wantNormalized: recorded, fullRebuild: true, nested: true},
		{name: "full rebuild retains another nested ambiguity", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, fullRebuild: true, nested: true, otherUnresolved: true},
		{name: "scoped repair retains another nested root", resolution: export.ProjectResolutionResolved, wantNormalized: recorded, nested: true, otherUnresolved: true},
		{name: "full rebuild retains another nested root", resolution: export.ProjectResolutionResolved, wantNormalized: recorded, fullRebuild: true, nested: true, otherUnresolved: true},
		{name: "mapped project", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, mapped: true},
		{name: "full rebuild removed nested checkout", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, fullRebuild: true, nested: true},
		{name: "unknown root only", resolution: export.ProjectResolutionUnknown, wantNormalized: recorded},
		{name: "resolved root only", resolution: export.ProjectResolutionResolved, wantNormalized: recorded},
		{name: "ambiguous", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded},
		{name: "full rebuild root only", resolution: export.ProjectResolutionResolved, wantNormalized: recorded, fullRebuild: true},
		{name: "full rebuild ambiguous", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, fullRebuild: true},
		{name: "another session remains ambiguous", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, otherUnresolved: true},
		{name: "full rebuild retains another ambiguous session", resolution: export.ProjectResolutionAmbiguous, wantNormalized: recorded, fullRebuild: true, otherUnresolved: true},
		{
			name: "full rebuild repairs checkout remote", resolution: export.ProjectResolutionResolved,
			remote: "https://example.com/team/other.git", remoteName: "origin",
			wantNormalized: recorded, fullRebuild: true,
		},
		{
			name: "resolved checkout remote", resolution: export.ProjectResolutionResolved,
			remote: "https://example.com/team/other.git", remoteName: "origin",
			wantNormalized: recorded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			cwd := filepath.Join(root, "removed-checkout")
			checkout := filepath.Join(root, ".codex", "worktrees", "abcd", "api")
			if tc.nested {
				cwd = filepath.Join(checkout, "internal", "parser")
				require.NoError(t, os.MkdirAll(cwd, 0o755))
				require.NoError(t, os.Mkdir(filepath.Join(checkout, ".git"), 0o755))
			}
			if tc.mapped {
				_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
					Machine: "local", PathPrefix: cwd, Project: "mapped-api", Enabled: true,
				})
				require.NoError(t, err)
			}
			id := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			source := filepath.Join(root, "rollout-"+id+".jsonl")
			meta := testjsonl.CodexSessionMetaWithFieldsJSON(
				id, cwd, "codex_cli_rs", "2026-10-08T12:00:00Z",
				map[string]any{"git": map[string]any{"repository_url": "https://example.com/team/api.git"}},
			)
			dbtest.WriteTestFile(t, source, []byte(meta+"\n"+
				testjsonl.CodexMsgJSON("user", "add rate limiting", "2026-10-08T12:00:01Z")+"\n"))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
			engine := sync.NewEngine(ctx, database, cfg)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			engine.Close()
			before, err := database.GetSessionFull(ctx, "codex:"+id)
			require.NoError(t, err)
			require.NotNil(t, before)
			priorSnapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			require.Len(t, priorSnapshots, 1)
			oldRoot := priorSnapshots[0].RootPath
			if tc.nested {
				// Older parsers recorded the discovered checkout as the root of a
				// session that ran in one of its folders.
				oldRoot = checkout
				priorSnapshots[0].RootPath = checkout
				priorSnapshots[0].RepositoryPath = checkout
				priorSnapshots[0].WorktreeRootPath = checkout
				priorSnapshots[0].WorktreeRelationship = export.WorktreeMain
			}
			// Older parsers discarded the URL and kept checkout-derived evidence.
			version := 137
			if tc.fullRebuild {
				version = 135
			}
			oldIdentity := export.BuildStoredProjectIdentity(export.ProjectIdentityInput{
				RootPath: oldRoot, GitRemote: tc.remote, GitRemoteName: tc.remoteName,
			})
			if tc.resolution == export.ProjectResolutionAmbiguous {
				oldIdentity = export.StoredProjectIdentity{}
			}
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				for _, table := range []string{"session_project_identity_snapshots", "project_identity_observations"} {
					_, err := tx.ExecContext(ctx, `
					UPDATE `+table+` SET root_path=?, git_remote=?, git_remote_name=?,
					    normalized_remote=?, key=?, key_source=?, remote_resolution=?,
					    remote_candidate_count=0`,
						oldRoot, tc.remote, tc.remoteName, oldIdentity.NormalizedRemote,
						oldIdentity.Key, oldIdentity.KeySource, tc.resolution)
					if err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(ctx, fmt.Sprintf(
					"UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version, version))
				return err
			}))
			assignedProject := ""
			if tc.otherUnresolved {
				other := priorSnapshots[0]
				other.SessionID = "unavailable-session"
				other.Project = before.Project
				other.GitRemote, other.GitRemoteName = "", ""
				other.RemoteResolution = tc.resolution
				if tc.otherRootOnly {
					other.RemoteResolution = export.ProjectResolutionResolved
					other.WorktreeRelationship = export.WorktreeMain
				}
				other.ObservedAt = time.Now()
				if tc.additionalAmbiguous {
					ambiguous := other
					ambiguous.SessionID = "ambiguous-sibling"
					ambiguous.RemoteResolution = export.ProjectResolutionAmbiguous
					ambiguous.ObservedAt = other.ObservedAt.Add(-time.Hour)
					require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, db.Session{
						ID: ambiguous.SessionID, Project: before.Project, Machine: "local", Agent: "codex",
					}, ambiguous, priorSnapshots[0].Project))
				}
				require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, db.Session{
					ID: "unavailable-session", Project: before.Project, Machine: "local", Agent: "codex",
				}, other, priorSnapshots[0].Project))
				if tc.otherAssigned {
					assignment, err := database.AssignSessionProject(ctx, other.SessionID, "separate-project")
					require.NoError(t, err)
					assignedProject = assignment.Project
				}
			}
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "ALTER TABLE session_project_identity_snapshots DROP COLUMN recorded_git_remote")
				return err
			}))
			if tc.nested {
				require.NoError(t, os.RemoveAll(checkout))
			}
			path := database.Path()
			require.NoError(t, database.Close())
			database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
			require.NoError(t, err)
			assert.True(t, needsSync)
			assert.Equal(t, tc.fullRebuild, fullRebuild)
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats, err := engine.SyncThenRun(ctx, false, nil, func(bool) error { return nil })
			require.NoError(t, err)
			require.Equal(t, 1, stats.Synced)
			require.Zero(t, stats.Failed)
			require.False(t, stats.Aborted)
			after, err := database.GetSessionFull(ctx, "codex:"+id)
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, before.ID, after.ID)
			assert.Equal(t, before.FilePath, after.FilePath)
			assert.Equal(t, before.FileHash, after.FileHash)
			assert.Equal(t, before.SourceSessionID, after.SourceSessionID)
			assert.Equal(t, db.CurrentDataVersion(), after.DataVersion)
			snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			found := false
			for _, snapshot := range snapshots {
				if snapshot.SessionID == after.ID {
					found = true
					assert.Equal(t, tc.wantNormalized, snapshot.NormalizedRemote)
					assert.Equal(t, export.ProjectResolutionResolved, snapshot.RemoteResolution)
				}
			}
			require.True(t, found, "the reparsed session must retain its snapshot")
			projects, err := database.BuildProjectIdentityMap(ctx, []string{after.Project})
			require.NoError(t, err)
			wantResolution := export.ProjectResolutionResolved
			if tc.otherUnresolved && !tc.otherAssigned && (!tc.otherRootOnly || tc.nested) {
				wantResolution = export.ProjectResolutionAmbiguous
			}
			assert.Equal(t, wantResolution, projects[after.Project].Resolution)
			if tc.otherAssigned {
				assigned, err := database.BuildProjectIdentityMap(ctx, []string{assignedProject})
				require.NoError(t, err)
				assert.Equal(t, export.ProjectResolutionAmbiguous, assigned[assignedProject].Resolution)
			}
			if tc.otherRootOnly {
				observations, err := database.ListProjectIdentityObservations(ctx, []string{after.Project})
				require.NoError(t, err)
				var fallbacks []export.ProjectIdentityObservation
				for _, observation := range observations {
					if observation.RootPath == oldRoot && observation.GitRemote == "" {
						fallbacks = append(fallbacks, observation)
					}
				}
				if tc.nested {
					require.Len(t, fallbacks, 1, "the sibling still supports the previous root")
					wantFallback := export.ProjectResolutionResolved
					if tc.additionalAmbiguous {
						wantFallback = export.ProjectResolutionAmbiguous
					}
					assert.Equal(t, wantFallback, fallbacks[0].RemoteResolution)
				} else {
					assert.Empty(t, fallbacks, "the recorded remote supersedes same-root fallbacks")
				}
			}
			var sessions int
			require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
			wantSessions := 1
			if tc.otherUnresolved {
				wantSessions++
			}
			if tc.additionalAmbiguous {
				wantSessions++
			}
			assert.Len(t, snapshots, wantSessions)
			assert.Equal(t, wantSessions, sessions)
			assert.Zero(t, engine.SyncAll(ctx, nil).Synced, "unchanged sources must stop reparsing after the upgrade")
		})
	}
}

func TestCodexCloudToolTextUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(151, 152)
	assert.Equal(t, []parser.AgentType{parser.AgentCodexCloud}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	source := filepath.Join(root, "account-key", "thread-a.jsonl.zstd")
	fetched := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	_, err := mirror.Append(source, 0, []mirror.Record{
		{Kind: mirror.KindThread, FetchedAt: fetched, Data: jsontext.Value(`{"id":"thread-a","createdAt":1759320000,"updatedAt":1759323600,"cwd":"/workspace/project-a"}`)},
		{Kind: mirror.KindItem, FetchedAt: fetched, Data: jsontext.Value(`{"turnId":"turn-1","startedAtMs":1759320000000,"item":` +
			`{"type":"commandExecution","id":"c1","command":"make","cwd":"/workspace/project-a","status":"completed"}}`)},
	})
	require.NoError(t, err)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodexCloud: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "codex-cloud:thread-a"
	messages, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	// Reproduce the previous parser, which wrote the call as plain prose.
	messages[0].Content = "$ make"
	messages[0].ContentLength = len(messages[0].Content)
	require.NoError(t, database.ReplaceSessionMessages(ctx, id, messages))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "the Codex cloud upgrade must reparse in place")

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	messages, err = database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "[Bash]\n$ make", messages[0].Content)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Equal(t, source, database.GetSessionFilePath(ctx, id))
	var sessions int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
	assert.Equal(t, 1, sessions)
}

func TestPiSubagentRelationshipUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(155, 156)
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentPi, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode,
	}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	stem := "2026-10-09T10-00-00-000Z_parent-uuid"
	parentPath := filepath.Join(root, "encoded-cwd", stem+".jsonl")
	childPath := filepath.Join(root, "encoded-cwd", stem, "run-abc", "run-0", "session.jsonl")
	dbtest.WriteTestFile(t, parentPath, []byte(
		`{"type":"session","version":3,"id":"parent-uuid","timestamp":"2026-10-09T10:00:00Z","cwd":"/work/project"}`+"\n"+
			`{"type":"message","id":"p1","timestamp":"2026-10-09T10:00:01Z","message":{"role":"user","content":"run a subagent"}}`+"\n"))
	parentPathJSON, err := json.Marshal(parentPath)
	require.NoError(t, err)
	dbtest.WriteTestFile(t, childPath, []byte(
		`{"type":"session","version":3,"id":"child-uuid","timestamp":"2026-10-09T10:05:00Z","cwd":"/work/project","parentSession":`+string(parentPathJSON)+`}`+"\n"+
			`{"type":"message","id":"c1","timestamp":"2026-10-09T10:05:01Z","message":{"role":"user","content":"do the task"}}`+"\n"))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "pi:child-uuid"
	// Reproduce the previous parser, which typed the child as a fork.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			fmt.Sprintf("UPDATE sessions SET relationship_type='fork' WHERE id=?; UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1), id)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "the Pi subagent upgrade must reparse in place")

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	var rel, parent string
	require.NoError(t, database.Reader().QueryRow(ctx,
		"SELECT relationship_type, parent_session_id FROM sessions WHERE id=?", id).Scan(&rel, &parent))
	assert.Equal(t, "subagent", rel)
	assert.Equal(t, "pi:parent-uuid", parent)
	assert.Equal(t, childPath, database.GetSessionFilePath(ctx, id), "source path is unchanged")
	var sessions int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
	assert.Equal(t, 2, sessions)
}

func TestPiSkillExpansionUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(187, 188)
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode,
		parser.AgentDirectAPI, parser.AgentPrimeAgent,
	}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(188))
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

func TestOMPParentLinkUpgradePreservesSessionIdentityAndCuration(t *testing.T) {
	scope := db.ScopedDataVersionProviders(157, 158)
	require.Equal(t, []parser.AgentType{parser.AgentOMP}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	ompRoot, piRoot := t.TempDir(), t.TempDir()
	project := filepath.Join(ompRoot, "synthetic-project")
	rootStem := "2026-09-20T10-00-00-000Z_root-file-token"
	parentSource := filepath.Join(project, rootStem+".jsonl")
	childSource := filepath.Join(project, rootStem, "Worker.jsonl")
	grandchildSource := filepath.Join(project, rootStem, "Worker", "Reviewer.jsonl")
	unavailableSource := filepath.Join(project, "unavailable-file-token.jsonl")
	piSource := filepath.Join(piRoot, "synthetic-project", "unaffected.jsonl")
	writeOMP := func(source, id, parent, prompt string) {
		t.Helper()
		body := fmt.Sprintf(`{"type":"title","v":1,"title":"","pad":"   "}
{"type":"session","version":3,"id":%q,"timestamp":"2026-09-20T10:00:00Z","cwd":"/synthetic/project","parentSession":%q}
{"type":"message","id":"user-message","timestamp":"2026-09-20T10:00:01Z","message":{"role":"user","content":%q}}
`, id, parent, prompt)
		dbtest.WriteTestFile(t, source, []byte(body))
	}
	writeOMP(parentSource, "parent-header-id", "", "Synthetic parent task")
	writeOMP(childSource, "child-header-id", parentSource, "Synthetic worker task")
	writeOMP(grandchildSource, "grandchild-header-id", childSource, "Synthetic review task")
	writeOMP(unavailableSource, "unavailable-header-id", "", "Synthetic retained task")
	dbtest.WriteTestFile(t, piSource, []byte(`{"type":"session","version":3,"id":"unaffected-pi-id","timestamp":"2026-09-20T10:00:00Z","cwd":"/synthetic/project"}
{"type":"message","id":"pi-user-message","timestamp":"2026-09-20T10:00:01Z","message":{"role":"user","content":"Synthetic Pi task"}}
`))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{
		parser.AgentOMP: {ompRoot}, parser.AgentPi: {piRoot},
	}}
	engine := sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 5, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	const childID = "omp:child-header-id"
	displayName, note := "Saved worker task", "Keep this worker prompt"
	require.NoError(t, database.RenameSession(ctx, childID, &displayName))
	starred, err := database.StarSession(ctx, childID)
	require.NoError(t, err)
	require.True(t, starred)
	childMessages, err := database.GetAllMessages(ctx, childID)
	require.NoError(t, err)
	require.Len(t, childMessages, 1)
	pinnedMessageID := childMessages[0].ID
	pinID, err := database.PinMessage(ctx, childID, pinnedMessageID, &note)
	require.NoError(t, err)
	require.NotZero(t, pinID)

	// Pi shares the parser, but its archived output must not be invalidated by
	// this OMP-only upgrade. A reparse would replace this stored sentinel.
	piMessages, err := database.GetAllMessages(ctx, "pi:unaffected-pi-id")
	require.NoError(t, err)
	require.Len(t, piMessages, 1)
	piMessages[0].Content = "Retained Pi archive output"
	piMessages[0].ContentLength = len(piMessages[0].Content)
	require.NoError(t, database.ReplaceSessionMessages(ctx, "pi:unaffected-pi-id", piMessages))

	expected := []struct {
		id, source, parent, name, content string
		wantVersion                       int
	}{
		{"omp:parent-header-id", parentSource, "", "", "Synthetic parent task", version},
		{childID, childSource, "omp:parent-header-id", "Worker", "Synthetic worker task", version},
		{"omp:grandchild-header-id", grandchildSource, childID, "Reviewer", "Synthetic review task", version},
		{"omp:unavailable-header-id", unavailableSource, "", "", "Synthetic retained task", version - 1},
		{"pi:unaffected-pi-id", piSource, "", "", "Retained Pi archive output", version},
	}
	before := make(map[string]*db.Session, len(expected))
	for _, want := range expected {
		session, err := database.GetSessionFull(ctx, want.id)
		require.NoError(t, err)
		require.NotNil(t, session, want.id)
		before[want.id] = session
	}
	require.NoError(t, os.Remove(unavailableSource))

	// Reproduce the old parser's verbatim path parents and missing subagent
	// classifications without touching source bytes or source identities.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for _, old := range []struct{ id, parentSource string }{
			{childID, parentSource},
			{"omp:grandchild-header-id", childSource},
		} {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions
				SET parent_session_id=?, parser_parent_session_id=?,
				    relationship_type='', parser_relationship_type='', session_name=NULL
				WHERE id=?`, "omp:"+old.parentSource, "omp:"+old.parentSource, old.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version=?", version-1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync(), "the OMP repair must upgrade in place")
	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild)
	assert.Equal(t, version-1, database.GetSessionDataVersion(ctx, childID))
	assert.Equal(t, version, database.GetSessionDataVersion(ctx, "pi:unaffected-pi-id"))

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	assert.Equal(t, 3, stats.Synced, "only the available OMP sources need reparsing")
	assert.Equal(t, 1, stats.Skipped)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	for _, want := range expected {
		t.Run(want.id, func(t *testing.T) {
			after, err := database.GetSessionFull(ctx, want.id)
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, before[want.id].ID, after.ID)
			require.NotNil(t, after.FilePath)
			assert.Equal(t, want.source, *after.FilePath)
			assert.Equal(t, before[want.id].FileHash, after.FileHash)
			assert.Equal(t, before[want.id].SourceSessionID, after.SourceSessionID)
			assert.Equal(t, want.wantVersion, after.DataVersion)
			var parserRelationship string
			require.NoError(t, database.Reader().QueryRow(ctx,
				"SELECT COALESCE(parser_relationship_type, '') FROM sessions WHERE id=?", want.id,
			).Scan(&parserRelationship))
			if want.parent == "" {
				assert.Nil(t, after.ParentSessionID)
				assert.Nil(t, after.ParserParentSessionID)
				assert.Empty(t, after.RelationshipType)
				assert.Empty(t, parserRelationship)
			} else {
				assert.Equal(t, &want.parent, after.ParentSessionID)
				assert.Equal(t, &want.parent, after.ParserParentSessionID)
				assert.Equal(t, "subagent", after.RelationshipType)
				assert.Equal(t, "subagent", parserRelationship)
				assert.Equal(t, &want.name, after.SessionName)
			}
			messages, err := database.GetAllMessages(ctx, want.id)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, want.content, messages[0].Content)
		})
	}

	child, err := database.GetSessionFull(ctx, childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, &displayName, child.DisplayName)
	stars, err := database.ListStarredSessionIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{childID}, stars)
	// The all-pins view includes the joined message content.
	pins, err := database.ListPinnedMessages(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, childID, pins[0].SessionID)
	assert.Equal(t, pinnedMessageID, pins[0].MessageID)
	assert.Equal(t, &note, pins[0].Note)
	assert.Equal(t, &childMessages[0].Content, pins[0].Content)
	var count int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&count))
	assert.Equal(t, 5, count, "the upgrade must not replace or duplicate session identities")
}

func TestCopilotSubagentUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(root, "session-state", "delegated.jsonl")
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "copilot", "session-state", "delegated.jsonl"))
	require.NoError(t, err)
	// The old parser treated the agent's messages and usage as the parent's.
	dbtest.WriteTestFile(t, source, bytes.ReplaceAll(body, []byte(`"agentId"`), []byte(`"ignored"`)))
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const parent = "copilot:delegated"
	const child = "copilot:delegated:subagent:worker"
	before, err := database.GetAllMessages(ctx, parent)
	require.NoError(t, err)
	require.Len(t, before, 4)
	_, err = database.PinMessage(ctx, parent, before[3].ID, new("Keep this reply"))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, source, body)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version=230; PRAGMA user_version=230`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync())
	assert.Equal(t, 230, database.GetSessionDataVersion(ctx, parent))
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	after, err := database.GetAllMessages(ctx, parent)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 1)
	assert.Equal(t, child, after[1].ToolCalls[0].SubagentSessionID)
	session, err := database.GetSessionFull(ctx, child)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new(parent), session.ParentSessionID)
	assert.Equal(t, "subagent", session.RelationshipType)
	messages, err := database.GetAllMessages(ctx, child)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "Read example", messages[0].Content)
	assert.Equal(t, "Looks good", messages[1].Content)
	recovered, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, recovered, 1)
	pins, err := database.ListPinnedMessages(ctx, recovered[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, new("Keep this reply"), pins[0].Note)
	for _, tc := range []struct {
		id     string
		output int
		cost   int64
	}{{parent, 7, 600}, {child, 5, 400}} {
		usage, err := database.GetSessionUsage(ctx, tc.id, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, tc.output, usage.TotalOutputTokens)
		assert.Equal(t, tc.cost, usage.Cost.Microdollars)
	}
	assert.Zero(t, engine.SyncAll(ctx, nil).Synced)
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

	stats, err := database.GetSessionStats(ctx, db.StatsFilter{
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

	stats, err := database.GetSessionStats(ctx, db.StatsFilter{Since: "2026-12-02", Until: "2026-12-03", Agent: "copilot"})
	require.NoError(t, err)
	assert.Zero(t, stats.ToolMix.TotalCalls)
	assert.Empty(t, stats.ToolMix.ByCategory)

	timing, err := database.GetSessionTiming(ctx, "copilot:slash-only")
	require.NoError(t, err)
	require.NotNil(t, timing)
	assert.Zero(t, timing.ToolCallCount)
	assert.Empty(t, timing.ByCategory)

	// ConversationToolSummary preserves the skill use while reporting 0 execution categories.
	exported, err := database.ExportConversationChanges(ctx, db.ConversationExportOptions{ToolSummaries: true})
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

func TestCopilotShutdownIncludesChildOutput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "copilot", "session-state", "delegated.jsonl"))
	require.NoError(t, err)
	database := dbtest.OpenTestDB(t)
	body = bytes.ReplaceAll(body, []byte("gpt-5.4"), []byte("test-delegated"))
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "test-delegated", OutputPerMTok: money.Money{Microdollars: 2_000_000},
	}}))
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}})
	t.Cleanup(engine.Close)
	const childReceipt = `"session.usage_record","agentId":"worker"`
	const resumed = `{"type":"assistant.message","timestamp":"2026-12-01T11:00:00Z","data":{"model":"test-delegated","content":"Resumed","outputTokens":3}}`
	const later = `{"type":"subagent.started","agentId":"later","timestamp":"2026-12-01T11:00:00Z","data":{"toolCallId":"next","model":"test-delegated"}}
{"type":"assistant.message","agentId":"later","timestamp":"2026-12-01T11:00:01Z","data":{"content":"Later","outputTokens":5}}
`
	for _, tc := range []struct {
		remove, extra                  string
		children, parentOutput, output int
		cost                           int64
	}{
		{`"session.usage_record"`, "", 1, 12, 12, 1000},
		{`"session.usage_record"`, resumed, 1, 15, 15, 1006},
		{childReceipt, "", 1, 7, 12, 1000},
		{childReceipt, later, 2, 7, 17, 1010},
	} {
		var transcript bytes.Buffer
		for line := range bytes.Lines(body) {
			if !bytes.Contains(line, []byte(tc.remove)) {
				transcript.Write(line)
			}
		}
		transcript.WriteString(tc.extra)
		dbtest.WriteTestFile(t, filepath.Join(root, "session-state", "delegated.jsonl"), transcript.Bytes())
		require.Zero(t, engine.SyncAll(ctx, nil).Failed)
		parent, err := database.GetSession(ctx, "copilot:delegated")
		require.NoError(t, err)
		require.NotNil(t, parent)
		assert.Equal(t, tc.parentOutput, parent.TotalOutputTokens)
		own, err := database.GetSessionUsage(ctx, "copilot:delegated", true)
		require.NoError(t, err)
		require.NotNil(t, own)
		assert.Equal(t, tc.parentOutput, own.TotalOutputTokens)
		usage, err := service.SessionUsageWithSubagents(ctx, database, "copilot:delegated", true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, tc.children, usage.SubagentCount)
		assert.Equal(t, tc.output, usage.TotalOutputTokens)
		assert.True(t, usage.HasCost)
		assert.Equal(t, tc.cost, usage.Cost.Microdollars)
		daily, err := database.GetDailyUsage(ctx, db.UsageFilter{From: "2026-12-01", To: "2026-12-01", Timezone: "UTC"})
		require.NoError(t, err)
		assert.Equal(t, tc.cost, daily.Totals.TotalCost.Microdollars)
	}
}

func TestCopilotUsageRecordUpgradeReparsesInPlace(t *testing.T) {
	ctx := t.Context()
	scope := db.ScopedDataVersionProviders(162, 163)
	require.Contains(t, scope, parser.AgentCopilot)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	source := filepath.Join(root, "session-state", "receipt-upgrade", "events.jsonl")
	dbtest.WriteTestFile(t, source, []byte(`{"type":"session.start","timestamp":"2026-09-01T12:00:00Z","data":{"sessionId":"receipt-upgrade"}}
{"type":"user.message","timestamp":"2026-09-01T12:00:01Z","data":{"content":"Synthetic task"}}
{"type":"session.usage_record","timestamp":"2026-09-01T12:00:02Z","data":{"usage":{"model":"gpt-5.4","inputTokens":100,"outputTokens":7}}}
`))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "copilot:receipt-upgrade"
	// Reproduce the archive left by the parser that ignored receipts.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM usage_events WHERE session_id=?`, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET total_output_tokens=0, has_total_output_tokens=0, peak_context_tokens=0, has_peak_context_tokens=0, data_version=? WHERE id=?`, version-1, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync())
	assert.Equal(t, version-1, database.GetSessionDataVersion(ctx, id))
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after, err := database.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 7, after.TotalOutputTokens)
	assert.Equal(t, version, database.GetSessionDataVersion(ctx, id))
	var count int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM usage_events WHERE session_id=? AND source='usage-record'", id).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestClaudePeerRewindUpgradePreservesBranchOwnership(t *testing.T) {
	ctx := t.Context()
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{
		version: db.ScopedDataVersionProviders(165, 166),
	}))
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "c0000000-0000-4000-8000-000000000166"
	const forkID = id + "-retry"
	source := filepath.Join(root, "project", id+".jsonl")
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "claude", "peer_nonmeta_rewind.jsonl"))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, source, body)
	info, err := os.Stat(source)
	require.NoError(t, err)

	// Seed the version-165 archive layout independently of the current parser.
	// The first nine records belonged to the main session; the retry was a fork.
	var rows []db.Message
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		var entry struct {
			Type       string                   `json:"type"`
			UUID       string                   `json:"uuid"`
			ParentUUID string                   `json:"parentUuid"`
			Timestamp  string                   `json:"timestamp"`
			Message    struct{ Content string } `json:"message"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &entry))
		rows = append(rows, db.Message{
			Role: entry.Type, SourceUUID: entry.UUID, SourceParentUUID: entry.ParentUUID,
			Content: entry.Message.Content, ContentLength: len(entry.Message.Content), Timestamp: entry.Timestamp,
		})
	}
	require.NoError(t, scanner.Err())
	require.Len(t, rows, 11)
	for _, old := range []struct {
		id, first string
		rows      []db.Message
		users     int
	}{
		{id, "start", rows[:9], 5},
		{forkID, "try again", rows[9:], 1},
	} {
		session := db.Session{
			ID: old.id, Project: "project", Machine: "local", Agent: "claude",
			FirstMessage: &old.first, MessageCount: len(old.rows), UserMessageCount: old.users,
			FilePath: &source, FileSize: dbtest.Ptr(info.Size()), FileMtime: dbtest.Ptr(info.ModTime().UnixNano()),
			ClaudeLinearParse: dbtest.Ptr(false),
		}
		if old.id == forkID {
			session.ParentSessionID = dbtest.Ptr(id)
			session.ParserParentSessionID = dbtest.Ptr(id)
			session.RelationshipType = "fork"
		}
		require.NoError(t, database.UpsertSession(ctx, session))
		for ordinal := range old.rows {
			old.rows[ordinal].SessionID = old.id
			old.rows[ordinal].Ordinal = ordinal
		}
		dbtest.SeedMessages(t, database, old.rows...)
	}
	displayName := "Saved retry"
	require.NoError(t, database.RenameSession(ctx, forkID, &displayName))
	forkRows, err := database.GetAllMessages(ctx, forkID)
	require.NoError(t, err)
	require.Len(t, forkRows, 2)
	_, err = database.PinMessage(ctx, forkID, forkRows[0].ID, dbtest.Ptr("Keep this retry"))
	require.NoError(t, err)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync(), "the scoped upgrade must preserve the archive")
	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 2, stats.Synced)
	for _, want := range []struct {
		id, first, last string
		uuids           []string
	}{
		{id, "start", "answer 3", []string{"root", "peer-0", "reply-0", "peer-1", "reply-1", "peer-2", "reply-2", "peer-3", "reply-3"}},
		{forkID, "try again", "retry answer", []string{"retry", "retry-reply"}},
	} {
		session, err := database.GetSessionFull(ctx, want.id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, &source, session.FilePath)
		assert.Equal(t, &want.first, session.FirstMessage)
		assert.Equal(t, 1, session.UserMessageCount)
		assert.Equal(t, version, session.DataVersion)
		assert.Nil(t, session.DeletedAt)
		messages, err := database.GetAllMessages(ctx, want.id)
		require.NoError(t, err)
		require.Len(t, messages, len(want.uuids))
		for i, uuid := range want.uuids {
			assert.Equal(t, uuid, messages[i].SourceUUID)
		}
		assert.Equal(t, want.last, messages[len(messages)-1].Content)
		if want.id == id {
			assert.Nil(t, session.ParentSessionID)
			for _, ordinal := range []int{1, 3, 5, 7} {
				assert.True(t, messages[ordinal].IsSystem)
				assert.Equal(t, "peer_message", messages[ordinal].SourceSubtype)
			}
		} else {
			assert.Equal(t, dbtest.Ptr(id), session.ParentSessionID)
			assert.Equal(t, "fork", session.RelationshipType)
			assert.Equal(t, &displayName, session.DisplayName)
		}
	}
	pins, err := database.ListPinnedMessages(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, forkID, pins[0].SessionID)
	assert.Equal(t, dbtest.Ptr("try again"), pins[0].Content)
	var count int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&count))
	assert.Equal(t, 2, count)
	after, err := os.Stat(source)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime(), after.ModTime())
	afterBody, err := os.ReadFile(source)
	require.NoError(t, err)
	assert.Equal(t, body, afterBody)
}

func TestRecordedCostUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(175, 176)
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentPrimeAgent,
		parser.AgentStepCode, parser.AgentOpenClaw, parser.AgentQClaw,
		parser.AgentShelley, parser.AgentFx, parser.AgentOpenCode, parser.AgentKilo,
		parser.AgentMiMoCode, parser.AgentIcodemate,
	}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "2026-10-09T10-00-00-000Z_cost-uuid.jsonl")
	// A custom model the catalog cannot price, with Pi's recorded cost.
	dbtest.WriteTestFile(t, sourcePath, []byte(
		`{"type":"session","version":3,"id":"cost-uuid","timestamp":"2026-10-09T10:00:00Z","cwd":"/work/project"}`+"\n"+
			`{"type":"message","id":"u1","timestamp":"2026-10-09T10:00:01Z","message":{"role":"user","content":"hello"}}`+"\n"+
			`{"type":"message","id":"a1","timestamp":"2026-10-09T10:00:02Z","message":{"role":"assistant","content":"hi","model":"rc-custom-model","usage":{"input":100,"output":20,"cost":{"total":0.0125}}}}`+"\n"))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "pi:cost-uuid"
	usage, err := database.GetSessionUsage(ctx, id, true)
	require.NoError(t, err)
	assert.True(t, usage.HasCost, "the recorded cost prices the unpriceable model")
	assert.Equal(t, int64(12_500), usage.Cost.Microdollars)

	// Reproduce the previous parser, which dropped the recorded cost.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			`UPDATE messages SET token_usage='{"input_tokens":100,"output_tokens":20}' WHERE session_id=? AND role='assistant';
			UPDATE sessions SET data_version=%d; PRAGMA user_version=%d`, version-1, version-1), id)
		return err
	}))
	usage, err = database.GetSessionUsage(ctx, id, true)
	require.NoError(t, err)
	assert.False(t, usage.HasCost, "without the recorded cost the model is unpriced")
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "the recorded-cost upgrade must reparse in place")

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	usage, err = database.GetSessionUsage(ctx, id, true)
	require.NoError(t, err)
	assert.True(t, usage.HasCost)
	assert.Equal(t, int64(12_500), usage.Cost.Microdollars)
	assert.Equal(t, sourcePath, database.GetSessionFilePath(ctx, id), "source path is unchanged")
	var sessions int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
	assert.Equal(t, 1, sessions)
}

func TestClaudeCostStateUpgradeKeepsSessionTotalApart(t *testing.T) {
	providers := []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}
	scope := db.ScopedDataVersionProviders(176, 177)
	assert.ElementsMatch(t, providers, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "rc-claude-model",
		InputPerMTok:  money.Money{Microdollars: 1_000_000},
		OutputPerMTok: money.Money{Microdollars: 2_000_000},
	}}))
	root := t.TempDir()
	sessionID := "c0000000-0000-4000-8000-000000000174"
	source := filepath.Join(root, "project", sessionID+".jsonl")
	body := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-10-08T12:00:00Z", "hello", sessionID).String() + "\n" +
		`{"type":"assistant","timestamp":"2026-10-08T12:00:01Z","sessionId":"` + sessionID + `","uuid":"a1","requestId":"req_1",` +
		`"message":{"id":"msg_1","role":"assistant","model":"rc-claude-model","content":[{"type":"text","text":"hi"}],` +
		`"usage":{"input_tokens":1000,"output_tokens":500}}}` + "\n" +
		`{"type":"cost-state","sessionId":"` + sessionID + `","totalCostUSD":0.75,"startTime":1,` +
		`"modelUsage":{"rc-claude-model":{"inputTokens":1500,"outputTokens":530,"thinkingTokens":0,` +
		`"cacheReadInputTokens":0,"cacheCreationInputTokens":0,"webSearchRequests":0,"costUSD":0.75}},"hasUnknownModelCost":false}` + "\n"
	dbtest.WriteTestFile(t, source, []byte(body))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	var id string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions").Scan(&id))

	requireTotal := func(database *archivedb.DB) {
		t.Helper()
		usage, err := database.GetSessionUsage(ctx, id, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		// The catalog prices the transcript's own call; the agent's total
		// sits beside it and is never added.
		assert.Equal(t, int64(2_000), usage.Cost.Microdollars)
		require.NotNil(t, usage.SessionTotal)
		assert.Equal(t, claude.ClaudeCostStateSource, usage.SessionTotal.Source)
		assert.Equal(t, parser.SubagentScopeIncluded, usage.SessionTotal.SubagentScope)
		require.NotNil(t, usage.SessionTotal.Cost)
		assert.Equal(t, int64(750_000), usage.SessionTotal.Cost.Microdollars)
		require.Len(t, usage.SessionTotal.Models, 1)
		assert.Equal(t, int64(530), usage.SessionTotal.Models[0].OutputTokens)
		daily, err := database.GetDailyUsage(ctx, db.UsageFilter{From: "2026-10-08", To: "2026-10-08", Timezone: "UTC"})
		require.NoError(t, err)
		assert.Equal(t, int64(2_000), daily.Totals.TotalCost.Microdollars, "usage totals exclude the session total")
		assert.Equal(t, 500, daily.Totals.OutputTokens)
	}
	requireTotal(database)

	// Reproduce the previous parser, which dropped cost-state.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			"DELETE FROM session_usage_totals; UPDATE sessions SET data_version=%d; PRAGMA user_version=%d",
			version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync(), "the cost-state upgrade must reparse in place")
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	requireTotal(database)
	assert.Equal(t, source, database.GetSessionFilePath(ctx, id))
}

func TestGrokCompactionUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(177, 178)
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentGrok}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.CopyFS(root, os.DirFS(filepath.Join("..", "parser", "testdata", "grok-build", "compacted"))))
	const id = "grok:019f6000-0000-7000-8000-000000000020"
	source := filepath.Join(root, "%2Fworkspace%2Ffetchkit", "019f6000-0000-7000-8000-000000000020", "summary.json")
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Reproduce the previous parser, which kept only the rows after the last
	// compaction and never marked a boundary.
	var lastBoundary int
	require.NoError(t, database.Reader().QueryRow(ctx,
		"SELECT max(ordinal) FROM messages WHERE session_id=? AND is_compact_boundary=1", id).Scan(&lastBoundary))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM tool_calls WHERE session_id=? AND message_id IN (SELECT id FROM messages WHERE session_id=? AND ordinal<=?)",
			id, id, lastBoundary); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM messages WHERE session_id=? AND ordinal<=?", id, lastBoundary); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(
			"UPDATE sessions SET compaction_count=0, data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "the Grok compaction upgrade must reparse in place")

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	session, err := database.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 2, session.CompactionCount)
	assert.Equal(t, source, database.GetSessionFilePath(ctx, id), "source path is unchanged")
	var first string
	require.NoError(t, database.Reader().QueryRow(ctx,
		"SELECT content FROM messages WHERE session_id=? AND ordinal=0", id).Scan(&first))
	assert.Equal(t, "Add a retry with backoff to the fetch helper and run the tests.", first)
	var sessions int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
	assert.Equal(t, 1, sessions)
}

func TestEvenerCompactionUpgradeReparsesStoredLabels(t *testing.T) {
	scope := db.ScopedDataVersionProviders(181, 182)
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentEvener}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	data, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "evener", "sessions", "compaction.transcript.jsonl"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(sessions, "compaction.transcript.jsonl"), data, 0o600))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentEvener: {root}}, DisableFilesystemProjectDiscovery: true}
	engine := sync.NewEngine(ctx, database, cfg)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	engine.Close()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET source_type = 'entry' WHERE session_id = 'evener:compaction'`)
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(ctx, "evener:compaction", version-1))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, fullRebuild)
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	messages, err := database.GetAllMessages(ctx, "evener:compaction")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, evener.EvenerLiteralCompactionSourceType, messages[1].SourceType)
}

func TestMusePersonalRunCategoryUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(192, 193)
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentMusePersonal}, scope)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	for _, tc := range []struct {
		fixture          string
		wantKind         string
		wantAutomated    bool
		wantRelationship string
		wantParent       string
		wantUsers        int
	}{
		// The cron sample has an injected approval, so it has two user
		// messages and still counts as automated.
		{"scheduler-cron", parser.SessionKindMuseBackground, true, "", "", 2},
		// Delegated browser work becomes a parentless Subagent worker.
		{"runtime-browser-input", parser.SessionKindNonInteractive, false, string(parser.RelSubagent), "", 1},
		// A subagent run links to the session named by its requester.
		{"runtime-subagent", parser.SessionKindNonInteractive, false, string(parser.RelSubagent), "muse-personal:77777777-8888-4999-8aaa-bbbbbbbbbbbb", 1},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			data, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "muse_personal", "sources", tc.fixture+".jsonl"))
			require.NoError(t, err)
			dbtest.WriteTestFile(t, filepath.Join(root, "agent-66666666-7777-4888-8999-000000000000", "sessions", "11111111-2222-4333-8444-555555555555.jsonl"), data)
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentMusePersonal: {root}}, DisableFilesystemProjectDiscovery: true}
			engine := sync.NewEngine(ctx, database, cfg)
			stats := engine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)
			engine.Close()
			const id = "muse-personal:11111111-2222-4333-8444-555555555555"

			// Reproduce the version-192 archive: the parser left every Muse
			// Personal session unclassified and without a relationship.
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE sessions SET session_kind = '', is_automated = 0, relationship_type = '', parser_relationship_type = NULL, parent_session_id = NULL, parser_parent_session_id = NULL WHERE id = ?`, id)
				return err
			}))
			require.NoError(t, database.SetSessionDataVersion(ctx, id, version-1))
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version-1))
				return err
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
			require.NoError(t, err)
			assert.False(t, fullRebuild)
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats = engine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)
			sess, err := database.GetSession(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, tc.wantKind, sess.SessionKind)
			assert.Equal(t, tc.wantAutomated, sess.IsAutomated)
			assert.Equal(t, tc.wantRelationship, sess.RelationshipType)
			if tc.wantParent == "" {
				assert.Nil(t, sess.ParentSessionID)
			} else if assert.NotNil(t, sess.ParentSessionID) {
				assert.Equal(t, tc.wantParent, *sess.ParentSessionID)
			}
			assert.Equal(t, tc.wantUsers, sess.UserMessageCount)
			var sessions int
			require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions))
			assert.Equal(t, 1, sessions, "the reparse keeps the session identity")
		})
	}
}

func TestClaudeToolResultImageUpgradeReparsesAndIndexes(t *testing.T) {
	scope := db.ScopedDataVersionProviders(188, 189)
	assert.Contains(t, scope, parser.AgentClaude)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))

	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	claudeProject := filepath.Join(root, "proj")
	require.NoError(t, os.MkdirAll(claudeProject, 0o755))

	const sessionID = "c0000000-0000-4000-8000-000000000188"
	pngB64 := testjsonl.SolidPNGBase64(1, 1, color.RGBA{R: 99, G: 11, B: 22, A: 255})
	body := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u0","parentUuid":null,"sessionId":"`+sessionID+`","timestamp":"2026-11-24T01:00:00Z","message":{"role":"user","content":"Check screenshot"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u0","sessionId":"`+sessionID+`","timestamp":"2026-11-24T01:00:01Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_upgrade_1","name":"Bash","input":{"command":"shot"}}]}}`,
		`{"type":"user","uuid":"u1","parentUuid":"a1","sessionId":"`+sessionID+`","timestamp":"2026-11-24T01:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_upgrade_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pngB64+`"}}]}]}}`,
	)
	dbtest.WriteTestFile(t, filepath.Join(claudeProject, sessionID+".jsonl"), []byte(body))

	cfg := sync.EngineConfig{
		Machine:          "local",
		AgentDirs:        map[parser.AgentType][]string{parser.AgentClaude: {root}},
		ToolResultImages: config.ToolResultImagesKeep,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	engine.Close()

	var id string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE agent='claude'").Scan(&id))

	// Simulate the pre-fix v0.48.0 database state where tool_result images
	// were decoded to empty strings and produced zero occurrences.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET result_content = '' WHERE session_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tool_result_events SET content = '' WHERE session_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM image_text_occurrences WHERE session_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))

	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild)

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	require.NoError(t, database.BackfillImageTextOccurrences(ctx))

	var eventContent string
	var resultContentLen int
	require.NoError(t, database.Reader().QueryRow(ctx,
		`SELECT content FROM tool_result_events WHERE session_id = ? AND tool_use_id = ?`, id, "toolu_upgrade_1",
	).Scan(&eventContent))
	require.NoError(t, database.Reader().QueryRow(ctx,
		`SELECT COALESCE(result_content_length, 0) FROM tool_calls WHERE session_id = ? AND tool_use_id = ?`, id, "toolu_upgrade_1",
	).Scan(&resultContentLen))
	retained := db.RetainedToolResultImages(eventContent)
	require.Len(t, retained, 1)
	assert.Equal(t, len(eventContent), resultContentLen)

	messages, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Len(t, db.RetainedToolResultImages(messages[1].ToolCalls[0].ResultContent), 1)

	var occCount int
	require.NoError(t, database.Reader().QueryRow(ctx,
		`SELECT count(*) FROM image_text_occurrences WHERE session_id = ? AND image_hash = ?`, id, retained[0].SHA256,
	).Scan(&occCount))
	assert.Positive(t, occCount)
}

func TestZCodeToolResultImageUpgradeReparsesAndIndexes(t *testing.T) {
	scope := db.ScopedDataVersionProviders(188, 189)
	assert.Contains(t, scope, parser.AgentZCode)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))

	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	cliRoot := filepath.Join(root, ".zcode", "cli")
	dbDir := filepath.Join(cliRoot, "db")
	require.NoError(t, os.MkdirAll(dbDir, 0o755))
	zcodeDBPath := filepath.Join(dbDir, "db.sqlite")

	srcDB, err := sql.Open("sqlite3", zcodeDBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srcDB.Close() })
	_, err = srcDB.ExecContext(ctx, `
		CREATE TABLE session (
			id TEXT PRIMARY KEY NOT NULL,
			project_id TEXT,
			workspace_id TEXT,
			directory TEXT,
			title TEXT,
			time_created INTEGER,
			time_updated INTEGER
		);
		CREATE TABLE model_usage (
			session_id TEXT NOT NULL,
			turn_id TEXT,
			provider_id TEXT,
			model_id TEXT,
			status TEXT,
			input_tokens INTEGER,
			output_tokens INTEGER,
			reasoning_tokens INTEGER,
			cache_creation_input_tokens INTEGER,
			cache_read_input_tokens INTEGER,
			computed_total_tokens INTEGER,
			started_at INTEGER,
			completed_at INTEGER,
			duration_ms INTEGER,
			tool_call_count INTEGER
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY NOT NULL,
			session_id TEXT NOT NULL,
			time_created TEXT,
			data TEXT
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY NOT NULL,
			message_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			time_created TEXT,
			data TEXT
		);
	`)
	require.NoError(t, err)

	pngB64 := testjsonl.SolidPNGBase64(1, 1, color.RGBA{R: 44, G: 88, B: 12, A: 255})
	_, err = srcDB.ExecContext(ctx, `
		INSERT INTO session (id, directory, title, time_created, time_updated)
		VALUES ('zcode-upgrade-img', '/workspace/acme', 'Screenshot check', '2026-11-24T01:00:00Z', '2026-11-24T01:00:02Z');
		INSERT INTO message (id, session_id, time_created, data)
		VALUES
			('m0', 'zcode-upgrade-img', '2026-11-24T01:00:00Z', '{"role":"user"}'),
			('m1', 'zcode-upgrade-img', '2026-11-24T01:00:01Z', '{"role":"assistant","modelID":"claude-sonnet-4-6"}'),
			('m2', 'zcode-upgrade-img', '2026-11-24T01:00:02Z', '{"role":"user"}');
		INSERT INTO part (id, message_id, session_id, time_created, data)
		VALUES
			('p0', 'm0', 'zcode-upgrade-img', '2026-11-24T01:00:00Z', '{"type":"text","text":"Check screenshot"}'),
			('p1', 'm1', 'zcode-upgrade-img', '2026-11-24T01:00:01Z', '{"type":"tool_use","id":"zcode_upgrade_1","name":"Bash","input":{"command":"shot"}}'),
			('p2', 'm2', 'zcode-upgrade-img', '2026-11-24T01:00:02Z', ?);
	`, `{"type":"tool_result","tool_use_id":"zcode_upgrade_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pngB64+`"}}]}`)
	require.NoError(t, err)
	require.NoError(t, srcDB.Close())

	cfg := sync.EngineConfig{
		Machine:                           "local",
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentZCode: {cliRoot}},
		ToolResultImages:                  config.ToolResultImagesKeep,
		DisableFilesystemProjectDiscovery: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	engine.Close()

	var id string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE agent='zcode'").Scan(&id))

	// Simulate pre-fix database state while leaving the Z Code source DB untouched.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET result_content = '', result_content_length = 0 WHERE session_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM image_text_occurrences WHERE session_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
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
	assert.False(t, fullRebuild)

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	require.NoError(t, database.BackfillImageTextOccurrences(ctx))

	var resultContent string
	var resultContentLen int
	require.NoError(t, database.Reader().QueryRow(ctx,
		`SELECT result_content, COALESCE(result_content_length, 0) FROM tool_calls WHERE session_id = ? AND tool_use_id = ?`, id, "zcode_upgrade_1",
	).Scan(&resultContent, &resultContentLen))
	retained := db.RetainedToolResultImages(resultContent)
	require.Len(t, retained, 1)
	assert.Equal(t, len(resultContent), resultContentLen)

	messages, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Len(t, db.RetainedToolResultImages(messages[1].ToolCalls[0].ResultContent), 1)

	var occCount int
	require.NoError(t, database.Reader().QueryRow(ctx,
		`SELECT count(*) FROM image_text_occurrences WHERE session_id = ? AND image_hash = ?`, id, retained[0].SHA256,
	).Scan(&occCount))
	assert.Positive(t, occCount)
}

func TestRepositoryTouchUpgradeReparsesInPlace(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(197))
	for _, tc := range []struct {
		agent       parser.AgentType
		unavailable string
	}{
		{parser.AgentClaude, ""},
		{parser.AgentCodex, ""},
		{parser.AgentCodex, "source"},
		{parser.AgentCodex, "checkout"},
	} {
		t.Run(fmt.Sprintf("%s/%s", tc.agent, tc.unavailable), func(t *testing.T) {
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			require.NoError(t, database.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
			root := t.TempDir()
			checkout := filepath.Join(root, "app")
			require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
			sourceRoot := filepath.Join(root, "sources")
			const id = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
			const start = "2026-07-28T12:00:00Z"
			const end = "2026-07-28T12:01:00Z"
			var source, body string
			if tc.agent == parser.AgentClaude {
				source = filepath.Join(sourceRoot, "project", id+".jsonl")
				body = testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("work", start, root), testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "id": "call", "name": "Read", "input": map[string]any{"file_path": filepath.Join(checkout, "file")}}}, end))
			} else {
				source = filepath.Join(sourceRoot, "2026", "07", "28", "rollout-2026-07-28T12-00-00-"+id+".jsonl")
				body = testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", start), testjsonl.CodexMsgJSON("user", "work", start), testjsonl.CodexFunctionCallWithCallIDJSON("read_file", "call", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(checkout, "file")), end))
			}
			dbtest.WriteTestFile(t, source, []byte(body))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{tc.agent: {sourceRoot}}}
			engine := sync.NewEngine(ctx, database, cfg)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			engine.Close()
			var session string
			require.NoError(t, database.Reader().QueryRowContext(ctx, `SELECT id FROM sessions WHERE agent=?`, string(tc.agent)).Scan(&session))
			before, err := database.GetAllMessages(ctx, session)
			require.NoError(t, err)
			require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "unaffected", Agent: "junie", Project: "notes"}))
			require.NoError(t, database.InsertMessages(ctx, []db.Message{{SessionID: "unaffected", Ordinal: 0, Role: "user", Content: "unaffected content"}}))
			unaffected, err := database.GetAllMessages(ctx, "unaffected")
			require.NoError(t, err)
			require.Len(t, unaffected, 1)
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=NULL; UPDATE sessions SET data_version=196; PRAGMA user_version=196`)
				return err
			}))
			switch tc.unavailable {
			case "source":
				require.NoError(t, os.Remove(source))
			case "checkout":
				require.NoError(t, os.Remove(filepath.Join(checkout, ".git", "config")))
				require.NoError(t, os.Remove(filepath.Join(checkout, ".git")))
			}
			path := database.Path()
			require.NoError(t, database.Close())
			database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			assert.Zero(t, stats.Failed)
			if tc.unavailable != "source" {
				assert.Equal(t, 1, stats.Synced)
			}
			after, err := database.GetAllMessages(ctx, session)
			require.NoError(t, err)
			require.Len(t, after, len(before))
			for i := range before {
				assert.Equal(t, before[i].ID, after[i].ID)
			}
			var raw sql.NullString
			require.NoError(t, database.Reader().QueryRowContext(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id=? AND tool_use_id='call'`, session).Scan(&raw))
			switch tc.unavailable {
			case "":
				require.True(t, raw.Valid)
				assert.Contains(t, raw.String, "example.com/app")
				stale, _, _, err := db.ArchiveResyncState(ctx, path)
				require.NoError(t, err)
				assert.False(t, stale)
			case "checkout":
				assert.False(t, raw.Valid)
			}
			assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, "unaffected"))
			unaffectedAfter, err := database.GetAllMessages(ctx, "unaffected")
			require.NoError(t, err)
			require.Len(t, unaffectedAfter, 1)
			assert.Equal(t, unaffected[0].ID, unaffectedAfter[0].ID)
			assert.Equal(t, "unaffected content", unaffectedAfter[0].Content)
			pending, err := database.ScopedUpgradePending(ctx)
			require.NoError(t, err)
			assert.False(t, pending)
		})
	}
}

func TestClaudeSubagentMetaTitleLateArrivalAndScopedUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	projectDir := filepath.Join(root, "-workspace-demo")
	parentPath := filepath.Join(projectDir, "parent-1.jsonl")
	subPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-a1.jsonl")
	metaPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-a1.meta.json")

	parentBody := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2026-11-29T10:00:00Z","uuid":"u1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"role":"user","content":"start"}}`,
		`{"type":"assistant","timestamp":"2026-11-29T10:00:05Z","uuid":"a1","parentUuid":"u1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"id":"m1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	subBody := testjsonl.JoinJSONL(
		`{"parentUuid":null,"isSidechain":true,"agentId":"a1","type":"user","timestamp":"2026-11-29T10:01:00Z","uuid":"su1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"role":"user","content":"implement task 4"}}`,
		`{"parentUuid":"su1","isSidechain":true,"agentId":"a1","type":"assistant","timestamp":"2026-11-29T10:01:05Z","uuid":"sa1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"id":"sm1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	dbtest.WriteTestFile(t, parentPath, []byte(parentBody))
	dbtest.WriteTestFile(t, subPath, []byte(subBody))
	// Backdate the transcript before the initial and unchanged syncs so it
	// stays untouched through companion-file creation and the cutoff sync.
	oldTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(subPath, oldTime, oldTime))

	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{
		Machine:                           "local",
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {root}},
		DisableFilesystemProjectDiscovery: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 2, stats.Synced)

	before, err := database.GetSession(ctx, "agent-a1")
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Nil(t, before.DisplayName)

	// Run an unchanged SyncAll first so the subagent is promoted into the
	// in-memory verified-source gate before the companion file appears.
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Zero(t, stats.Synced)

	// Write a late-arriving .meta.json while leaving the backdated transcript
	// untouched so both the cutoff filter and verified-source gate must notice
	// the new sidecar.
	cutoff := time.Now().Add(-1 * time.Hour)
	dbtest.WriteTestFile(t, metaPath, []byte(`{"agentType":"general-purpose","description":"Audit auth handler: token checks","finished":true}`))

	stats = engine.SyncAllSince(ctx, cutoff, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)

	afterLate, err := database.GetSession(ctx, "agent-a1")
	require.NoError(t, err)
	require.NotNil(t, afterLate)
	require.NotNil(t, afterLate.DisplayName)
	assert.Equal(t, "Audit auth handler: token checks", *afterLate.DisplayName)

	// Repeat sync with no further changes must not reparse.
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Zero(t, stats.Synced)

	// Editing the sidecar description must refresh the applied title once.
	dbtest.WriteTestFile(t, metaPath, []byte(`{"agentType":"general-purpose","description":"Audit auth handler: updated title","finished":true}`))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	afterEdit, err := database.GetSession(ctx, "agent-a1")
	require.NoError(t, err)
	require.NotNil(t, afterEdit.DisplayName)
	assert.Equal(t, "Audit auth handler: updated title", *afterEdit.DisplayName)

	// Appending an ai-title record must supersede the sidecar-derived title.
	subWithAI := subBody + "\n" + `{"type":"ai-title","aiTitle":"Generated subagent title"}` + "\n"
	dbtest.WriteTestFile(t, subPath, []byte(subWithAI))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	afterAI, err := database.GetSession(ctx, "agent-a1")
	require.NoError(t, err)
	require.NotNil(t, afterAI.DisplayName)
	assert.Equal(t, "Generated subagent title", *afterAI.DisplayName)

	// Deleting the sidecar on a sidecar-named subagent must clear the title.
	subPlainPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-a2.jsonl")
	metaPlainPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-a2.meta.json")
	subPlainBody := testjsonl.JoinJSONL(
		`{"parentUuid":null,"isSidechain":true,"agentId":"a2","type":"user","timestamp":"2026-11-29T10:02:00Z","uuid":"s2u1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"role":"user","content":"check logs"}}`,
		`{"parentUuid":"s2u1","isSidechain":true,"agentId":"a2","type":"assistant","timestamp":"2026-11-29T10:02:05Z","uuid":"s2a1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"id":"s2m1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	dbtest.WriteTestFile(t, subPlainPath, []byte(subPlainBody))
	dbtest.WriteTestFile(t, metaPlainPath, []byte(`{"description":"Temporary sidecar title"}`))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	plainBeforeRemove, err := database.GetSession(ctx, "agent-a2")
	require.NoError(t, err)
	require.NotNil(t, plainBeforeRemove.DisplayName)
	assert.Equal(t, "Temporary sidecar title", *plainBeforeRemove.DisplayName)

	require.NoError(t, os.Remove(metaPlainPath))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	plainAfterRemove, err := database.GetSession(ctx, "agent-a2")
	require.NoError(t, err)
	assert.Nil(t, plainAfterRemove.DisplayName)

	// Clearing a subagent title via /rename while a sidecar exists must keep
	// the title cleared and stay on the incremental path for later appends.
	subClearPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-a3.jsonl")
	metaClearPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-a3.meta.json")
	subClearInitial := testjsonl.JoinJSONL(
		`{"parentUuid":null,"isSidechain":true,"agentId":"a3","type":"user","timestamp":"2026-11-29T10:03:00Z","uuid":"s3u1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"role":"user","content":"start"}}`,
		`{"parentUuid":"s3u1","isSidechain":true,"agentId":"a3","type":"assistant","timestamp":"2026-11-29T10:03:05Z","uuid":"s3a1","sessionId":"parent-1","cwd":"/workspace/demo","message":{"id":"s3m1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"system","subtype":"local_command","timestamp":"2026-11-29T10:03:06Z","uuid":"s3r1","sessionId":"parent-1","content":"<command-name>/rename</command-name><command-args></command-args>"}`,
	)
	dbtest.WriteTestFile(t, subClearPath, []byte(subClearInitial))
	dbtest.WriteTestFile(t, metaClearPath, []byte(`{"description":"Sidecar title ignored after clear"}`))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	clearedBefore, err := database.GetSession(ctx, "agent-a3")
	require.NoError(t, err)
	assert.Nil(t, clearedBefore.DisplayName)

	// Append a new user/assistant turn without touching meta.json; the append
	// must take the incremental write path and keep DisplayName nil.
	subClearAppended := subClearInitial + "\n" + testjsonl.JoinJSONL(
		`{"parentUuid":"s3a1","isSidechain":true,"agentId":"a3","type":"user","timestamp":"2026-11-29T10:03:10Z","uuid":"s3u2","sessionId":"parent-1","cwd":"/workspace/demo","message":{"role":"user","content":"follow up"}}`,
		`{"parentUuid":"s3u2","isSidechain":true,"agentId":"a3","type":"assistant","timestamp":"2026-11-29T10:03:15Z","uuid":"s3a2","sessionId":"parent-1","cwd":"/workspace/demo","message":{"id":"s3m2","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	dbtest.WriteTestFile(t, subClearPath, []byte(subClearAppended))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	clearedAfter, err := database.GetSessionFull(ctx, "agent-a3")
	require.NoError(t, err)
	require.NotNil(t, clearedAfter)
	assert.True(t, clearedAfter.LastWriteIncremental, "appending after /rename clear must take the incremental write path")
	assert.Nil(t, clearedAfter.DisplayName)
	assert.Equal(t, 4, clearedAfter.MessageCount)

	// Simulate an archive upgrading from data version 195 with a pre-fix
	// unnamed subagent row; reopening must schedule a scoped Claude
	// reparse that keeps session identity and fills session_name.
	dbtest.WriteTestFile(t, subPath, []byte(subBody))
	dbtest.WriteTestFile(t, metaPath, []byte(`{"agentType":"general-purpose","description":"Audit auth handler: token checks","finished":true}`))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)

	engine.Close()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET session_name = NULL, data_version = 195`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 195`)
		return err
	}))
	dbPath := database.Path()
	require.NoError(t, database.Close())

	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, dbPath)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild)

	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	engine = sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(engine.Close)

	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 4, stats.Synced)

	upgraded, err := reopened.GetSessionFull(ctx, "agent-a1")
	require.NoError(t, err)
	require.NotNil(t, upgraded)
	require.NotNil(t, upgraded.DisplayName)
	assert.Equal(t, "Audit auth handler: token checks", *upgraded.DisplayName)
	require.NotNil(t, upgraded.FilePath)
	assert.Equal(t, subPath, *upgraded.FilePath)
}

func TestClaudeSubagentMetaRemoteImportEditAndRemoval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	subBody := testjsonl.JoinJSONL(
		`{"parentUuid":null,"isSidechain":true,"agentId":"r1","type":"user","timestamp":"2026-11-29T10:00:00Z","uuid":"ru1","sessionId":"parent-1","cwd":"/srv/demo","message":{"role":"user","content":"audit service"}}`,
		`{"parentUuid":"ru1","isSidechain":true,"agentId":"r1","type":"assistant","timestamp":"2026-11-29T10:00:05Z","uuid":"ra1","sessionId":"parent-1","cwd":"/srv/demo","message":{"id":"rm1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	fixedMtime := time.Date(2026, 11, 29, 10, 0, 5, 0, time.UTC)

	runMirror := func(metaContent *string) sync.SyncStats {
		t.Helper()
		mirrorRoot := t.TempDir()
		subPath := filepath.Join(mirrorRoot, "-srv-demo", "parent-1", "subagents", "agent-r1.jsonl")
		metaPath := filepath.Join(mirrorRoot, "-srv-demo", "parent-1", "subagents", "agent-r1.meta.json")
		dbtest.WriteTestFile(t, subPath, []byte(subBody))
		require.NoError(t, os.Chtimes(subPath, fixedMtime, fixedMtime))
		if metaContent != nil {
			dbtest.WriteTestFile(t, metaPath, []byte(*metaContent))
		}
		rewrite := func(p string) string {
			rel, err := filepath.Rel(mirrorRoot, p)
			if err != nil {
				return "remote-box:" + p
			}
			return "remote-box:/remote/.claude/projects/" + filepath.ToSlash(rel)
		}
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			Machine:                           "remote-box",
			IDPrefix:                          "remote-box~",
			AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {mirrorRoot}},
			PathRewriter:                      rewrite,
			Ephemeral:                         true,
			DisableFilesystemProjectDiscovery: true,
		})
		defer engine.Close()
		stats := engine.SyncAll(ctx, nil)
		require.Zero(t, stats.Failed)
		return stats
	}

	// Initial remote import populates session_name and leaves temp-file
	// transcript stat tracking disabled.
	initial := `{"description":"Remote initial title"}`
	stats := runMirror(&initial)
	require.Equal(t, 1, stats.Synced)
	got, err := database.GetSession(ctx, "remote-box~agent-r1")
	require.NoError(t, err)
	require.NotNil(t, got.DisplayName)
	assert.Equal(t, "Remote initial title", *got.DisplayName)

	_, hasTranscriptStat, err := database.GetProviderStatHash(
		ctx, parser.AgentClaude, "remote-box:/remote/.claude/projects/-srv-demo/parent-1/subagents/agent-r1.jsonl",
	)
	require.NoError(t, err)
	assert.False(t, hasTranscriptStat, "remote import must keep temp-file transcript stat tracking disabled")

	// Re-importing into a fresh temp directory with identical transcript and
	// companion content must skip without reparsing.
	stats = runMirror(&initial)
	assert.Zero(t, stats.Synced)

	// Editing only the companion file on an unchanged transcript refreshes the
	// stored title once.
	updated := `{"description":"Remote updated title"}`
	stats = runMirror(&updated)
	require.Equal(t, 1, stats.Synced)
	got, err = database.GetSession(ctx, "remote-box~agent-r1")
	require.NoError(t, err)
	require.NotNil(t, got.DisplayName)
	assert.Equal(t, "Remote updated title", *got.DisplayName)

	// Removing the companion file on an unchanged transcript clears the title.
	stats = runMirror(nil)
	require.Equal(t, 1, stats.Synced)
	got, err = database.GetSession(ctx, "remote-box~agent-r1")
	require.NoError(t, err)
	assert.Nil(t, got.DisplayName)

	// Repeating the import with the companion still absent must skip.
	stats = runMirror(nil)
	assert.Zero(t, stats.Synced)

	// Pre-existing remote sessions imported before companion tracking have no
	// stored companion digest in provider_freshness; editing or deleting their
	// companion on an unchanged transcript must still trigger one authoritative
	// parse and persist the new digest.
	seed := `{"description":"Pre-upgrade remote title"}`
	require.Equal(t, 1, runMirror(&seed).Synced)
	const metaFreshnessKey = "remote-box:/remote/.claude/projects/-srv-demo/parent-1/subagents/agent-r1.meta.json"
	require.NoError(t, database.DeleteProviderStatHash(ctx, parser.AgentClaude, metaFreshnessKey))
	postUpgradeEdit := `{"description":"Post-upgrade remote title"}`
	stats = runMirror(&postUpgradeEdit)
	require.Equal(t, 1, stats.Synced)
	got, err = database.GetSession(ctx, "remote-box~agent-r1")
	require.NoError(t, err)
	require.NotNil(t, got.DisplayName)
	assert.Equal(t, "Post-upgrade remote title", *got.DisplayName)
	assert.Zero(t, runMirror(&postUpgradeEdit).Synced)

	require.NoError(t, database.DeleteProviderStatHash(ctx, parser.AgentClaude, metaFreshnessKey))
	stats = runMirror(nil)
	require.Equal(t, 1, stats.Synced)
	got, err = database.GetSession(ctx, "remote-box~agent-r1")
	require.NoError(t, err)
	assert.Nil(t, got.DisplayName)
	assert.Zero(t, runMirror(nil).Synced)
}

func TestClaudeSubagentContinuationSiblingMetaRefresh(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	projectDir := filepath.Join(root, "-workspace-cont")
	firstPath := filepath.Join(projectDir, "parent-1", "subagents", "agent-c1.jsonl")
	secondPath := filepath.Join(projectDir, "parent-2", "subagents", "agent-c1.jsonl")
	secondMetaPath := filepath.Join(projectDir, "parent-2", "subagents", "agent-c1.meta.json")

	// Make parent-1 larger so discovery selects parent-1 as the primary file
	// while parent-2 is joined as its continuation.
	firstBody := testjsonl.JoinJSONL(
		`{"parentUuid":null,"isSidechain":true,"agentId":"c1","type":"user","timestamp":"2026-11-29T09:00:00Z","uuid":"cu1","sessionId":"parent-1","cwd":"/workspace/cont","message":{"role":"user","content":"first continuation step with enough detail to be larger than the second file"}}`,
		`{"parentUuid":"cu1","isSidechain":true,"agentId":"c1","type":"assistant","timestamp":"2026-11-29T09:00:05Z","uuid":"ca1","sessionId":"parent-1","cwd":"/workspace/cont","message":{"id":"cm1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"completed first part with detailed output"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	secondBody := testjsonl.JoinJSONL(
		`{"parentUuid":null,"isSidechain":true,"agentId":"c1","type":"user","timestamp":"2026-11-29T09:05:00Z","uuid":"cu2","sessionId":"parent-2","cwd":"/workspace/cont","message":{"role":"user","content":"part 2"}}`,
		`{"parentUuid":"cu2","isSidechain":true,"agentId":"c1","type":"assistant","timestamp":"2026-11-29T09:05:05Z","uuid":"ca2","sessionId":"parent-2","cwd":"/workspace/cont","message":{"id":"cm2","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	dbtest.WriteTestFile(t, firstPath, []byte(firstBody))
	dbtest.WriteTestFile(t, secondPath, []byte(secondBody))
	oldTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(firstPath, oldTime, oldTime))
	require.NoError(t, os.Chtimes(secondPath, oldTime, oldTime))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		Machine:                           "local",
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {root}},
		DisableFilesystemProjectDiscovery: true,
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)

	// Promote the joined session into the in-memory verified-source gate.
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Zero(t, stats.Synced)

	// Writing a sidecar only next to the non-selected continuation transcript
	// must pass SyncAllSince and invalidate verified-source trust.
	cutoff := time.Now().Add(-1 * time.Hour)
	dbtest.WriteTestFile(t, secondMetaPath, []byte(`{"description":"Continuation sibling title"}`))
	stats = engine.SyncAllSince(ctx, cutoff, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	got, err := database.GetSession(ctx, "agent-c1")
	require.NoError(t, err)
	require.NotNil(t, got.DisplayName)
	assert.Equal(t, "Continuation sibling title", *got.DisplayName)

	// Editing the continuation sibling's sidecar refreshes the joined title.
	dbtest.WriteTestFile(t, secondMetaPath, []byte(`{"description":"Continuation updated title"}`))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	got, err = database.GetSession(ctx, "agent-c1")
	require.NoError(t, err)
	require.NotNil(t, got.DisplayName)
	assert.Equal(t, "Continuation updated title", *got.DisplayName)

	// Deleting the continuation sibling's sidecar clears the joined title.
	require.NoError(t, os.Remove(secondMetaPath))
	stats = engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	got, err = database.GetSession(ctx, "agent-c1")
	require.NoError(t, err)
	assert.Nil(t, got.DisplayName)
}

func TestSkillNameUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	const id = "77777777-7777-4777-8777-777777777777"
	sessionID := "codex:" + id
	sourcePath := filepath.Join(root, "2026", "09", "01", "rollout-2026-09-01T10-00-00-"+id+".jsonl")
	dbtest.WriteTestFile(t, sourcePath, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-09-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "inspect skills", "2026-09-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-1", `{"cmd":"for s in a b; do cat $P/$s/SKILL.md; done"}`, "2026-09-01T10:00:02Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-2", `{"cmd":"cat /nix/store/zvn44cry56jxg9lqb6b9jb6cdwkbk9-hm_sqlopt/SKILL.md"}`, "2026-09-01T10:00:03Z"),
	)))

	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{
		Machine:                           "local",
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
		DisableFilesystemProjectDiscovery: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Put the archive back in the state the version 199 parser left.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET skill_name = '$s' WHERE session_id = ?`, sessionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 199 WHERE id = ?`, sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 199`)
		return err
	}))
	dbPath := database.Path()
	require.NoError(t, database.Close())

	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, dbPath)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild)

	database, err = archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)

	assert.Equal(t, sourcePath, database.GetSessionFilePath(ctx, sessionID))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, sessionID))
	messages, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	var skills []string
	for _, msg := range messages {
		for _, tc := range msg.ToolCalls {
			skills = append(skills, tc.SkillName)
		}
	}
	assert.Equal(t, []string{"", "hm_sqlopt"}, skills)
}

func TestSkillScopedUpgradeRereadsOnlyMatchingSources(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentCursorIDE} {
		t.Run(string(agent), func(t *testing.T) {
			ctx := t.Context()
			version := db.CurrentDataVersion()
			// Seed cache keys at the previous agent version before the condition exists.
			restoreScopes := db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version - 1: {agent}, version: {}})
			t.Cleanup(restoreScopes)
			var roots, ids []string
			var selected string
			wantInitial, wantSkipped := 3, 2
			if agent == parser.AgentCodex {
				root := t.TempDir()
				roots = []string{root}
				for i, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"} {
					lines := []string{testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-09-01T10:00:00Z"), testjsonl.CodexMsgJSON("user", "inspect", "2026-09-01T10:00:01Z")}
					if i == 0 {
						lines = append(lines, testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-1", `{"cmd":"cat /skills/example/SKILL.md"}`, "2026-09-01T10:00:02Z"))
						selected = "codex:" + id
					}
					dbtest.WriteTestFile(t, filepath.Join(root, "rollout-2026-09-01T10-00-00-"+id+".jsonl"), []byte(testjsonl.JoinJSONL(lines...)))
					ids = append(ids, "codex:"+id)
				}
			} else {
				roots = []string{t.TempDir(), t.TempDir()}
				wantInitial, wantSkipped = 6, 1
				selected = "cursor-ide:affected"
				for i, members := range [][]string{{"affected", "first-other", "second-other"}, {"unaffected", "third-other", "fourth-other"}} {
					container, err := sql.Open("sqlite3", filepath.Join(roots[i], "state.vscdb"))
					require.NoError(t, err)
					_, err = container.ExecContext(ctx, `CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`)
					require.NoError(t, err)
					for _, id := range members {
						bubble := `{"type":1,"text":"hello","createdAt":"2026-06-21T07:27:29.606Z"}`
						bubbleType := 1
						if id == "affected" {
							bubbleType = 2
							bubble = `{"type":2,"text":"inspect","toolFormerData":{"toolCallId":"call","name":"sample_tool","rawArgs":"{}","result":"done"}}`
						}
						composer := fmt.Sprintf(`{"name":"Original","createdAt":1782026756842,"lastUpdatedAt":1782026791522,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":%d}]}`, bubbleType)
						_, err = container.ExecContext(ctx, `INSERT INTO cursorDiskKV VALUES (?, ?), (?, ?)`, "composerData:"+id, composer, "bubbleId:"+id+":b1", bubble)
						require.NoError(t, err)
						ids = append(ids, "cursor-ide:"+id)
					}
					require.NoError(t, container.Close())
				}
			}
			database := dbtest.OpenTestDB(t)
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{agent: roots}, DisableFilesystemProjectDiscovery: true}
			engine := sync.NewEngine(ctx, database, cfg)
			require.Equal(t, wantInitial, engine.SyncAll(ctx, nil).Synced)
			engine.Close()
			restoreScopes()
			t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version - 1: {agent}, version: {agent}}))
			t.Cleanup(db.InstallDataVersionSessionScopesForTest(map[int]string{version: "id IN (SELECT session_id FROM tool_calls WHERE skill_name IS NOT NULL)"}))
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "UPDATE tool_calls SET skill_name = 'obsolete' WHERE session_id = ?", selected); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
				return err
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			assert.Equal(t, 1, stats.Synced)
			assert.Equal(t, wantSkipped, stats.Skipped)
			fresh := dbtest.OpenTestDB(t)
			freshEngine := sync.NewEngine(ctx, fresh, cfg)
			require.Equal(t, wantInitial, freshEngine.SyncAll(ctx, nil).Synced)
			freshEngine.Close()
			for _, id := range ids {
				assertParsedSessionEqual(t, database, fresh, id)
			}
		})
	}
}

func TestTranscriptScopedUpgrade(t *testing.T) {
	ctx := t.Context()
	version := db.CurrentDataVersion()
	restore := db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version - 1: {parser.AgentCodex}, version: {}})
	t.Cleanup(restore)
	root := t.TempDir()
	var ids []string
	for i := range 5 {
		id := fmt.Sprintf("%08d-1111-4111-8111-111111111111", i+1)
		message := "ordinary message"
		if i < 2 {
			message = "marker's message"
		}
		path := filepath.Join(root, "rollout-2026-09-01T10-00-00-"+id+".jsonl")
		dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-09-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", message, "2026-09-01T10:00:01Z"),
		)))
		ids = append(ids, "codex:"+id)
	}
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 5, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	restore()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version - 1: {parser.AgentCodex}, version: {parser.AgentCodex}}))
	t.Cleanup(db.InstallDataVersionSessionScopesForTest(map[int]string{version: db.TranscriptContainsForTest("marker's")}))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE messages SET content = 'obsolete' WHERE session_id IN (?, ?)", ids[0], ids[1]); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 2, stats.Synced)
	assert.Equal(t, 3, stats.Skipped)
	fresh := dbtest.OpenTestDB(t)
	freshEngine := sync.NewEngine(ctx, fresh, cfg)
	require.Equal(t, 5, freshEngine.SyncAll(ctx, nil).Synced)
	freshEngine.Close()
	for _, id := range ids {
		assertParsedSessionEqual(t, database, fresh, id)
	}
}

func assertParsedSessionEqual(t *testing.T, actual, fresh *archivedb.DB, id string) {
	t.Helper()
	ctx := t.Context()
	got, err := actual.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got)
	want, err := fresh.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, want)
	got.CreatedAt, want.CreatedAt = "", ""
	got.LocalModifiedAt, want.LocalModifiedAt = nil, nil
	got.TranscriptRevision, want.TranscriptRevision = nil, nil
	assert.Equal(t, want, got)
	messages, err := actual.GetAllMessages(ctx, id)
	require.NoError(t, err)
	freshMessages, err := fresh.GetAllMessages(ctx, id)
	require.NoError(t, err)
	for _, set := range [][]db.Message{messages, freshMessages} {
		for i := range set {
			set[i].ID = 0
			for j := range set[i].ToolCalls {
				set[i].ToolCalls[j].MessageID = 0
			}
		}
	}
	assert.Equal(t, freshMessages, messages)
	usage, err := actual.GetUsageEvents(ctx, id)
	require.NoError(t, err)
	freshUsage, err := fresh.GetUsageEvents(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, freshUsage, usage)
}

func TestCodexSlashCommandUpgradeRetitlesInPlace(t *testing.T) {
	t.Parallel()
	const version = 210
	scope := db.ScopedDataVersionProviders(version-1, version)
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
		scope)
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const id = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const envelope = "<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args></command-args>"
	const output = "<local-command-stdout>Set model to gpt-5.5</local-command-stdout>"
	sessionID := "codex:" + id
	source := filepath.Join(root, "rollout-"+id+".jsonl")
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", "2026-11-16T09:00:00Z"),
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`,
		testjsonl.CodexMsgJSON("user", envelope, "2026-11-16T09:00:01Z"),
		testjsonl.CodexMsgJSON("user", output, "2026-11-16T09:00:01Z"),
		testjsonl.CodexMsgJSON("user", "fix the failing build", "2026-11-16T09:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "The build passes now.", "2026-11-16T09:00:03Z"),
	)
	dbtest.WriteTestFile(t, source, []byte(body))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Model the archive the previous parser wrote: the same rows, with the
	// envelope as the session title.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET first_message = ? WHERE id = ?", envelope, sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE sessions SET data_version=%d; PRAGMA user_version=%d", version-1, version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync(), "Codex upgrade must reparse in place")
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	assert.Equal(t, source, database.GetSessionFilePath(ctx, sessionID))
	var firstMessage string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT first_message FROM sessions WHERE id = ?", sessionID).Scan(&firstMessage))
	assert.Equal(t, "fix the failing build", firstMessage)
	var count int
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&count))
	assert.Equal(t, 1, count)
}

// An archive written before the retry tables existed gains them on open, at
// the same data version and without a resync.
func TestCodexRetryTablesAddedInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		thread    = "00000000-0000-4000-8000-000000000001"
		sessionID = "codex:" + thread
		body      = "archived transcript without a source"
	)
	archive := dbtest.OpenTestDB(t)
	require.NoError(t, archive.UpsertSession(ctx, db.Session{ID: sessionID, Agent: "codex", Machine: "local", MessageCount: 1}))
	require.NoError(t, archive.InsertMessages(ctx, []db.Message{{SessionID: sessionID, Role: "user", Content: body}}))
	var version int
	require.NoError(t, archive.Reader().QueryRow(ctx, "PRAGMA user_version").Scan(&version))
	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TABLE codex_retry_events; DROP TABLE codex_retry_cursors`)
		return err
	}))
	path := archive.Path()
	require.NoError(t, archive.Close())
	before, err := os.Stat(path)
	require.NoError(t, err)
	needsResync, fullRebuild, schemaRepair, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, needsResync)
	assert.False(t, fullRebuild)
	assert.False(t, schemaRepair)

	upgraded, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after))
	assert.False(t, upgraded.NeedsResync())
	pending, err := upgraded.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
	var reopenedVersion int
	require.NoError(t, upgraded.Reader().QueryRow(ctx, "PRAGMA user_version").Scan(&reopenedVersion))
	assert.Equal(t, version, reopenedVersion)
	messages, err := upgraded.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, body, messages[0].Content)

	at := time.Date(2026, 2, 1, 0, 0, 0, 257, time.UTC)
	cursor := parser.CodexRetryLogCursor{ID: 7, Seconds: at.Unix(), Nanos: 257}
	_, err = upgraded.SaveCodexRetryPage(ctx, "fixture", "", []parser.CodexRetryLogEvent{{
		Key: "retry-1", ThreadID: thread, OccurredAt: at, Retries: 1, MaxRetries: 5, Reason: "Model is at capacity.",
	}}, &cursor, nil)
	require.NoError(t, err)
	storedCursor, err := upgraded.CodexRetryCursor(ctx, "fixture")
	require.NoError(t, err)
	assert.Equal(t, cursor, storedCursor)
	events, err := upgraded.ListCodexRetryEvents(ctx, db.CodexRetryFilter{SessionID: sessionID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "Model is at capacity.", events[0].Reason)
}

func TestCodexPostCompactionUpgradeReparsesOnlyRecordSessions(t *testing.T) {
	ctx := t.Context()
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
		db.ScopedDataVersionProviders(208, 209),
	)

	root := t.TempDir()
	const (
		compactedID = "0198c0de-0000-7000-8000-00000000c0de"
		plainID     = "0198c0de-0000-7000-8000-00000000c0df"
	)
	corpusPath := filepath.Join("..", "parser", "testdata", "data-version-corpus", "codex", "2026", "12", "01", "rollout-2026-12-01T10-00-00-"+compactedID+".jsonl")
	corpusBytes, err := os.ReadFile(corpusPath)
	require.NoError(t, err)
	dayDir := filepath.Join(root, "2026", "12", "01")
	dbtest.WriteTestFile(t, filepath.Join(dayDir, "rollout-2026-12-01T10-00-00-"+compactedID+".jsonl"), corpusBytes)
	dbtest.WriteTestFile(t, filepath.Join(dayDir, "rollout-2026-12-01T10-00-00-"+plainID+".jsonl"), []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(plainID, "/work/project", "codex_cli_rs", "2026-12-01T15:00:00Z"),
		testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:01Z"),
		testjsonl.CodexMsgJSON("user", "No usage records here.", "2026-12-01T15:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "Plain reply.", "2026-12-01T15:00:03Z"),
		`{"timestamp":"2026-12-01T15:00:04.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":500,"cached_input_tokens":100,"cache_write_input_tokens":0,"output_tokens":40,"reasoning_output_tokens":0,"total_tokens":540},"last_token_usage":{"input_tokens":500,"cached_input_tokens":100,"cache_write_input_tokens":0,"output_tokens":40,"reasoning_output_tokens":0,"total_tokens":540},"model_context_window":272000}}}`,
	)))

	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{
		Machine:                           "local",
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
		DisableFilesystemProjectDiscovery: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	compactedSessionID := "codex:" + compactedID
	plainSessionID := "codex:" + plainID
	// Simulate pre-209 archive state where the post-compaction session carried
	// an extra empty assistant row with duplicate output tokens.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, ordinal, role, content, timestamp, has_thinking, has_tool_use, content_length, is_system, model, token_usage, context_tokens, output_tokens, has_context_tokens, has_output_tokens) VALUES (?, 5, 'assistant', '', '2026-12-01T15:00:12Z', 0, 0, 0, 1, 'gpt-5.4', '{"cache_read_input_tokens":500,"input_tokens":100,"output_tokens":50}', 600, 50, 1, 1)`, compactedSessionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 208`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 208`)
		return err
	}))
	dbPath := database.Path()
	require.NoError(t, database.Close())

	// Later versions may reparse every Codex session; empty them so this test
	// sees only version 209's narrowing to transcripts with token_usage_record.
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(209))
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	// The plain session without token_usage_record is promoted without reparse;
	// the compacted session with token_usage_record stays stale for reparse.
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(ctx, plainSessionID))
	assert.Equal(t, 208, reopened.GetSessionDataVersion(ctx, compactedSessionID))

	reopenedEngine := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(reopenedEngine.Close)
	stats := reopenedEngine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 1, stats.Skipped)

	fresh := dbtest.OpenTestDB(t)
	freshEngine := sync.NewEngine(ctx, fresh, cfg)
	require.Equal(t, 2, freshEngine.SyncAll(ctx, nil).Synced)
	freshEngine.Close()

	for _, id := range []string{compactedSessionID, plainSessionID} {
		assertParsedSessionEqual(t, reopened, fresh, id)
	}
	msgs, err := reopened.GetAllMessages(ctx, compactedSessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	var totalOutput int
	for _, m := range msgs {
		totalOutput += m.OutputTokens
	}
	assert.Equal(t, 450, totalOutput)
}

func TestAcceptedPlanUpgradeReparsesInPlace(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			line := `{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z",%s"message":{"role":"user","content":"Implement the following plan:\n\n# Add dark mode"}}` + "\n"
			dbtest.WriteTestFile(t, filepath.Join(root, "project", "accepted.jsonl"), fmt.Appendf(nil, line, `"planContent":"# Add dark mode",`))
			dbtest.WriteTestFile(t, filepath.Join(root, "project", "fix-request.jsonl"), []byte(`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","planContent":"# Add dark mode","message":{"role":"user","content":"# Fix Request\n\nAdd dark mode"}}`+"\n"))
			dbtest.WriteTestFile(t, filepath.Join(root, "project", "pasted.jsonl"), fmt.Appendf(nil, line, ""))
			dbtest.WriteTestFile(t, filepath.Join(root, "project", "unrelated.jsonl"), []byte(`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","planContent":"unrelated","message":{"role":"user","content":"Ordinary prompt"}}`+"\n"))

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			cfg := sync.EngineConfig{
				Machine:                           "local",
				AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {root}},
				DisableFilesystemProjectDiscovery: true,
			}
			engine := sync.NewEngine(ctx, database, cfg)
			require.Equal(t, 4, engine.SyncAll(ctx, nil).Synced)
			engine.Close()

			// Put the archive back in the state the version 222 parser left.
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET is_automated = 1 WHERE id IN ('accepted', 'pasted', 'fix-request')`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 222`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET source_subtype = ''`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `PRAGMA user_version = 222`)
				return err
			}))
			dbPath := database.Path()
			require.NoError(t, database.Close())

			database, err := archivedb.Wrap(db.OpenIsolatedWithArchiveContent(ctx, dbPath, policy))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			assert.Equal(t, 4, stats.Synced)
			assert.Equal(t, 0, stats.Skipped)
			fixRequest, err := database.GetSession(ctx, "fix-request")
			require.NoError(t, err)
			require.NotNil(t, fixRequest)
			assert.False(t, fixRequest.IsAutomated)

			session, err := database.GetSession(ctx, "accepted")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.False(t, session.IsAutomated)
			if policy == config.ArchiveContentUsage {
				return
			}
			messages, err := database.GetAllMessages(ctx, "accepted")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, parser.SourceSubtypeAcceptedPlan, messages[0].SourceSubtype)
		})
	}
}

func TestSyntheticStopUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	dbtest.WriteTestFile(t, filepath.Join(root, "project", "stopped.jsonl"), []byte(
		`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Summarize the open issues"}}`+"\n"+
			`{"type":"assistant","uuid":"a1","timestamp":"2026-10-01T10:00:02Z","message":{"role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"Usage limit reached."}],"usage":{"input_tokens":0,"output_tokens":0}}}`+"\n"))

	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{
		Machine:                           "local",
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {root}},
		DisableFilesystemProjectDiscovery: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Put the archive back in the state the version 223 parser left.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 223, termination_status = 'clean'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 223`)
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
	assert.Equal(t, 1, stats.Synced)

	stopped, err := database.GetSession(ctx, "stopped")
	require.NoError(t, err)
	require.NotNil(t, stopped)
	require.NotNil(t, stopped.TerminationStatus)
	assert.Equal(t, "awaiting_user", *stopped.TerminationStatus)
}

func writePlainPiSession(t *testing.T, root string) {
	t.Helper()
	dbtest.WriteTestFile(t, filepath.Join(root, "encoded-cwd", "2026-12-14T11-00-00-000Z_plain.jsonl"), []byte(
		`{"type":"session","version":3,"id":"pi-plain-session","timestamp":"2026-12-14T11:00:00.000Z","cwd":"/work/project"}`+"\n"+
			`{"type":"message","id":"p1","parentId":null,"timestamp":"2026-12-14T11:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}`+"\n"+
			`{"type":"message","id":"p2","parentId":"p1","timestamp":"2026-12-14T11:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}],"model":"gpt-5.4","usage":{"input":5,"output":2,"cacheRead":0,"cacheWrite":0}}}`+"\n"))
}

func TestPiUpgradeReparsesOnlyAffectedSessions(t *testing.T) {
	const plainID = "pi:pi-plain-session"
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode,
		parser.AgentDirectAPI, parser.AgentPrimeAgent,
	}, db.ScopedDataVersionProviders(229, 230))

	for _, tc := range []struct {
		name, fixture, id, sourcePattern string
		from                             int
		rows                             int64
	}{
		{"usage", "session-cache-warm.jsonl", "pi:pi-cache-warm-session", "cw-4@%", 229, 1},
		{"shell", "session-bash.jsonl", "pi:pi-release", "check%", 243, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			corpus, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "pi", "encoded-cwd", tc.fixture))
			require.NoError(t, err)
			dbtest.WriteTestFile(t, filepath.Join(root, "encoded-cwd", "2026-12-14T10-00-00-000Z_changed.jsonl"), corpus)
			writePlainPiSession(t, root)

			database := dbtest.OpenTestDB(t)
			cfg := sync.EngineConfig{
				Machine:                           "local",
				AgentDirs:                         map[parser.AgentType][]string{parser.AgentPi: {root}},
				DisableFilesystemProjectDiscovery: true,
			}
			engine := sync.NewEngine(ctx, database, cfg)
			require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
			engine.Close()

			// Remove the rows the previous parser omitted.
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				res, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND source_uuid LIKE ?`, tc.id, tc.sourcePattern)
				if err != nil {
					return err
				}
				if n, err := res.RowsAffected(); err != nil || n != tc.rows {
					return fmt.Errorf("deleted %d message rows: %w", n, err)
				}
				_, err = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE sessions SET data_version = %[1]d; PRAGMA user_version = %[1]d`, tc.from))
				return err
			}))
			dbPath := database.Path()
			require.NoError(t, database.Close())

			// Isolate this upgrade from later changes to Pi sessions.
			t.Cleanup(db.EmptyDataVersionScopesAfterForTest(tc.from + 1))
			reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(ctx, plainID))
			assert.Equal(t, tc.from, reopened.GetSessionDataVersion(ctx, tc.id))

			reopenedEngine := sync.NewEngine(ctx, reopened, cfg)
			t.Cleanup(reopenedEngine.Close)
			stats := reopenedEngine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			assert.Equal(t, 1, stats.Synced)
			assert.Equal(t, 1, stats.Skipped)

			fresh := dbtest.OpenTestDB(t)
			freshEngine := sync.NewEngine(ctx, fresh, cfg)
			require.Equal(t, 2, freshEngine.SyncAll(ctx, nil).Synced)
			freshEngine.Close()
			for _, id := range []string{tc.id, plainID} {
				assertParsedSessionEqual(t, reopened, fresh, id)
			}

			switch tc.name {
			case "usage":
				var cacheRead, output int
				require.NoError(t, reopened.Reader().QueryRow(ctx, `
					SELECT COALESCE(SUM(json_extract(token_usage, '$.cache_read_input_tokens')), 0),
					       COALESCE(SUM(output_tokens), 0)
					FROM messages WHERE session_id = ? AND token_usage != ''`, tc.id).Scan(&cacheRead, &output))
				assert.Equal(t, 15997+16030, cacheRead, "the cache warm's tokens count toward usage")
				assert.Equal(t, 30+1+8, output)
			case "shell":
				session, err := reopened.GetSession(ctx, tc.id)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, 1, session.UserMessageCount)
				for _, mode := range []string{"", "fts"} {
					command, err := reopened.SearchContent(ctx, db.ContentSearchFilter{Pattern: "releasecheck", Sources: []string{"messages"}, Mode: mode, IncludeOneShot: true, Limit: 10})
					require.NoError(t, err)
					require.Len(t, command.Matches, 1, "mode %q", mode)
					assert.Equal(t, tc.id, command.Matches[0].SessionID)
				}
				page, err := reopened.Search(ctx, db.SearchFilter{Query: "blockedviolet", Limit: 10})
				require.NoError(t, err)
				require.Len(t, page.Results, 1)
				assert.Equal(t, tc.id, page.Results[0].SessionID)
			}
		})
	}
}

func TestCodeModePatchUpgradeAddsRecentEdits(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(228))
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

	edits, err := database.RecentFileActivity(ctx, db.RecentFileActivityParams{})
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

func TestCopilotReplyOutputUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "copilot", "session-state", "receipt-reply.jsonl"))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, filepath.Join(root, "session-state", "receipt-reply", "events.jsonl"), body)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "copilot:receipt-reply"
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET total_output_tokens=901, data_version=235 WHERE id=?`, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `PRAGMA user_version=235`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after, err := database.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 498, after.TotalOutputTokens)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, id))
}

func TestGeminiToolErrorUpgradeReparsesInPlace(t *testing.T) {
	scope := db.ScopedDataVersionProviders(243, 244)
	require.Contains(t, scope, parser.AgentGemini)
	version := db.CurrentDataVersion()
	t.Cleanup(db.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: scope}))
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root, claude := t.TempDir(), t.TempDir()
	const chat = "tmp/project/chats/session-2026-06-20T12-00-errors.json"
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "gemini", chat))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, filepath.Join(root, chat), body)
	dbtest.WriteTestFile(t, filepath.Join(claude, "project", "unchanged.jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-06-20T12:00:00Z", "unaffected").String()))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}, parser.AgentClaude: {claude}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	// Version 243 kept only response.output, even on cancellation.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`
			DELETE FROM tool_result_events WHERE tool_use_id='read';
			UPDATE tool_result_events SET status='', source='', content='Running tests', content_length=13 WHERE tool_use_id='run';
			UPDATE tool_calls SET result_content='', result_content_length=0 WHERE tool_use_id='read';
			UPDATE tool_calls SET result_content='Running tests', result_content_length=13 WHERE tool_use_id='run';
			UPDATE sessions SET data_version=%d;
			PRAGMA user_version=%d`, version-1, version-1))
		return err
	}))
	const id = "gemini:tool-errors"
	before, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	calls := before[1].ToolCalls
	require.Len(t, calls, 2)
	require.Empty(t, calls[0].ResultContent)
	require.Equal(t, "Running tests", calls[1].ResultContent)
	other, err := database.GetAllMessages(ctx, "unchanged")
	require.NoError(t, err)
	require.Len(t, other, 1)

	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 2)
	for i, want := range []string{"File not found", "Running tests\nUser cancelled"} {
		call := after[1].ToolCalls[i]
		assert.Equal(t, calls[i].ToolUseID, call.ToolUseID)
		assert.Equal(t, want, call.ResultContent)
		require.Len(t, call.ResultEvents, 1)
		assert.Equal(t, "errored", call.ResultEvents[0].Status)
	}
	unchanged, err := database.GetAllMessages(ctx, "unchanged")
	require.NoError(t, err)
	assert.Equal(t, other, unchanged)
}

func TestReadManyFilesUpgradeRemovesArchivedFileContents(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(245))
	const secret = "synthetic-file-body-7f3a"
	const start = "2026-10-08T12:00:00Z"
	for _, agent := range []parser.AgentType{parser.AgentGemini, parser.AgentQwen} {
		t.Run(string(agent), func(t *testing.T) {
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			write := func(sessionID string) string {
				if agent == parser.AgentGemini {
					path := filepath.Join(root, "tmp", "app", "chats", "session-"+sessionID+".json")
					dbtest.WriteTestFile(t, path, []byte(testjsonl.GeminiSessionJSON(sessionID, "app", start, start, []map[string]any{
						testjsonl.GeminiUserMsg("u1", start, "read the files"),
						testjsonl.GeminiAssistantMsg("a1", start, "done", &testjsonl.GeminiMsgOpts{ToolCalls: []testjsonl.GeminiToolCall{
							{ID: "call", Name: "read_many_files", ResultOutput: secret},
						}}),
					})))
					return path
				}
				path := filepath.Join(root, "app", "chats", sessionID+".jsonl")
				head := `"sessionId":"` + sessionID + `","timestamp":"` + start + `","cwd":"/work/app"`
				dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(
					`{"uuid":"u1","type":"user",`+head+`,"message":{"role":"user","parts":[{"text":"read the files"}]}}`,
					`{"uuid":"a1","type":"assistant",`+head+`,"message":{"role":"model","parts":[{"functionCall":{"id":"call","name":"read_many_files","args":{}}}]}}`,
					`{"uuid":"t1","type":"user",`+head+`,"message":{"role":"user","parts":[{"functionResponse":{"id":"call","name":"read_many_files","response":{"output":"`+secret+`"}}}]}}`,
				)))
				return path
			}
			present := write("11111111-2222-4333-8444-555555555555")
			missing := write("66666666-7777-4888-8999-000000000000")

			// An older build stored these results as "Other", which is not blocked.
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{agent: {root}}, DisableFilesystemProjectDiscovery: true}
			engine := sync.NewEngine(ctx, database, cfg)
			require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
			engine.Close()
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE tool_calls SET category='Other'; UPDATE sessions SET data_version=244; PRAGMA user_version=244`)
				return err
			}))

			type archived struct {
				session  string
				messages []int64
				result   string
			}
			read := func(source string) archived {
				var a archived
				require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE file_path=?", source).Scan(&a.session))
				messages, err := database.GetAllMessages(ctx, a.session)
				require.NoError(t, err)
				for _, m := range messages {
					a.messages = append(a.messages, m.ID)
					for _, call := range m.ToolCalls {
						a.result += call.ResultContent
						for _, event := range call.ResultEvents {
							a.result += event.Content
						}
					}
				}
				return a
			}
			search := func() []string {
				page, err := database.SearchContent(ctx, db.ContentSearchFilter{Pattern: secret, Sources: []string{"tool_result"}, IncludeOneShot: true})
				require.NoError(t, err)
				var ids []string
				for _, match := range page.Matches {
					ids = append(ids, match.SessionID)
				}
				return ids
			}
			before, kept := read(present), read(missing)
			require.Contains(t, before.result, secret)
			require.Contains(t, kept.result, secret)
			require.ElementsMatch(t, []string{before.session, kept.session}, search())
			require.NoError(t, os.Remove(missing))

			path := database.Path()
			require.NoError(t, database.Close())
			database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			cfg.BlockedResultCategories = []string{"Read", "Glob"}
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)

			after := read(present)
			assert.Equal(t, before.session, after.session)
			assert.Equal(t, before.messages, after.messages)
			assert.NotContains(t, after.result, secret)
			assert.Equal(t, kept, read(missing))
			assert.Equal(t, []string{kept.session}, search())
		})
	}
}

func TestToolCallFactsUpgrade(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(283))
	ctx := t.Context()
	root, codex := t.TempDir(), t.TempDir()
	const plain = "c0000000-0000-4000-8000-000000000259"
	dbtest.WriteTestFile(t, filepath.Join(root, "project", plain+".jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-10-08T12:00:00Z", "Hello", plain).String()))
	const id = "c0000000-0000-4000-8000-000000000258"
	source := filepath.Join(root, "project", id+".jsonl")
	body := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-10-08T12:00:00Z", "Read and review", id).String()
	dbtest.WriteTestFile(t, source, []byte(body+"\n"+`{"type":"assistant","timestamp":"2026-10-08T12:00:01Z","message":{"content":[{"type":"tool_use","name":"Read","id":"read","input":{"absolute_path":"/work/a.go"}},{"type":"tool_use","name":"PowerShell","id":"shell","input":{"command":"gh pr view 42 -R example/repo"}}]}}`+"\n"))
	meta := testjsonl.CodexSessionMetaWithFieldsJSON(id, codex, "codex_cli_rs", "2026-10-08T12:00:00Z", nil)
	dbtest.WriteTestFile(t, filepath.Join(codex, "rollout-"+id+".jsonl"), []byte(meta+"\n"+testjsonl.CodexMsgJSON("user", "unaffected", "2026-10-08T12:00:01Z")+"\n"))
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentCodex: {codex}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	var session string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE file_path=?", source).Scan(&session))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tool_calls SET file_path='' WHERE tool_name='Read';
			UPDATE tool_calls SET category='Other' WHERE tool_name='PowerShell';
			UPDATE sessions SET data_version=282; PRAGMA user_version=282`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, "codex:"+id))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, plain))
	assert.Equal(t, 282, database.GetSessionDataVersion(ctx, session))
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	assert.Equal(t, source, database.GetSessionFilePath(ctx, session))
	var pathRead, group string
	require.NoError(t, database.Reader().QueryRow(ctx, `SELECT file_path FROM tool_calls WHERE session_id=? AND tool_name='Read'`, session).Scan(&pathRead))
	require.NoError(t, database.Reader().QueryRow(ctx, `SELECT category FROM tool_calls WHERE session_id=? AND tool_name='PowerShell'`, session).Scan(&group))
	assert.Equal(t, "/work/a.go", pathRead)
	assert.Equal(t, "Bash", group)
}

func TestEditPathUpgradeRestoresNotebookHistory(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(248))
	ctx := t.Context()
	root := t.TempDir()
	const id = "c0000000-0000-4000-8000-000000000242"
	source := filepath.Join(root, "project", id+".jsonl")
	body := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-10-08T12:00:00Z", "Edit notebook", id).String()
	dbtest.WriteTestFile(t, source, []byte(body+"\n"+`{"type":"assistant","timestamp":"2026-10-08T12:00:01Z","message":{"content":[{"type":"tool_use","name":"NotebookEdit","id":"edit","input":{"notebook_path":"/work/a.ipynb"}}]}}`+"\n"))
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	var session string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions").Scan(&session))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tool_calls SET file_path=''; UPDATE sessions SET data_version=247; PRAGMA user_version=247`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync())
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	assert.Equal(t, source, database.GetSessionFilePath(ctx, session))
	history, err := database.FileHistory(ctx, db.FileHistoryParams{Path: "/work/a.ipynb", WritesOnly: true, Limit: 1})
	require.NoError(t, err)
	require.Len(t, history.Calls, 1)
	assert.Equal(t, session, history.Calls[0].SessionID)
}

func TestCodexShellCommandUpgradeCompletesSession(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(269))
	ctx := t.Context()
	root := t.TempDir()
	const shell, plain = "a0000000-0000-4000-8000-000000000269", "b0000000-0000-4000-8000-000000000269"
	for id, last := range map[string]string{shell: "<user_shell_command>\n<command>\ngit status\n</command>\n<result>\nclean\n</result>\n</user_shell_command>", plain: "One more thing"} {
		body := testjsonl.NewSessionBuilder().
			AddCodexMeta("2026-10-01T10:00:00Z", id, "/work", "user").
			AddCodexMessage("2026-10-01T10:00:01Z", "user", "Fix the bug").
			AddCodexMessage("2026-10-01T10:00:02Z", "assistant", "Fixed.").
			AddCodexMessage("2026-10-01T10:00:03Z", "user", last).String()
		dbtest.WriteTestFile(t, filepath.Join(root, "2026", "10", "01", "rollout-2026-10-01T10-00-00-"+id+".jsonl"), []byte(body))
	}
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{"UPDATE sessions SET data_version = 268, outcome = 'abandoned'", "UPDATE messages SET source_subtype = '' WHERE source_subtype = 'local_command'", "PRAGMA user_version = 268"} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolatedWithArchiveContent(ctx, path, config.ArchiveContentFull))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync())
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 1, stats.Skipped)
	for id, want := range map[string]string{shell: "completed", plain: "abandoned"} {
		session, err := database.GetSessionFull(ctx, "codex:"+id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, want, session.Outcome, id)
	}
}

func TestLocalCommandUpgradeReparsesInPlace(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(253))
	ctx := t.Context()
	root := t.TempDir()
	for id, content := range map[string]string{"exit": "<command-name>/exit</command-name><command-message>exit</command-message>", "shell": "<bash-input>git status</bash-input>", "plain": "Hello"} {
		line := fmt.Sprintf(`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":%q}}`, content)
		dbtest.WriteTestFile(t, filepath.Join(root, "project", id+".jsonl"), []byte(line+"\n"))
	}
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, DisableFilesystemProjectDiscovery: true}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{"UPDATE sessions SET data_version = 252", "UPDATE messages SET source_subtype = ''", "PRAGMA user_version = 252"} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolatedWithArchiveContent(ctx, path, config.ArchiveContentFull))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	assert.Equal(t, 2, stats.Synced)
	assert.Equal(t, 1, stats.Skipped)
	for id, want := range map[string]string{"exit": parser.SourceSubtypeLocalCommand, "shell": parser.SourceSubtypeLocalCommand, "plain": ""} {
		messages, err := database.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, want, messages[0].SourceSubtype, id)
	}
}

func TestArchivedOpenCodeSubagentUsage(t *testing.T) {
	t.Run("in place", func(t *testing.T) { checkArchivedOpenCodeUsage(t, false) })
	t.Run("full rebuild", func(t *testing.T) { checkArchivedOpenCodeUsage(t, true) })
}

func newOpenCodeTaskArchive(t *testing.T) (*archivedb.DB, *sync.Engine, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "opencode.db")
	data, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "opencode", "opencode-task.db"))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, path, data)
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "claude-sonnet-4-5", InputPerMTok: money.Money{Microdollars: 3_000_000}, OutputPerMTok: money.Money{Microdollars: 15_000_000},
	}}))
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}})
	t.Cleanup(engine.Close)
	return database, engine, path
}

func TestOpenCodeTaskReferencesIndependentSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, engine, path := newOpenCodeTaskArchive(t)
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { source.Close() })
	_, err = source.ExecContext(ctx, "UPDATE session SET parent_id = NULL WHERE id = 'ses_child'")
	require.NoError(t, err)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "launcher", Agent: "claude", Project: "notes"}))
	link, err := database.SetSessionExternalParent(ctx, "opencode:ses_child", "launcher")
	require.NoError(t, err)
	assert.True(t, link.Applied)
	_, err = source.ExecContext(ctx, "UPDATE session SET time_updated=time_updated+20000 WHERE id='ses_child'")
	require.NoError(t, err)
	require.Positive(t, engine.SyncAll(ctx, nil).Synced)
	msgs, err := database.GetAllMessages(ctx, "opencode:ses_parent")
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "opencode:ses_child", msgs[1].ToolCalls[0].SubagentSessionID)
	usage, err := service.SessionUsageWithSubagents(ctx, database, "opencode:ses_parent", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Zero(t, usage.SubagentCount)
	assert.EqualValues(t, 9000, usage.Cost.Microdollars)
	updated, err := database.LinkSubagentSessionsContext(ctx)
	require.NoError(t, err)
	assert.Zero(t, updated)
	child, err := database.GetSessionFull(ctx, "opencode:ses_child")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, new("launcher"), child.ParentSessionID)
}

func TestOpenCodeForkKeepsLinkWithoutSubagentCost(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before first import", "after first import"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database, engine, path := newOpenCodeTaskArchive(t)
			source, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { source.Close() })
			// Older task metadata names only the child. Copy it along with the conversation.
			_, err = source.ExecContext(ctx, `
				INSERT INTO session SELECT 'ses_fork', project_id, NULL, 'Fork', directory, time_created+10000, time_updated+10000 FROM session WHERE id='ses_parent';
				INSERT INTO message SELECT 'f'||id, 'ses_fork', time_created, time_updated, data FROM message WHERE session_id='ses_parent';
				INSERT INTO part SELECT 'f'||id, 'f'||message_id, 'ses_fork', time_created, time_updated, data FROM part WHERE session_id='ses_parent'`)
			require.NoError(t, err)
			if when == "after first import" {
				require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)
			}
			_, err = source.ExecContext(ctx, `
				DELETE FROM part WHERE id='m02p1';
				UPDATE session SET time_updated=time_updated+20000 WHERE id='ses_parent'`)
			require.NoError(t, err)
			engine.SyncAll(ctx, nil)
			for _, id := range []string{"opencode:ses_parent", "opencode:ses_fork"} {
				msgs, err := database.GetAllMessages(ctx, id)
				require.NoError(t, err)
				require.Len(t, msgs, 4)
				usage, err := service.SessionUsageWithSubagents(ctx, database, id, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				if id == "opencode:ses_parent" {
					assert.Empty(t, msgs[1].ToolCalls)
					assert.Equal(t, 1, usage.SubagentCount)
					assert.EqualValues(t, 909000, usage.Cost.Microdollars)
				} else {
					require.Len(t, msgs[1].ToolCalls, 1)
					assert.Equal(t, "opencode:ses_child", msgs[1].ToolCalls[0].SubagentSessionID)
					assert.Zero(t, usage.SubagentCount)
					assert.EqualValues(t, 9000, usage.Cost.Microdollars)
				}
			}
		})
	}
}

func checkArchivedOpenCodeUsage(t *testing.T, rebuild bool) {
	t.Helper()
	ctx := t.Context()
	database, engine, path := newOpenCodeTaskArchive(t)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	require.NoError(t, os.Remove(path))

	// Older imports retained the parent ID but neither the type nor the task link.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM pg_sync_state WHERE key = 'opencode_subagent_repair_v1';
			UPDATE tool_calls SET subagent_session_id = NULL;
			UPDATE sessions SET relationship_type = '', parser_relationship_type = '',
				friction_rules_version = 'current',
				local_modified_at = '2020-01-01T00:00:00.000Z' WHERE id = 'opencode:ses_child'`)
		return err
	}))
	if rebuild {
		stats := engine.ResyncAll(ctx, nil)
		require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
	} else {
		_, err := database.AssignSessionProject(ctx, "opencode:ses_parent", "billing")
		require.NoError(t, err)
		updated, err := database.LinkSubagentSessionsContext(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, updated)
	}
	child, err := database.GetSessionFull(ctx, "opencode:ses_child")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Empty(t, child.FrictionRulesVersion)
	if !rebuild {
		assert.Equal(t, "billing", child.Project)
	}
	if assert.NotNil(t, child.LocalModifiedAt) {
		assert.Greater(t, *child.LocalModifiedAt, "2020-01-01T00:00:00.000Z")
	}
	usage, err := service.SessionUsageWithSubagents(ctx, database, "opencode:ses_parent", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 1, usage.SubagentCount)
	assert.EqualValues(t, 909000, usage.Cost.Microdollars)
}

func TestClaudeBackgroundForkUpgradeRestoresSharedOpening(t *testing.T) {
	const version = 258
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	const twin = "c0000000-0000-4000-8000-000000000244"
	const forkA = "c0000000-0000-4000-8000-00000000a244"
	const forkB = "c0000000-0000-4000-8000-00000000b244"
	entry := func(kind, uuid, parent, session, text string) string {
		parentJSON := "null"
		if parent != "" {
			parentJSON = `"` + parent + `"`
		}
		message := `{"role":"user","content":"` + text + `"}`
		if kind == "assistant" {
			message = `{"role":"assistant","id":"msg_` + uuid + `","content":[{"type":"text","text":"` + text + `"}],"usage":{"input_tokens":10,"output_tokens":5}}`
		}
		return `{"type":"` + kind + `","uuid":"` + uuid + `","parentUuid":` + parentJSON +
			`,"timestamp":"2026-12-01T10:00:00Z","sessionId":"` + session + `","sessionKind":"bg","message":` + message + "}\n"
	}
	// forkA holds the shared opening plus a uuid-bearing record that makes no
	// message, so it is the same content as its twin.
	headOnly := func(id string) string {
		return entry("user", "u1", "", id, "first question") + entry("assistant", "a1", "u1", id, "first answer") +
			`{"type":"system","uuid":"s1","parentUuid":"a1","timestamp":"2026-12-01T10:00:00Z","sessionId":"` + id + `","sessionKind":"bg","subtype":"informational","content":"note"}` + "\n"
	}
	forkAPath := filepath.Join(root, "project", forkA+".jsonl")
	twinPath := filepath.Join(root, "project", twin+".jsonl")
	dbtest.WriteTestFile(t, forkAPath, []byte(headOnly(forkA)))
	dbtest.WriteTestFile(t, twinPath, []byte(headOnly(twin)))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	require.Empty(t, database.GetSessionFilePath(ctx, forkA), "the larger twin trims to nothing and stores no session")

	// Model the archive the previous parser wrote when forkA's sibling had
	// its own turns: forkA still has no session and its file stays in the skip
	// cache. Replace the twin with that sibling.
	require.NoError(t, os.Remove(twinPath))
	forkB1 := entry("user", "u1", "", forkB, "first question") + entry("assistant", "a1", "u1", forkB, "first answer") +
		entry("user", "u-b", "a1", forkB, "question b") + entry("assistant", "a-b", "u-b", forkB, "answer b")
	dbtest.WriteTestFile(t, filepath.Join(root, "project", forkB+".jsonl"), []byte(forkB1))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{"DELETE FROM messages WHERE session_id=?", "DELETE FROM sessions WHERE id=?"} {
			if _, err := tx.ExecContext(ctx, stmt, twin); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version-1))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync(), "Claude upgrade must reparse in place")
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

	// The smaller stem keeps the shared opening; forkB trims against it.
	var first string
	require.NoError(t, database.Reader().QueryRow(ctx,
		"SELECT content FROM messages WHERE session_id=? ORDER BY ordinal LIMIT 1", forkA).Scan(&first))
	assert.Equal(t, "first question", first)
}

func TestPromptImageUpgradeReparsesInPlace(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(261))
	ctx := t.Context()
	root := t.TempDir()
	const chat = "tmp/project/chats/session-2026-12-21T12-00-images.json"
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "gemini", chat))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, filepath.Join(root, chat), body)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	const id = "gemini:image-session"
	before, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM messages WHERE role='user'; UPDATE sessions SET data_version=260; PRAGMA user_version=260")
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	needsSync, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.True(t, needsSync)
	assert.False(t, fullRebuild)
	engine = sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after, err := reopened.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.Equal(t, "[image]", after[0].Content)
	assert.Equal(t, before[1].Content, after[1].Content)
}

func TestPiProviderErrorUpgradeAndRetry(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	source := filepath.Join(root, "encoded-cwd", "session-provider-error.jsonl")
	corpus, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "pi", "encoded-cwd", "session-provider-error.jsonl"))
	require.NoError(t, err)
	lines := bytes.SplitAfterN(corpus, []byte("\n"), 5)
	require.Len(t, lines, 5)
	dbtest.WriteTestFile(t, source, bytes.Join(lines[:3], nil))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	const id = "pi:provider-error"
	msgs, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	msgs[1].Content = "Looks safe, but"
	msgs[1].ContentLength = len(msgs[1].Content)
	require.NoError(t, database.ReplaceSessionMessages(ctx, id, msgs))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version=263, outcome='completed'; PRAGMA user_version=263")
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	check := func(outcome string, count int) {
		t.Helper()
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		session, err := database.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, outcome, session.Outcome)
		msgs, err := database.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, msgs, count)
		assert.Equal(t, "API Error: Provider unavailable\nLooks safe, but", msgs[1].Content)
	}
	check("errored", 2)
	dbtest.WriteTestFile(t, source, bytes.Join(lines[:4], nil))
	check("completed", 3)
}

func TestHermesCompactedMessagesUpgrade(t *testing.T) {
	t.Cleanup(db.EmptyDataVersionScopesAfterForTest(285))
	ctx := t.Context()
	hermesRoot, claudeRoot := t.TempDir(), t.TempDir()
	sessionsDir := filepath.Join(hermesRoot, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	stateDB := filepath.Join(hermesRoot, "state.db")

	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			model TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			message_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			timestamp REAL NOT NULL,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT,
			active INTEGER NOT NULL DEFAULT 1,
			compacted INTEGER NOT NULL DEFAULT 0,
			display_order INTEGER,
			display_metadata TEXT
		);
		INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
		VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, 1778767210.0, 2);
		INSERT INTO messages (session_id, role, content, timestamp, active, compacted, display_order) VALUES
			('compacted', 'user', 'pre-compaction prompt', 1778767201.0, 0, 1, 1),
			('compacted', 'user', 'rolled back prompt', 1778767202.0, 0, 0, 2),
			('compacted', 'user', '[CONTEXT COMPACTION — REFERENCE ONLY] summary', 1778767203.0, 1, 0, 3),
			('compacted', 'user', 'post-compaction prompt', 1778767204.0, 1, 0, 4);
	`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	const plain = "c0000000-0000-4000-8000-000000000285"
	dbtest.WriteTestFile(t, filepath.Join(claudeRoot, "project", plain+".jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-10-08T12:00:00Z", "Hello", plain).String()))

	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{
		Machine: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {sessionsDir},
			parser.AgentClaude: {claudeRoot},
		},
	}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	engine.Close()

	const hermesID = "hermes:compacted"
	beforePath := database.GetSessionFilePath(ctx, hermesID)
	// Simulate pre-285 stored state where compacted messages were omitted.
	msgs, err := database.GetAllMessages(ctx, hermesID)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.NoError(t, database.ReplaceSessionMessages(ctx, hermesID, msgs[1:]))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version=284; PRAGMA user_version=284")
		return err
	}))

	path := database.Path()
	require.NoError(t, database.Close())
	database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, plain))
	assert.Equal(t, 284, database.GetSessionDataVersion(ctx, hermesID))

	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	assert.Equal(t, beforePath, database.GetSessionFilePath(ctx, hermesID))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, hermesID))
	restored, err := database.GetAllMessages(ctx, hermesID)
	require.NoError(t, err)
	require.Len(t, restored, 3)
	assert.Equal(t, "pre-compaction prompt", restored[0].Content)
	assert.True(t, restored[1].IsCompactBoundary)
	assert.Equal(t, "post-compaction prompt", restored[2].Content)
}

func TestUpgradeFrom137AcrossAllParserScopes(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "PRAGMA user_version=137")
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	upgraded, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	require.NoError(t, upgraded.Close())
}
