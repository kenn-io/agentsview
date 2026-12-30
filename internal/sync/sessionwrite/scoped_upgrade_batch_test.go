package sessionwrite

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestWriteBatchBulkIsolatesPrepareErrorsAndCommitsPriorWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	database := dbtest.OpenTestDB(t)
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
	writer := newTestWriter(t, database, &Writer{
		Machine:  device,
		IDPrefix: device + "~",
		ArchiveWriteProvenance: func(_ *db.Session, native string) (db.ArchiveSessionProvenance, error) {
			if native == "batch-bad-2" {
				return db.ArchiveSessionProvenance{}, injectedErr
			}
			return db.ArchiveSessionProvenance{ArchiveSourceProvenance: prov, NativeSessionID: native}, nil
		},
	})

	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	makePending := func(id string) PendingWrite {
		return PendingWrite{
			Sess: parser.ParsedSession{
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
			Msgs: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "hello " + id, Timestamp: now},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "reply " + id, Timestamp: now.Add(time.Second)},
			},
		}
	}

	batch := []PendingWrite{
		makePending("batch-good-1"),
		makePending("batch-bad-2"),
		makePending("batch-good-3"),
	}
	outcome := writer.WriteBatchBulkWithOutcomeContext(ctx, batch, false)
	require.ErrorIs(t, outcome.Err, injectedErr)
	assert.Equal(t, 2, outcome.WrittenSessions, "valid sessions before and after the prepare error must commit")
	assert.Equal(t, 1, outcome.FailedSessions)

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
			d := dbtest.OpenTestDB(t)
			writer := newTestWriter(t, d, &Writer{Machine: "local"})
			const usage = `{"input_tokens":100}`
			pw := PendingWrite{
				Sess: parser.ParsedSession{ID: "qwen:turn", Agent: parser.AgentQwen, Machine: "local", MessageCount: 1},
				Msgs: []parser.ParsedMessage{{Role: parser.RoleAssistant, Content: "Done", TokenUsage: []byte(usage)}},
			}
			require.NoError(t, writer.writeSessionFull(pw))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_usage BEFORE INSERT ON usage_events BEGIN SELECT RAISE(ABORT, 'usage failed'); END`)
				return err
			}))

			pw.Msgs[0].TokenUsage = nil
			pw.UsageEvents = []parser.ParsedUsageEvent{{Source: "qwen", InputTokens: 100, OccurredAt: "2026-12-15T23:59:52Z"}}
			if mode == "full" {
				require.ErrorContains(t, writer.writeSessionFull(pw), "usage failed")
			} else {
				outcome := writer.WriteBatchContext(ctx, []PendingWrite{pw}, ModeDefault, true)
				require.Equal(t, 1, outcome.FailedSessions)
			}
			msgs, err := d.GetMessages(ctx, pw.Sess.ID, 0, 1, true)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			assert.JSONEq(t, usage, string(msgs[0].TokenUsage))
		})
	}
}
