//go:build fts5

package db_test

import (
	"database/sql"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestOpenRestoresClaudeFastPricing(t *testing.T) {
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
		for i, speed := range speeds {
			msg := db.Message{SessionID: agent, Ordinal: i, Role: "assistant", Content: "reply", Model: "claude-opus-5-5", TokenUsage: []byte(`{"speed":"` + speed + `","input_tokens":100,"output_tokens":50}`)}
			if i == 2 {
				msg.ProviderID = "existing"
			}
			msgs = append(msgs, msg)
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, agent, msgs))
		before[agent] = revision(agent)
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 273) }))
	require.NoError(t, d.Close())
	next, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, next.Close()) })
	d = next
	for agent, rev := range before {
		rows, err := d.GetAllMessages(ctx, agent)
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		if agent == "pi" {
			assert.Empty(t, rows[0].ProviderID)
			assert.Equal(t, rev, revision(agent))
			continue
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
