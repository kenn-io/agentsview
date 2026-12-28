package sync

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// TestSyncAllScopedUpgradeBatchesInPlaceUpdates verifies that a scoped upgrade
// through SyncAll routes stale sessions through batched writes (rather than
// per-session multi-transaction writes), prepares batches safely in parallel,
// preserves existing message rowids via in-place diffing, and promotes every
// session to CurrentDataVersion.
func TestSyncAllScopedUpgradeBatchesInPlaceUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	codexRoot := t.TempDir()
	dayDir := filepath.Join(codexRoot, "2026", "08", "01")
	require.NoError(t, os.MkdirAll(dayDir, 0o700))

	const sessionCount = 6
	for i := range sessionCount {
		uuid := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
		path := filepath.Join(dayDir, fmt.Sprintf("rollout-2026-08-01T10-00-0%d-%s.jsonl", i, uuid))
		body := fmt.Sprintf(
			`{"timestamp":"2026-08-01T10:00:0%d.000Z","type":"session_meta","payload":{"id":"%s","timestamp":"2026-08-01T10:00:0%d.000Z","cwd":"/tmp/sample-proj","originator":"codex_cli_rs"}}`+"\n"+
				`{"timestamp":"2026-08-01T10:00:0%d.100Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Check session %d"}]}}`+"\n"+
				`{"timestamp":"2026-08-01T10:00:0%d.200Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checked session %d"}]}}`+"\n",
			i, uuid, i, i, i, i, i,
		)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}

	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(ctx, nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, sessionCount, initial.Synced)

	readMessageRowIDs := func() map[string]int64 {
		rows, err := database.Reader().QueryContext(ctx,
			"SELECT session_id || ':' || ordinal, id FROM messages")
		require.NoError(t, err)
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var key string
			var id int64
			require.NoError(t, rows.Scan(&key, &id))
			out[key] = id
		}
		require.NoError(t, rows.Err())
		return out
	}

	// Record existing message rowids, then simulate a pending scoped upgrade
	// where every Codex session sits at an older data_version and has NULL
	// dialogue_text.
	rowidsBefore := readMessageRowIDs()
	require.Len(t, rowidsBefore, sessionCount*2)

	staleVersion := db.CurrentDataVersion() - 1
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"UPDATE sessions SET data_version = ?", staleVersion); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE messages SET dialogue_text = NULL, dialogue_is_content = 0"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			"INSERT INTO stats (key, value) VALUES ('scoped_upgrade_pending', '1') ON CONFLICT(key) DO UPDATE SET value = '1'")
		return err
	}))

	upgrade := engine.SyncAll(ctx, nil)
	require.Zero(t, upgrade.Failed)
	require.Equal(t, sessionCount, upgrade.Synced)
	assert.GreaterOrEqual(t, engine.phaseStats.Batches.Load(), int64(1),
		"scoped upgrade should write via WriteSessionBatchContext")
	assert.Equal(t, int64(sessionCount), engine.phaseStats.BatchedWrites.Load(),
		"every upgraded session should be written in a batch")

	// Verify every session reached CurrentDataVersion and kept its message rowids.
	var staleRemaining int
	require.NoError(t, database.Reader().QueryRowContext(ctx,
		"SELECT count(*) FROM sessions WHERE data_version < ?", db.CurrentDataVersion(),
	).Scan(&staleRemaining))
	assert.Zero(t, staleRemaining)

	assert.Equal(t, rowidsBefore, readMessageRowIDs(),
		"in-place diff during scoped upgrade should preserve message rowids")
}

// TestSyncAllForceParseAfterCacheBatchesRemoteImport verifies that the forced
// full pass behind a first remote import commits its sessions together, not in
// several transactions per session.
func TestSyncAllForceParseAfterCacheBatchesRemoteImport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	claudeRoot := t.TempDir()
	projectDir := filepath.Join(claudeRoot, "-tmp-sample-proj")
	require.NoError(t, os.MkdirAll(projectDir, 0o700))

	const sessionCount = 4
	var wantIDs []string
	for i := range sessionCount {
		uuid := fmt.Sprintf("22222222-3333-4444-8555-%012d", i+1)
		body := testjsonl.JoinJSONL(
			testjsonl.ClaudeUserWithSessionIDJSON("Check the report", "2026-08-01T10:00:00Z", uuid),
			testjsonl.ClaudeAssistantJSON("Checked the report", "2026-08-01T10:00:01Z"),
		)
		require.NoError(t, os.WriteFile(filepath.Join(projectDir, uuid+".jsonl"), []byte(body), 0o600))
		wantIDs = append(wantIDs, "buildhost~"+uuid)
	}

	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
		Machine:  "buildhost",
		IDPrefix: "buildhost~",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAllForceParseAfterCache(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, sessionCount, stats.Synced)
	assert.Equal(t, int64(1), engine.phaseStats.Batches.Load())
	assert.Equal(t, int64(sessionCount), engine.phaseStats.BatchedWrites.Load())

	for _, id := range wantIDs {
		messages, err := database.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 2, id)
		assert.Equal(t, "Check the report", messages[0].Content)
		assert.Equal(t, "Checked the report", messages[1].Content)
	}
}

