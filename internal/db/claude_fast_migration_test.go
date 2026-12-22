//go:build fts5

package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestOpenRestoresClaudeFastPricing(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	path := d.Path()
	revision := func(id string) string {
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		return *s.TranscriptRevision
	}
	before := map[string]string{}
	for _, agent := range []string{"claude", "cowork", "qoder", "icodemate", "openclaude", "pi"} {
		insertSession(t, d, agent, "project", func(s *Session) { s.Agent = agent })
		var msgs []Message
		for i, speed := range []string{"fast", "standard", "fast"} {
			msg := Message{SessionID: agent, Ordinal: i, Role: "assistant", Content: "reply", Model: "claude-opus-5-5", TokenUsage: []byte(`{"speed":"` + speed + `","input_tokens":100,"output_tokens":50}`)}
			if i == 2 {
				msg.ProviderID = "existing"
			}
			msgs = append(msgs, msg)
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, agent, msgs))
		before[agent] = revision(agent)
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return writeUserVersion(ctx, tx, 240) }))
	for pass := range 2 {
		require.NoError(t, d.Close())
		next, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, next.Close()) })
		d = next
		if pass == 0 {
			assert.Equal(t, before["claude"], revision("claude"))
			_, err := d.GetDailyUsage(ctx, UsageFilter{Timezone: "UTC"})
			require.NoError(t, err)
		}
		assert.False(t, d.claudeFastPending.Load())
		require.NoError(t, d.RunDeferredMaintenance(ctx))
		for agent, rev := range before {
			rows, err := d.GetAllMessages(ctx, agent)
			require.NoError(t, err)
			require.Len(t, rows, 3)
			want := "anthropic-fast"
			if agent == "pi" {
				want = ""
			}
			assert.Equal(t, want, rows[0].ProviderID, agent)
			assert.Empty(t, rows[1].ProviderID)
			assert.Equal(t, "existing", rows[2].ProviderID)
			if pass == 0 && agent != "pi" {
				assert.NotEqual(t, rev, revision(agent))
			} else {
				assert.Equal(t, rev, revision(agent))
			}
			before[agent] = revision(agent)
		}
	}
}
