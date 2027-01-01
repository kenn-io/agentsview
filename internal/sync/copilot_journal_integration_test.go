package sync_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
			if policy == config.ArchiveContentFull {
				assert.Len(t, parentMsgs, 4)
				assert.Len(t, childMsgs, 2)
			} else {
				assert.Len(t, parentMsgs, 2)
				assert.Len(t, childMsgs, 1)
			}

			// A Copilot-only full rebuild when the source is preserved must
			// succeed (not abort) and keep the archived session intact.
			if policy == config.ArchiveContentFull {
				rebuild := engine.ResyncAll(ctx, nil)
				assert.False(t, rebuild.Aborted, "Copilot-only rebuild with preserved incomplete journal must not abort")
				assert.Len(t, syncenv.FetchMessages(t, database, parentID), 4)
				assert.Len(t, syncenv.FetchMessages(t, database, childID), 2)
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

		// Now a new nested subagent appears while the predecessor is still
		// missing: neither SyncAll nor SyncSingleSession may insert it beneath
		// the preserved root.
		eventsWithNested := events + strings.Join([]string{
			`{"type":"subagent.started","agentId":"sub-2","parentAgentId":"sub-1","timestamp":"2026-09-03T10:06:00Z","data":{"toolCallId":"call-sub-2","agentDisplayName":"nested"}}`,
			`{"type":"user.message","agentId":"sub-2","timestamp":"2026-09-03T10:06:01Z","data":{"content":"Nested prompt"}}`,
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(eventsPath, []byte(eventsWithNested), 0o644))
		engine.SyncAll(ctx, nil)
		require.NoError(t, engine.SyncSingleSessionContext(ctx, "copilot:inc-first-1"))
		assert.Empty(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-2"),
			"already-archived incomplete Copilot source must preserve root and skip new nested subagents")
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