func TestWriteBatchBulkIsolatesPrepareErrorsAndCommitsPriorWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	database := openTestDB(t)
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	key := db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: "snapshot"}
	prov := db.ArchiveSourceProvenance{
		Attachment: key,
		ManifestID: "manifest",
		Source: db.ArchiveSourceIdentity{
			ArchiveID: "archive", DeviceID: device, RootID: "root", SourceKey: "source",
		},
	}
	require.NoError(t, database.RegisterArchiveAttachment(ctx, key, "archive"))
	require.NoError(t, database.SetArchiveAttachmentTargets(ctx, key, "target", []rebuilddb.ArchiveSourceTarget{{Provenance: prov, Target: "target"}}))

	injectedErr := errors.New("injected provenance error")
	engine := NewEngine(ctx, database, EngineConfig{
		Machine:  device,
		IDPrefix: device + "~",
		ArchiveWriteProvenance: func(_ *db.Session, native string) (db.ArchiveSessionProvenance, error) {
			if native == "batch-bad-2" {
				return db.ArchiveSessionProvenance{}, injectedErr
			}
			return db.ArchiveSessionProvenance{ArchiveSourceProvenance: prov, NativeSessionID: native}, nil
		},
	})
	t.Cleanup(engine.Close)

	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	makePending := func(id string) pendingWrite {
		return pendingWrite{
			sess: parser.ParsedSession{
				ID:               id,
				Project:          "sample-proj",
				Machine:          device,
				Agent:            parser.AgentCodex,
				StartedAt:        now,
				EndedAt:          now.Add(time.Second),
				MessageCount:     2,
				UserMessageCount: 1,
				File:             parser.FileInfo{Path: "/tmp/" + id + ".jsonl", Size: 64},
			},
			msgs: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "hello " + id, Timestamp: now},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "reply " + id, Timestamp: now.Add(time.Second)},
			},
		}
	}

	batch := []pendingWrite{
		makePending("batch-good-1"),
		makePending("batch-bad-2"),
		makePending("batch-good-3"),
	}
	outcome := engine.writeBatchBulkWithOutcomeContext(ctx, batch, false)
	require.ErrorIs(t, outcome.err, injectedErr)
	assert.Equal(t, 2, outcome.writtenSessions, "valid sessions before and after the prepare error must commit")
	assert.Equal(t, 1, outcome.failedSessions)

	good1, err := database.GetSession(ctx, device+"~batch-good-1")
	require.NoError(t, err)
	assert.NotNil(t, good1)
	bad2, err := database.GetSession(ctx, device+"~batch-bad-2")
	require.NoError(t, err)
	assert.Nil(t, bad2)
	good3, err := database.GetSession(ctx, device+"~batch-good-3")
	require.NoError(t, err)
	assert.NotNil(t, good3)
}

func TestQwenUsageWriteFailurePreservesMessageBilling(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"full", "default"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := openTestDB(t)
			engine := NewEngine(ctx, d, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			const usage = `{"input_tokens":100}`
			pw := pendingWrite{
				sess: parser.ParsedSession{ID: "qwen:turn", Agent: parser.AgentQwen, Machine: "local", MessageCount: 1},
				msgs: []parser.ParsedMessage{{Role: parser.RoleAssistant, Content: "Done", TokenUsage: []byte(usage)}},
			}
			require.NoError(t, engine.writeSessionFull(pw))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_usage BEFORE INSERT ON usage_events BEGIN SELECT RAISE(ABORT, 'usage failed'); END`)
				return err
			}))

			pw.msgs[0].TokenUsage = nil
			pw.usageEvents = []parser.ParsedUsageEvent{{Source: "qwen", InputTokens: 100, OccurredAt: "2026-12-15T23:59:52Z"}}
			if mode == "full" {
				require.ErrorContains(t, engine.writeSessionFull(pw), "usage failed")
			} else {
				outcome := engine.writeBatchWithOutcomeContext(ctx, []pendingWrite{pw}, syncWriteDefault, true)
				require.Equal(t, 1, outcome.failedSessions)
			}
			msgs, err := d.GetMessages(ctx, pw.sess.ID, 0, 1, true)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			assert.JSONEq(t, usage, string(msgs[0].TokenUsage))
		})
	}
}
