package usagedb

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestGetSessionUsageSplitResponseTotal checks the stored session total
// alongside the same two cumulative snapshots. New parses store the response
// once; pre-290 sessions still need the duplicate snapshot removed on read.
func TestGetSessionUsageSplitResponseTotal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		dataVersion int
		stored      int
		edit        string
	}{
		{name: "normalized session", dataVersion: db.CurrentDataVersion(), stored: 465},
		{name: "pre-dedup session", dataVersion: db.ClaudeSplitResponseDataVersion - 1, stored: 925},
		{name: "restore during upgrade", dataVersion: 289, stored: 925, edit: "restore"},
		{name: "folder change during upgrade", dataVersion: 289, stored: 925, edit: "cwd"},
		{name: "normalized during upgrade", dataVersion: db.CurrentDataVersion(), stored: 465, edit: "restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "claude:split", "proj", func(s *db.Session) {
				s.Agent = "claude-code"
				if tc.edit != "" {
					s.Agent = "claude"
				}
				s.TotalOutputTokens = tc.stored
				s.HasTotalOutputTokens = true
			})
			require.NoError(t, d.SetSessionDataVersion(ctx, "claude:split", tc.dataVersion))
			for ordinal, output := range []int{460, 465} {
				coretest.InsertMessages(t, d.DB, db.Message{
					SessionID: "claude:split", Ordinal: ordinal, Role: "assistant",
					Model: "claude-opus-4-6", HasOutputTokens: true, OutputTokens: output,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, output)),
				})
			}
			if tc.edit != "" {
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 289) }))
				require.NoError(t, d.SetDataVersion(ctx))
			} else {
				require.NoError(t, d.SetExistingSessionDataVersions(ctx, []string{"claude:split"}, db.CurrentDataVersion()-1))
			}
			if tc.edit == "cwd" {
				require.NoError(t, d.UpdateSessionCwd(ctx, "claude:split", "/new"))
			} else {
				require.NoError(t, d.SoftDeleteSession(ctx, "claude:split"))
				_, err := d.RestoreSession(ctx, "claude:split")
				require.NoError(t, err)
			}
			got, err := d.GetSessionUsage(ctx, "claude:split", false)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, 465, got.TotalOutputTokens)
		})
	}
}
