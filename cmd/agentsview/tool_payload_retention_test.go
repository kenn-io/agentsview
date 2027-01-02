package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

func TestToolPayloadRetentionMaintenance(t *testing.T) {
	for _, mode := range []string{"daemon", "direct"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cfg, d := newDirectSyncFixture(t)
			require.NoError(t, d.UpsertSession(ctx, db.Session{
				ID: "historical", Agent: "claude", Project: "example", Machine: "local",
			}))
			require.NoError(t, d.InsertMessages(ctx, []db.Message{{
				SessionID: "historical", Role: "assistant", Timestamp: "2020-01-01T00:00:00Z",
				ToolCalls: []db.ToolCall{{ToolName: "Bash", ResultContent: "old result"}},
			}}))
			// The mirror had already consumed this session before retention was enabled.
			_, err := d.Writer().Exec(ctx, "UPDATE sessions SET sync_marker = '2020-01-01T00:00:00Z' WHERE id='historical'")
			require.NoError(t, err)
			since := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			rows, err := d.ListSessionsForMirrorWindow(ctx, since, []string{"example"}, nil)
			require.NoError(t, err)
			require.Empty(t, rows)
			cfg.ToolPayloadRetentionDays = 30
			d.ToolPayloadRetentionDays = cfg.ToolPayloadRetentionDays
			if mode == "daemon" {
				srv := server.New(cfg, d, nil)
				t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
				require.NoError(t, toolPayloadRetentionJob(d, srv, nil).Run(ctx))
			} else {
				_, err = runLocalSyncAuthoritative(ctx, cfg, d, false)
				require.NoError(t, err)
			}
			rows, err = d.ListSessionsForMirrorWindow(ctx, since, []string{"example"}, nil)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			msgs, err := d.GetAllMessages(ctx, rows[0].ID)
			require.NoError(t, err)
			require.Empty(t, msgs[0].ToolCalls[0].ResultContent)
			require.Equal(t, len("old result"), msgs[0].ToolCalls[0].ResultContentLength)
		})
	}
}
