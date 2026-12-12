package main

import (
	"bytes"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

// A sync emit reaches the prewarm and costs it one pass. A closed database
// makes every pass log an error, so log lines count passes without touching
// analytics internals. The broadcaster's own tests cover coalescing.
func TestAnalyticsPrewarmRunsOnSyncEmit(t *testing.T) {
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "prewarm.db"))
	require.NoError(t, err)
	require.NoError(t, database.Close())

	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	synctest.Test(t, func(t *testing.T) {
		b := server.NewBroadcaster(100 * time.Millisecond)
		stop := startAnalyticsPrewarm(t.Context(), database, b)
		defer stop()
		synctest.Wait()
		passes := func() int { return strings.Count(logs.String(), "analytics prewarm:") }
		require.Equal(t, 1, passes(), "startup pass")

		b.Emit("sync")
		synctest.Wait()
		require.Equal(t, 2, passes(), "one more pass after the emit")
	})
}
