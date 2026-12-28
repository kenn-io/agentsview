package sync

import (
	"encoding/json/v2"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

func readEngineContainerVerification(t *testing.T, archive *archivedb.DB, path string) (sourcefile.SqliteContainerVerification, bool) {
	t.Helper()
	raw, err := archive.GetSyncState(t.Context(), sourcefile.SqliteContainerSyncStatePrefix+path)
	require.NoError(t, err)
	var record sourcefile.SqliteContainerVerification
	if raw == "" {
		return record, false
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &record))
	return record, true
}

func writeEngineContainerVerification(t *testing.T, archive *archivedb.DB, path string, state parser.SQLiteContainerState, at time.Time) {
	t.Helper()
	raw, err := json.Marshal(sourcefile.SqliteContainerVerification{Version: 1, State: state, VerifiedAt: at})
	require.NoError(t, err)
	require.NoError(t, archive.SetSyncState(t.Context(), sourcefile.SqliteContainerSyncStatePrefix+path, string(raw)))
}
