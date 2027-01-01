package sync_test

import (
	"os"
	"path/filepath"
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

	// If Copilot later prunes events.1.jsonl, previously archived pre-rotation
	// turns survive sync while new post-rotation turns still append cleanly.
	require.NoError(t, os.Remove(filepath.Join(sessDir, "events.1.jsonl")))
	f, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(
		`{"type":"user.message","timestamp":"2026-09-02T10:15:01Z","data":{"content":"Now build feature C"}}` + "\n" +
			`{"type":"assistant.message","timestamp":"2026-09-02T10:15:02Z","data":{"content":"Feature C done.","model":"gpt-5","outputTokens":90}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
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
		"Now build feature C",
		"Feature C done.",
	}, gotPruned)
}

func TestCopilotIncompleteJournalPreservesScatteredTurnsSubagentUsageAndPeak(t *testing.T) {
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

			// Initial log with two parent turns (with usage_record receipts carrying
			// high input context 8000) plus a subagent turn.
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

			// Rotate and immediately delete events.1.jsonl. The surviving events.jsonl
			// repeats ONLY a scattered checkpoint of Reply one (omitting Turn two /
			// Reply two) plus a new parent turn 3 and a new subagent turn 2.
			postMissing := "" +
				`{"type":"session.journal_link","id":"j1","timestamp":"2026-09-02T10:10:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"rot-full-1","version":1}}` + "\n" +
				`{"type":"session.start","id":"e0","checkpoint":true,"timestamp":"2026-09-02T10:00:00Z","data":{"sessionId":"rot-full-1","context":{"cwd":"/workspace/app"}}}` + "\n" +
				`{"type":"assistant.message","id":"e2","checkpoint":true,"timestamp":"2026-09-02T10:00:02Z","data":{"content":"Reply one","model":"gpt-5","outputTokens":100}}` + "\n" +
				`{"type":"user.message","id":"e10","timestamp":"2026-09-02T10:10:01Z","data":{"content":"Turn three"}}` + "\n" +
				`{"type":"assistant.message","id":"e11","timestamp":"2026-09-02T10:10:02Z","data":{"content":"Reply three","model":"gpt-5","outputTokens":200}}` + "\n" +
				`{"type":"session.usage_record","id":"e12","timestamp":"2026-09-02T10:10:02Z","data":{"usage":{"model":"gpt-5","inputTokens":3000,"outputTokens":200}}}` + "\n" +
				`{"type":"subagent.started","id":"e7","checkpoint":true,"agentId":"sub-1","timestamp":"2026-09-02T10:02:00Z","data":{"toolCallId":"call-sub","agentDisplayName":"worker","model":"gpt-5"}}` + "\n" +
				`{"type":"user.message","id":"e13","agentId":"sub-1","timestamp":"2026-09-02T10:10:05Z","data":{"content":"Child turn two"}}` + "\n" +
				`{"type":"assistant.message","id":"e14","agentId":"sub-1","timestamp":"2026-09-02T10:10:06Z","data":{"content":"Child reply two","model":"gpt-5","outputTokens":70}}` + "\n"
			require.NoError(t, os.WriteFile(eventsPath, []byte(postMissing), 0o644))
			require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

			const parentID = "copilot:rot-full-1"
			const childID = "copilot:rot-full-1:subagent:sub-1"

			parentSess, err := database.GetSessionFull(ctx, parentID)
			require.NoError(t, err)
			require.NotNil(t, parentSess)
			assert.Equal(t, 450, parentSess.TotalOutputTokens, "100 + 150 + 200 across deleted predecessor and surviving log")
			assert.True(t, parentSess.HasPeakContextTokens)
			assert.Equal(t, 8000, parentSess.PeakContextTokens, "peak context from archived receipt (8000 total input) must survive")

			parentUsage, err := database.GetSessionUsage(ctx, parentID, false)
			require.NoError(t, err)
			require.NotNil(t, parentUsage)
			assert.Equal(t, 450, parentUsage.TotalOutputTokens)

			parentMsgs := syncenv.FetchMessages(t, database, parentID)
			childMsgs := syncenv.FetchMessages(t, database, childID)
			if policy == config.ArchiveContentFull {
				gotParent := make([]string, len(parentMsgs))
				for i, m := range parentMsgs {
					gotParent[i] = m.Content
				}
				assert.Equal(t, []string{
					"Turn one", "Reply one",
					"Turn two", "Reply two",
					"Turn three", "Reply three",
				}, gotParent, "scattered checkpoint must not discard Turn two / Reply two")

				gotChild := make([]string, len(childMsgs))
				for i, m := range childMsgs {
					gotChild[i] = m.Content
				}
				assert.Equal(t, []string{
					"Child turn one", "Child reply one",
					"Child turn two", "Child reply two",
				}, gotChild, "subagent archived turns must survive missing predecessor")
			} else {
				assert.Len(t, parentMsgs, 3, "usage-only archive keeps all 3 assistant turns")
				assert.Len(t, childMsgs, 2, "usage-only archive keeps both subagent assistant turns")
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
