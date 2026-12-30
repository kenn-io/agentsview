package coretest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// ConversationTombstoneCounts returns the live and removed conversation rows.
func ConversationTombstoneCounts(t *testing.T, d *db.DB) (live, removed int) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(removed = 0), 0), COALESCE(SUM(removed), 0) FROM conversation_messages`).Scan(&live, &removed)
	}))
	return live, removed
}
