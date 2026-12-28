package sessionwrite

import (
	"context"
	"os"
	"runtime"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
)

// newTestWriter completes a writer with the defaults that an engine gives it.
func newTestWriter(tb testing.TB, database *archivedb.DB, w *Writer) *Writer {
	tb.Helper()
	home, err := os.UserHomeDir()
	require.NoError(tb, err)
	database.SetArchiveContent("")
	w.DB, w.Stat = database, os.Stat
	w.HomeDir, w.Goos = home, runtime.GOOS
	w.T3StatePath = config.T3StateDBPath()
	if w.ToolResultImages == "" {
		w.ToolResultImages = database.ToolResultImages()
	}
	w.SkipCache = make(map[string]int64)
	w.SkipFingerprints = make(map[string]string)
	w.SkipHashKeys = make(map[string]string)
	w.ProjectIdentityCache = make(map[string]ProjectIdentityCacheEntry)
	w.ProjectIdentityWritten = make(map[string]ProjectIdentityWrittenEntry)
	w.ProjectIdentityCheckoutRemote = make(map[string]string)
	w.SourceSet.Store(NewSourceSet(nil, SourceConfig{}))
	w.SignalSched = NewSignalScheduler(
		SignalRecomputeInterval,
		func(ctx context.Context, sessionID string) {
			_, err := w.RecomputeSignalsFromDB(ctx, sessionID)
			assert.NoError(tb, err)
		},
		func(flush func()) { flush() },
	)
	tb.Cleanup(w.SignalSched.Stop)
	if w.DisableSignalRecompute {
		w.SignalSched.Stop()
	}
	return w
}
