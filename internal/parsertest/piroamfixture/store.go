// Package piroamfixture provides Pi Roam session store fixtures without importing the parser.
package piroamfixture

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// Schema creates the two tables of a Pi Roam session store that AgentsView reads
// and the main conversation.
const Schema = `
CREATE TABLE "pi.harness.durable:conversations" (
	"id" INTEGER NOT NULL, "owner_conversation_id" INTEGER NOT NULL,
	"owner_task_id" INTEGER NOT NULL, "record" TEXT NOT NULL,
	"record$v" INTEGER NOT NULL, "$v" INTEGER NOT NULL, PRIMARY KEY ("id")
) STRICT;
CREATE TABLE "pi.harness.durable:entries" (
	"id" INTEGER NOT NULL, "conversation_id" INTEGER NOT NULL,
	"commit_seq" INTEGER NOT NULL, "record" TEXT NOT NULL,
	"record$v" INTEGER NOT NULL, "$v" INTEGER NOT NULL, PRIMARY KEY ("id")
) STRICT;
INSERT INTO "pi.harness.durable:conversations" VALUES (1, 0, 0, '{"id":1}', 1, 1);`

// InsertEntry adds one transcript entry with the given record.
func InsertEntry(t *testing.T, db *sql.DB, id, conversation int64, record string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO "pi.harness.durable:entries" VALUES (?, ?, 0, ?, 1, 1)`,
		id, conversation, record)
	require.NoError(t, err)
}
