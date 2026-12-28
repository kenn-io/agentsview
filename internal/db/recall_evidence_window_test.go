package db_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestRecallEvidenceSourceUUIDLookupUsesPartialIndex(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedRecallEvidenceWindow(t, d, "query-plan", 10, "stable", "")

	tx, err := d.Reader().BeginTx(
		t.Context(),
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	rows, err := tx.QueryContext(
		t.Context(),
		"EXPLAIN QUERY PLAN "+db.RecallEvidenceOrdinalBySourceUUIDSQLForTest,
		"query-plan",
		"stable-10",
	)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id int
		var parent int
		var unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	usesSourceUUIDIndex := false
	for _, detail := range details {
		if strings.Contains(detail, "SEARCH messages") &&
			strings.Contains(detail, "idx_messages_source_uuid") {
			usesSourceUUIDIndex = true
			break
		}
	}
	assert.True(
		t,
		usesSourceUUIDIndex,
		"query plan must search via idx_messages_source_uuid: %v",
		details,
	)
}
