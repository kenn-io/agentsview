package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func TestCopilotJournalRotationPreservesPreRotationHistoryOnSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	copilotDir := t.TempDir()
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCopilot: {copilotDir},
		},
		Machine: "local",
	})

	sessDir := filepath.Join(copilotDir, "session-state", "rot-sync-1")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	eventsPath := filepath.Join(sessDir, "events.jsonl")

	preRotation := "" +
		`{"type":"session.start","timestamp":"2026-09-02T10:00:00Z","data":{"sessionId":"rot-sync-1","context":{"cwd":"/workspace/copilot-app"}}}` + "\n" +
		`{"type":"user.message","timestamp":"2026-09-02T10:00:01Z","data":{"content":"Build feature A"}}` + "\n" +
		`{"type":"assistant.message","timestamp":"2026-09-02T10:00:02Z","data":{"content":"Feature A done.","model":"gpt-5","outputTokens":120}}` + "\n"
	require.NoError(t, os.WriteFile(eventsPath, []byte(preRotation), 0o644))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	const sessionID = "copilot:rot-sync-1"
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 2)

	// Simulate Copilot CLI rotating events.jsonl -> events.1.jsonl and writing
	// a new events.jsonl starting with session.journal_link, checkpoint copies,
	// and a new turn.
	require.NoError(t, os.Rename(eventsPath, filepath.Join(sessDir, "events.1.jsonl")))
	postRotation := "" +
		`{"type":"session.journal_link","timestamp":"2026-09-02T10:10:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"rot-sync-1","version":1}}` + "\n" +
		`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-02T10:00:00Z","data":{"sessionId":"rot-sync-1","context":{"cwd":"/workspace/copilot-app"}}}` + "\n" +
		`{"type":"assistant.message","checkpoint":true,"timestamp":"2026-09-02T10:00:02Z","data":{"content":"Feature A done.","model":"gpt-5","outputTokens":120}}` + "\n" +
		`{"type":"user.message","timestamp":"2026-09-02T10:10:01Z","data":{"content":"Now build feature B"}}` + "\n" +
		`{"type":"assistant.message","timestamp":"2026-09-02T10:10:02Z","data":{"content":"Feature B done.","model":"gpt-5","outputTokens":180}}` + "\n"
	require.NoError(t, os.WriteFile(eventsPath, []byte(postRotation), 0o644))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after := syncenv.FetchMessages(t, database, sessionID)
	got := make([]string, len(after))
	for i, m := range after {
		got[i] = m.Content
	}
	assert.Equal(t, []string{
		"Build feature A",
		"Feature A done.",
		"Now build feature B",
		"Feature B done.",
	}, got)

	usage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 300, usage.TotalOutputTokens)

	// If Copilot later prunes events.1.jsonl, keep the archived session as-is
	// across repeated syncs rather than overwriting complete history or
	// inflating usage totals.
	require.NoError(t, os.Remove(filepath.Join(sessDir, "events.1.jsonl")))
	for range 3 {
		engine.SyncAll(ctx, nil)
	}
	afterPrune := syncenv.FetchMessages(t, database, sessionID)
	gotPruned := make([]string, len(afterPrune))
	for i, m := range afterPrune {
		gotPruned[i] = m.Content
	}
	assert.Equal(t, []string{
		"Build feature A",
		"Feature A done.",
		"Now build feature B",
		"Feature B done.",
	}, gotPruned)
	usageAfterPrune, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usageAfterPrune)
	assert.Equal(t, 300, usageAfterPrune.TotalOutputTokens)
}

