package sourcefile

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestWatchBatchFixtureMatchesUpsertSession(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	syncfixture.SeedUnrelatedSessions(t, database, 3, "candidate-")
	referencePath := filepath.Join(t.TempDir(), "reference.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "reference", Agent: "claude", Project: "cold", Machine: "local",
		FilePath: &referencePath, MessageCount: 1, UserMessageCount: 1,
	}))

	var stored int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT count(*) FROM sessions WHERE project = 'cold' AND agent = 'claude' AND machine = 'local' AND message_count = 1 AND user_message_count = 1 AND file_path IS NOT NULL",
	).Scan(&stored))
	require.Equal(t, 4, stored)

	read := func(id string) (map[string]any, string) {
		rows, err := database.Reader().Query(t.Context(), "SELECT * FROM sessions WHERE id = ?", id)
		require.NoError(t, err)
		defer rows.Close()

		columns, err := rows.Columns()
		require.NoError(t, err)
		require.True(t, rows.Next())
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		require.NoError(t, rows.Scan(pointers...))
		require.False(t, rows.Next())
		require.NoError(t, rows.Err())

		result := make(map[string]any, len(columns)-4)
		var filePath string
		for i, column := range columns {
			switch column {
			case "id":
				value, ok := values[i].(string)
				require.True(t, ok, "id must be text")
				require.Equal(t, id, value)
			case "file_path":
				value, ok := values[i].(string)
				require.True(t, ok, "file_path must be text")
				filePath = value
			case "created_at", "sync_marker":
				value, ok := values[i].(string)
				require.True(t, ok, "%s must be text", column)
				_, err := time.Parse(time.RFC3339Nano, value)
				require.NoError(t, err, "%s must be RFC3339Nano", column)
			case "trends_generation", "tools_generation":
				value, ok := values[i].(string)
				require.True(t, ok, "%s must be text", column)
				require.NotEmpty(t, value)
			default:
				result[column] = values[i]
			}
		}
		return result, filePath
	}

	reference, _ := read("reference")
	commonRoot := ""
	paths := make(map[string]struct{}, 3)
	for i := range 3 {
		id := fmt.Sprintf("candidate-%05d", i)
		candidate, path := read(id)
		require.Equal(t, reference, candidate)
		require.Equal(t, fmt.Sprintf("%05d.jsonl", i), filepath.Base(path))
		root := filepath.Dir(path)
		require.NotEmpty(t, root)
		if commonRoot == "" {
			commonRoot = root
		} else {
			require.Equal(t, commonRoot, root)
		}
		_, duplicate := paths[path]
		require.False(t, duplicate)
		paths[path] = struct{}{}
	}
}
