package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/usagedb"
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
		syncStats := engine.SyncAll(ctx, nil)
		assert.Equal(t, 1, syncStats.Synced, "SyncAll preserves unchanged root and writes newly launched sub-2 without needing SyncSingleSessionContext")
		assert.Empty(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-old"),
			"pre-truncation unarchived subagent must remain skipped beneath archived root after SyncAll")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-2"), 1,
			"brand-new post-truncation live subagent must be archived by SyncAll")
		require.NoError(t, engine.SyncSingleSessionContext(ctx, "copilot:inc-first-1"))
		assert.Empty(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-old"),
			"pre-truncation unarchived subagent must remain skipped beneath archived root after single-session sync")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-2"), 1,
			"brand-new post-truncation live subagent must stay archived")
	})

	t.Run("unreadable linked predecessor preserves archive and recovers when readable", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not block reads on Windows or as root")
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

		// Restore readability and append a new turn to events.1.jsonl; next sync must recover it.
		require.NoError(t, os.Chmod(seg1Path, 0o644))
		f, err := os.OpenFile(seg1Path, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(`{"type":"user.message","timestamp":"2026-09-04T10:00:03Z","data":{"content":"Recovered predecessor turn"}}` + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		recovered := engine.SyncAll(ctx, nil)
		assert.Equal(t, 1, recovered.Synced)
		recoveredMsgs := syncenv.FetchMessages(t, database, "copilot:unreadable-pred-1")
		require.Len(t, recoveredMsgs, 4)
		assert.Equal(t, "Recovered predecessor turn", recoveredMsgs[2].Content)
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

			assertDelayedReply := func(label string) {
				t.Helper()
				msgs := syncenv.FetchMessages(t, database, sid)
				reply2Count := 0
				for _, m := range msgs {
					if m.Role == "assistant" && m.Timestamp == "2026-09-08T10:05:03Z" {
						reply2Count++
						if policy == config.ArchiveContentFull {
							assert.Equal(t, "Reply 2", m.Content, label)
						}
					}
				}
				assert.Equal(t, 1, reply2Count, label+": delayed reply must be present exactly once")
			}
			assertDelayedReply("after SyncAll")

			sess, err = database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 300, sess.TotalOutputTokens, "reply arriving after its receipt must not double-count")

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-08", To: "2026-09-08"})
			require.NoError(t, err)
			assert.Equal(t, 300, daily.Totals.OutputTokens, "daily usage must not double-count reply covered by earlier receipt")
			sessUsage, err := database.GetSessionUsage(ctx, sid, true)
			require.NoError(t, err)
			require.NotNil(t, sessUsage)
			assert.Equal(t, 300, sessUsage.TotalOutputTokens, "session usage breakdown must not double-count covered reply")

			rebuild := engine.ResyncAll(ctx, nil)
			assert.False(t, rebuild.Aborted)
			assertDelayedReply("after ResyncAll")
			sess, err = database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 300, sess.TotalOutputTokens, "rebuild must keep 300 tokens")
			dailyAfter, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-08", To: "2026-09-08"})
			require.NoError(t, err)
			assert.Equal(t, 300, dailyAfter.Totals.OutputTokens, "daily usage after rebuild must keep 300 tokens")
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

func TestCopilotJournalShortenedAndRestoredPredecessors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("shortened predecessor at line boundary preserves archived history", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "shortened-pred-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-09T10:00:00Z","data":{"sessionId":"shortened-pred-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-09T10:00:01Z","data":{"content":"Turn 1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-09T10:00:02Z","data":{"content":"Reply 1","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-09T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"shortened-pred-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-09T10:05:01Z","data":{"content":"Turn 2"}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:shortened-pred-1"
		require.Len(t, syncenv.FetchMessages(t, database, sid), 3)

		// Truncate events.1.jsonl cleanly on a line boundary (dropping Reply 1) and add Reply 2.
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-09T10:00:00Z","data":{"sessionId":"shortened-pred-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-09T10:00:01Z","data":{"content":"Turn 1"}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-09T10:05:01Z","data":{"content":"Turn 2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-09T10:05:02Z","data":{"content":"Reply 2","model":"gpt-5","outputTokens":55}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4, "shortened predecessor must preserve archived Reply 1 and append Reply 2")
		assert.Equal(t, "Reply 1", msgs[1].Content)
		assert.Equal(t, "Reply 2", msgs[3].Content)
	})

	t.Run("restored intermediate segment prepends earlier turns without duplicating archived turns", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "restore-mid-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		// First import starts with only events.jsonl (events.1 and events.2 missing).
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-09T11:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"restore-mid-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-09T11:10:01Z","data":{"content":"Turn 3"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-09T11:10:02Z","data":{"content":"Reply 3","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:restore-mid-1"
		require.Len(t, syncenv.FetchMessages(t, database, sid), 2)

		// Restore events.2.jsonl while events.1.jsonl remains absent.
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-09T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"restore-mid-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-09T11:05:01Z","data":{"content":"Turn 2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-09T11:05:02Z","data":{"content":"Reply 2","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4)
		assert.Equal(t, []string{"Turn 2", "Reply 2", "Turn 3", "Reply 3"},
			[]string{msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content})
		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 50, sess.TotalOutputTokens)
	})
}

func TestCopilotJournalTruncatedUsageEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("usage-only receipt-only continuation survives SyncAll and ResyncAll", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "receipt-only-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-10T10:00:00Z","data":{"sessionId":"receipt-only-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-10T10:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-10T10:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":100}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-10T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":10,"outputTokens":100}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-10T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"receipt-only-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:receipt-only-1"

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.usage_record","timestamp":"2026-09-10T10:05:05Z","data":{"usage":{"model":"gpt-5","inputTokens":20,"outputTokens":60}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 160, sess.TotalOutputTokens)

		rebuild := engine.ResyncAll(ctx, nil)
		assert.False(t, rebuild.Aborted)
		sess, err = database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 160, sess.TotalOutputTokens)
	})

	t.Run("multiple receipt-before-reply turns, earlier uncovered reply, and equal timestamps", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "multi-receipt-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		// Turn 1 has an uncovered reply (80 tokens, no receipt).
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-10T11:00:00Z","data":{"sessionId":"multi-receipt-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-10T11:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-10T11:00:02Z","data":{"content":"A1 uncovered","model":"gpt-5","outputTokens":80}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-10T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"multi-receipt-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:multi-receipt-1"
		require.NoError(t, os.Remove(seg1))

		// Turn 2 receipt arrives before reply; Turn 3 receipt also arrives before reply.
		step1 := link +
			`{"type":"user.message","timestamp":"2026-09-10T11:05:01Z","data":{"content":"P2"}}` + "\n" +
			`{"type":"session.usage_record","timestamp":"2026-09-10T11:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":10,"outputTokens":100}}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-10T11:05:03Z","data":{"content":"P3"}}` + "\n" +
			`{"type":"session.usage_record","timestamp":"2026-09-10T11:05:04Z","data":{"usage":{"model":"gpt-5","inputTokens":10,"outputTokens":120}}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(step1), 0o644))
		engine.SyncAll(ctx, nil)

		// Now Turn 3's reply arrives at the exact same timestamp (11:05:04Z) as its receipt,
		// and Turn 4 arrives with an equal-timestamp user+assistant pair.
		step2 := step1 +
			`{"type":"assistant.message","timestamp":"2026-09-10T11:05:04Z","data":{"content":"A3","model":"gpt-5","outputTokens":120}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-10T11:05:05Z","data":{"content":"P4"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-10T11:05:05Z","data":{"content":"A4","model":"gpt-5","outputTokens":50}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(step2), 0o644))
		engine.SyncAll(ctx, nil)

		// Total must be 80 (uncovered A1) + 100 (P2 receipt) + 120 (P3 receipt covering A3) + 50 (uncovered A4) = 350.
		msgs := syncenv.FetchMessages(t, database, sid)
		a3Count := 0
		for _, m := range msgs {
			if m.Role == "assistant" && m.Content == "A3" && m.Timestamp == "2026-09-10T11:05:04Z" {
				a3Count++
			}
		}
		assert.Equal(t, 1, a3Count, "equal-timestamp delayed reply A3 must be archived exactly once")
		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 350, sess.TotalOutputTokens)
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-10", To: "2026-09-10"})
		require.NoError(t, err)
		assert.Equal(t, 350, daily.Totals.OutputTokens, "daily usage must preserve earlier uncovered reply and avoid double-counting covered equal-timestamp reply")
	})

	t.Run("session-store recovery merges rows across priorEnd and recomputes remainder fresh", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "store-rec-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-11T10:00:00Z","data":{"sessionId":"store-rec-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-11T10:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-11T10:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":100}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-11T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":50,"outputTokens":100}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-11T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"store-rec-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-11T10:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-11T10:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":150}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:store-rec-1"
		require.NoError(t, os.Remove(seg1))

		// Create session-store.db after truncation with rows covering both A1 (before priorEnd) and A2.
		storePath := filepath.Join(copilotDir, "session-store.db")
		storeDB, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = storeDB.Close() })
		_, err = storeDB.ExecContext(ctx, `
			CREATE TABLE sessions (id TEXT PRIMARY KEY);
			CREATE TABLE assistant_usage_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL,
				model TEXT NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL DEFAULT 0,
				cache_write_tokens INTEGER NOT NULL DEFAULT 0,
				reasoning_tokens INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL
			);
			INSERT INTO sessions(id) VALUES ('store-rec-1');
			INSERT INTO assistant_usage_events(session_id, model, input_tokens, output_tokens, created_at)
			VALUES
				('store-rec-1', 'gpt-5', 50, 100, '2026-09-11T10:00:02Z'),
				('store-rec-1', 'gpt-5', 60, 120, '2026-09-11T10:05:02Z');
		`)
		require.NoError(t, err)
		engine.SyncAll(ctx, nil)

		// Store has 100 + 120 = 220, plus 30 transcript-output-remainder for A2 (150 - 120) = 250 total.
		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var storeOuts []int
		remOut := 0
		receiptCount := 0
		for _, ev := range events {
			switch ev.Source {
			case "session-store":
				storeOuts = append(storeOuts, ev.OutputTokens)
			case "transcript-output-remainder":
				remOut += ev.OutputTokens
			case "usage-record":
				receiptCount++
			}
		}
		assert.ElementsMatch(t, []int{100, 120}, storeOuts, "session-store recovery must store both recovered rows")
		assert.Equal(t, 30, remOut, "session-store recovery must emit fresh 30-token remainder")
		assert.Equal(t, 0, receiptCount, "overlapping usage-record must be replaced by session-store")
		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 250, sess.TotalOutputTokens, "session-store recovery must replace overlapping usage-record and compute fresh remainder")
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-11", To: "2026-09-11"})
		require.NoError(t, err)
		assert.Equal(t, 250, daily.Totals.OutputTokens)
	})

	t.Run("cumulative shutdown deducts pruned subagent cost", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "cost-sub-deduct-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		// Parent + subagent with exact reported cost (10000 microdollars on child), parent shutdown total = 30000 microdollars.
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-12T10:00:00Z","data":{"sessionId":"cost-sub-deduct-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-12T10:00:01Z","data":{"content":"Start"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-12T10:00:02Z","data":{"content":"Delegating","model":"claude-sonnet-4.6","outputTokens":100}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-c","timestamp":"2026-09-12T10:00:03Z","data":{"toolCallId":"c-sub","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-c","timestamp":"2026-09-12T10:00:04Z","data":{"content":"Work"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-c","timestamp":"2026-09-12T10:00:05Z","data":{"content":"Done","model":"claude-sonnet-4.6","outputTokens":50}}`+"\n"+
			`{"type":"session.usage_record","agentId":"sub-c","timestamp":"2026-09-12T10:00:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":50,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-12T10:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-12T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"cost-sub-deduct-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
		const rootID = "copilot:cost-sub-deduct-1"
		const childID = "copilot:cost-sub-deduct-1:subagent:sub-c"

		// Delete predecessor, then emit a newer cumulative shutdown (totalNanoAiu = 5000000000 => 50,000 microdollars).
		// Root must deduct archived child's 10,000 microdollars => 40,000 on root so root+child = 50,000.
		require.NoError(t, os.Remove(seg1))
		afterShutdown := link +
			`{"type":"session.shutdown","timestamp":"2026-09-12T10:05:05Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(afterShutdown), 0o644))
		engine.SyncAll(ctx, nil)

		rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		childUsage, err := database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(40_000), rootUsage.Cost.Microdollars, "root shutdown must deduct pruned subagent cost")
		assert.Equal(t, int64(10_000), childUsage.Cost.Microdollars)
	})

	t.Run("resumed session after model-backed shutdown settles historical cost", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "cost-settle-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-12T11:00:00Z","data":{"sessionId":"cost-settle-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-12T11:00:01Z","data":{"content":"Start"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-12T11:00:02Z","data":{"content":"Initial","model":"claude-sonnet-4.6","outputTokens":100}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-12T11:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-12T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"cost-settle-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const rootID = "copilot:cost-settle-1"

		// Delete predecessor and resume after shutdown with a new assistant reply (no newer shutdown):
		// historical model-backed shutdown cost (30,000 microdollars) must settle onto model-backed
		// rows (copilot-settled) and the new reply is priced on top.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-12T11:06:00Z","data":{"content":"Follow-up"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-12T11:06:01Z","data":{"content":"After shutdown","model":"claude-sonnet-4.6","outputTokens":1000}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		events, err := database.GetUsageEvents(ctx, rootID)
		require.NoError(t, err)
		hasSettled := false
		for _, ev := range events {
			if ev.CostSource == "copilot-settled" && ev.Cost != nil && ev.Cost.Microdollars == 30_000 {
				hasSettled = true
			}
		}
		assert.True(t, hasSettled, "resuming after model-backed shutdown must settle historical reported cost")
		resumedUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Greater(t, resumedUsage.Cost.Microdollars, int64(30_000), "resumed reply must add catalog cost on top of settled shutdown")
	})
}

func TestCopilotJournalTruncatedLinksToolStartWorkspaceAndTranscripts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("nested subagent launch link, late tool_execution_start, child-only usage, and workspace rename", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "meta-links-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		workspaceFile := filepath.Join(sessDir, "workspace.yaml")
		require.NoError(t, os.WriteFile(workspaceFile, []byte("name: Initial name\n"), 0o644))
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-13T10:00:00Z","data":{"sessionId":"meta-links-1","context":{"cwd":"/workspace/old-proj"}}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-13T10:00:01Z","data":{"content":"Launch tools"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-13T10:00:02Z","data":{"content":"Calling","model":"gpt-5","outputTokens":30,"toolRequests":[{"toolCallId":"call-late-start","name":"bash","arguments":"{}"},{"toolCallId":"call-launch-sub","name":"task","arguments":"{}"}]}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-13T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"meta-links-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const rootID = "copilot:meta-links-1"
		const childID = "copilot:meta-links-1:subagent:sub-linked"

		// Delete predecessor, rename workspace.yaml, emit late tool.execution_start,
		// launch subagent matching call-launch-sub, and emit child-only usage_record.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(workspaceFile, []byte("name: Renamed session\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"tool.execution_start","id":"ev-start","timestamp":"2026-09-13T10:05:01Z","data":{"toolCallId":"call-late-start"}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-linked","timestamp":"2026-09-13T10:05:02Z","data":{"toolCallId":"call-launch-sub","agentDisplayName":"linked-worker"}}`+"\n"+
			`{"type":"session.usage_record","agentId":"sub-linked","timestamp":"2026-09-13T10:05:03Z","data":{"usage":{"model":"gpt-5","inputTokens":20,"outputTokens":45}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		verify := func(label string) {
			t.Helper()
			rootSess, err := database.GetSessionFull(ctx, rootID)
			require.NoError(t, err)
			require.NotNil(t, rootSess.SessionName, label)
			assert.Equal(t, "Renamed session", *rootSess.SessionName, label)

			msgs := syncenv.FetchMessages(t, database, rootID)
			require.Len(t, msgs, 2, label)
			require.Len(t, msgs[1].ToolCalls, 2, label)
			assert.NotEmpty(t, msgs[1].ToolCalls[0].ResultEvents, label+": late tool.execution_start must attach")
			assert.Equal(t, "started", msgs[1].ToolCalls[0].ResultEvents[0].Status, label)
			assert.Equal(t, childID, msgs[1].ToolCalls[1].SubagentSessionID, label+": subagent launch call must link across truncation")

			childSess, err := database.GetSessionFull(ctx, childID)
			require.NoError(t, err)
			require.NotNil(t, childSess, label)
			assert.Equal(t, 45, childSess.TotalOutputTokens, label+": child-only usage_record must archive")
		}
		verify("after SyncAll")
		rebuild := engine.ResyncAll(ctx, nil)
		assert.False(t, rebuild.Aborted)
		verify("after ResyncAll")
	})

	t.Run("ArchiveContentTranscripts tool-completion dedup ignores stripped content", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentTranscripts)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "transcripts-dedup-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-13T11:00:00Z","data":{"sessionId":"transcripts-dedup-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-13T11:00:01Z","data":{"content":"Run"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-13T11:00:02Z","data":{"content":"Running","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"call-t","name":"bash","arguments":"{}"}]}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-13T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"transcripts-dedup-1","version":1}}` + "\n"
		comp := `{"type":"tool.execution_complete","id":"ev-c1","timestamp":"2026-09-13T11:05:01Z","data":{"toolCallId":"call-t","success":true,"result":"large stripped output"}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+comp), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:transcripts-dedup-1"

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1, "repeated truncated sync in transcripts mode must not duplicate stripped tool completion events")
	})
}

func TestCopilotJournalEdgeCaseRegressions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("cleanly shortened predecessor retains tool results and shutdown charges", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "clean-shorten-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		prefix := "" +
			`{"type":"session.start","timestamp":"2026-09-14T10:00:00Z","data":{"sessionId":"clean-shorten-1"}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-14T10:00:01Z","data":{"content":"Run build"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-14T10:00:02Z","data":{"content":"Running","model":"claude-sonnet-4.6","outputTokens":100,"toolRequests":[{"toolCallId":"call-b1","name":"bash","arguments":"{}"}]}}` + "\n"
		fullSeg1 := prefix +
			`{"type":"tool.execution_complete","id":"ev-b1","timestamp":"2026-09-14T10:00:03Z","data":{"toolCallId":"call-b1","success":true,"result":"build ok"}}` + "\n" +
			`{"type":"session.shutdown","timestamp":"2026-09-14T10:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}` + "\n"
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"clean-shorten-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(fullSeg1), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:clean-shorten-1"

		// Shorten seg1 at a valid JSONL line boundary dropping tool result and shutdown.
		require.NoError(t, os.WriteFile(seg1, []byte(prefix), 0o644))
		engine.SyncAll(ctx, nil)

		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "build ok", msgs[1].ToolCalls[0].ResultContent)
		usage, err := database.GetSessionUsage(ctx, sid, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), usage.Cost.Microdollars)
	})

	t.Run("cleanly truncated subagent.started keeps child replies out of parent", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "clean-sub-trunc-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		startLines := "" +
			`{"type":"session.start","timestamp":"2026-09-14T11:00:00Z","data":{"sessionId":"clean-sub-trunc-1"}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-14T11:00:01Z","data":{"content":"Main"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-14T11:00:02Z","data":{"content":"Parent reply","model":"gpt-5","outputTokens":100}}` + "\n"
		subStart := `{"type":"subagent.started","agentId":"sub-a","timestamp":"2026-09-14T11:00:03Z","data":{"toolCallId":"c-1","agentDisplayName":"worker"}}` + "\n"
		childLines := "" +
			`{"type":"user.message","agentId":"sub-a","timestamp":"2026-09-14T11:00:04Z","data":{"content":"Child task"}}` + "\n" +
			`{"type":"assistant.message","agentId":"sub-a","timestamp":"2026-09-14T11:00:05Z","data":{"content":"Child reply","model":"gpt-5","outputTokens":50}}` + "\n"
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"clean-sub-trunc-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(startLines+subStart+childLines), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		// Rewrite seg1 cleanly without subagent.started while keeping child lines.
		require.NoError(t, os.WriteFile(seg1, []byte(startLines+childLines), 0o644))
		engine.SyncAll(ctx, nil)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-14", To: "2026-09-14"})
		require.NoError(t, err)
		assert.Equal(t, 150, daily.Totals.OutputTokens, "child reply must stay routed to child instead of doubling in parent")
	})

	t.Run("usage-only matching ignores derived token_usage when predecessor receipt disappears", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "usage-only-match-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T12:00:00Z","data":{"sessionId":"usage-only-match-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T12:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-14T12:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":20,"outputTokens":100}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T12:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-only-match-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"assistant.message","timestamp":"2026-09-14T12:05:01Z","data":{"content":"A1","model":"gpt-5","outputTokens":100}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:usage-only-match-1"

		// Delete predecessor containing the receipt and resync: A1 must match archived A1 (not duplicate to 200).
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 100, sess.TotalOutputTokens)
	})

	t.Run("late inclusive shutdown covers archived child fallback usage through sync and rebuild", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"sync", "rebuild"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				database := dbtest.OpenTestDB(t)
				copilotDir := t.TempDir()
				engine := sync.NewEngine(ctx, database, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
					Machine:   "local",
				})

				sessDir := filepath.Join(copilotDir, "session-state", "late-sh-"+mode)
				require.NoError(t, os.MkdirAll(sessDir, 0o755))
				seg1 := filepath.Join(sessDir, "events.1.jsonl")
				head := filepath.Join(sessDir, "events.jsonl")
				require.NoError(t, os.WriteFile(seg1, []byte(""+
					`{"type":"session.start","timestamp":"2026-09-14T13:00:00Z","data":{"sessionId":"late-sh-`+mode+`"}}`+"\n"+
					`{"type":"user.message","timestamp":"2026-09-14T13:00:01Z","data":{"content":"P1"}}`+"\n"+
					`{"type":"assistant.message","timestamp":"2026-09-14T13:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":100}}`+"\n"+
					`{"type":"subagent.started","agentId":"sub-1","timestamp":"2026-09-14T13:00:03Z","data":{"toolCallId":"tc-1","agentDisplayName":"worker"}}`+"\n"+
					`{"type":"user.message","agentId":"sub-1","timestamp":"2026-09-14T13:00:04Z","data":{"content":"C1"}}`+"\n"+
					`{"type":"assistant.message","agentId":"sub-1","timestamp":"2026-09-14T13:00:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
				link := `{"type":"session.journal_link","timestamp":"2026-09-14T13:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"late-sh-` + mode + `","version":1}}` + "\n"
				require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
				require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

				// Delete predecessor and append late inclusive shutdown (150 total output).
				require.NoError(t, os.Remove(seg1))
				require.NoError(t, os.WriteFile(head, []byte(link+
					`{"type":"session.shutdown","timestamp":"2026-09-14T13:05:05Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":300,"outputTokens":150}}}}}`+"\n"), 0o644))
				if mode == "sync" {
					engine.SyncAll(ctx, nil)
				} else {
					res := engine.ResyncAll(ctx, nil)
					require.False(t, res.Aborted)
				}

				daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-14", To: "2026-09-14"})
				require.NoError(t, err)
				assert.Equal(t, 150, daily.Totals.OutputTokens, "archived child fallback tokens must be covered by late parent shutdown")
			})
		}
	})

	t.Run("overlapping child receipts do not double-count child reported cost", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "child-cost-delta-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T14:00:00Z","data":{"sessionId":"child-cost-delta-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T14:00:00.500Z","data":{"content":"Main"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T14:00:00.900Z","data":{"content":"Delegating","model":"claude-sonnet-4.6","outputTokens":10}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-d","timestamp":"2026-09-14T14:00:01Z","data":{"toolCallId":"c-d","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-d","timestamp":"2026-09-14T14:00:02Z","data":{"content":"W1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-d","timestamp":"2026-09-14T14:00:03Z","data":{"content":"D1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T14:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"child-cost-delta-1","version":1}}` + "\n"
		r1 := `{"type":"session.usage_record","agentId":"sub-d","timestamp":"2026-09-14T14:05:01Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":40,"copilotUsage":{"totalNanoAiu":1000000000}}}}` + "\n"
		sh1 := `{"type":"session.shutdown","timestamp":"2026-09-14T14:05:01.500Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}` + "\n"
		r2 := `{"type":"session.usage_record","agentId":"sub-d","timestamp":"2026-09-14T14:05:02Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":50,"copilotUsage":{"totalNanoAiu":1000000000}}}}` + "\n"
		sh2 := `{"type":"session.shutdown","timestamp":"2026-09-14T14:05:03Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+r1+sh1), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
		const rootID = "copilot:child-cost-delta-1"
		const childID = "copilot:child-cost-delta-1:subagent:sub-d"

		// Delete seg1 and append r2 + sh2 (keeping overlapping r1 in head):
		// child cost must be 20,000 (not 30,000) and root cost must be 30,000.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+r1+sh1+r2+sh2), 0o644))
		engine.SyncAll(ctx, nil)

		childUsage, err := database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(20_000), childUsage.Cost.Microdollars)
		rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), rootUsage.Cost.Microdollars)

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		childUsage, err = database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(20_000), childUsage.Cost.Microdollars)
		rootUsage, err = database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), rootUsage.Cost.Microdollars)
	})

	t.Run("store recovery zeros settled shutdown tokens instead of double-counting", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "store-settled-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T15:00:00Z","data":{"sessionId":"store-settled-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T15:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T15:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":100}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-14T15:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T15:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"store-settled-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:store-settled-1"

		// Delete seg1 and resume so shutdown becomes copilot-settled.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-14T15:06:00Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T15:06:01Z","data":{"content":"A2","model":"claude-sonnet-4.6","outputTokens":70}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		// Now session-store.db arrives with rows for both turns (100 + 70 = 170).
		storePath := filepath.Join(copilotDir, "session-store.db")
		storeDB, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = storeDB.Close() })
		_, err = storeDB.ExecContext(ctx, `
			CREATE TABLE sessions (id TEXT PRIMARY KEY);
			CREATE TABLE assistant_usage_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL,
				model TEXT NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL DEFAULT 0,
				cache_write_tokens INTEGER NOT NULL DEFAULT 0,
				reasoning_tokens INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL
			);
			INSERT INTO sessions(id) VALUES ('store-settled-1');
			INSERT INTO assistant_usage_events(session_id, model, input_tokens, output_tokens, created_at)
			VALUES
				('store-settled-1', 'claude-sonnet-4.6', 200, 100, '2026-09-14T15:00:02Z'),
				('store-settled-1', 'claude-sonnet-4.6', 150, 70, '2026-09-14T15:06:01Z');
		`)
		require.NoError(t, err)
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 170, sess.TotalOutputTokens, "store recovery must zero tokens on retained copilot-settled rows")
	})

	t.Run("receipt reconciliation recomputes transcript output remainder", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentTranscripts)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "receipt-rem-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T16:00:00Z","data":{"sessionId":"receipt-rem-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T16:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T16:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":150}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-14T16:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":50,"outputTokens":100}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T16:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"receipt-rem-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:receipt-rem-1"

		// Delete seg1 and append a second turn whose reply (70) exceeds its receipt (50) by 20:
		// total must be 100 + 50 (receipts) + 50 + 20 (remainders) = 220.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-14T16:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T16:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":70}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-14T16:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":30,"outputTokens":50}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 220, sess.TotalOutputTokens)
	})

	t.Run("reply-only continuation after receipt-backed shutdown preserves reported charge", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "receipt-sh-keep-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T17:00:00Z","data":{"sessionId":"receipt-sh-keep-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T17:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T17:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":100}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-14T17:00:02Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":200,"outputTokens":100}}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-14T17:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T17:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"receipt-sh-keep-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:receipt-sh-keep-1"

		// Delete seg1 and append a reply with no new receipt: authoritative 30,000 shutdown charge must remain.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-14T17:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T17:05:02Z","data":{"content":"A2","model":"claude-sonnet-4.6","outputTokens":50}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		usage, err := database.GetSessionUsage(ctx, sid, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), usage.Cost.Microdollars)
	})

	t.Run("first import with missing predecessor retains child-attributed store rows", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "first-imp-child-store-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		head := filepath.Join(sessDir, "events.jsonl")
		// Head points at a missing predecessor and has only parent activity.
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-14T18:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"first-imp-child-store-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T18:05:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T18:05:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))

		storePath := filepath.Join(copilotDir, "session-store.db")
		storeDB, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = storeDB.Close() })
		_, err = storeDB.ExecContext(ctx, `
			CREATE TABLE sessions (id TEXT PRIMARY KEY);
			CREATE TABLE assistant_usage_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL,
				agent_id TEXT,
				model TEXT NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL DEFAULT 0,
				cache_write_tokens INTEGER NOT NULL DEFAULT 0,
				reasoning_tokens INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL
			);
			INSERT INTO sessions(id) VALUES ('first-imp-child-store-1');
			INSERT INTO assistant_usage_events(session_id, agent_id, model, input_tokens, output_tokens, created_at)
			VALUES
				('first-imp-child-store-1', '', 'gpt-5', 5, 10, '2026-09-14T18:05:02Z'),
				('first-imp-child-store-1', 'sub-x', 'gpt-5', 25, 50, '2026-09-14T18:00:05Z');
		`)
		require.NoError(t, err)

		engine.SyncAll(ctx, nil)
		childSess, err := database.GetSessionFull(ctx, "copilot:first-imp-child-store-1:subagent:sub-x")
		require.NoError(t, err)
		require.NotNil(t, childSess)
		assert.Equal(t, 50, childSess.TotalOutputTokens)
	})

	t.Run("checkpointed session.start still prepends restored intermediate turns", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "checkpoint-prepend-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		// Initially only head (events.jsonl) exists with a checkpointed session.start from 19:00:00Z and Turn 3 at 19:10:01Z.
		linkTo2 := `{"type":"session.journal_link","timestamp":"2026-09-14T19:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"checkpoint-prepend-1","version":1}}` + "\n"
		headContent := linkTo2 +
			`{"type":"session.start","timestamp":"2026-09-14T19:00:00Z","data":{"sessionId":"checkpoint-prepend-1"}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-14T19:10:01Z","data":{"content":"Turn 3"}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(headContent), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:checkpoint-prepend-1"

		// Restore intermediate segment events.2.jsonl (linking to still-missing events.1.jsonl) with Turn 2 at 19:05:01Z.
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-14T19:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"checkpoint-prepend-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T19:05:01Z","data":{"content":"Turn 2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T19:05:02Z","data":{"content":"Reply 2","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 3)
		assert.Equal(t, []string{"Turn 2", "Reply 2", "Turn 3"}, []string{msgs[0].Content, msgs[1].Content, msgs[2].Content})
	})

	t.Run("ResyncAll links child first discovered during rebuild to orphaned parent tool call", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "rebuild-link-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T20:00:00Z","data":{"sessionId":"rebuild-link-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T20:00:01Z","data":{"content":"Spawn"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T20:00:02Z","data":{"content":"Spawning","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"call-orphan-spawn","name":"task","arguments":"{}"}]}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T20:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"rebuild-link-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const rootID = "copilot:rebuild-link-1"
		const childID = "copilot:rebuild-link-1:subagent:sub-reb"

		// Remove predecessor so parent becomes truncated (only link + subagent launch in head),
		// and discover child for the first time during ResyncAll.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"sub-reb","timestamp":"2026-09-14T20:05:01Z","data":{"toolCallId":"call-orphan-spawn","agentDisplayName":"reb-worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-reb","timestamp":"2026-09-14T20:05:02Z","data":{"content":"Work"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-reb","timestamp":"2026-09-14T20:05:03Z","data":{"content":"Done","model":"gpt-5","outputTokens":15}}`+"\n"), 0o644))
		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)

		msgs := syncenv.FetchMessages(t, database, rootID)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, childID, msgs[1].ToolCalls[0].SubagentSessionID)
	})

	t.Run("metadata-only truncated head applies workspace rename while preserving transcript", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "meta-rename-only-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		workspaceFile := filepath.Join(sessDir, "workspace.yaml")
		require.NoError(t, os.WriteFile(workspaceFile, []byte("name: Before rename\n"), 0o644))
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T21:00:00Z","data":{"sessionId":"meta-rename-only-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T21:00:01Z","data":{"content":"Keep me"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T21:00:02Z","data":{"content":"Kept","model":"gpt-5","outputTokens":25}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T21:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"meta-rename-only-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:meta-rename-only-1"

		// Delete predecessor so head holds only session.journal_link, then rename workspace.yaml.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(workspaceFile, []byte("name: After rename\n"), 0o644))
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		require.NotNil(t, sess.SessionName)
		assert.Equal(t, "After rename", *sess.SessionName)
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Keep me", msgs[0].Content)
	})

	t.Run("nested child-to-grandchild launch links across pruned predecessor", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "nested-launch-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-14T22:00:00Z","data":{"sessionId":"nested-launch-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-14T22:00:01Z","data":{"content":"Root"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-14T22:00:02Z","data":{"content":"Spawn child","model":"gpt-5","outputTokens":10,"toolRequests":[{"toolCallId":"call-root-to-child","name":"task","arguments":"{}"}]}}`+"\n"+
			`{"type":"subagent.started","agentId":"child-1","timestamp":"2026-09-14T22:00:03Z","data":{"toolCallId":"call-root-to-child","agentDisplayName":"child"}}`+"\n"+
			`{"type":"user.message","agentId":"child-1","timestamp":"2026-09-14T22:00:04Z","data":{"content":"Child prompt"}}`+"\n"+
			`{"type":"assistant.message","agentId":"child-1","timestamp":"2026-09-14T22:00:05Z","data":{"content":"Spawn grandchild","model":"gpt-5","outputTokens":15,"toolRequests":[{"toolCallId":"call-child-to-grand","name":"task","arguments":"{}"}]}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T22:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"nested-launch-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
		const childID = "copilot:nested-launch-1:subagent:child-1"
		const grandID = "copilot:nested-launch-1:subagent:grand-1"

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"grand-1","timestamp":"2026-09-14T22:05:01Z","data":{"toolCallId":"call-child-to-grand","agentDisplayName":"grandchild"}}`+"\n"+
			`{"type":"user.message","agentId":"grand-1","timestamp":"2026-09-14T22:05:02Z","data":{"content":"Grand prompt"}}`+"\n"+
			`{"type":"assistant.message","agentId":"grand-1","timestamp":"2026-09-14T22:05:03Z","data":{"content":"Grand reply","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		verifyNested := func(label string) {
			t.Helper()
			grandSess, err := database.GetSessionFull(ctx, grandID)
			require.NoError(t, err)
			require.NotNil(t, grandSess, label)
			require.NotNil(t, grandSess.ParentSessionID, label)
			assert.Equal(t, childID, *grandSess.ParentSessionID, label+": grandchild must attach to archived child")
			childMsgs := syncenv.FetchMessages(t, database, childID)
			require.Len(t, childMsgs, 2, label)
			require.Len(t, childMsgs[1].ToolCalls, 1, label)
			assert.Equal(t, grandID, childMsgs[1].ToolCalls[0].SubagentSessionID, label+": archived child tool call must link to grandchild")
		}
		verifyNested("after SyncAll")
		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		verifyNested("after ResyncAll")
	})
}