func TestCopilotIncompleteJournalPreservesArchivedSessionAsIs(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCopilot: {copilotDir},
				},
				Machine: "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "rot-full-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			eventsPath := filepath.Join(sessDir, "events.jsonl")

			initial := "" +
				`{"type":"session.start","id":"e0","timestamp":"2026-09-02T10:00:00Z","data":{"sessionId":"rot-full-1","context":{"cwd":"/workspace/app"}}}` + "\n" +
				`{"type":"user.message","id":"e1","timestamp":"2026-09-02T10:00:01Z","data":{"content":"Turn one"}}` + "\n" +
				`{"type":"assistant.message","id":"e2","timestamp":"2026-09-02T10:00:02Z","data":{"content":"Reply one","model":"gpt-5","outputTokens":100}}` + "\n" +
				`{"type":"session.usage_record","id":"e3","timestamp":"2026-09-02T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":8000,"outputTokens":100,"cacheReadTokens":500}}}` + "\n" +
				`{"type":"user.message","id":"e4","timestamp":"2026-09-02T10:01:01Z","data":{"content":"Turn two"}}` + "\n" +
				`{"type":"assistant.message","id":"e5","timestamp":"2026-09-02T10:01:02Z","data":{"content":"Reply two","model":"gpt-5","outputTokens":150}}` + "\n" +
				`{"type":"session.usage_record","id":"e6","timestamp":"2026-09-02T10:01:02Z","data":{"usage":{"model":"gpt-5","inputTokens":4000,"outputTokens":150}}}` + "\n" +
				`{"type":"subagent.started","id":"e7","agentId":"sub-1","timestamp":"2026-09-02T10:02:00Z","data":{"toolCallId":"call-sub","agentDisplayName":"worker","model":"gpt-5"}}` + "\n" +
				`{"type":"user.message","id":"e8","agentId":"sub-1","timestamp":"2026-09-02T10:02:01Z","data":{"content":"Child turn one"}}` + "\n" +
				`{"type":"assistant.message","id":"e9","agentId":"sub-1","timestamp":"2026-09-02T10:02:02Z","data":{"content":"Child reply one","model":"gpt-5","outputTokens":50}}` + "\n"
			require.NoError(t, os.WriteFile(eventsPath, []byte(initial), 0o644))
			require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

			// Rotate with a missing predecessor file and run multiple syncs.
			// Both parent and subagent must stay preserved as-is without losing
			// archived messages, usage events, or peak context, and without
			// inflating output totals across repeated reparses.
			postMissing := "" +
				`{"type":"session.journal_link","id":"j1","timestamp":"2026-09-02T10:10:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"rot-full-1","version":1}}` + "\n" +
				`{"type":"session.start","id":"e0","checkpoint":true,"timestamp":"2026-09-02T10:00:00Z","data":{"sessionId":"rot-full-1","context":{"cwd":"/workspace/app"}}}` + "\n" +
				`{"type":"assistant.message","id":"e2","checkpoint":true,"timestamp":"2026-09-02T10:00:02Z","data":{"content":"Reply one","model":"gpt-5","outputTokens":100}}` + "\n" +
				`{"type":"subagent.started","id":"e7","checkpoint":true,"agentId":"sub-1","timestamp":"2026-09-02T10:02:00Z","data":{"toolCallId":"call-sub","agentDisplayName":"worker","model":"gpt-5"}}` + "\n" +
				`{"type":"assistant.message","id":"e14","agentId":"sub-1","timestamp":"2026-09-02T10:10:06Z","data":{"content":"Child reply two","model":"gpt-5","outputTokens":70}}` + "\n"
			require.NoError(t, os.WriteFile(eventsPath, []byte(postMissing), 0o644))
			for range 3 {
				engine.SyncAll(ctx, nil)
			}

			const parentID = "copilot:rot-full-1"
			const childID = "copilot:rot-full-1:subagent:sub-1"

			parentSess, err := database.GetSessionFull(ctx, parentID)
			require.NoError(t, err)
			require.NotNil(t, parentSess)
			assert.Equal(t, 250, parentSess.TotalOutputTokens, "archived total (100 + 150) must stay stable across repeated syncs")
			assert.True(t, parentSess.HasPeakContextTokens)
			assert.Equal(t, 8000, parentSess.PeakContextTokens)

			usageEvents, err := database.GetUsageEvents(ctx, parentID)
			require.NoError(t, err)
			require.Len(t, usageEvents, 2, "archived usage_events must stay intact")
			assert.Equal(t, 100, usageEvents[0].OutputTokens)
			assert.Equal(t, 150, usageEvents[1].OutputTokens)

			parentMsgs := syncenv.FetchMessages(t, database, parentID)
			childMsgs := syncenv.FetchMessages(t, database, childID)
			childSess, err := database.GetSessionFull(ctx, childID)
			require.NoError(t, err)
			require.NotNil(t, childSess)
			assert.Equal(t, 120, childSess.TotalOutputTokens, "continuing child must append new turn (50 + 70) once and stay stable across repeated syncs")
			if policy == config.ArchiveContentFull {
				assert.Len(t, parentMsgs, 4)
				assert.Len(t, childMsgs, 3)
				assert.Equal(t, "Child reply two", childMsgs[2].Content)
			} else {
				assert.Len(t, parentMsgs, 2)
				assert.Len(t, childMsgs, 2)
			}

			// A Copilot-only full rebuild when the source is preserved must
			// succeed (not abort) and keep the archived session intact.
			if policy == config.ArchiveContentFull {
				rebuild := engine.ResyncAll(ctx, nil)
				assert.False(t, rebuild.Aborted, "Copilot-only rebuild with preserved incomplete journal must not abort")
				assert.Len(t, syncenv.FetchMessages(t, database, parentID), 4)
				assert.Len(t, syncenv.FetchMessages(t, database, childID), 3)
			}
		})
	}
}

func TestCopilotSyncAllSinceDetectsRotatedPredecessorEdit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	copilotDir := t.TempDir()
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCopilot: {copilotDir},
		},
		Machine: "local",
	})

	sessDir := filepath.Join(copilotDir, "session-state", "rot-since-1")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	eventsPath := filepath.Join(sessDir, "events.jsonl")
	seg1Path := filepath.Join(sessDir, "events.1.jsonl")

	require.NoError(t, os.WriteFile(seg1Path, []byte(
		`{"type":"session.start","timestamp":"2026-09-02T10:00:00Z","data":{"sessionId":"rot-since-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-02T10:00:01Z","data":{"content":"Original turn"}}`+"\n"), 0o644))
	require.NoError(t, os.WriteFile(eventsPath, []byte(
		`{"type":"session.journal_link","timestamp":"2026-09-02T10:10:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"rot-since-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-02T10:10:01Z","data":{"content":"Later turn"}}`+"\n"), 0o644))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Place cutoff in the future so root, session dir, and events.jsonl all
	// stay older than cutoff, then advance ONLY events.1.jsonl past cutoff.
	cutoff := time.Now().Add(30 * time.Second)
	f, err := os.OpenFile(seg1Path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"assistant.message","timestamp":"2026-09-02T10:00:02Z","data":{"content":"Restored predecessor reply","model":"gpt-5","outputTokens":25}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	futureTime := time.Now().Add(2 * time.Minute)
	require.NoError(t, os.Chtimes(seg1Path, futureTime, futureTime))

	res := engine.SyncAllSince(ctx, cutoff, nil)
	assert.Equal(t, 1, res.Synced, "SyncAllSince must detect edits to rotated predecessor segments")
	msgs := syncenv.FetchMessages(t, database, "copilot:rot-since-1")
	require.Len(t, msgs, 3)
	assert.Equal(t, "Restored predecessor reply", msgs[1].Content)
}

