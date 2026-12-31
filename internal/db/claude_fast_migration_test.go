//go:build fts5

package db_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

type fastPricingCase struct {
	name                string
	ordinary, interrupt bool
}

func TestOpenRestoresClaudeFastPricing(t *testing.T) {
	for _, tc := range []fastPricingCase{
		{name: "daemon"},
		{name: "ordinary", ordinary: true},
		{name: "resume", interrupt: true},
	} {
		t.Run(tc.name, tc.run)
	}
}

func (tc fastPricingCase) run(t *testing.T) {
	ctx := t.Context()
	d := coretest.Open(t)
	path := d.Path()
	revision := func(id string) string {
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		return *s.TranscriptRevision
	}
	before := map[string]string{}
	for _, agent := range []string{"claude", "cowork", "qoder", "icodemate", "openclaude", "pi"} {
		coretest.InsertSession(t, d, agent, "project", func(s *db.Session) { s.Agent = agent })
		var msgs []db.Message
		speeds := []string{"fast"}
		if agent == "claude" {
			speeds = append(speeds, "standard", "fast")
		}
		if agent == "qoder" && tc.interrupt {
			for range 1000 {
				speeds = append(speeds, "fast")
			}
		}
		for i, speed := range speeds {
			msg := db.Message{SessionID: agent, Ordinal: i, Role: "assistant", Content: "reply", Model: "claude-opus-5-5", TokenUsage: []byte(`{"speed":"` + speed + `","input_tokens":100,"output_tokens":50}`)}
			if agent == "cowork" {
				msg.Model = ""
			} else if agent == "qoder" {
				msg.Model = "<synthetic>"
			}
			if agent == "claude" && i == 2 {
				msg.ProviderID = "existing"
			}
			msgs = append(msgs, msg)
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, agent, msgs))
		before[agent] = revision(agent)
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 273) }))
	open := func() {
		t.Helper()
		require.NoError(t, d.Close())
		var next *db.DB
		var err error
		if tc.ordinary {
			next, err = db.Open(ctx, path)
		} else {
			next, err = db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		}
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, next.Close()) })
		d = next
	}
	if tc.interrupt {
		open()
		_, err := d.Writer().Exec(ctx, `CREATE TRIGGER interrupt_pricing BEFORE UPDATE OF provider_id ON messages
        WHEN NEW.session_id = 'cowork' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, d.RunDeferredMaintenance(ctx), "interrupted")
		assert.NotEqual(t, before["claude"], revision("claude"))
		assert.Equal(t, before["cowork"], revision("cowork"))
		_, err = d.Writer().Exec(ctx, "DROP TRIGGER interrupt_pricing")
		require.NoError(t, err)
	}
	committed := revision("claude")
	open()
	if !tc.ordinary {
		rows, err := d.GetAllMessages(ctx, "cowork")
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		require.Empty(t, rows[0].ProviderID)
		require.True(t, d.DeferredMaintenancePending())
		conn, err := d.Writer().Conn(ctx)
		require.NoError(t, err)
		require.NoError(t, conn.Raw(func(raw any) error {
			raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, db.MaxSQLVars)
			return nil
		}))
		require.NoError(t, conn.Close())
		var notified bool
		d.Follow(db.Follower{
			Stop:       func(context.Context) error { return nil },
			SwapReader: func(swap func()) { swap() },
			SessionsChanged: func(ids []string) {
				notified = true
				assert.Empty(t, d.BulkReads.Slots, "pricing held a bulk read slot while writing %v", ids)
			},
		})
		require.NoError(t, d.RunDeferredMaintenance(ctx))
		assert.True(t, notified)
	}
	if tc.interrupt {
		assert.Equal(t, committed, revision("claude"))
	}
	var done bool
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key = ?", db.ClaudeFastStatsKey).Scan(&done))
	assert.True(t, done)
	for agent, rev := range before {
		rows, err := d.GetAllMessages(ctx, agent)
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		if agent == "pi" {
			assert.Empty(t, rows[0].ProviderID)
			assert.Equal(t, rev, revision(agent))
			continue
		}
		if agent == "qoder" && tc.interrupt {
			require.Len(t, rows, 1001)
			for _, row := range rows {
				require.Equal(t, "anthropic-fast", row.ProviderID)
			}
		}
		assert.Equal(t, "anthropic-fast", rows[0].ProviderID, agent)
		assert.NotEqual(t, rev, revision(agent))
		if agent == "claude" {
			require.Len(t, rows, 3)
			assert.Empty(t, rows[1].ProviderID)
			assert.Equal(t, "existing", rows[2].ProviderID)
		}
	}
}
