package sync_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	avsync "go.kenn.io/agentsview/internal/sync"
)

func TestServiceParentEditsDuringSync(t *testing.T) {
	t.Parallel()
	for _, condition := range []string{"held lock", "swapped handle"} {
		t.Run(condition, func(t *testing.T) {
			archive := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "sessions.db"))
			engine := avsync.NewEngine(t.Context(), archive, avsync.EngineConfig{})
			backend := service.NewDirectBackend(archive, engine).(service.SessionAnnotator)
			var replacement *db.DB
			if condition == "swapped handle" {
				replacement = dbtest.OpenTestDB(t)
				avsync.SetTestActiveDatabase(engine, replacement)
			} else {
				held, release := make(chan struct{}), make(chan struct{})
				done := make(chan error, 1)
				go func() { done <- engine.RunExclusive(func() error { close(held); <-release; return nil }) }()
				<-held
				t.Cleanup(func() { close(release); assert.NoError(t, <-done) })
			}
			for _, parent := range []string{"manager", ""} {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				_, err := backend.SetSessionParent(ctx, "worker", parent)
				cancel()
				require.NoError(t, err)
				link, err := archive.GetSessionExternalParent(t.Context(), "worker")
				if parent == "" {
					require.ErrorIs(t, err, sql.ErrNoRows)
				} else {
					require.NoError(t, err)
					assert.Equal(t, parent, link.ParentSessionID)
				}
				if replacement != nil {
					_, err := replacement.GetSessionExternalParent(t.Context(), "worker")
					assert.ErrorIs(t, err, sql.ErrNoRows)
				}
			}
		})
	}
}