func TestCopilotIncompleteFirstImportIncludesSubagentsAndUnreadablePredecessor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("first import includes direct subagents when predecessor is missing", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCopilot: {copilotDir},
			},
			Machine: "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "inc-first-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		// Predecessor events.1.jsonl is missing from the start (first import).
		events := strings.Join([]string{
			`{"type":"session.journal_link","timestamp":"2026-09-03T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"inc-first-1","version":1}}`,
			`{"type":"user.message","timestamp":"2026-09-03T10:05:01Z","data":{"content":"Main prompt"}}`,
			`{"type":"assistant.message","timestamp":"2026-09-03T10:05:02Z","data":{"content":"Main reply","model":"gpt-5","outputTokens":30}}`,
			`{"type":"subagent.started","agentId":"sub-1","timestamp":"2026-09-03T10:05:03Z","data":{"toolCallId":"call-sub","agentDisplayName":"worker"}}`,
			`{"type":"user.message","agentId":"sub-1","timestamp":"2026-09-03T10:05:04Z","data":{"content":"Child prompt"}}`,
			`{"type":"assistant.message","agentId":"sub-1","timestamp":"2026-09-03T10:05:05Z","data":{"content":"Child reply","model":"gpt-5","outputTokens":20}}`,
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(eventsPath, []byte(events), 0o644))

		stats := engine.SyncAll(ctx, nil)
		assert.Equal(t, 2, stats.Synced, "first import must write both root and subagent")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1"), 2)
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-1"), 2)

		// An older pre-truncation subagent (StartedAt <= root.EndedAt) must
		// stay skipped, while a genuinely new post-truncation live subagent
		// (StartedAt > root.EndedAt) is archived cleanly.
		eventsWithSubagents := events + strings.Join([]string{
			`{"type":"subagent.started","agentId":"sub-old","timestamp":"2026-09-03T10:05:00Z","data":{"toolCallId":"call-old","agentDisplayName":"old"}}`,
			`{"type":"user.message","agentId":"sub-old","timestamp":"2026-09-03T10:05:01Z","data":{"content":"Old prompt"}}`,
			`{"type":"subagent.started","agentId":"sub-2","parentAgentId":"sub-1","timestamp":"2026-09-03T10:06:00Z","data":{"toolCallId":"call-sub-2","agentDisplayName":"nested"}}`,
			`{"type":"user.message","agentId":"sub-2","timestamp":"2026-09-03T10:06:01Z","data":{"content":"Nested prompt"}}`,
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(eventsPath, []byte(eventsWithSubagents), 0o644))
		engine.SyncAll(ctx, nil)
		require.NoError(t, engine.SyncSingleSessionContext(ctx, "copilot:inc-first-1"))
		assert.Empty(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-old"),
			"pre-truncation unarchived subagent must remain skipped beneath archived root")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-2"), 1,
			"brand-new post-truncation live subagent must be archived")
	})

	t.Run("unreadable linked predecessor preserves archive and recovers when readable", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file read permissions")
		}
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCopilot: {copilotDir},
			},
			Machine: "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "unreadable-pred-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1Path := filepath.Join(sessDir, "events.1.jsonl")
		eventsPath := filepath.Join(sessDir, "events.jsonl")

		require.NoError(t, os.WriteFile(seg1Path, []byte(
			`{"type":"session.start","timestamp":"2026-09-04T10:00:00Z","data":{"sessionId":"unreadable-pred-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-04T10:00:01Z","data":{"content":"Early turn"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-04T10:00:02Z","data":{"content":"Early reply","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(eventsPath, []byte(
			`{"type":"session.journal_link","timestamp":"2026-09-04T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"unreadable-pred-1","version":1}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-04T10:05:01Z","data":{"content":"Later turn"}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		require.Len(t, syncenv.FetchMessages(t, database, "copilot:unreadable-pred-1"), 3)

		// Make the older linked predecessor unreadable; sync and rebuild must
		// succeed by preserving archived history rather than failing/aborting.
		require.NoError(t, os.Chmod(seg1Path, 0o000))
		t.Cleanup(func() { _ = os.Chmod(seg1Path, 0o644) })

		stats := engine.SyncAll(ctx, nil)
		assert.Zero(t, stats.Failed, "unreadable older predecessor must not fail sync")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:unreadable-pred-1"), 3)

		rebuild := engine.ResyncAll(ctx, nil)
		assert.False(t, rebuild.Aborted, "Copilot-only rebuild with unreadable older predecessor must not abort")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:unreadable-pred-1"), 3)

		// Restore readability and append a new turn to events.1.jsonl; next sync recovers it.
		require.NoError(t, os.Chmod(seg1Path, 0o644))
		f, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(`{"type":"assistant.message","timestamp":"2026-09-04T10:05:02Z","data":{"content":"Later reply","model":"gpt-5","outputTokens":25}}` + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		recovered := engine.SyncAll(ctx, nil)
		assert.Equal(t, 1, recovered.Synced)
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:unreadable-pred-1"), 4)
	})
}

func TestCopilotLiveSessionAppendsAfterPredecessorDeletedAndOver64Rotations(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run("deleted_predecessor/"+string(policy), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCopilot: {copilotDir},
				},
				Machine: "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "live-del-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1Path := filepath.Join(sessDir, "events.1.jsonl")
			eventsPath := filepath.Join(sessDir, "events.jsonl")

			require.NoError(t, os.WriteFile(seg1Path, []byte(""+
				`{"type":"session.start","id":"e0","timestamp":"2026-09-05T10:00:00Z","data":{"sessionId":"live-del-1","context":{"cwd":"/workspace/app"}}}`+"\n"+
				`{"type":"user.message","id":"e1","timestamp":"2026-09-05T10:00:01Z","data":{"content":"Turn one"}}`+"\n"+
				`{"type":"assistant.message","id":"e2","timestamp":"2026-09-05T10:00:02Z","data":{"content":"Reply one","model":"gpt-5","outputTokens":100}}`+"\n"+
				`{"type":"session.usage_record","id":"e3","timestamp":"2026-09-05T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":9000,"outputTokens":100}}}`+"\n"), 0o644))
			require.NoError(t, os.WriteFile(eventsPath, []byte(""+
				`{"type":"session.journal_link","id":"j1","timestamp":"2026-09-05T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"live-del-1","version":1}}`+"\n"+
				`{"type":"user.message","id":"e4","timestamp":"2026-09-05T10:05:01Z","data":{"content":"Turn two"}}`+"\n"+
				`{"type":"assistant.message","id":"e5","timestamp":"2026-09-05T10:05:02Z","data":{"content":"Reply two","model":"gpt-5","outputTokens":150}}`+"\n"+
				`{"type":"session.usage_record","id":"e6","timestamp":"2026-09-05T10:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":5000,"outputTokens":150}}}`+"\n"), 0o644))

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			const sessionID = "copilot:live-del-1"

			// Delete older rotated predecessor, then continue the live session
			// by appending Turn three to events.jsonl.
			require.NoError(t, os.Remove(seg1Path))
			f, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString("" +
				`{"type":"user.message","id":"e7","timestamp":"2026-09-05T10:10:01Z","data":{"content":"Turn three"}}` + "\n" +
				`{"type":"assistant.message","id":"e8","timestamp":"2026-09-05T10:10:02Z","data":{"content":"Reply three","model":"gpt-5","outputTokens":200}}` + "\n" +
				`{"type":"session.usage_record","id":"e9","timestamp":"2026-09-05T10:10:02Z","data":{"usage":{"model":"gpt-5","inputTokens":6000,"outputTokens":200}}}` + "\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())

			for range 3 {
				engine.SyncAll(ctx, nil)
			}

			sess, err := database.GetSessionFull(ctx, sessionID)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, 450, sess.TotalOutputTokens, "100 + 150 + 200 without inflation across repeated syncs")
			assert.Equal(t, 9000, sess.PeakContextTokens, "archived peak context must be preserved")
			assert.Equal(t, 6, sess.MessageCount)
			assert.Equal(t, 3, sess.UserMessageCount)

			events, err := database.GetUsageEvents(ctx, sessionID)
			require.NoError(t, err)
			require.Len(t, events, 3, "all three usage events must be stored with distinct dedup keys")

			msgs := syncenv.FetchMessages(t, database, sessionID)
			if policy == config.ArchiveContentFull {
				require.Len(t, msgs, 6)
				assert.Equal(t, "Turn one", msgs[0].Content)
				assert.Equal(t, "Reply three", msgs[5].Content)
			} else {
				require.Len(t, msgs, 3)
				assert.Equal(t, 200, msgs[2].OutputTokens)
			}
		})
	}

	t.Run("over_64_rotated_files", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCopilot: {copilotDir},
			},
			Machine: "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "live-66")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		baseTime := time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)

		// First sync at 60 rotations (complete chain).
		writeSegment := func(idx int, prev string, target string) {
			t0 := baseTime.Add(time.Duration(idx) * time.Minute)
			var sb strings.Builder
			if prev != "" {
				fmt.Fprintf(&sb, `{"type":"session.journal_link","timestamp":"%s","data":{"previousFile":"%s","sessionId":"live-66","version":1}}`+"\n",
					t0.Format(time.RFC3339), prev)
			} else {
				fmt.Fprintf(&sb, `{"type":"session.start","timestamp":"%s","data":{"sessionId":"live-66","context":{"cwd":"/workspace/app"}}}`+"\n",
					t0.Format(time.RFC3339))
			}
			fmt.Fprintf(&sb, `{"type":"user.message","timestamp":"%s","data":{"content":"Prompt %d"}}`+"\n",
				t0.Add(time.Second).Format(time.RFC3339), idx)
			fmt.Fprintf(&sb, `{"type":"assistant.message","timestamp":"%s","data":{"content":"Reply %d","model":"gpt-5","outputTokens":10}}`+"\n",
				t0.Add(2*time.Second).Format(time.RFC3339), idx)
			require.NoError(t, os.WriteFile(target, []byte(sb.String()), 0o644))
		}

		for i := 1; i <= 59; i++ {
			prev := ""
			if i > 1 {
				prev = fmt.Sprintf("events.%d.jsonl", i-1)
			}
			writeSegment(i, prev, filepath.Join(sessDir, fmt.Sprintf("events.%d.jsonl", i)))
		}
		writeSegment(60, "events.59.jsonl", eventsPath)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		require.Len(t, syncenv.FetchMessages(t, database, "copilot:live-66"), 120)

		// Rotate past 64 files (66 segments total) and verify new turns append
		// instead of freezing the session.
		for i := 60; i <= 65; i++ {
			writeSegment(i, fmt.Sprintf("events.%d.jsonl", i-1), filepath.Join(sessDir, fmt.Sprintf("events.%d.jsonl", i)))
		}
		writeSegment(66, "events.65.jsonl", eventsPath)
		for range 2 {
			engine.SyncAll(ctx, nil)
		}

		msgs := syncenv.FetchMessages(t, database, "copilot:live-66")
		require.Len(t, msgs, 132, "all 66 turns (132 messages) must be archived beyond the 64-file chain cap")
		assert.Equal(t, "Prompt 1", msgs[0].Content)
		assert.Equal(t, "Reply 66", msgs[len(msgs)-1].Content)

		sess, err := database.GetSessionFull(ctx, "copilot:live-66")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 660, sess.TotalOutputTokens)
	})
}

