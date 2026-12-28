package coretest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func ArchiveSchema(t *testing.T, d *db.DB) map[string]string {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(),
		`SELECT type || ' ' || name, COALESCE(sql, '') FROM sqlite_master`)
	require.NoError(t, err)
	defer rows.Close()
	schema := map[string]string{}
	for rows.Next() {
		var name, sql string
		require.NoError(t, rows.Scan(&name, &sql))
		schema[name] = strings.NewReplacer(`"`, "", "'", "").Replace(sql) // A rename changes the quotes.
	}
	require.NoError(t, rows.Err())
	return schema
}

func OpenDaemonArchive(t *testing.T, path string) *db.DB {
	t.Helper()
	d, err := db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// RequireSubstringIndexMatchesMessages compares every index entry with the
// stored text, in both directions.
func RequireSubstringIndexMatchesMessages(t *testing.T, d *db.DB) {
	t.Helper()
	for _, table := range []string{"message_trigram_fts", "thinking_trigram_fts"} {
		_, err := d.Writer().Exec(t.Context(),
			fmt.Sprintf("INSERT INTO %[1]s(%[1]s, rank) VALUES('integrity-check', 1)", table))
		require.NoError(t, err, table)
	}
}
