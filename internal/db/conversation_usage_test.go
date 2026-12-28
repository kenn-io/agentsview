package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An archive written before message usage revisions existed records each
// message's usage fingerprint when it opens, so its first later usage change
// is published.
func TestConversationSchemaReadsMessageColumnsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	w := d.Writer()
	conn, err := w.Conn(ctx)
	require.NoError(t, err)
	var probes int
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, name, arg, _ string) int {
			if op == sqlite3.SQLITE_PRAGMA && name == "table_info" && arg == "conversation_messages" {
				probes++
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	require.NoError(t, db.EnsureConversationSchemaLocked(ctx, w))
	assert.Equal(t, 1, probes)
}