func TestCopilotTornPredecessorAndMetadataOnlyRebuild(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			copilotDir := t.TempDir()

			// Create session-store.db with parent (10) + child (50) usage rows.
			storePath := filepath.Join(copilotDir, "session-store.db")
			storeDB, err := sql.Open("sqlite3", storePath)
			require.NoError(t, err)
			_, err = storeDB.ExecContext(ctx, `
				CREATE TABLE sessions (id TEXT PRIMARY KEY);
				CREATE TABLE assistant_usage_events (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					session_id TEXT NOT NULL,
					model TEXT NOT NULL,
					input_tokens INTEGER,
					output_tokens INTEGER,
					cache_read_tokens INTEGER,
					cache_write_tokens INTEGER,
					reasoning_tokens INTEGER,
					created_at TEXT,
					agent_id TEXT,
					total_nano_aiu INTEGER
				);
				INSERT INTO sessions VALUES ('torn-1'), ('torn-sub-1'), ('meta-1');
				INSERT INTO assistant_usage_events (session_id, model, output_tokens, created_at, agent_id)
				VALUES
					('torn-sub-1', 'gpt-5', 10, '2026-09-07T10:00:02Z', ''),
					('torn-sub-1', 'gpt-5', 50, '2026-09-07T10:01:02Z', 'sub-1');`)
			require.NoError(t, err)
			require.NoError(t, storeDB.Close())

			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCopilot: {copilotDir},
				},
				Machine: "local",
			})

			// 1) Torn predecessor erasing a saved 100-token reply.
			tornDir := filepath.Join(copilotDir, "session-state", "torn-1")
			require.NoError(t, os.MkdirAll(tornDir, 0o755))
			tornSeg1 := filepath.Join(tornDir, "events.1.jsonl")
			tornHead := filepath.Join(tornDir, "events.jsonl")
			require.NoError(t, os.WriteFile(tornSeg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"torn-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-07T10:00:01Z","data":{"content":"Prompt 1"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-07T10:00:02Z","data":{"content":"Saved 100-token reply","model":"gpt-5","outputTokens":100}}`+"\n"), 0o644))
			require.NoError(t, os.WriteFile(tornHead, []byte(""+
				`{"type":"session.journal_link","timestamp":"2026-09-07T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"torn-1","version":1}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-07T10:05:01Z","data":{"content":"Prompt 2"}}`+"\n"), 0o644))

			// 2) Session with subagent whose launch will be torn.
			subDir := filepath.Join(copilotDir, "session-state", "torn-sub-1")
			require.NoError(t, os.MkdirAll(subDir, 0o755))
			subSeg1 := filepath.Join(subDir, "events.1.jsonl")
			subHead := filepath.Join(subDir, "events.jsonl")
			require.NoError(t, os.WriteFile(subSeg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"torn-sub-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-07T10:00:01Z","data":{"content":"Parent prompt"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-07T10:00:02Z","data":{"content":"Parent reply","model":"gpt-5","outputTokens":10}}`+"\n"+
				`{"type":"subagent.started","agentId":"sub-1","timestamp":"2026-09-07T10:01:00Z","data":{"toolCallId":"call-1","agentDisplayName":"worker"}}`+"\n"+
				`{"type":"user.message","agentId":"sub-1","timestamp":"2026-09-07T10:01:01Z","data":{"content":"Child prompt"}}`+"\n"+
				`{"type":"assistant.message","agentId":"sub-1","timestamp":"2026-09-07T10:01:02Z","data":{"content":"Child reply","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
			require.NoError(t, os.WriteFile(subHead, []byte(""+
				`{"type":"session.journal_link","timestamp":"2026-09-07T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"torn-sub-1","version":1}}`+"\n"+
				`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"torn-sub-1"}}`+"\n"), 0o644))

			// 3) Session that will later have only a metadata-only replay head.
			metaDir := filepath.Join(copilotDir, "session-state", "meta-1")
			require.NoError(t, os.MkdirAll(metaDir, 0o755))
			metaHead := filepath.Join(metaDir, "events.jsonl")
			require.NoError(t, os.WriteFile(metaHead, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"meta-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-07T10:00:01Z","data":{"content":"Original"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-07T10:00:02Z","data":{"content":"Saved answer","model":"gpt-5","outputTokens":80}}`+"\n"), 0o644))

			require.Equal(t, 4, engine.SyncAll(ctx, nil).Synced)

			// Tear torn-1's predecessor (valid start + truncated reply line).
			require.NoError(t, os.WriteFile(tornSeg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"torn-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-07T10:00:01Z","data":{"content":"Prompt 1"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-07T10:00:02Z","data":{"content":"Saved`+"\n"), 0o644))

			// Tear torn-sub-1's subagent.started line (and drop child messages).
			require.NoError(t, os.WriteFile(subSeg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"torn-sub-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-07T10:00:01Z","data":{"content":"Parent prompt"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-07T10:00:02Z","data":{"content":"Parent reply","model":"gpt-5","outputTokens":10}}`+"\n"+
				`{"type":"subagent.started","agentId":"sub-1","timestamp":"2026-09-07T10:01:00Z","data":`+"\n"), 0o644))

			// Replace meta-1 with metadata-only replay head and missing predecessor.
			require.NoError(t, os.WriteFile(metaHead, []byte(""+
				`{"type":"session.journal_link","timestamp":"2026-09-07T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"meta-1","version":1}}`+"\n"+
				`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-07T10:00:00Z","data":{"sessionId":"meta-1"}}`+"\n"), 0o644))

			engine.SyncAll(ctx, nil)

			// Verify torn-1 kept its 100-token reply.
			tornSess, err := database.GetSessionFull(ctx, "copilot:torn-1")
			require.NoError(t, err)
			require.NotNil(t, tornSess)
			assert.Equal(t, 100, tornSess.TotalOutputTokens)
			if policy == config.ArchiveContentFull {
				assert.Len(t, syncenv.FetchMessages(t, database, "copilot:torn-1"), 3)
			}

			// Verify torn-sub-1 parent stayed at 10 and child stayed at 50 (combined 60, never 110).
			parentSess, err := database.GetSessionFull(ctx, "copilot:torn-sub-1")
			require.NoError(t, err)
			require.NotNil(t, parentSess)
			childSess, err := database.GetSessionFull(ctx, "copilot:torn-sub-1:subagent:sub-1")
			require.NoError(t, err)
			require.NotNil(t, childSess)
			assert.Equal(t, 10, parentSess.TotalOutputTokens)
			assert.Equal(t, 50, childSess.TotalOutputTokens)

			// Verify Copilot-only rebuild with ONLY metadata-only replay head does NOT abort!
			require.NoError(t, os.RemoveAll(tornDir))
			require.NoError(t, os.RemoveAll(subDir))
			rebuild := engine.ResyncAll(ctx, nil)
			assert.False(t, rebuild.Aborted, "Copilot-only rebuild with metadata-only replay head must not abort")
			metaSess, err := database.GetSessionFull(ctx, "copilot:meta-1")
			require.NoError(t, err)
			require.NotNil(t, metaSess)
			assert.Equal(t, 80, metaSess.TotalOutputTokens)
		})
	}
}

func TestCopilotJournalEmptyJSONObjectPredecessorPreservesHistoryAndPin(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{
		config.ArchiveContentFull,
		config.ArchiveContentUsage,
	} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCopilot: {copilotDir},
				},
				Machine: "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "empty-obj-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-08T10:00:00Z","data":{"sessionId":"empty-obj-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-08T10:00:01Z","data":{"content":"First"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-08T10:00:02Z","data":{"content":"Pinned reply","model":"gpt-5","outputTokens":100}}`+"\n"), 0o644))
			require.NoError(t, os.WriteFile(head, []byte(""+
				`{"type":"session.journal_link","timestamp":"2026-09-08T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"empty-obj-1","version":1}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-08T10:05:01Z","data":{"content":"Second"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-08T10:05:02Z","data":{"content":"Second reply","model":"gpt-5","outputTokens":200}}`+"\n"), 0o644))

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			const sid = "copilot:empty-obj-1"
			var pinnedMsgID int64
			if policy == config.ArchiveContentFull {
				msgs := syncenv.FetchMessages(t, database, sid)
				require.Len(t, msgs, 4)
				pinnedMsgID = msgs[1].ID
				_, err := database.PinMessage(ctx, sid, pinnedMsgID, nil)
				require.NoError(t, err)
			}

			// Replace predecessor with a type-less JSON object "{}" and touch head.
			require.NoError(t, os.WriteFile(seg1, []byte("{}\n"), 0o644))
			later := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(head, later, later))
			engine.SyncAll(ctx, nil)

			sess, err := database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, 300, sess.TotalOutputTokens)
			if policy == config.ArchiveContentFull {
				pins, err := database.ListPinnedMessages(ctx, sid, "")
				require.NoError(t, err)
				require.Len(t, pins, 1)
				assert.Equal(t, pinnedMsgID, pins[0].MessageID)
			}
		})
	}
}

