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

// A burst of sync emits spread across the broadcaster's coalescing window
// costs the prewarm two passes (leading and trailing edge), rather than one per
// emit. A closed database makes every pass log an error, so log lines count
// passes without touching analytics internals.
func TestAnalyticsPrewarmHonorsBroadcasterCoalescing(t *testing.T) {
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "prewarm.db"))
	require.NoError(t, err)
	require.NoError(t, database.Close())

	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		b := server.NewBroadcaster(interval)
		stop := startAnalyticsPrewarm(t.Context(), database, b)
		defer stop()
		synctest.Wait()
		passes := func() int { return strings.Count(logs.String(), "analytics prewarm:") }
		require.Equal(t, 1, passes(), "startup pass")

		// Five emits 10ms apart land inside one coalescing window.
		for range 5 {
			b.Emit("sync")
			synctest.Sleep(10 * time.Millisecond)
		}
		synctest.Sleep(interval)
		synctest.Wait()
		require.Equal(t, 3, passes(), "startup, leading edge, and one trailing edge")
	})
}
