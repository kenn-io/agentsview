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
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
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

		// Both a recovered pre-truncation unarchived subagent and a newly
		// launched post-truncation subagent are archived cleanly while the
		// unchanged truncated root stays preserved.
		eventsWithSubagents := events + strings.Join([]string{
			`{"type":"subagent.started","agentId":"sub-old","timestamp":"2026-09-03T10:05:00Z","data":{"toolCallId":"call-old","agentDisplayName":"old"}}`,
			`{"type":"user.message","agentId":"sub-old","timestamp":"2026-09-03T10:05:01Z","data":{"content":"Old prompt"}}`,
			`{"type":"subagent.started","agentId":"sub-2","parentAgentId":"sub-1","timestamp":"2026-09-03T10:06:00Z","data":{"toolCallId":"call-sub-2","agentDisplayName":"nested"}}`,
			`{"type":"user.message","agentId":"sub-2","timestamp":"2026-09-03T10:06:01Z","data":{"content":"Nested prompt"}}`,
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(eventsPath, []byte(eventsWithSubagents), 0o644))
		syncStats := engine.SyncAll(ctx, nil)
		assert.Equal(t, 2, syncStats.Synced, "SyncAll preserves unchanged root and writes both recovered sub-old and newly launched sub-2")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-old"), 1,
			"recovered historical unarchived subagent must be archived beneath archived root after SyncAll")
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-2"), 1,
			"brand-new post-truncation live subagent must be archived by SyncAll")
		require.NoError(t, engine.SyncSingleSessionContext(ctx, "copilot:inc-first-1"))
		assert.Len(t, syncenv.FetchMessages(t, database, "copilot:inc-first-1:subagent:sub-old"), 1,
			"recovered historical unarchived subagent must stay archived after single-session sync")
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
		toolResult := `{"type":"tool.execution_complete","id":"ev-b1","timestamp":"2026-09-14T10:00:03Z","data":{"toolCallId":"call-b1","success":true,"result":"build ok"}}` + "\n"
		shutdown := `{"type":"session.shutdown","timestamp":"2026-09-14T10:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}` + "\n"
		fullSeg1 := prefix + toolResult + shutdown
		link := `{"type":"session.journal_link","timestamp":"2026-09-14T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"clean-shorten-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(fullSeg1), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:clean-shorten-1"

		// Drop only the shutdown while keeping the tool completion: shutdown cost must survive.
		require.NoError(t, os.WriteFile(seg1, []byte(prefix+toolResult), 0o644))
		engine.SyncAll(ctx, nil)
		usage, err := database.GetSessionUsage(ctx, sid, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), usage.Cost.Microdollars)

		// Now drop only the tool completion while keeping the shutdown: tool result must survive.
		require.NoError(t, os.WriteFile(seg1, []byte(prefix+shutdown), 0o644))
		engine.SyncAll(ctx, nil)
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "build ok", msgs[1].ToolCalls[0].ResultContent)
		usage, err = database.GetSessionUsage(ctx, sid, true)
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

				rootID := "copilot:late-sh-" + mode
				childID := rootID + ":subagent:sub-1"
				rootEvents, err := database.GetUsageEvents(ctx, rootID)
				require.NoError(t, err)
				var shutdownOut int
				for _, ev := range rootEvents {
					if strings.HasPrefix(ev.DedupKey, "shutdown:copilot:") {
						shutdownOut += ev.OutputTokens
					}
				}
				assert.Equal(t, 150, shutdownOut, "parent must retain the 150-token shutdown usage event")

				childMsgs := syncenv.FetchMessages(t, database, childID)
				require.Len(t, childMsgs, 2)
				assert.Empty(t, childMsgs[1].TokenUsage, "covered child fallback token_usage must be cleared")
				var usageOut, usageWeb int
				require.NoError(t, database.Reader().QueryRowContext(ctx,
					`SELECT usage_output_tokens, usage_web_search_requests FROM messages WHERE session_id = ? AND ordinal = 1`,
					childID,
				).Scan(&usageOut, &usageWeb))
				assert.Zero(t, usageOut, "covered child usage_output_tokens must be cleared")
				assert.Zero(t, usageWeb, "covered child usage_web_search_requests must be cleared")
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
		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var storeOutputs []int
		var settledCount int
		for _, ev := range events {
			if strings.HasPrefix(ev.DedupKey, "session-store:") {
				storeOutputs = append(storeOutputs, ev.OutputTokens)
			}
			if ev.CostSource == "copilot-settled" {
				settledCount++
				assert.Zero(t, ev.InputTokens)
				assert.Zero(t, ev.OutputTokens)
				require.NotNil(t, ev.Cost)
				assert.Equal(t, int64(30_000), ev.Cost.Microdollars)
			}
		}
		assert.ElementsMatch(t, []int{100, 70}, storeOutputs, "both session-store recovery rows must be persisted")
		assert.Equal(t, 1, settledCount, "retained settled shutdown must keep its 30,000 microdollar charge with zero tokens")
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
		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var receiptOutputs []int
		var remainderOutputs []int
		for _, ev := range events {
			switch ev.Source {
			case "usage-record":
				receiptOutputs = append(receiptOutputs, ev.OutputTokens)
			case "transcript-output-remainder":
				remainderOutputs = append(remainderOutputs, ev.OutputTokens)
			}
		}
		assert.ElementsMatch(t, []int{100, 50}, receiptOutputs)
		assert.Equal(t, []int{70}, remainderOutputs)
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
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4, "new continuation turn must be merged instead of freezing the archive")
		assert.Equal(t, "A2", msgs[3].Content)
		assert.Equal(t, 50, msgs[3].OutputTokens)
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
			`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-14T19:00:00Z","data":{"sessionId":"checkpoint-prepend-1"}}` + "\n" +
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

	t.Run("shortened predecessor losing smaller receipt retains both receipts when head adds larger receipt", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "receipt-shorten-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		prefix := "" +
			`{"type":"session.start","timestamp":"2026-09-15T10:00:00Z","data":{"sessionId":"receipt-shorten-1"}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-15T10:00:01Z","data":{"content":"P1"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-15T10:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}` + "\n"
		receipt1 := `{"type":"session.usage_record","timestamp":"2026-09-15T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":30,"outputTokens":10}}}` + "\n"
		link := `{"type":"session.journal_link","timestamp":"2026-09-15T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"receipt-shorten-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(prefix+receipt1), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Shorten seg1 dropping the 30-input-token receipt while appending a larger 60-input-token receipt in head.
		require.NoError(t, os.WriteFile(seg1, []byte(prefix), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-15T10:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-15T10:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":20}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-15T10:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":60,"outputTokens":20}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		events, err := database.GetUsageEvents(ctx, "copilot:receipt-shorten-1")
		require.NoError(t, err)
		var totalInput, totalOutput int
		for _, ev := range events {
			totalInput += ev.InputTokens
			totalOutput += ev.OutputTokens
		}
		assert.Equal(t, 90, totalInput, "dropped 30-token receipt must merge with new 60-token receipt")
		assert.Equal(t, 30, totalOutput)
	})

	t.Run("restored intermediate turn merges between checkpoint turn 1 and live turn 3", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "intermediate-restore-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		linkTo2 := `{"type":"session.journal_link","timestamp":"2026-09-15T11:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"intermediate-restore-1","version":1}}` + "\n"
		headContent := linkTo2 +
			`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-15T11:00:00Z","data":{"sessionId":"intermediate-restore-1"}}` + "\n" +
			`{"type":"user.message","checkpoint":true,"timestamp":"2026-09-15T11:00:01Z","data":{"content":"Turn 1"}}` + "\n" +
			`{"type":"assistant.message","checkpoint":true,"timestamp":"2026-09-15T11:00:02Z","data":{"content":"Reply 1","model":"gpt-5","outputTokens":10}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-15T11:10:01Z","data":{"content":"Turn 3"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-15T11:10:02Z","data":{"content":"Reply 3","model":"gpt-5","outputTokens":20}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(headContent), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:intermediate-restore-1"

		// Restore seg2 (linking to still-missing events.1.jsonl) holding Turn 2 (50 output tokens).
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-15T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"intermediate-restore-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-15T11:05:01Z","data":{"content":"Turn 2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-15T11:05:02Z","data":{"content":"Reply 2","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		checkState := func(label string) {
			t.Helper()
			msgs := syncenv.FetchMessages(t, database, sid)
			require.Len(t, msgs, 6, label)
			got := make([]string, len(msgs))
			for i, m := range msgs {
				got[i] = m.Content
			}
			assert.Equal(t, []string{"Turn 1", "Reply 1", "Turn 2", "Reply 2", "Turn 3", "Reply 3"}, got, label)
			sess, err := database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 80, sess.TotalOutputTokens, label)
		}
		checkState("after first restore sync")
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		checkState("after idempotent resync")
	})

	t.Run("usage-only rebuild on incomplete journal does not inflate prompt counts", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "usage-only-counts-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-15T12:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-only-counts-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-15T12:05:01Z","data":{"content":"Only prompt"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-15T12:05:02Z","data":{"content":"Only reply","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:usage-only-counts-1"

		for i := range 2 {
			res := engine.ResyncAll(ctx, nil)
			require.False(t, res.Aborted)
			sess, err := database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 1, sess.UserMessageCount, "rebuild %d must not inflate user_message_count", i+1)
			assert.Equal(t, 2, sess.MessageCount, "rebuild %d must not inflate message_count", i+1)
		}
	})

	t.Run("clean shortening with session.start-only predecessor delivers child continuation", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "start-only-child-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		startLine := `{"type":"session.start","timestamp":"2026-09-15T13:00:00Z","data":{"sessionId":"start-only-child-1"}}` + "\n"
		fullSeg1 := startLine +
			`{"type":"user.message","timestamp":"2026-09-15T13:00:01Z","data":{"content":"Root prompt"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-15T13:00:02Z","data":{"content":"Root reply","model":"gpt-5","outputTokens":15}}` + "\n" +
			`{"type":"subagent.started","agentId":"sub-c","timestamp":"2026-09-15T13:00:03Z","data":{"toolCallId":"tc-c","agentDisplayName":"worker"}}` + "\n" +
			`{"type":"user.message","agentId":"sub-c","timestamp":"2026-09-15T13:00:04Z","data":{"content":"Child 1"}}` + "\n" +
			`{"type":"assistant.message","agentId":"sub-c","timestamp":"2026-09-15T13:00:05Z","data":{"content":"Child reply 1","model":"gpt-5","outputTokens":20}}` + "\n"
		link := `{"type":"session.journal_link","timestamp":"2026-09-15T13:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"start-only-child-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(fullSeg1), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		// Shorten seg1 to only session.start while head appends a 30-token child continuation.
		require.NoError(t, os.WriteFile(seg1, []byte(startLine), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","agentId":"sub-c","timestamp":"2026-09-15T13:05:01Z","data":{"content":"Child 2"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-c","timestamp":"2026-09-15T13:05:02Z","data":{"content":"Child reply 2","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		childSess, err := database.GetSessionFull(ctx, "copilot:start-only-child-1:subagent:sub-c")
		require.NoError(t, err)
		require.NotNil(t, childSess)
		assert.Equal(t, 50, childSess.TotalOutputTokens, "child continuation must merge onto archived 20-token child")
	})

	t.Run("shutdown before earliest receipt keeps its tokens while child-only receipt suppresses overlapping parent shutdown", func(t *testing.T) {
		t.Parallel()
		t.Run("earlier shutdown before later receipt", func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
				Machine:   "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "sh-before-rec-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-15T14:00:00Z","data":{"sessionId":"sh-before-rec-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-15T14:00:01Z","data":{"content":"P1"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-15T14:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":40}}`+"\n"+
				`{"type":"session.shutdown","timestamp":"2026-09-15T14:00:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":120,"outputTokens":40}}}}}`+"\n"), 0o644))
			link := `{"type":"session.journal_link","timestamp":"2026-09-15T14:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sh-before-rec-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			// Delete seg1 and append a later receipt-backed turn: earlier shutdown tokens must remain.
			require.NoError(t, os.Remove(seg1))
			require.NoError(t, os.WriteFile(head, []byte(link+
				`{"type":"user.message","timestamp":"2026-09-15T14:05:01Z","data":{"content":"P2"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-15T14:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":60}}`+"\n"+
				`{"type":"session.usage_record","timestamp":"2026-09-15T14:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":180,"outputTokens":60}}}`+"\n"), 0o644))
			engine.SyncAll(ctx, nil)

			events, err := database.GetUsageEvents(ctx, "copilot:sh-before-rec-1")
			require.NoError(t, err)
			var totalIn, totalOut int
			for _, ev := range events {
				totalIn += ev.InputTokens
				totalOut += ev.OutputTokens
			}
			assert.Equal(t, 300, totalIn, "shutdown strictly before earliest receipt must keep its 120 input tokens")
			assert.Equal(t, 100, totalOut, "shutdown strictly before earliest receipt must keep its 40 output tokens")
		})

		t.Run("child-only archived receipt suppresses overlapping parent shutdown", func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
				Machine:   "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "child-rec-sh-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-15T14:30:00Z","data":{"sessionId":"child-rec-sh-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-15T14:30:01Z","data":{"content":"Main"}}`+"\n"+
				`{"type":"subagent.started","agentId":"sub-r","timestamp":"2026-09-15T14:30:02Z","data":{"toolCallId":"tc-r","agentDisplayName":"worker"}}`+"\n"+
				`{"type":"user.message","agentId":"sub-r","timestamp":"2026-09-15T14:30:03Z","data":{"content":"Work"}}`+"\n"+
				`{"type":"assistant.message","agentId":"sub-r","timestamp":"2026-09-15T14:30:04Z","data":{"content":"Done","model":"gpt-5","outputTokens":80}}`+"\n"+
				`{"type":"session.usage_record","agentId":"sub-r","timestamp":"2026-09-15T14:30:04Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":80}}}`+"\n"), 0o644))
			link := `{"type":"session.journal_link","timestamp":"2026-09-15T14:35:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"child-rec-sh-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
			require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

			// Delete seg1 and append a parent shutdown overlapping the child's archived receipt.
			require.NoError(t, os.Remove(seg1))
			require.NoError(t, os.WriteFile(head, []byte(link+
				`{"type":"session.shutdown","timestamp":"2026-09-15T14:35:05Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":100,"outputTokens":80}}}}}`+"\n"), 0o644))
			engine.SyncAll(ctx, nil)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-15", To: "2026-09-15"})
			require.NoError(t, err)
			assert.Equal(t, 80, daily.Totals.OutputTokens, "child-only archived receipt must prevent overlapping parent shutdown from double-counting")
		})
	})

	t.Run("model-less quit shutdown keeps archived model-backed charge and late shutdown attributes pruned child cost", func(t *testing.T) {
		t.Parallel()
		t.Run("model-less quit shutdown after model-backed shutdown", func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
				Machine:   "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "modelless-quit-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-15T15:00:00Z","data":{"sessionId":"modelless-quit-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-15T15:00:01Z","data":{"content":"P1"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-15T15:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":100}}`+"\n"+
				`{"type":"session.shutdown","timestamp":"2026-09-15T15:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
			link := `{"type":"session.journal_link","timestamp":"2026-09-15T15:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"modelless-quit-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			const sid = "copilot:modelless-quit-1"

			// Delete seg1 and append an unchanged model-less quit shutdown (same 30,000 charge, no modelMetrics).
			require.NoError(t, os.Remove(seg1))
			require.NoError(t, os.WriteFile(head, []byte(link+
				`{"type":"session.shutdown","timestamp":"2026-09-15T15:05:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
			engine.SyncAll(ctx, nil)

			usage, err := database.GetSessionUsage(ctx, sid, true)
			require.NoError(t, err)
			assert.Equal(t, int64(30_000), usage.Cost.Microdollars, "model-less quit shutdown must preserve archived 30,000 charge")
			sess, err := database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 100, sess.TotalOutputTokens)
			events, err := database.GetUsageEvents(ctx, sid)
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, "shutdown", events[0].Source)
			assert.Equal(t, "claude-sonnet-4-6", events[0].Model)
			assert.Equal(t, 200, events[0].InputTokens)
			assert.Equal(t, 100, events[0].OutputTokens)
			require.NotNil(t, events[0].Cost)
			assert.Equal(t, int64(30_000), events[0].Cost.Microdollars)
			assert.Equal(t, parser.CopilotReportedCostSource, events[0].CostSource)
		})

		t.Run("late parent shutdown attributes pruned child nanoAIU cost to child and deducts from root", func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
				Machine:   "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "pruned-child-cost-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-15T15:30:00Z","data":{"sessionId":"pruned-child-cost-1"}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-15T15:30:01Z","data":{"content":"Main"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-15T15:30:02Z","data":{"content":"Delegating","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
				`{"type":"session.usage_record","timestamp":"2026-09-15T15:30:02Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":40,"copilotUsage":{"totalNanoAiu":2000000000}}}}`+"\n"+
				`{"type":"subagent.started","agentId":"sub-p","timestamp":"2026-09-15T15:30:03Z","data":{"toolCallId":"tc-p","agentDisplayName":"worker"}}`+"\n"+
				`{"type":"user.message","agentId":"sub-p","timestamp":"2026-09-15T15:30:04Z","data":{"content":"Child task"}}`+"\n"+
				`{"type":"assistant.message","agentId":"sub-p","timestamp":"2026-09-15T15:30:05Z","data":{"content":"Child done","model":"claude-sonnet-4.6","outputTokens":60}}`+"\n"+
				`{"type":"session.usage_record","agentId":"sub-p","timestamp":"2026-09-15T15:30:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":150,"outputTokens":60,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
			link := `{"type":"session.journal_link","timestamp":"2026-09-15T15:35:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"pruned-child-cost-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
			require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
			const rootID = "copilot:pruned-child-cost-1"
			const childID = "copilot:pruned-child-cost-1:subagent:sub-p"

			// Delete seg1 and append a late inclusive parent shutdown of 30,000 microdollars (20k root + 10k child).
			require.NoError(t, os.Remove(seg1))
			require.NoError(t, os.WriteFile(head, []byte(link+
				`{"type":"session.shutdown","timestamp":"2026-09-15T15:35:05Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
			engine.SyncAll(ctx, nil)

			childUsage, err := database.GetSessionUsage(ctx, childID, true)
			require.NoError(t, err)
			assert.Equal(t, int64(10_000), childUsage.Cost.Microdollars, "pruned child must receive exact reported 10,000 microdollar cost")
			rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
			require.NoError(t, err)
			assert.Equal(t, int64(20_000), rootUsage.Cost.Microdollars, "root must deduct pruned child cost from inclusive 30,000 shutdown")
		})
	})

	t.Run("unchanged truncated parent promotes stale data version through SyncAll and ResyncAll", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "promote-dv-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-15T16:00:00Z","data":{"sessionId":"promote-dv-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-15T16:00:01Z","data":{"content":"Keep"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-15T16:00:02Z","data":{"content":"Kept","model":"gpt-5","outputTokens":25}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-15T16:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"promote-dv-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:promote-dv-1"

		// Prune seg1 so head is unchanged/truncated, then demote data_version to simulate upgrade from previous version.
		require.NoError(t, os.Remove(seg1))
		stale := db.CurrentDataVersion() - 1
		require.NoError(t, database.SetSessionDataVersion(ctx, sid, stale))

		engine.SyncAll(ctx, nil)
		assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, sid),
			"SyncAll must promote unchanged truncated Copilot parent to current data_version")
		assert.Len(t, syncenv.FetchMessages(t, database, sid), 2)

		// Demote again and verify ResyncAll completes cleanly and promotes data_version.
		require.NoError(t, database.SetSessionDataVersion(ctx, sid, stale))
		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted, "ResyncAll must not abort when unchanged truncated Copilot parent is preserved")
		assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, sid),
			"ResyncAll must promote unchanged truncated Copilot parent to current data_version")
		assert.Len(t, syncenv.FetchMessages(t, database, sid), 2)
	})

	t.Run("switching intact rotated archive from usage-only to full restores all turns without duplication", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "usage-to-full-rot-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-15T17:00:00Z","data":{"sessionId":"usage-to-full-rot-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-15T17:00:01Z","data":{"content":"Turn 1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-15T17:00:02Z","data":{"content":"Reply 1","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-15T17:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-to-full-rot-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-15T17:05:01Z","data":{"content":"Turn 2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-15T17:05:02Z","data":{"content":"Reply 2","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:usage-to-full-rot-1"

		// Switch storage policy to full transcripts by reopening the archive
		// under ArchiveContentFull and rebuilding.
		dbPath := database.Path()
		require.NoError(t, database.Close())
		fullDB, err := archivedb.Wrap(db.OpenWithArchiveContent(ctx, dbPath, config.ArchiveContentFull))
		require.NoError(t, err)
		t.Cleanup(func() { _ = fullDB.Close() })
		fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})
		res := fullEngine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)

		msgs := syncenv.FetchMessages(t, fullDB, sid)
		require.Len(t, msgs, 4)
		assert.Equal(t, []string{"Turn 1", "Reply 1", "Turn 2", "Reply 2"}, []string{
			msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content,
		})
		sess, err := fullDB.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 70, sess.TotalOutputTokens)
	})

	t.Run("incomplete journal preserves input-only archived usage record with zero messages", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "input-only-rec-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-15T18:00:00Z","data":{"sessionId":"input-only-rec-1"}}`+"\n"+
			`{"type":"session.usage_record","timestamp":"2026-09-15T18:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":500,"outputTokens":0}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-15T18:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"input-only-rec-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:input-only-rec-1"

		// Delete seg1 and append a second input-only usage record in head.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.usage_record","timestamp":"2026-09-15T18:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":250,"outputTokens":0}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var totalIn int
		for _, ev := range events {
			totalIn += ev.InputTokens
		}
		assert.Equal(t, 750, totalIn, "input-only archived usage record must be preserved and merged")
	})

	t.Run("parent replace with late shutdown clears archived child fallback usage and replays after interruption", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "replace-child-cover-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		parentLines := "" +
			`{"type":"session.start","timestamp":"2026-09-15T19:00:00Z","data":{"sessionId":"replace-child-cover-1"}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-15T19:00:01Z","data":{"content":"P1"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-15T19:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":100}}` + "\n"
		childLines := "" +
			`{"type":"subagent.started","agentId":"sub-rc","timestamp":"2026-09-15T19:00:03Z","data":{"toolCallId":"tc-rc","agentDisplayName":"worker"}}` + "\n" +
			`{"type":"user.message","agentId":"sub-rc","timestamp":"2026-09-15T19:00:04Z","data":{"content":"C1"}}` + "\n" +
			`{"type":"assistant.message","agentId":"sub-rc","timestamp":"2026-09-15T19:00:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":50}}` + "\n"
		link := `{"type":"session.journal_link","timestamp":"2026-09-15T19:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"replace-child-cover-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(parentLines+childLines), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		// Rewrite seg1 keeping all parent messages (so parent takes HistoryReplace!) while removing child lines and adding an inclusive shutdown.
		require.NoError(t, os.WriteFile(seg1, []byte(parentLines), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.shutdown","timestamp":"2026-09-15T19:05:05Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":300,"outputTokens":150}}}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-15", To: "2026-09-15"})
		require.NoError(t, err)
		assert.Equal(t, 150, daily.Totals.OutputTokens, "HistoryReplace with late parent shutdown must clear archived child fallback usage")
		const childID = "copilot:replace-child-cover-1:subagent:sub-rc"
		parentEvents, err := database.GetUsageEvents(ctx, "copilot:replace-child-cover-1")
		require.NoError(t, err)
		var shutdownOutput int
		for _, ev := range parentEvents {
			if ev.Source == "shutdown" {
				shutdownOutput += ev.OutputTokens
			}
		}
		assert.Equal(t, 150, shutdownOutput, "parent shutdown must retain 150 output tokens")
		childMsgsBefore := syncenv.FetchMessages(t, database, childID)
		require.Len(t, childMsgsBefore, 2)
		assert.Empty(t, childMsgsBefore[1].TokenUsage, "HistoryReplace with late parent shutdown must clear child fallback usage before replay")

		// Simulate an interruption between parent commit and child cleanup by restoring child fallback usage,
		// then verify a subsequent truncated sync replays descendant cleanup even when parent is unchanged.
		_, err = database.Writer().ExecContext(ctx,
			`UPDATE messages SET token_usage = '{"output_tokens":50}', usage_output_tokens = 50 WHERE session_id = ? AND ordinal = 1`,
			childID,
		)
		require.NoError(t, err)
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, "copilot:replace-child-cover-1"))

		childMsgs := syncenv.FetchMessages(t, database, childID)
		require.Len(t, childMsgs, 2)
		assert.Empty(t, childMsgs[1].TokenUsage, "replayable descendant cleanup must clear remaining child fallback usage")
	})

	t.Run("distinct event IDs prevent collapsing identical replies and corrected store row replaces stale usage", func(t *testing.T) {
		t.Parallel()
		t.Run("distinct event IDs keep identical replies separate", func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
				Machine:   "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "distinct-id-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			seg1 := filepath.Join(sessDir, "events.1.jsonl")
			head := filepath.Join(sessDir, "events.jsonl")
			require.NoError(t, os.WriteFile(seg1, []byte(""+
				`{"type":"session.start","timestamp":"2026-09-15T20:00:00Z","data":{"sessionId":"distinct-id-1"}}`+"\n"+
				`{"type":"user.message","id":"u-1","timestamp":"2026-09-15T20:00:01Z","data":{"content":"Ping"}}`+"\n"+
				`{"type":"assistant.message","id":"a-1","timestamp":"2026-09-15T20:00:02Z","data":{"content":"OK","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))
			link := `{"type":"session.journal_link","timestamp":"2026-09-15T20:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"distinct-id-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			const sid = "copilot:distinct-id-1"

			// Delete seg1 and append an identical-content turn with same timestamp but distinct event IDs.
			require.NoError(t, os.Remove(seg1))
			require.NoError(t, os.WriteFile(head, []byte(link+
				`{"type":"user.message","id":"u-2","timestamp":"2026-09-15T20:00:01Z","data":{"content":"Ping"}}`+"\n"+
				`{"type":"assistant.message","id":"a-2","timestamp":"2026-09-15T20:00:02Z","data":{"content":"OK","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))
			engine.SyncAll(ctx, nil)

			msgs := syncenv.FetchMessages(t, database, sid)
			require.Len(t, msgs, 4, "distinct event IDs must prevent collapsing two identical turns")
			sess, err := database.GetSessionFull(ctx, sid)
			require.NoError(t, err)
			assert.Equal(t, 20, sess.TotalOutputTokens)
		})

		t.Run("corrected session-store row replaces stale archived usage", func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			copilotDir := t.TempDir()
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
				Machine:   "local",
			})

			sessDir := filepath.Join(copilotDir, "session-state", "store-correct-1")
			require.NoError(t, os.MkdirAll(sessDir, 0o755))
			head := filepath.Join(sessDir, "events.jsonl")
			link := `{"type":"session.journal_link","timestamp":"2026-09-15T20:35:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"store-correct-1","version":1}}` + "\n"
			require.NoError(t, os.WriteFile(head, []byte(link+
				`{"type":"user.message","timestamp":"2026-09-15T20:35:01Z","data":{"content":"P1"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-09-15T20:35:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))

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
				INSERT INTO sessions(id) VALUES ('store-correct-1');
				INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
				VALUES (1, 'store-correct-1', 'gpt-5', 100, 50, '2026-09-15T20:35:02Z');
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			const sid = "copilot:store-correct-1"

			// Correct the store row in place for the same durable key session-store:1.
			_, err = storeDB.ExecContext(ctx, `UPDATE assistant_usage_events SET input_tokens = 240, output_tokens = 90 WHERE id = 1`)
			require.NoError(t, err)
			require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

			events, err := database.GetUsageEvents(ctx, sid)
			require.NoError(t, err)
			var storeIn, storeOut int
			for _, ev := range events {
				if ev.DedupKey == "session-store:1" {
					storeIn += ev.InputTokens
					storeOut += ev.OutputTokens
				}
			}
			assert.Equal(t, 240, storeIn, "corrected session-store input tokens must replace stale archived row")
			assert.Equal(t, 90, storeOut, "corrected session-store output tokens must replace stale archived row")
		})
	})
}

func TestCopilotJournalRegressionFixes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("store request key stays stable when charged shutdown arrives after pruning predecessor", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "store-key-stable-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T10:00:00Z","data":{"sessionId":"store-key-stable-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-16T10:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-16T10:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":50}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"store-key-stable-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))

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
			INSERT INTO sessions(id) VALUES ('store-key-stable-1');
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
			VALUES (1, 'store-key-stable-1', 'claude-sonnet-4.6', 100, 50, '2026-09-16T10:00:02Z');
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:store-key-stable-1"

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.shutdown","timestamp":"2026-09-16T10:05:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 50, sess.TotalOutputTokens)
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-16", To: "2026-09-16"})
		require.NoError(t, err)
		assert.Equal(t, 50, daily.Totals.OutputTokens)
		usage, err := database.GetSessionUsage(ctx, sid, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), usage.Cost.Microdollars)
	})

	t.Run("skewed receipt and session-store row deduplicate whether store appears or disappears", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"store_appears", "store_disappears"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				database := dbtest.OpenTestDB(t)
				copilotDir := t.TempDir()
				engine := sync.NewEngine(ctx, database, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
					Machine:   "local",
				})

				idSuffix := "skew-" + mode
				sessDir := filepath.Join(copilotDir, "session-state", idSuffix)
				require.NoError(t, os.MkdirAll(sessDir, 0o755))
				seg1 := filepath.Join(sessDir, "events.1.jsonl")
				head := filepath.Join(sessDir, "events.jsonl")
				link := `{"type":"session.journal_link","timestamp":"2026-09-16T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"` + idSuffix + `","version":1}}` + "\n"
				receiptLine := `{"type":"session.usage_record","id":"r-1","timestamp":"2026-09-16T10:05:01Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":50}}}` + "\n"
				require.NoError(t, os.WriteFile(seg1, []byte(""+
					`{"type":"session.start","timestamp":"2026-09-16T10:00:00Z","data":{"sessionId":"`+idSuffix+`"}}`+"\n"+
					`{"type":"user.message","timestamp":"2026-09-16T10:00:01Z","data":{"content":"P1"}}`+"\n"+
					`{"type":"assistant.message","timestamp":"2026-09-16T10:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
				require.NoError(t, os.WriteFile(head, []byte(link+receiptLine), 0o644))

				storePath := filepath.Join(copilotDir, "session-store.db")
				createStore := func() *sql.DB {
					sdb, err := sql.Open("sqlite3", storePath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = sdb.Close() })
					_, err = sdb.ExecContext(ctx, `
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
						INSERT INTO sessions(id) VALUES (?);
						INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
						VALUES (1, ?, 'gpt-5', 100, 50, '2026-09-16T10:05:02Z');
					`, idSuffix, idSuffix)
					require.NoError(t, err)
					return sdb
				}

				if mode == "store_disappears" {
					sdb := createStore()
					require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
					require.NoError(t, sdb.Close())
					require.NoError(t, os.Remove(storePath))
				} else {
					require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
					_ = createStore()
				}

				require.NoError(t, os.Remove(seg1))
				require.NoError(t, engine.SyncSingleSessionContext(ctx, "copilot:"+idSuffix))

				sess, err := database.GetSessionFull(ctx, "copilot:"+idSuffix)
				require.NoError(t, err)
				assert.Equal(t, 50, sess.TotalOutputTokens)
			})
		}
	})

	t.Run("restoring intermediate segment pairs earlier receipt with archived reply", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "restore-receipt-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		linkHead := `{"type":"session.journal_link","timestamp":"2026-09-16T11:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"restore-receipt-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(linkHead+
			`{"type":"assistant.message","timestamp":"2026-09-16T11:10:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:restore-receipt-1"

		// Restore intermediate seg2 carrying the turn prompt and earlier receipt (with seg1 still missing).
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-16T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"restore-receipt-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-16T11:09:45Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"session.usage_record","id":"r-restored","timestamp":"2026-09-16T11:09:50Z","data":{"usage":{"model":"gpt-5","inputTokens":120,"outputTokens":50}}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 50, sess.TotalOutputTokens)
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-16", To: "2026-09-16"})
		require.NoError(t, err)
		assert.Equal(t, 50, daily.Totals.OutputTokens)
		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		foundReceipt := false
		for _, ev := range events {
			if ev.Source == "usage-record" && ev.InputTokens == 120 && ev.OutputTokens == 50 {
				foundReceipt = true
			}
		}
		assert.True(t, foundReceipt, "stored usage must include the restored receipt with 120 input and 50 output tokens")
	})

	t.Run("cleanly shortened predecessor removing child receipt supersedes overlapping parent shutdown", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "replace-child-receipt-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		parentLines := "" +
			`{"type":"session.start","timestamp":"2026-09-16T12:00:00Z","data":{"sessionId":"replace-child-receipt-1"}}` + "\n" +
			`{"type":"user.message","timestamp":"2026-09-16T12:00:01Z","data":{"content":"P1"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-16T12:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":40}}` + "\n"
		childLines := "" +
			`{"type":"subagent.started","agentId":"sub-r","timestamp":"2026-09-16T12:00:03Z","data":{"toolCallId":"tc-r","agentDisplayName":"worker"}}` + "\n" +
			`{"type":"user.message","agentId":"sub-r","timestamp":"2026-09-16T12:00:04Z","data":{"content":"C1"}}` + "\n" +
			`{"type":"assistant.message","agentId":"sub-r","timestamp":"2026-09-16T12:00:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":60}}` + "\n" +
			`{"type":"session.usage_record","id":"cr-1","agentId":"sub-r","timestamp":"2026-09-16T12:00:05Z","data":{"usage":{"model":"gpt-5","inputTokens":150,"outputTokens":60}}}` + "\n"
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T12:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"replace-child-receipt-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(parentLines+childLines), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		// Rewrite seg1 without child lines (parent keeps all its messages -> HistoryReplace) and append inclusive shutdown.
		require.NoError(t, os.WriteFile(seg1, []byte(parentLines), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.shutdown","timestamp":"2026-09-16T12:05:05Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":250,"outputTokens":100}}}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-16", To: "2026-09-16"})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens, "inclusive parent shutdown must not double-count archived child receipt")
	})

	t.Run("pruned child receipt and new child receipt both accumulate into first parent shutdown", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "child-first-sh-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T13:00:00Z","data":{"sessionId":"child-first-sh-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-16T13:00:01Z","data":{"content":"Main"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-16T13:00:02Z","data":{"content":"Delegating","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-c","timestamp":"2026-09-16T13:00:03Z","data":{"toolCallId":"tc-c","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-c","timestamp":"2026-09-16T13:00:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-c","timestamp":"2026-09-16T13:00:05Z","data":{"content":"CA1","model":"claude-sonnet-4.6","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-old","agentId":"sub-c","timestamp":"2026-09-16T13:00:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T13:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"child-first-sh-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"assistant.message","agentId":"sub-c","timestamp":"2026-09-16T13:05:02Z","data":{"content":"CA2","model":"claude-sonnet-4.6","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-new","agentId":"sub-c","timestamp":"2026-09-16T13:05:02Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"copilotUsage":{"totalNanoAiu":2000000000}}}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-16T13:05:05Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		const rootID = "copilot:child-first-sh-1"
		const childID = "copilot:child-first-sh-1:subagent:sub-c"
		childUsage, err := database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), childUsage.Cost.Microdollars, "child must receive both 10k pruned and 20k new microdollars")
		rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(20_000), rootUsage.Cost.Microdollars, "root must deduct total 30k child cost from 50k shutdown")
	})

	t.Run("child-only continuation after split shutdown clears stale parent charge and supersedes parent shutdown tokens", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "child-cont-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T14:00:00Z","data":{"sessionId":"child-cont-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-16T14:00:01Z","data":{"content":"Main"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-16T14:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"session.usage_record","id":"pr-1","timestamp":"2026-09-16T14:00:02Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":40,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-16T14:00:10Z","data":{"totalNanoAiu":2000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T14:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"child-cont-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Delete seg1 and append only a child receipt after the archived shutdown.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"sub-after","timestamp":"2026-09-16T14:05:01Z","data":{"toolCallId":"tc-after","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-after","timestamp":"2026-09-16T14:05:02Z","data":{"content":"C2"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-after","timestamp":"2026-09-16T14:05:03Z","data":{"content":"CA2","model":"claude-sonnet-4.6","outputTokens":60}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-after","agentId":"sub-after","timestamp":"2026-09-16T14:05:03Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":150,"outputTokens":60,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		const rootID = "copilot:child-cont-1"
		rootEvents, err := database.GetUsageEvents(ctx, rootID)
		require.NoError(t, err)
		foundParentReceipt := false
		for _, ev := range rootEvents {
			assert.NotEqual(t, parser.CopilotReportedCostSource, ev.CostSource, "stale parent reported charge must clear after child-only continuation")
			assert.NotEqual(t, "copilot-settled", ev.CostSource, "stale parent reported charge must clear after child-only continuation")
			if ev.Source == "usage-record" && ev.InputTokens == 100 && ev.OutputTokens == 40 {
				foundParentReceipt = true
			}
		}
		assert.True(t, foundParentReceipt, "original parent receipt (100 in / 40 out) must remain intact")
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-16", To: "2026-09-16"})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens, "combined parent (40) and child (60) output must equal 100 tokens")
	})

	t.Run("distinct receipt event IDs with identical timestamp and tokens survive pruning", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "distinct-receipt-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T15:00:00Z","data":{"sessionId":"distinct-receipt-1"}}`+"\n"+
			`{"type":"session.usage_record","id":"rcpt-1","timestamp":"2026-09-16T15:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":50}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T15:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"distinct-receipt-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.usage_record","id":"rcpt-2","timestamp":"2026-09-16T15:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":50}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, "copilot:distinct-receipt-1")
		require.NoError(t, err)
		assert.Equal(t, 100, sess.TotalOutputTokens)
	})

	t.Run("pruned model_change matches reply by event ID and recovers model on restore", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "model-change-id-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		seg1Content := "" +
			`{"type":"session.start","timestamp":"2026-09-16T16:00:00Z","data":{"sessionId":"model-change-id-1"}}` + "\n" +
			`{"type":"session.model_change","timestamp":"2026-09-16T16:00:00Z","data":{"newModel":"gpt-5"}}` + "\n"
		headContent := "" +
			`{"type":"session.journal_link","timestamp":"2026-09-16T16:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"model-change-id-1","version":1}}` + "\n" +
			`{"type":"user.message","id":"u-1","timestamp":"2026-09-16T16:05:01Z","data":{"content":"P1"}}` + "\n" +
			`{"type":"assistant.message","id":"a-1","timestamp":"2026-09-16T16:05:02Z","data":{"content":"A1","outputTokens":40}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(seg1Content), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(headContent), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:model-change-id-1"

		// Prune seg1 so head reply loses inherited model, then append a second turn: must not duplicate a-1.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(headContent+
			`{"type":"user.message","id":"u-2","timestamp":"2026-09-16T16:06:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","id":"a-2","timestamp":"2026-09-16T16:06:02Z","data":{"content":"A2","outputTokens":30}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4)
		assert.Equal(t, "gpt-5", msgs[1].Model, "archived inherited model must survive pruned model_change")

		// Restore seg1 and verify a-2 also recovers inherited model without duplication.
		require.NoError(t, os.WriteFile(seg1, []byte(seg1Content), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		msgs = syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4)
		assert.Equal(t, "gpt-5", msgs[1].Model)
		assert.Equal(t, "gpt-5", msgs[3].Model)
	})

	t.Run("pre-chain checkpoint in intermediate segment preserves order and avoids duplication on restore", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "prechain-mid-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-16T17:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"prechain-mid-1","version":1}}`+"\n"+
			`{"type":"user.message","id":"u-pre","checkpoint":true,"timestamp":"2026-09-16T17:00:01Z","data":{"content":"Early prompt"}}`+"\n"+
			`{"type":"user.message","id":"u-mid","timestamp":"2026-09-16T17:05:01Z","data":{"content":"Middle prompt"}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-16T17:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"prechain-mid-1","version":1}}`+"\n"+
			`{"type":"assistant.message","id":"a-pre","checkpoint":true,"timestamp":"2026-09-16T17:00:02Z","data":{"content":"Early answer","model":"gpt-5","outputTokens":25}}`+"\n"+
			`{"type":"assistant.message","id":"a-head","timestamp":"2026-09-16T17:10:02Z","data":{"content":"Head answer","model":"gpt-5","outputTokens":35}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:prechain-mid-1"

		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4)
		assert.Equal(t, []string{"Early prompt", "Early answer", "Middle prompt", "Head answer"}, []string{
			msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content,
		})

		// Restore seg1 carrying the original early turn and verify no duplication.
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T17:00:00Z","data":{"sessionId":"prechain-mid-1"}}`+"\n"+
			`{"type":"user.message","id":"u-pre","timestamp":"2026-09-16T17:00:01Z","data":{"content":"Early prompt"}}`+"\n"+
			`{"type":"assistant.message","id":"a-pre","timestamp":"2026-09-16T17:00:02Z","data":{"content":"Early answer","model":"gpt-5","outputTokens":25}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		msgs = syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4)
		assert.Equal(t, []string{"Early prompt", "Early answer", "Middle prompt", "Head answer"}, []string{
			msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content,
		})
	})

	t.Run("usage-only to full upgrade preserves subagent link and omitted prompt counts across syncs", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "usage-subagent-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T18:00:00Z","data":{"sessionId":"usage-subagent-1"}}`+"\n"+
			`{"type":"user.message","id":"u1","timestamp":"2026-09-16T18:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a1","timestamp":"2026-09-16T18:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))
		headBase := "" +
			`{"type":"session.journal_link","timestamp":"2026-09-16T18:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-subagent-1","version":1}}` + "\n" +
			`{"type":"user.message","id":"u2","timestamp":"2026-09-16T18:05:01Z","data":{"content":"P2"}}` + "\n" +
			`{"type":"assistant.message","id":"a2","timestamp":"2026-09-16T18:05:02Z","data":{"content":"Delegating","model":"gpt-5","outputTokens":30,"toolRequests":[{"toolCallId":"tc-u","name":"task","arguments":{"description":"work"}}]}}` + "\n"
		headLaunch := "" +
			`{"type":"subagent.started","agentId":"sub-u","timestamp":"2026-09-16T18:05:03Z","data":{"toolCallId":"tc-u","agentDisplayName":"worker"}}` + "\n" +
			`{"type":"user.message","agentId":"sub-u","timestamp":"2026-09-16T18:05:04Z","data":{"content":"Sub"}}` + "\n" +
			`{"type":"assistant.message","agentId":"sub-u","timestamp":"2026-09-16T18:05:05Z","data":{"content":"SubDone","model":"gpt-5","outputTokens":10}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(headBase+headLaunch), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:usage-subagent-1"
		const childID = "copilot:usage-subagent-1:subagent:sub-u"

		// Prune seg1 and omit subagent.started from head during upgrade while
		// retaining the delegating message, then reopen as ArchiveContentFull
		// and rebuild. The archived delegation link must survive upgrade and append.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(headBase), 0o644))
		dbPath := database.Path()
		require.NoError(t, database.Close())
		fullDB, err := archivedb.Wrap(db.OpenWithArchiveContent(ctx, dbPath, config.ArchiveContentFull))
		require.NoError(t, err)
		t.Cleanup(func() { _ = fullDB.Close() })
		fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})
		res := fullEngine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)

		msgs := syncenv.FetchMessages(t, fullDB, sid)
		require.Len(t, msgs, 3, "a1 stub + u2 + a2 upgraded without duplicating a2")
		assert.Equal(t, "Delegating", msgs[2].Content)
		require.Len(t, msgs[2].ToolCalls, 1)
		assert.Equal(t, childID, msgs[2].ToolCalls[0].SubagentSessionID, "archived delegation link must survive usage-only to full upgrade without replaying launch event")
		sess, err := fullDB.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 2, sess.UserMessageCount, "omitted P1 prompt must remain counted after upgrade")
		assert.Equal(t, 4, sess.MessageCount)

		// Append P3/A3 and verify omitted P1 count and delegation link stay intact across subsequent syncs.
		require.NoError(t, os.WriteFile(head, []byte(headBase+
			`{"type":"user.message","id":"u3","timestamp":"2026-09-16T18:06:01Z","data":{"content":"P3"}}`+"\n"+
			`{"type":"assistant.message","id":"a3","timestamp":"2026-09-16T18:06:02Z","data":{"content":"A3","model":"gpt-5","outputTokens":15}}`+"\n"), 0o644))
		fullEngine.SyncAll(ctx, nil)
		msgs = syncenv.FetchMessages(t, fullDB, sid)
		require.Len(t, msgs, 5)
		require.Len(t, msgs[2].ToolCalls, 1)
		assert.Equal(t, childID, msgs[2].ToolCalls[0].SubagentSessionID, "delegation link must survive subsequent appends")
		sess, err = fullDB.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 3, sess.UserMessageCount, "omitted P1 prompt must stay counted across later syncs")
		assert.Equal(t, 6, sess.MessageCount)
	})

	t.Run("full to usage-only policy switch aligns replies after pruned predecessor prompt", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "full-to-usage-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T19:00:00Z","data":{"sessionId":"full-to-usage-1"}}`+"\n"+
			`{"type":"user.message","id":"u1","timestamp":"2026-09-16T19:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a1","timestamp":"2026-09-16T19:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))
		headBase := "" +
			`{"type":"session.journal_link","timestamp":"2026-09-16T19:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"full-to-usage-1","version":1}}` + "\n" +
			`{"type":"user.message","id":"u2","timestamp":"2026-09-16T19:05:01Z","data":{"content":"P2"}}` + "\n" +
			`{"type":"assistant.message","id":"a2","timestamp":"2026-09-16T19:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":30}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(headBase), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:full-to-usage-1"

		require.NoError(t, os.Remove(seg1))
		dbPath := database.Path()
		require.NoError(t, database.Close())
		usageDB, err := archivedb.Wrap(db.OpenWithArchiveContent(ctx, dbPath, config.ArchiveContentUsage))
		require.NoError(t, err)
		t.Cleanup(func() { _ = usageDB.Close() })
		usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})
		require.NoError(t, os.WriteFile(head, []byte(headBase+
			`{"type":"user.message","id":"u3","timestamp":"2026-09-16T19:06:01Z","data":{"content":"P3"}}`+"\n"+
			`{"type":"assistant.message","id":"a3","timestamp":"2026-09-16T19:06:02Z","data":{"content":"A3","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
		usageEngine.SyncAll(ctx, nil)

		sess, err := usageDB.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 90, sess.TotalOutputTokens, "full-to-usage switch must not duplicate a2")
	})

	t.Run("cleanly shortened usage-only predecessor removing prompt preserves prompt count", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "short-usage-prompt-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T20:00:00Z","data":{"sessionId":"short-usage-prompt-1"}}`+"\n"+
			`{"type":"user.message","id":"u1","timestamp":"2026-09-16T20:00:01Z","data":{"content":"P1"}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T20:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"short-usage-prompt-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","id":"u2","timestamp":"2026-09-16T20:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","id":"a2","timestamp":"2026-09-16T20:05:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:short-usage-prompt-1"

		// Shorten seg1 to drop u1 while keeping session.start so chain still appears intact.
		require.NoError(t, os.WriteFile(seg1, []byte(
			`{"type":"session.start","timestamp":"2026-09-16T20:00:00Z","data":{"sessionId":"short-usage-prompt-1"}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 2, sess.UserMessageCount, "shortened usage-only predecessor must not lose archived prompt count")
	})

	t.Run("remote contributor resync transfers deferred Copilot post-orphan work", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		remoteDir := t.TempDir()
		remoteCfg := sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {remoteDir}},
			Machine:   "remote-box",
			IDPrefix:  "remote-box:",
		}
		remoteEngine := sync.NewEngine(ctx, database, remoteCfg)

		sessDir := filepath.Join(remoteDir, "session-state", "contrib-post-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T21:00:00Z","data":{"sessionId":"contrib-post-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-16T21:00:01Z","data":{"content":"Main"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-16T21:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-rc","timestamp":"2026-09-16T21:00:03Z","data":{"toolCallId":"tc-rc","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-rc","timestamp":"2026-09-16T21:00:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-rc","timestamp":"2026-09-16T21:00:05Z","data":{"content":"CA1","model":"claude-sonnet-4.6","outputTokens":60}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-rc","agentId":"sub-rc","timestamp":"2026-09-16T21:00:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":150,"outputTokens":60,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-16T21:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"contrib-post-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, remoteEngine.SyncAll(ctx, nil).Synced)

		// Prune seg1 and add late parent shutdown, then rebuild via host ResyncAllWithOptions with remote contributor.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.shutdown","timestamp":"2026-09-16T21:05:05Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		hostEngine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "local"})
		stats, err := hostEngine.ResyncAllWithOptions(ctx, nil, sync.RebuildOptions{
			Contributors: []sync.RebuildContributor{{Name: "remote-box", Config: remoteCfg}},
		})
		require.NoError(t, err)
		require.False(t, stats.Aborted)

		const rootID = "remote-box:copilot:contrib-post-1"
		const childID = "remote-box:copilot:contrib-post-1:subagent:sub-rc"
		assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, rootID))
		childUsage, err := database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(10_000), childUsage.Cost.Microdollars, "contributor rebuild must attribute pruned child cost")
		rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(20_000), rootUsage.Cost.Microdollars, "contributor rebuild must deduct child cost from root")
	})

	t.Run("empty first-import incomplete head resolves without failing child promotion", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "empty-head-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-16T22:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"empty-head-1","version":1}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-only","timestamp":"2026-09-16T22:05:01Z","data":{"toolCallId":"tc-only","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-only","timestamp":"2026-09-16T22:05:02Z","data":{"content":"Only child"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-only","timestamp":"2026-09-16T22:05:03Z","data":{"content":"Child reply","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))

		stats := engine.SyncAll(ctx, nil)
		assert.Zero(t, stats.Failed, "empty incomplete parent placeholder must not fail source completion")
		const childID = "copilot:empty-head-1:subagent:sub-only"
		assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, childID))
	})

	t.Run("archived model-specific shutdown suppresses fallback tokens for restored earlier reply", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "archived-sh-cover-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-16T23:00:00Z","data":{"sessionId":"archived-sh-cover-1"}}`+"\n"+
			`{"type":"user.message","id":"u1","timestamp":"2026-09-16T23:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a1","timestamp":"2026-09-16T23:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":50}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-16T23:00:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link2 := `{"type":"session.journal_link","timestamp":"2026-09-16T23:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"archived-sh-cover-1","version":1}}` + "\n"
		linkHead := `{"type":"session.journal_link","timestamp":"2026-09-16T23:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"archived-sh-cover-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg2, []byte(link2), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(linkHead), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:archived-sh-cover-1"

		// Remove seg1 (which held the model-specific shutdown) and restore a pre-shutdown reply in seg2.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(seg2, []byte(link2+
			`{"type":"user.message","id":"u-pre","timestamp":"2026-09-16T23:00:04Z","data":{"content":"P1b"}}`+"\n"+
			`{"type":"assistant.message","id":"a-pre","timestamp":"2026-09-16T23:00:05Z","data":{"content":"A1b","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-16", To: "2026-09-16"})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens, "archived model-specific shutdown must cover restored pre-shutdown reply")
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 4, "restored prompt and reply must both be stored alongside original turn")
		assert.Equal(t, []string{"P1", "A1", "P1b", "A1b"}, []string{
			msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content,
		})
		assert.Empty(t, msgs[3].TokenUsage, "restored pre-shutdown reply must not carry fallback TokenUsage")
	})

	t.Run("copilot model-backed shutdown does not clear externally linked Claude child usage", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		claudeDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCopilot: {copilotDir},
				parser.AgentClaude:  {claudeDir},
			},
			Machine: "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "ext-claude-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T10:00:00Z","data":{"sessionId":"ext-claude-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T10:00:01Z","data":{"content":"Start"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T10:00:02Z","data":{"content":"Done","model":"gpt-5","outputTokens":40}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"ext-claude-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))

		claudeProj := filepath.Join(claudeDir, "proj-a")
		require.NoError(t, os.MkdirAll(claudeProj, 0o755))
		claudeFile := filepath.Join(claudeProj, "claude-ext-1.jsonl")
		require.NoError(t, os.WriteFile(claudeFile, []byte(""+
			`{"type":"user","uuid":"cu-1","sessionId":"claude-ext-1","timestamp":"2026-09-17T10:01:00Z","message":{"role":"user","content":"Analyze"}}`+"\n"+
			`{"type":"assistant","uuid":"ca-1","parentUuid":"cu-1","sessionId":"claude-ext-1","timestamp":"2026-09-17T10:01:05Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Result"}],"usage":{"input_tokens":200,"output_tokens":60}}}`+"\n"), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		const rootID = "copilot:ext-claude-1"
		const claudeID = "claude-ext-1"
		_, err := database.SetSessionExternalParent(ctx, claudeID, rootID)
		require.NoError(t, err)

		// Prune Copilot predecessor and sync parent with a model-backed shutdown.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.shutdown","timestamp":"2026-09-17T10:05:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":100,"outputTokens":40}}}}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, rootID))

		claudeMsgs := syncenv.FetchMessages(t, database, claudeID)
		require.Len(t, claudeMsgs, 2)
		assert.NotEmpty(t, claudeMsgs[1].TokenUsage, "externally linked Claude session must keep its token usage")
		claudeSess, err := database.GetSessionFull(ctx, claudeID)
		require.NoError(t, err)
		assert.Equal(t, 60, claudeSess.TotalOutputTokens)
	})

	t.Run("shortened predecessor with checkpoint in head preserves chronological order without duplicating reply", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "chk-order-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		seg1Start := `{"type":"session.start","timestamp":"2026-09-17T11:00:00Z","data":{"sessionId":"chk-order-1"}}` + "\n"
		seg1A := `{"type":"user.message","id":"u-a","timestamp":"2026-09-17T11:00:01Z","data":{"content":"Prompt A"}}` + "\n" +
			`{"type":"assistant.message","id":"a-a","timestamp":"2026-09-17T11:00:02Z","data":{"content":"Reply A","model":"gpt-5","outputTokens":40}}` + "\n"
		seg2B := `{"type":"session.journal_link","timestamp":"2026-09-17T11:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"chk-order-1","version":1}}` + "\n" +
			`{"type":"user.message","id":"u-b","timestamp":"2026-09-17T11:05:01Z","data":{"content":"Prompt B"}}` + "\n" +
			`{"type":"assistant.message","id":"a-b","timestamp":"2026-09-17T11:05:02Z","data":{"content":"Reply B","model":"gpt-5","outputTokens":70}}` + "\n"
		headC := `{"type":"session.journal_link","timestamp":"2026-09-17T11:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"chk-order-1","version":1}}` + "\n" +
			`{"type":"assistant.message","id":"a-a","checkpoint":true,"timestamp":"2026-09-17T11:00:02Z","data":{"content":"Reply A","model":"gpt-5","outputTokens":40}}` + "\n" +
			`{"type":"user.message","id":"u-c","timestamp":"2026-09-17T11:10:01Z","data":{"content":"Prompt C"}}` + "\n" +
			`{"type":"assistant.message","id":"a-c","timestamp":"2026-09-17T11:10:02Z","data":{"content":"Reply C","model":"gpt-5","outputTokens":80}}` + "\n"
		require.NoError(t, os.WriteFile(seg1, []byte(seg1Start+seg1A), 0o644))
		require.NoError(t, os.WriteFile(seg2, []byte(seg2B), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(headC), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:chk-order-1"

		// Cleanly truncate Reply A out of seg1 while leaving seg1 valid.
		require.NoError(t, os.WriteFile(seg1, []byte(seg1Start), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		msgs := syncenv.FetchMessages(t, database, sid)
		contents := make([]string, len(msgs))
		for i, m := range msgs {
			contents[i] = m.Content
		}
		assert.Equal(t, []string{"Prompt A", "Reply A", "Prompt B", "Reply B", "Prompt C", "Reply C"}, contents)
		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 190, sess.TotalOutputTokens)

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		sess, err = database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 190, sess.TotalOutputTokens)
	})

	t.Run("resumed cumulative settled shutdown after pruned reported shutdown does not double-count cost", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "resumed-sh-cost-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T12:00:00Z","data":{"sessionId":"resumed-sh-cost-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T12:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T12:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T12:00:10Z","data":{"totalNanoAiu":2000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":40}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T12:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"resumed-sh-cost-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:resumed-sh-cost-1"

		// Prune seg1 and sync a reply, cumulative 5B shutdown, and another reply together.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-17T12:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T12:05:02Z","data":{"content":"A2","model":"claude-sonnet-4.6","outputTokens":50}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T12:05:10Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":120,"outputTokens":50}}}}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T12:06:01Z","data":{"content":"P3"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T12:06:02Z","data":{"content":"A3","model":"claude-sonnet-4.6","outputTokens":20}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var settledMicros int64
		for _, ev := range events {
			if ev.Source == "shutdown" && ev.Cost != nil {
				settledMicros += ev.Cost.Microdollars
			}
		}
		assert.Equal(t, int64(50_000), settledMicros, "cumulative 5B shutdown after archived 2B shutdown must settle to 50k total, not 70k")

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		events, err = database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		settledMicros = 0
		for _, ev := range events {
			if ev.Source == "shutdown" && ev.Cost != nil {
				settledMicros += ev.Cost.Microdollars
			}
		}
		assert.Equal(t, int64(50_000), settledMicros, "rebuild must preserve 50k settled shutdown total")
	})

	t.Run("skewed store replacement for archived child receipt does not double-charge child or double-deduct parent", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "skew-store-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T13:00:00Z","data":{"sessionId":"skew-store-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T13:00:01Z","data":{"content":"Main"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T13:00:02Z","data":{"content":"Delegating","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-s","timestamp":"2026-09-17T13:00:03Z","data":{"toolCallId":"tc-s","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-s","timestamp":"2026-09-17T13:00:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-s","timestamp":"2026-09-17T13:00:05Z","data":{"content":"CA1","model":"claude-sonnet-4.6","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-s1","agentId":"sub-s","timestamp":"2026-09-17T13:00:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T13:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"skew-store-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

		// Prune seg1, recover session-store.db with +2s skewed child request (1B nanoAIU), and append first 5B shutdown.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"session.shutdown","timestamp":"2026-09-17T13:05:10Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}`+"\n"), 0o644))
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
				created_at TEXT NOT NULL,
				agent_id TEXT NOT NULL DEFAULT '',
				total_nano_aiu INTEGER NOT NULL DEFAULT 0
			);
			INSERT INTO sessions(id) VALUES ('skew-store-1');
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at, agent_id, total_nano_aiu)
			VALUES
				(1, 'skew-store-1', 'claude-sonnet-4.6', 100, 40, '2026-09-17T13:00:02Z', '', 4000000000),
				(2, 'skew-store-1', 'claude-sonnet-4.6', 100, 30, '2026-09-17T13:00:07Z', 'sub-s', 1000000000);
		`)
		require.NoError(t, err)
		engine.SyncAll(ctx, nil)

		const rootID = "copilot:skew-store-1"
		const childID = "copilot:skew-store-1:subagent:sub-s"
		childUsage, err := database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(10_000), childUsage.Cost.Microdollars, "child must be charged 10k once, not 20k")
		rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(40_000), rootUsage.Cost.Microdollars, "root must deduct 10k once (40k remaining), not 20k")
	})

	t.Run("restored reply with archived store row when store disappears does not double-count output", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "arch-store-restore-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		linkHead := `{"type":"session.journal_link","timestamp":"2026-09-17T14:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"arch-store-restore-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(linkHead+
			`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-17T14:00:00Z","data":{"sessionId":"arch-store-restore-1"}}`+"\n"), 0o644))

		storePath := filepath.Join(copilotDir, "session-store.db")
		storeDB, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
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
			INSERT INTO sessions(id) VALUES ('arch-store-restore-1');
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
			VALUES (1, 'arch-store-restore-1', 'gpt-5', 100, 50, '2026-09-17T14:05:02Z');
		`)
		require.NoError(t, err)
		require.NoError(t, storeDB.Close())
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:arch-store-restore-1"

		// Remove session-store.db and restore seg2 carrying the reply (seg1 still missing).
		require.NoError(t, os.Remove(storePath))
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-17T14:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"arch-store-restore-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T14:05:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T14:05:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":50}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 50, sess.TotalOutputTokens)
		msgs := syncenv.FetchMessages(t, database, sid)
		require.Len(t, msgs, 2)
		assert.Equal(t, "A1", msgs[1].Content)
		assert.Empty(t, msgs[1].TokenUsage, "restored reply covered by archived store must keep empty per-message usage")
		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "session-store", events[0].Source)
		assert.Equal(t, 100, events[0].InputTokens)
		assert.Equal(t, 50, events[0].OutputTokens)
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 50, daily.Totals.OutputTokens)
	})

	t.Run("superseding archived parent shutdown by child receipt restores parent fallback tokens", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "sup-parent-fb-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		// First sync: parent has A1 (40) + model-backed shutdown (120) while child is not present yet.
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T15:00:00Z","data":{"sessionId":"sup-parent-fb-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T15:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T15:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":40}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T15:00:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":200,"outputTokens":120}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T15:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sup-parent-fb-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Prune seg1 and sync a child carrying an 80-token usage-record receipt (superseding parent shutdown).
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"sub-80","timestamp":"2026-09-17T15:00:03Z","data":{"toolCallId":"tc-80","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-80","timestamp":"2026-09-17T15:00:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-80","timestamp":"2026-09-17T15:00:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":80}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-80","agentId":"sub-80","timestamp":"2026-09-17T15:00:05Z","data":{"usage":{"model":"gpt-5","inputTokens":150,"outputTokens":80}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		parentSess, err := database.GetSessionFull(ctx, "copilot:sup-parent-fb-1")
		require.NoError(t, err)
		assert.Equal(t, 40, parentSess.TotalOutputTokens, "parent must restore 40 uncovered fallback output tokens")
		childSess, err := database.GetSessionFull(ctx, "copilot:sup-parent-fb-1:subagent:sub-80")
		require.NoError(t, err)
		require.NotNil(t, childSess)
		assert.Equal(t, 80, childSess.TotalOutputTokens, "child must record 80 receipt output tokens")
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 120, daily.Totals.OutputTokens, "superseded parent shutdown must restore uncovered 40-token parent fallback alongside 80-token child receipt")
	})

	t.Run("restoring older child reply under unchanged parent with archived model shutdown suppresses duplicate child fallback", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "unchanged-parent-sh-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T16:00:00Z","data":{"sessionId":"unchanged-parent-sh-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T16:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T16:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":40}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T16:00:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link2 := `{"type":"session.journal_link","timestamp":"2026-09-17T16:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"unchanged-parent-sh-1","version":1}}` + "\n"
		linkHead := `{"type":"session.journal_link","timestamp":"2026-09-17T16:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"unchanged-parent-sh-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg2, []byte(link2), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(linkHead), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Prune seg1 and discover a pre-shutdown child reply in head (parent itself is unchanged).
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(linkHead+
			`{"type":"subagent.started","agentId":"sub-old","timestamp":"2026-09-17T16:00:03Z","data":{"toolCallId":"tc-old","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-old","timestamp":"2026-09-17T16:00:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-old","timestamp":"2026-09-17T16:00:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":60}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		childID := "copilot:unchanged-parent-sh-1:subagent:sub-old"
		childMsgs := syncenv.FetchMessages(t, database, childID)
		require.Len(t, childMsgs, 2)
		assert.Equal(t, 60, childMsgs[1].OutputTokens)
		assert.Empty(t, childMsgs[1].TokenUsage, "covered child reply must keep empty per-message fallback usage")
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens, "child reply covered by archived parent shutdown must not double-count")

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		childMsgs = syncenv.FetchMessages(t, database, childID)
		require.Len(t, childMsgs, 2)
		assert.Equal(t, 60, childMsgs[1].OutputTokens)
		assert.Empty(t, childMsgs[1].TokenUsage, "rebuild must keep covered child reply fallback empty")
		daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens, "rebuild must keep child fallback cleared under archived parent shutdown")
	})

	t.Run("standalone session preserves reported shutdown charge on later session-store request", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "standalone-store-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T17:00:00Z","data":{"sessionId":"standalone-store-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T17:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T17:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T17:00:10Z","data":{"totalNanoAiu":3000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T17:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"standalone-store-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))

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
			INSERT INTO sessions(id) VALUES ('standalone-store-1');
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
			VALUES (1, 'standalone-store-1', 'claude-sonnet-4.6', 100, 40, '2026-09-17T17:00:02Z');
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid = "copilot:standalone-store-1"

		// Prune seg1 and insert a later session-store row without delegated agents.
		require.NoError(t, os.Remove(seg1))
		_, err = storeDB.ExecContext(ctx, `
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
			VALUES (2, 'standalone-store-1', 'claude-sonnet-4.6', 100, 30, '2026-09-17T17:05:02Z');
		`)
		require.NoError(t, err)
		// Full SyncAll (relying on store freshness fingerprinting on link-only head) must load the second store request.
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 70, sess.TotalOutputTokens, "link-only pruned head must load second store request (40 + 30)")
		usage, err := database.GetSessionUsage(ctx, sid, true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), usage.Cost.Microdollars, "standalone session must preserve reported closing charge on later store request")
	})

	t.Run("metadata-only rotated chain loads eligible session-store usage", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "meta-only-store-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(
			`{"type":"session.start","timestamp":"2026-09-17T18:00:00Z","data":{"sessionId":"meta-only-store-1"}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(
			`{"type":"session.journal_link","timestamp":"2026-09-17T18:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"meta-only-store-1","version":1}}`+"\n"), 0o644))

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
			INSERT INTO sessions(id) VALUES ('meta-only-store-1');
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
			VALUES (1, 'meta-only-store-1', 'gpt-5', 100, 55, '2026-09-17T18:00:05Z');
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		sess, err := database.GetSessionFull(ctx, "copilot:meta-only-store-1")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 55, sess.TotalOutputTokens)
	})

	t.Run("usage-only checkpoint reply counts restored prompt once and avoids recounting pending prompt across receipt and reply", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		// Case 1: checkpoint-only reply restored with its prompt later.
		sessDir1 := filepath.Join(copilotDir, "session-state", "usage-chk-prompt-1")
		require.NoError(t, os.MkdirAll(sessDir1, 0o755))
		seg1 := filepath.Join(sessDir1, "events.1.jsonl")
		head1 := filepath.Join(sessDir1, "events.jsonl")
		link1 := `{"type":"session.journal_link","timestamp":"2026-09-17T19:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-chk-prompt-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head1, []byte(link1+
			`{"type":"assistant.message","id":"a-chk","checkpoint":true,"timestamp":"2026-09-17T19:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		const sid1 = "copilot:usage-chk-prompt-1"
		sess1, err := database.GetSessionFull(ctx, sid1)
		require.NoError(t, err)
		assert.Equal(t, 0, sess1.UserMessageCount)

		// Restore seg1 carrying prompt u-chk + reply a-chk.
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T19:00:00Z","data":{"sessionId":"usage-chk-prompt-1"}}`+"\n"+
			`{"type":"user.message","id":"u-chk","timestamp":"2026-09-17T19:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a-chk","timestamp":"2026-09-17T19:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid1))
		sess1, err = database.GetSessionFull(ctx, sid1)
		require.NoError(t, err)
		assert.Equal(t, 1, sess1.UserMessageCount, "restored prompt for checkpoint-only reply must be counted")
		assert.Equal(t, 2, sess1.MessageCount)

		// Repeat sync & rebuild must keep counts at 1 / 2.
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid1))
		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		sess1, err = database.GetSessionFull(ctx, sid1)
		require.NoError(t, err)
		assert.Equal(t, 1, sess1.UserMessageCount)
		assert.Equal(t, 2, sess1.MessageCount)

		// Case 2: usage-only prompt-only update + receipt-before-reply must not drop or double-count prompts.
		sessDir2 := filepath.Join(copilotDir, "session-state", "usage-pending-prompt-1")
		require.NoError(t, os.MkdirAll(sessDir2, 0o755))
		head2 := filepath.Join(sessDir2, "events.jsonl")
		link2 := `{"type":"session.journal_link","timestamp":"2026-09-17T19:10:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-pending-prompt-1","version":1}}` + "\n"
		p1Line := `{"type":"user.message","id":"up-1","timestamp":"2026-09-17T19:10:01Z","data":{"content":"First"}}` + "\n"
		require.NoError(t, os.WriteFile(head2, []byte(link2+p1Line), 0o644))
		engine.SyncAll(ctx, nil)
		const sid2 = "copilot:usage-pending-prompt-1"
		sess2, err := database.GetSessionFull(ctx, sid2)
		require.NoError(t, err)
		require.NotNil(t, sess2)
		assert.Equal(t, 1, sess2.UserMessageCount)

		// Sync a second prompt without any reply or usage event yet.
		p2Line := `{"type":"user.message","id":"up-2","timestamp":"2026-09-17T19:10:05Z","data":{"content":"Second"}}` + "\n"
		require.NoError(t, os.WriteFile(head2, []byte(link2+p1Line+p2Line), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid2))
		sess2, err = database.GetSessionFull(ctx, sid2)
		require.NoError(t, err)
		assert.Equal(t, 2, sess2.UserMessageCount, "second prompt-only update in usage-only archive must persist")

		// Sync receipt before reply, then sync reply: prompt count must stay 2 (not 3).
		r2Line := `{"type":"session.usage_record","id":"rp-2","timestamp":"2026-09-17T19:10:08Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":40}}}` + "\n"
		require.NoError(t, os.WriteFile(head2, []byte(link2+p1Line+p2Line+r2Line), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid2))
		a2Line := `{"type":"assistant.message","id":"ap-2","timestamp":"2026-09-17T19:10:10Z","data":{"content":"Done","model":"gpt-5","outputTokens":40}}` + "\n"
		require.NoError(t, os.WriteFile(head2, []byte(link2+p1Line+p2Line+r2Line+a2Line), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid2))
		sess2, err = database.GetSessionFull(ctx, sid2)
		require.NoError(t, err)
		assert.Equal(t, 2, sess2.UserMessageCount, "reply arriving after receipt must not recount pending prompt")
		assert.Equal(t, 3, sess2.MessageCount)
	})

	t.Run("restoring launch event without new child replies links nested parent during sync and rebuild", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "launch-recover-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T20:00:00Z","data":{"sessionId":"launch-recover-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T20:00:01Z","data":{"content":"Root"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T20:00:02Z","data":{"content":"Spawn A","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"tc-a","name":"task","arguments":{"description":"a"}}]}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-a","timestamp":"2026-09-17T20:00:03Z","data":{"toolCallId":"tc-a","agentDisplayName":"worker-a"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-a","timestamp":"2026-09-17T20:00:04Z","data":{"content":"A work"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-a","timestamp":"2026-09-17T20:00:05Z","data":{"content":"Spawn B","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"tc-b","name":"task","arguments":{"description":"b"}}]}}`+"\n"), 0o644))
		link2 := `{"type":"session.journal_link","timestamp":"2026-09-17T20:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"launch-recover-1","version":1}}` + "\n"
		linkHead := `{"type":"session.journal_link","timestamp":"2026-09-17T20:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"launch-recover-1","version":1}}` + "\n"
		// Initially seg2 is missing so sub-b is imported without subagent.started and falls back to root parent.
		require.NoError(t, os.WriteFile(head, []byte(linkHead+
			`{"type":"user.message","agentId":"sub-b","timestamp":"2026-09-17T20:10:01Z","data":{"content":"B work"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-b","timestamp":"2026-09-17T20:10:02Z","data":{"content":"B done","model":"gpt-5","outputTokens":15}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)
		// First sync with seg1 intact so sub-a is archived, then remove seg1 and restore seg2 with ONLY subagent.started for sub-b.
		require.NoError(t, os.WriteFile(seg2, []byte(link2), 0o644))
		engine.SyncAll(ctx, nil)

		const rootID = "copilot:launch-recover-1"
		const subAID = "copilot:launch-recover-1:subagent:sub-a"
		const subBID = "copilot:launch-recover-1:subagent:sub-b"
		subB, err := database.GetSessionFull(ctx, subBID)
		require.NoError(t, err)
		require.NotNil(t, subB.ParentSessionID)
		assert.Equal(t, rootID, *subB.ParentSessionID)

		// Now prune seg1 and restore ONLY subagent.started for sub-b in seg2 (no new replies/receipts on sub-b).
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(seg2, []byte(link2+
			`{"type":"subagent.started","agentId":"sub-b","timestamp":"2026-09-17T20:05:01Z","data":{"toolCallId":"tc-b","agentDisplayName":"worker-b"}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		subB, err = database.GetSessionFull(ctx, subBID)
		require.NoError(t, err)
		require.NotNil(t, subB.ParentSessionID)
		assert.Equal(t, subAID, *subB.ParentSessionID, "restoring launch event without new replies must reparent sub-b under sub-a")
		subAMsgs := syncenv.FetchMessages(t, database, subAID)
		require.Len(t, subAMsgs, 2)
		require.Len(t, subAMsgs[1].ToolCalls, 1)
		assert.Equal(t, subBID, subAMsgs[1].ToolCalls[0].SubagentSessionID, "sub-a tool call must link to sub-b")

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		subB, err = database.GetSessionFull(ctx, subBID)
		require.NoError(t, err)
		require.NotNil(t, subB.ParentSessionID)
		assert.Equal(t, subAID, *subB.ParentSessionID)
		subAMsgs = syncenv.FetchMessages(t, database, subAID)
		require.Len(t, subAMsgs, 2)
		require.Len(t, subAMsgs[1].ToolCalls, 1)
		assert.Equal(t, subBID, subAMsgs[1].ToolCalls[0].SubagentSessionID)
	})

	t.Run("launch-only recovery without child replies in head repairs nested links and never creates empty child on first import", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "launch-only-recover-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T20:30:00Z","data":{"sessionId":"launch-only-recover-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T20:30:01Z","data":{"content":"Root"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T20:30:02Z","data":{"content":"Spawn A","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"tc-a2","name":"task","arguments":{"description":"a"}}]}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-a","timestamp":"2026-09-17T20:30:03Z","data":{"toolCallId":"tc-a2","agentDisplayName":"worker-a"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-a","timestamp":"2026-09-17T20:30:04Z","data":{"content":"A work"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-a","timestamp":"2026-09-17T20:30:05Z","data":{"content":"Spawn B","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"tc-b2","name":"task","arguments":{"description":"b"}}]}}`+"\n"), 0o644))
		link2 := `{"type":"session.journal_link","timestamp":"2026-09-17T20:35:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"launch-only-recover-1","version":1}}` + "\n"
		linkHead := `{"type":"session.journal_link","timestamp":"2026-09-17T20:40:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"launch-only-recover-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(seg2, []byte(link2), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(linkHead+
			`{"type":"user.message","agentId":"sub-b","timestamp":"2026-09-17T20:40:01Z","data":{"content":"B work"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-b","timestamp":"2026-09-17T20:40:02Z","data":{"content":"B done","model":"gpt-5","outputTokens":15}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-empty","timestamp":"2026-09-17T20:40:03Z","data":{"toolCallId":"tc-empty","agentDisplayName":"empty"}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		const subAID = "copilot:launch-only-recover-1:subagent:sub-a"
		const subBID = "copilot:launch-only-recover-1:subagent:sub-b"
		emptySess, err := database.GetSessionFull(ctx, "copilot:launch-only-recover-1:subagent:sub-empty")
		require.NoError(t, err)
		assert.Nil(t, emptySess, "first import must not create empty subagent session for launch-only event")

		// Prune seg1, remove sub-b's already-archived replies from head, and restore ONLY subagent.started for sub-b in seg2.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(linkHead), 0o644))
		require.NoError(t, os.WriteFile(seg2, []byte(link2+
			`{"type":"subagent.started","agentId":"sub-b","timestamp":"2026-09-17T20:35:01Z","data":{"toolCallId":"tc-b2","agentDisplayName":"worker-b"}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		subB, err := database.GetSessionFull(ctx, subBID)
		require.NoError(t, err)
		require.NotNil(t, subB.ParentSessionID)
		assert.Equal(t, subAID, *subB.ParentSessionID)
		subAMsgs := syncenv.FetchMessages(t, database, subAID)
		require.Len(t, subAMsgs, 2)
		require.Len(t, subAMsgs[1].ToolCalls, 1)
		assert.Equal(t, subBID, subAMsgs[1].ToolCalls[0].SubagentSessionID)

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		subB, err = database.GetSessionFull(ctx, subBID)
		require.NoError(t, err)
		require.NotNil(t, subB.ParentSessionID)
		assert.Equal(t, subAID, *subB.ParentSessionID)
		subAMsgs = syncenv.FetchMessages(t, database, subAID)
		require.Len(t, subAMsgs, 2)
		require.Len(t, subAMsgs[1].ToolCalls, 1)
		assert.Equal(t, subBID, subAMsgs[1].ToolCalls[0].SubagentSessionID)
	})

	t.Run("recovered earlier child receipt deducts from archived pruned shutdown", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "arch-sh-child-deduct-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T21:00:00Z","data":{"sessionId":"arch-sh-child-deduct-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T21:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:00:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T21:00:10Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T21:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"arch-sh-child-deduct-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Prune seg1 and recover an earlier child receipt worth 1B nanoAIU ($0.010).
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"sub-1","timestamp":"2026-09-17T21:00:03Z","data":{"toolCallId":"tc-1","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-1","timestamp":"2026-09-17T21:00:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-1","timestamp":"2026-09-17T21:00:05Z","data":{"content":"CA1","model":"claude-sonnet-4.6","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"cr-1","agentId":"sub-1","timestamp":"2026-09-17T21:00:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		const rootID = "copilot:arch-sh-child-deduct-1"
		const childID = "copilot:arch-sh-child-deduct-1:subagent:sub-1"
		rootUsage, err := database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(40_000), rootUsage.Cost.Microdollars)
		childUsage, err := database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(10_000), childUsage.Cost.Microdollars)

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		rootUsage, err = database.GetSessionUsage(ctx, rootID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(40_000), rootUsage.Cost.Microdollars)
		childUsage, err = database.GetSessionUsage(ctx, childID, true)
		require.NoError(t, err)
		assert.Equal(t, int64(10_000), childUsage.Cost.Microdollars)
	})

	t.Run("distinct child requests do not collapse and corrected store charges replace receipts consistently", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		// Subcase A: distinct child requests 30s apart with different tokens must both deduct.
		sessDirA := filepath.Join(copilotDir, "session-state", "distinct-child-req-1")
		require.NoError(t, os.MkdirAll(sessDirA, 0o755))
		seg1A := filepath.Join(sessDirA, "events.1.jsonl")
		headA := filepath.Join(sessDirA, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1A, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T21:10:00Z","data":{"sessionId":"distinct-child-req-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T21:10:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:10:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-d","timestamp":"2026-09-17T21:10:03Z","data":{"toolCallId":"tc-d","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-d","timestamp":"2026-09-17T21:10:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-d","timestamp":"2026-09-17T21:10:05Z","data":{"content":"CA1","model":"claude-sonnet-4.6","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"r-d1","agentId":"sub-d","timestamp":"2026-09-17T21:10:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		linkA := `{"type":"session.journal_link","timestamp":"2026-09-17T21:15:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"distinct-child-req-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(headA, []byte(linkA), 0o644))
		engine.SyncAll(ctx, nil)

		// Prune seg1A, add store request 30s later with 150in/50out and 1B nanoAIU + 5B shutdown.
		require.NoError(t, os.Remove(seg1A))
		storePath := filepath.Join(copilotDir, "session-store.db")
		storeDB, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = storeDB.Close() })
		_, err = storeDB.ExecContext(ctx, `
			CREATE TABLE sessions (id TEXT PRIMARY KEY);
			CREATE TABLE assistant_usage_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL,
				agent_id TEXT NOT NULL DEFAULT '',
				model TEXT NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL DEFAULT 0,
				cache_write_tokens INTEGER NOT NULL DEFAULT 0,
				reasoning_tokens INTEGER NOT NULL DEFAULT 0,
				total_nano_aiu INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL
			);
			INSERT INTO sessions(id) VALUES ('distinct-child-req-1');
			INSERT INTO assistant_usage_events(id, session_id, agent_id, model, input_tokens, output_tokens, total_nano_aiu, created_at)
			VALUES (1, 'distinct-child-req-1', 'sub-d', 'claude-sonnet-4.6', 150, 50, 1000000000, '2026-09-17T21:10:35Z');
		`)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(headA, []byte(linkA+
			`{"type":"session.shutdown","timestamp":"2026-09-17T21:11:00Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		rootA, err := database.GetSessionUsage(ctx, "copilot:distinct-child-req-1", true)
		require.NoError(t, err)
		childA, err := database.GetSessionUsage(ctx, "copilot:distinct-child-req-1:subagent:sub-d", true)
		require.NoError(t, err)
		assert.Equal(t, int64(30_000), rootA.Cost.Microdollars)
		assert.Equal(t, int64(20_000), childA.Cost.Microdollars)

		// Subcase B: skewed store request with corrected 1.5B charge replaces 1B receipt identically on parent and child.
		sessDirB := filepath.Join(copilotDir, "session-state", "corrected-store-charge-1")
		require.NoError(t, os.MkdirAll(sessDirB, 0o755))
		seg1B := filepath.Join(sessDirB, "events.1.jsonl")
		headB := filepath.Join(sessDirB, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1B, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T21:20:00Z","data":{"sessionId":"corrected-store-charge-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T21:20:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:20:02Z","data":{"content":"A1","model":"claude-sonnet-4.6","outputTokens":40}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-c","timestamp":"2026-09-17T21:20:03Z","data":{"toolCallId":"tc-c","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-c","timestamp":"2026-09-17T21:20:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-c","timestamp":"2026-09-17T21:20:05Z","data":{"content":"CA1","model":"claude-sonnet-4.6","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"r-c1","agentId":"sub-c","timestamp":"2026-09-17T21:20:05Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}}}`+"\n"), 0o644))
		linkB := `{"type":"session.journal_link","timestamp":"2026-09-17T21:25:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"corrected-store-charge-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(headB, []byte(linkB), 0o644))
		engine.SyncAll(ctx, nil)

		require.NoError(t, os.Remove(seg1B))
		_, err = storeDB.ExecContext(ctx, `
			INSERT INTO sessions(id) VALUES ('corrected-store-charge-1');
			INSERT INTO assistant_usage_events(id, session_id, agent_id, model, input_tokens, output_tokens, total_nano_aiu, created_at)
			VALUES (2, 'corrected-store-charge-1', 'sub-c', 'claude-sonnet-4.6', 100, 30, 1500000000, '2026-09-17T21:20:08Z');
		`)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(headB, []byte(linkB+
			`{"type":"session.shutdown","timestamp":"2026-09-17T21:21:00Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		rootB, err := database.GetSessionUsage(ctx, "copilot:corrected-store-charge-1", true)
		require.NoError(t, err)
		childB, err := database.GetSessionUsage(ctx, "copilot:corrected-store-charge-1:subagent:sub-c", true)
		require.NoError(t, err)
		assert.Equal(t, int64(35_000), rootB.Cost.Microdollars)
		assert.Equal(t, int64(15_000), childB.Cost.Microdollars)
	})

	t.Run("superseded shutdown restores archived sibling child output on sync and rebuild", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "sup-sibling-restore-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T21:30:00Z","data":{"sessionId":"sup-sibling-restore-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T21:30:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:30:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":40}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-sib","timestamp":"2026-09-17T21:30:03Z","data":{"toolCallId":"tc-sib","agentDisplayName":"sib"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-sib","timestamp":"2026-09-17T21:30:04Z","data":{"content":"S1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-sib","timestamp":"2026-09-17T21:30:05Z","data":{"content":"SA1","model":"gpt-5","outputTokens":60}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T21:30:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":300,"outputTokens":180}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T21:35:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sup-sibling-restore-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		engine.SyncAll(ctx, nil)

		// Prune seg1 and recover another child's earlier 80-token receipt.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"sub-rec","timestamp":"2026-09-17T21:30:06Z","data":{"toolCallId":"tc-rec","agentDisplayName":"rec"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-rec","timestamp":"2026-09-17T21:30:07Z","data":{"content":"R1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-rec","timestamp":"2026-09-17T21:30:08Z","data":{"content":"RA1","model":"gpt-5","outputTokens":80}}`+"\n"+
			`{"type":"session.usage_record","id":"r-rec","agentId":"sub-rec","timestamp":"2026-09-17T21:30:08Z","data":{"usage":{"model":"gpt-5","inputTokens":150,"outputTokens":80}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 180, daily.Totals.OutputTokens, "parent(40) + restored sibling(60) + recovered child(80)")

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 180, daily.Totals.OutputTokens, "rebuild must keep restored sibling child output")
	})

	t.Run("resumed multi-model shutdown allocates equally weighted unpriced models evenly", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "resumed-multi-model-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T21:40:00Z","data":{"sessionId":"resumed-multi-model-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T21:40:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:40:02Z","data":{"content":"A1","model":"unpriced-a","outputTokens":50}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T21:40:10Z","data":{"totalNanoAiu":2000000000,"modelMetrics":{"unpriced-a":{"usage":{"inputTokens":100,"outputTokens":50}},"unpriced-b":{"usage":{"inputTokens":100,"outputTokens":50}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T21:45:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"resumed-multi-model-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","timestamp":"2026-09-17T21:45:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:45:02Z","data":{"content":"A2","model":"unpriced-c","outputTokens":50}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T21:45:10Z","data":{"totalNanoAiu":5000000000,"modelMetrics":{"unpriced-c":{"usage":{"inputTokens":100,"outputTokens":50}}}}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T21:45:20Z","data":{"content":"P3"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T21:45:21Z","data":{"content":"A3","model":"unpriced-c","outputTokens":20}}`+"\n"), 0o644))
		const sid = "copilot:resumed-multi-model-1"
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		assertModelCosts := func() {
			t.Helper()
			events, err := database.GetUsageEvents(ctx, sid)
			require.NoError(t, err)
			byModel := make(map[string]int64)
			for _, ev := range events {
				if ev.Cost != nil {
					byModel[ev.Model] += ev.Cost.Microdollars
				}
			}
			assert.Equal(t, int64(10_000), byModel["unpriced-a"])
			assert.Equal(t, int64(10_000), byModel["unpriced-b"])
			assert.Equal(t, int64(30_000), byModel["unpriced-c"])
		}
		assertModelCosts()

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		assertModelCosts()
	})

	t.Run("usage-only shortened predecessor appending new turn and same-timestamp new prompt keep exact counts", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		// Subcase A: shorten seg1 (dropping P1, keeping A1 as checkpoint) while appending P3/A3 in the same sync.
		sessDir := filepath.Join(copilotDir, "session-state", "usage-short-append-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T22:00:00Z","data":{"sessionId":"usage-short-append-1"}}`+"\n"+
			`{"type":"user.message","id":"u1","timestamp":"2026-09-17T22:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a1","timestamp":"2026-09-17T22:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T22:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-short-append-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","id":"u2","timestamp":"2026-09-17T22:05:01Z","data":{"content":"P2"}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		const sid = "copilot:usage-short-append-1"
		require.NoError(t, os.WriteFile(seg1, []byte(
			`{"type":"session.start","timestamp":"2026-09-17T22:00:00Z","data":{"sessionId":"usage-short-append-1"}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"assistant.message","id":"a1","checkpoint":true,"timestamp":"2026-09-17T22:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"+
			`{"type":"user.message","id":"u2","timestamp":"2026-09-17T22:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"user.message","id":"u3","timestamp":"2026-09-17T22:05:10Z","data":{"content":"P3"}}`+"\n"+
			`{"type":"assistant.message","id":"a3","timestamp":"2026-09-17T22:05:11Z","data":{"content":"A3","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))

		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 3, sess.UserMessageCount)
		assert.Equal(t, 5, sess.MessageCount)

		// Subcase B: new turn whose prompt shares the exact timestamp of previous reply A3.
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"assistant.message","id":"a1","checkpoint":true,"timestamp":"2026-09-17T22:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"+
			`{"type":"user.message","id":"u2","timestamp":"2026-09-17T22:05:01Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"user.message","id":"u3","timestamp":"2026-09-17T22:05:10Z","data":{"content":"P3"}}`+"\n"+
			`{"type":"assistant.message","id":"a3","timestamp":"2026-09-17T22:05:11Z","data":{"content":"A3","model":"gpt-5","outputTokens":20}}`+"\n"+
			`{"type":"user.message","id":"u4","timestamp":"2026-09-17T22:05:11Z","data":{"content":"P4"}}`+"\n"+
			`{"type":"assistant.message","id":"a4","timestamp":"2026-09-17T22:05:12Z","data":{"content":"A4","model":"gpt-5","outputTokens":25}}`+"\n"), 0o644))
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		sess, err = database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 4, sess.UserMessageCount)
		assert.Equal(t, 7, sess.MessageCount)

		// Repeat sync + rebuild must remain stable at 4 / 7.
		require.NoError(t, engine.SyncSingleSessionContext(ctx, sid))
		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		sess, err = database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Equal(t, 4, sess.UserMessageCount)
		assert.Equal(t, 7, sess.MessageCount)
	})

	t.Run("equal-timestamp checkpoints preserve parentId ordering", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "eq-ts-order-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		seg2 := filepath.Join(sessDir, "events.2.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T22:10:00Z","data":{"sessionId":"eq-ts-order-1"}}`+"\n"+
			`{"type":"user.message","id":"u1","timestamp":"2026-09-17T22:10:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a1","parentId":"u1","timestamp":"2026-09-17T22:10:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(seg2, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-17T22:11:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"eq-ts-order-1","version":1}}`+"\n"+
			`{"type":"assistant.message","id":"a1","parentId":"u1","checkpoint":true,"timestamp":"2026-09-17T22:10:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}`+"\n"+
			`{"type":"assistant.message","id":"a2","parentId":"a1","checkpoint":true,"timestamp":"2026-09-17T22:10:02Z","data":{"content":"A2","model":"gpt-5","outputTokens":15}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-17T22:12:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"eq-ts-order-1","version":1}}`+"\n"+
			`{"type":"user.message","id":"u2","timestamp":"2026-09-17T22:12:01Z","data":{"content":"P2"}}`+"\n"), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		msgs := syncenv.FetchMessages(t, database, "copilot:eq-ts-order-1")
		require.Len(t, msgs, 4)
		assert.Equal(t, "A1", msgs[1].Content)
		assert.Equal(t, "A2", msgs[2].Content)
		assert.Equal(t, "P2", msgs[3].Content)
	})

	t.Run("empty launch-only subagent does not double-count later uncovered reply", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "empty-child-tokens-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(head, []byte(""+
			`{"type":"session.journal_link","timestamp":"2026-09-17T22:20:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"empty-child-tokens-1","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T22:20:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T22:20:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}`+"\n"+
			`{"type":"session.usage_record","id":"r1","timestamp":"2026-09-17T22:20:02Z","data":{"usage":{"model":"gpt-5","inputTokens":50,"outputTokens":10}}}`+"\n"+
			`{"type":"subagent.started","agentId":"empty-sub","timestamp":"2026-09-17T22:20:03Z","data":{"toolCallId":"tc-e","agentDisplayName":"empty"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T22:20:04Z","data":{"content":"P2"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T22:20:05Z","data":{"content":"A2","model":"gpt-5","outputTokens":20}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		sess, err := database.GetSessionFull(ctx, "copilot:empty-child-tokens-1")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 30, sess.TotalOutputTokens, "empty launch-only subagent must not double-count 20-token reply as 50")
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 30, daily.Totals.OutputTokens)
	})

	t.Run("modelless child reply under parent shutdown, zero parent total on superseded shutdown, and read-only prepare", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		// Subcase A: model-less child reply covered by archived parent shutdown + later uncovered model-less reply.
		sessDir := filepath.Join(copilotDir, "session-state", "modelless-child-sh-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T22:30:00Z","data":{"sessionId":"modelless-child-sh-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T22:30:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T22:30:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":40}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T22:30:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":200,"outputTokens":100}}}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T22:35:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"modelless-child-sh-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"user.message","agentId":"sub-ml","timestamp":"2026-09-17T22:30:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-ml","timestamp":"2026-09-17T22:30:05Z","data":{"content":"CA1","outputTokens":60}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-ml","timestamp":"2026-09-17T22:36:05Z","data":{"content":"CA2","outputTokens":25}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		childSess, err := database.GetSessionFull(ctx, "copilot:modelless-child-sh-1:subagent:sub-ml")
		require.NoError(t, err)
		require.NotNil(t, childSess)
		assert.Equal(t, 25, childSess.TotalOutputTokens, "covered model-less 60-token reply must not count while later uncovered 25-token reply remains")

		// Verify report-only PrepareSessionWrite on preserved parent does not mutate child rows or transcript_revision.
		_, err = database.Writer().ExecContext(ctx,
			`UPDATE messages SET token_usage = '{"output_tokens":60}', usage_output_tokens = 60 WHERE session_id = ? AND output_tokens = 60`,
			childSess.ID,
		)
		require.NoError(t, err)
		var revBefore int64
		require.NoError(t, database.Reader().QueryRowContext(ctx,
			`SELECT transcript_revision FROM sessions WHERE id = ?`, childSess.ID,
		).Scan(&revBefore))
		_, _, _ = sync.EngineWriter(engine).PrepareSessionWrite(sessionwrite.PendingWrite{
			Sess: parser.ParsedSession{
				ID:                "copilot:modelless-child-sh-1",
				Agent:             parser.AgentCopilot,
				IsTruncated:       true,
				HasRotatedJournal: true,
			},
		}, nil)
		var revAfter int64
		require.NoError(t, database.Reader().QueryRowContext(ctx,
			`SELECT transcript_revision FROM sessions WHERE id = ?`, childSess.ID,
		).Scan(&revAfter))
		assert.Equal(t, revBefore, revAfter, "report-only PrepareSessionWrite must not mutate archived child transcript_revision")
		msgsCheck := syncenv.FetchMessages(t, database, childSess.ID)
		assert.NotEmpty(t, msgsCheck[1].TokenUsage, "report-only PrepareSessionWrite must not clear archived child token_usage")

		// Subcase B: parent with no assistant output whose closing summary is superseded by child receipt zeroes parent total.
		sessDirZero := filepath.Join(copilotDir, "session-state", "zero-parent-sup-1")
		require.NoError(t, os.MkdirAll(sessDirZero, 0o755))
		seg1Z := filepath.Join(sessDirZero, "events.1.jsonl")
		headZ := filepath.Join(sessDirZero, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1Z, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T22:40:00Z","data":{"sessionId":"zero-parent-sup-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T22:40:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"session.shutdown","timestamp":"2026-09-17T22:40:10Z","data":{"modelMetrics":{"gpt-5":{"usage":{"inputTokens":200,"outputTokens":80}}}}}`+"\n"), 0o644))
		linkZ := `{"type":"session.journal_link","timestamp":"2026-09-17T22:45:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"zero-parent-sup-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(headZ, []byte(linkZ), 0o644))
		engine.SyncAll(ctx, nil)

		require.NoError(t, os.Remove(seg1Z))
		require.NoError(t, os.WriteFile(headZ, []byte(linkZ+
			`{"type":"subagent.started","agentId":"sub-z","timestamp":"2026-09-17T22:40:03Z","data":{"toolCallId":"tc-z","agentDisplayName":"z"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-z","timestamp":"2026-09-17T22:40:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-z","timestamp":"2026-09-17T22:40:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":80}}`+"\n"+
			`{"type":"session.usage_record","id":"rz-1","agentId":"sub-z","timestamp":"2026-09-17T22:40:05Z","data":{"usage":{"model":"gpt-5","inputTokens":200,"outputTokens":80}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		parentZero, err := database.GetSessionFull(ctx, "copilot:zero-parent-sup-1")
		require.NoError(t, err)
		assert.Equal(t, 0, parentZero.TotalOutputTokens, "superseded shutdown on assistant-less parent must zero parent total")
	})

	t.Run("unmatched receipt inside store gap is retained and workspace title blanking clears archived name", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})

		sessDir := filepath.Join(copilotDir, "session-state", "gap-and-title-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		wsPath := filepath.Join(sessDir, "workspace.yaml")
		require.NoError(t, os.WriteFile(wsPath, []byte("name: Initial Title\n"), 0o644))
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T23:00:00Z","data":{"sessionId":"gap-and-title-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T23:00:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T23:00:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"r-gap","timestamp":"2026-09-17T23:00:30Z","data":{"usage":{"model":"gpt-5","inputTokens":500,"outputTokens":45,"cacheReadTokens":120}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T23:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"gap-and-title-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		engine.SyncAll(ctx, nil)

		const sid = "copilot:gap-and-title-1"
		sess, err := database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		require.NotNil(t, sess.SessionName)
		assert.Equal(t, "Initial Title", *sess.SessionName)

		// Prune seg1, remove workspace.yaml, and add store rows bracketing r-gap (00:02 and 01:00) without matching r-gap.
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.Remove(wsPath))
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
			INSERT INTO sessions(id) VALUES ('gap-and-title-1');
			INSERT INTO assistant_usage_events(id, session_id, model, input_tokens, output_tokens, created_at)
			VALUES
				(1, 'gap-and-title-1', 'gpt-5', 100, 30, '2026-09-17T23:00:02Z'),
				(2, 'gap-and-title-1', 'gpt-5', 200, 60, '2026-09-17T23:01:00Z');
		`)
		require.NoError(t, err)
		engine.SyncAll(ctx, nil)

		sess, err = database.GetSessionFull(ctx, sid)
		require.NoError(t, err)
		assert.Nil(t, sess.SessionName, "removing workspace.yaml must clear archived workspace title on incomplete root")
		events, err := database.GetUsageEvents(ctx, sid)
		require.NoError(t, err)
		var totalIn, totalOut, totalCacheRead int
		for _, ev := range events {
			totalIn += ev.InputTokens
			totalOut += ev.OutputTokens
			totalCacheRead += ev.CacheReadInputTokens
		}
		assert.Equal(t, 680, totalIn, "unmatched receipt inside store gap must retain uncached input tokens (100+(500-120)+200)")
		assert.Equal(t, 135, totalOut, "unmatched receipt inside store gap must retain output tokens (30+45+60)")
		assert.Equal(t, 120, totalCacheRead, "unmatched receipt inside store gap must retain cache read tokens")
	})

	t.Run("parent request moved to child after rotation is deduplicated and usage-only archive keeps subagent task link", func(t *testing.T) {
		t.Parallel()
		// Subcase A: request initially archived on parent moves to child after child discovery.
		database := dbtest.OpenTestDB(t)
		copilotDir := t.TempDir()
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {copilotDir}},
			Machine:   "local",
		})
		sessDir := filepath.Join(copilotDir, "session-state", "ownership-move-1")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T23:10:00Z","data":{"sessionId":"ownership-move-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T23:10:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-17T23:10:02Z","data":{"content":"A1","model":"gpt-5","outputTokens":30}}`+"\n"+
			`{"type":"session.usage_record","id":"r-parent-only","timestamp":"2026-09-17T23:10:02Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":30}}}`+"\n"+
			`{"type":"session.usage_record","id":"r-moved","timestamp":"2026-09-17T23:10:05Z","data":{"usage":{"model":"gpt-5","inputTokens":120,"outputTokens":50}}}`+"\n"), 0o644))
		link := `{"type":"session.journal_link","timestamp":"2026-09-17T23:15:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"ownership-move-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(head, []byte(link), 0o644))
		engine.SyncAll(ctx, nil)

		// Prune seg1 and discover child owning r-moved (while r-parent-only remains genuinely missing from head).
		require.NoError(t, os.Remove(seg1))
		require.NoError(t, os.WriteFile(head, []byte(link+
			`{"type":"subagent.started","agentId":"sub-m","timestamp":"2026-09-17T23:10:03Z","data":{"toolCallId":"tc-m","agentDisplayName":"worker"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-m","timestamp":"2026-09-17T23:10:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-m","timestamp":"2026-09-17T23:10:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":50}}`+"\n"+
			`{"type":"session.usage_record","id":"r-moved","agentId":"sub-m","timestamp":"2026-09-17T23:10:05Z","data":{"usage":{"model":"gpt-5","inputTokens":120,"outputTokens":50}}}`+"\n"), 0o644))
		engine.SyncAll(ctx, nil)

		parentSess, err := database.GetSessionFull(ctx, "copilot:ownership-move-1")
		require.NoError(t, err)
		assert.Equal(t, 30, parentSess.TotalOutputTokens, "parent must drop moved request while preserving genuinely missing 30-token request")
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 80, daily.Totals.OutputTokens, "combined usage must be 30 + 50 without double-counting moved request")

		res := engine.ResyncAll(ctx, nil)
		require.False(t, res.Aborted)
		daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-17", To: "2026-09-17"})
		require.NoError(t, err)
		assert.Equal(t, 80, daily.Totals.OutputTokens)

		// Subcase B: usage-only archive preserves task-call subagent link when shortened log drops subagent.started.
		usageDB := dbtest.OpenTestDB(t)
		usageDB.SetArchiveContent(config.ArchiveContentUsage)
		usageDir := t.TempDir()
		usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {usageDir}},
			Machine:   "local",
		})
		uSessDir := filepath.Join(usageDir, "session-state", "usage-link-keep-1")
		require.NoError(t, os.MkdirAll(uSessDir, 0o755))
		uSeg1 := filepath.Join(uSessDir, "events.1.jsonl")
		uHead := filepath.Join(uSessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(uSeg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T23:20:00Z","data":{"sessionId":"usage-link-keep-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T23:20:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a-link","timestamp":"2026-09-17T23:20:02Z","data":{"content":"Spawn","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"tc-keep","name":"task","arguments":{"description":"work"}}]}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-k","timestamp":"2026-09-17T23:20:03Z","data":{"toolCallId":"tc-keep","agentDisplayName":"k"}}`+"\n"+
			`{"type":"user.message","agentId":"sub-k","timestamp":"2026-09-17T23:20:04Z","data":{"content":"C1"}}`+"\n"+
			`{"type":"assistant.message","agentId":"sub-k","timestamp":"2026-09-17T23:20:05Z","data":{"content":"CA1","model":"gpt-5","outputTokens":10}}`+"\n"), 0o644))
		uLink := `{"type":"session.journal_link","timestamp":"2026-09-17T23:25:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"usage-link-keep-1","version":1}}` + "\n"
		require.NoError(t, os.WriteFile(uHead, []byte(uLink), 0o644))
		usageEngine.SyncAll(ctx, nil)

		// Shorten uSeg1 removing subagent.started while keeping the task call intact.
		require.NoError(t, os.WriteFile(uSeg1, []byte(""+
			`{"type":"session.start","timestamp":"2026-09-17T23:20:00Z","data":{"sessionId":"usage-link-keep-1"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-17T23:20:01Z","data":{"content":"P1"}}`+"\n"+
			`{"type":"assistant.message","id":"a-link","timestamp":"2026-09-17T23:20:02Z","data":{"content":"Spawn","model":"gpt-5","outputTokens":20,"toolRequests":[{"toolCallId":"tc-keep","name":"task","arguments":{"description":"work"}}]}}`+"\n"), 0o644))
		usageEngine.SyncAll(ctx, nil)

		uMsgs := syncenv.FetchMessages(t, usageDB, "copilot:usage-link-keep-1")
		require.Len(t, uMsgs, 1)
		require.Len(t, uMsgs[0].ToolCalls, 1)
		assert.Equal(t, "copilot:usage-link-keep-1:subagent:sub-k", uMsgs[0].ToolCalls[0].SubagentSessionID, "usage-only archive must retain task-call subagent link")
		assert.Empty(t, uMsgs[0].ToolCalls[0].ResultContent, "usage-only archive must not restore discarded tool payloads")
		assert.Empty(t, uMsgs[0].ToolCalls[0].ResultEvents, "usage-only archive must not restore discarded tool result events")
	})
}