func TestCopilotJournalReceiptThenMessageSyncDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{
		config.ArchiveContentFull,
		config.ArchiveContentUsage,
	} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCopilot: {copilotDir},
				},
				Machine: "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "receipt-split-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-08T10:00:00Z","data":{"sessionId":"receipt-split-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-08T10:00:01Z","data":{"content":"Turn 1"}}`+"\n"+
				`{"type":"session.usage_record","timestamp":"2026-09-08T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":10,"outputTokens":100}}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-08T10:00:03Z","data":{"content":"Reply 1","model":"gpt-5","outputTokens":100}}`+"\n"), 0o644))
			headBase := `{"type":"session.journal_link","timestamp":"2026-09-08T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"receipt-split-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(headBase), 0o644))

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			const sid = "copilot:receipt-split-1"

			// Delete predecessor, write Turn 2 prompt + receipt before its assistant.message.
			require.NoError(t, os.Remove(seg1))
			headReceipt := headBase +
				`{"type":"user.message","timestamp":"2026-09-08T10:05:01Z","data":{"content":"Turn 2"}}` + "\n" +
				`{"type":"session.usage_record","timestamp":"2026-09-08T10:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":20,"outputTokens":200}}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(headReceipt), 0o644))
			engine.SyncAll(ctx, nil)

			sess, err := database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, 300, sess.TotalOutputTokens)

			// Now append the matching assistant.message for Turn 2 and sync + rebuild.
			headWithReply := headReceipt +
				`{"type":"assistant.message","timestamp":"2026-09-08T10:05:03Z","data":{"content":"Reply 2","model":"gpt-5","outputTokens":200}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(headWithReply), 0o644))
			engine.SyncAll(ctx, nil)

			sess, err = database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 300, sess.TotalOutputTokens, "reply arriving after its receipt must not double-count")

			rebuild := engine.ResyncAll(ctx, nil)
			assert.False(t, rebuild.Aborted)
			sess, err = database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 300, sess.TotalOutputTokens, "rebuild must keep 300 tokens")
		})
	}
}

func TestCopilotJournalChildOnlyContinuationAndDelayedSubagentFirstMessage(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{
		config.ArchiveContentFull,
		config.ArchiveContentUsage,
	} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCopilot: {copilotDir},
				},
				Machine: "local",
			})

			// 1) Child-only continuation after parent segment deleted.
			childOnlyDir := filepath.Join(copilotDir, "session-state", "child-cont-1")
			require.NoError(t, os.MkdirAll(childOnlyDir, 0o755))
			coSeg1 := filepath.Join(childOnlyDir, "events.1.jsonl")
			coHead := filepath.Join(childOnlyDir, "events.jsonl")
			require.NoError(t, os.WriteFile(coSeg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-08T10:00:00Z","data":{"sessionId":"child-cont-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-08T10:00:01Z","data":{"content":"Parent"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-08T10:00:02Z","data":{"content":"Parent reply","model":"gpt-5","outputTokens":20}}`+"\n"+
				`{"type":"subagent.started","agentId":"sub-a","timestamp":"2026-09-08T10:00:10Z","data":{"toolCallId":"c1","agentDisplayName":"worker"}}`+"\n"+
				`{"type":"user.message","agentId":"sub-a","timestamp":"2026-09-08T10:00:11Z","data":{"content":"Child 1"}}`+"\n"+
				`{"type":"assistant.message","agentId":"sub-a","timestamp":"2026-09-08T10:00:12Z","data":{"content":"Child reply 1","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
			coLink := `{"type":"session.journal_link","timestamp":"2026-09-08T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"child-cont-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(coHead, []byte(coLink), 0o644))

			// 2) Delayed subagent first message: subagent.started arrives before a parent sync,
			// then child's first reply arrives later.
			delayDir := filepath.Join(copilotDir, "session-state", "delay-sub-1")
			require.NoError(t, os.MkdirAll(delayDir, 0o755))
			dlSeg1 := filepath.Join(delayDir, "events.1.jsonl")
			dlHead := filepath.Join(delayDir, "events.jsonl")
			require.NoError(t, os.WriteFile(dlSeg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-08T11:00:00Z","data":{"sessionId":"delay-sub-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-08T11:00:01Z","data":{"content":"Start"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-08T11:00:02Z","data":{"content":"Ready","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))
			dlLink := `{"type":"session.journal_link","timestamp":"2026-09-08T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"delay-sub-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(dlHead, []byte(dlLink), 0o644))

			require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)

			// Delete both predecessors.
			require.NoError(t, os.Remove(coSeg1))
			require.NoError(t, os.Remove(dlSeg1))

			// Write child-only continuation (no parent messages in head).
			require.NoError(t, os.WriteFile(coHead, []byte(coLink+
				`{"type":"user.message","agentId":"sub-a","timestamp":"2026-09-08T10:06:01Z","data":{"content":"Child 2"}}`+"\n"+
				`{"type":"assistant.message","agentId":"sub-a","timestamp":"2026-09-08T10:06:02Z","data":{"content":"Child reply 2","model":"gpt-5","outputTokens":75}}`+"\n"), 0o644))

			// Write subagent.started at 11:06:00 and a parent message at 11:06:05 (no child messages yet).
			dlStarted := dlLink +
				`{"type":"subagent.started","agentId":"sub-late","timestamp":"2026-09-08T11:06:00Z","data":{"toolCallId":"c2","agentDisplayName":"late-worker"}}` + "\n" +
				`{"type":"user.message","timestamp":"2026-09-08T11:06:04Z","data":{"content":"Parent waiting"}}` + "\n" +
				`{"type":"assistant.message","timestamp":"2026-09-08T11:06:05Z","data":{"content":"Still waiting","model":"gpt-5","outputTokens":15}}` + "\n"
			require.NoError(t, os.WriteFile(dlHead, []byte(dlStarted), 0o644))
			engine.SyncAll(ctx, nil)

			// Child-only continuation must advance archived 50-token child to 125 tokens.
			childSess, err := database.GetSessionFull(ctx, "copilot:child-cont-1:subagent:sub-a")
			require.NoError(t, err)
			require.NotNil(t, childSess)
			assert.Equal(t, 125, childSess.TotalOutputTokens)

			// Now delayed child emits its first reply at 11:06:10 (after parent's 11:06:05 watermark).
			require.NoError(t, os.WriteFile(dlHead, []byte(dlStarted+
				`{"type":"user.message","agentId":"sub-late","timestamp":"2026-09-08T11:06:09Z","data":{"content":"Late work"}}`+"\n"+
				`{"type":"assistant.message","agentId":"sub-late","timestamp":"2026-09-08T11:06:10Z","data":{"content":"Done late","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
			engine.SyncAll(ctx, nil)

			lateChild, err := database.GetSessionFull(ctx, "copilot:delay-sub-1:subagent:sub-late")
			require.NoError(t, err)
			require.NotNil(t, lateChild, "newly launched subagent must archive once its first message arrives")
			assert.Equal(t, 40, lateChild.TotalOutputTokens)

			// Verify rebuild retains both children.
			rebuild := engine.ResyncAll(ctx, nil)
			assert.False(t, rebuild.Aborted)
			lateChild, err = database.GetSessionFull(ctx, "copilot:delay-sub-1:subagent:sub-late")
			require.NoError(t, err)
			require.NotNil(t, lateChild)
			assert.Equal(t, 40, lateChild.TotalOutputTokens)
		})
	}
}

func TestCopilotJournalTruncatedLateShutdownCostAndToolCompletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	copilotDir := t.TempDir()
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCopilot: {copilotDir},
		},
		Machine: "local",
	})

	sessDir := filepath.Join(copilotDir, "session-state", "late-updates-1")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	seg1 := filepath.Join(sessDir, "events.1.jsonl")
	head := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(seg1, []byte(""+
		`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"late-updates-1"}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"Run build"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-08T12:00:02Z","data":{"content":"Running","model":"gpt-5","outputTokens":50,"toolRequests":[{"toolCallId":"call-build","name":"bash","arguments":"{\"cmd\":\"make\"}"}]}}`+"\n"+
		`{"type":"tool.execution_start","timestamp":"2026-09-08T12:00:03Z","data":{"toolCallId":"call-build"}}`+"\n"+
		`{"type":"session.shutdown","timestamp":"2026-09-08T12:00:04Z","data":{"totalNanoAiu":700000000,"modelMetrics":{"gpt-5":{"usage":{"inputTokens":10,"outputTokens":50}}}}}`+"\n"), 0o644))
	link := `{"type":"session.journal_link","timestamp":"2026-09-08T12:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"late-updates-1","version":1}}` + "\n"
	require.NoError(t, os.WriteFile(head, []byte(link), 0o644))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	const sid = "copilot:late-updates-1"

	// Delete predecessor, then receive late tool completion + higher shutdown cost (30,000 microdollars).
	require.NoError(t, os.Remove(seg1))
	require.NoError(t, os.WriteFile(head, []byte(link+
		`{"type":"tool.execution_complete","id":"ev-done","timestamp":"2026-09-08T12:05:05Z","data":{"toolCallId":"call-build","success":true,"result":"build ok"}}`+"\n"+
		`{"type":"session.shutdown","timestamp":"2026-09-08T12:05:06Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
	engine.SyncAll(ctx, nil)

	checkUpdated := func(label string) {
		t.Helper()
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 2, label)
		require.Len(t, msgs[1].ToolCalls, 1, label)
		tc := msgs[1].ToolCalls[0]
		assert.Equal(t, "build ok", tc.ResultContent, label)
		require.NotEmpty(t, tc.ResultEvents, label)
		assert.Equal(t, "completed", tc.ResultEvents[len(tc.ResultEvents)-1].Status, label)

		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var reported int64
		reportedRows := 0
		for _, ev := range events {
			if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
				reported += ev.Cost.Microdollars
				reportedRows++
			}
		}
		assert.Equal(t, 1, reportedRows, label)
		assert.Equal(t, int64(30_000), reported, label)
	}

	checkUpdated("after incremental sync")
	rebuild := engine.ResyncAll(ctx, nil)
	assert.False(t, rebuild.Aborted)
	checkUpdated("after rebuild")
}

func TestCopilotJournalUsageOnlyPendingPromptNotRecounted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	copilotDir := t.TempDir()
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCopilot: {copilotDir},
		},
		Machine: "local",
	})

	sessDir := filepath.Join(copilotDir, "session-state", "pending-prompt-1")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	seg1 := filepath.Join(sessDir, "events.1.jsonl")
	head := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(seg1, []byte(""+
		`{"type":"session.start","timestamp":"2026-09-08T13:00:00Z","data":{"sessionId":"pending-prompt-1"}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-08T13:00:01Z","data":{"content":"P1"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-08T13:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))
	require.NoError(t, os.WriteFile(head, []byte(""+
		`{"type":"session.journal_link","timestamp":"2026-09-08T13:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"pending-prompt-1","version":1}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-08T13:05:01Z","data":{"content":"P2"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-08T13:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":20}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-08T13:05:03Z","data":{"content":"P3 pending"}}`+"\n"), 0o644))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	const sid = "copilot:pending-prompt-1"
	sess, err := database.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, 3, sess.UserMessageCount)

	// Delete predecessor, then run two single-session syncs and a rebuild without new events.
	require.NoError(t, os.Remove(seg1))
	require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
	require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
	rebuild := engine.ResyncAll(ctx, nil)
	assert.False(t, rebuild.Aborted)

	sess, err = database.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	assert.Equal(t, 3, sess.UserMessageCount, "pending prompt must not be recounted on repeated syncs or rebuild")
}
