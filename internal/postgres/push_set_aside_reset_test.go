package postgres

import (
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestWatermarkResetPreservesSetAside(t *testing.T) {
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	entries := make(setAsideSessions)
	entries.recordFailure("session", "fingerprint", errors.New("refused"), time.Now())
	entries.recordFailure("session", "fingerprint", errors.New("refused"), time.Now())
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	require.NoError(t, local.SetSyncState(t.Context(), setAsideStateKey, string(raw)))
	require.NoError(t, clearPushState(t.Context(), local))
	entries, err = readSetAsideSessions(t.Context(), local)
	require.NoError(t, err)
	require.Equal(t, 2, entries["session"].Failures)
}
