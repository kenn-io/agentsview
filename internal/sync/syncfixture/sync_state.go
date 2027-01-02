package syncfixture

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
)

// ReadSyncState decodes the JSON record that the archive keeps under key. It
// reports false when there is none.
func ReadSyncState[Record any](t *testing.T, archive *archivedb.DB, key string) (Record, bool) {
	t.Helper()
	raw, err := archive.GetSyncState(t.Context(), key)
	require.NoError(t, err)
	var record Record
	if raw == "" {
		return record, false
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &record))
	return record, true
}

// WriteSyncState stores record as JSON under key.
func WriteSyncState(t *testing.T, archive *archivedb.DB, key string, record any) {
	t.Helper()
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, archive.SetSyncState(t.Context(), key, string(raw)))
}
