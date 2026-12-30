package coretest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func ConversationProjectionState(t *testing.T, d *db.DB) (rows int, active bool) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_messages`).Scan(&rows); err != nil {
			return err
		}
		return tx.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key='conversation_export_initialized')`).Scan(&active)
	}))
	return rows, active
}
