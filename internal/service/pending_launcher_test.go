package service_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

func TestPendingLauncherEditCancels(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	path := service.PendingLauncherPath(dir, "codex:child")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	for _, parent := range []string{"claude:chosen", ""} {
		require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"session_id":"codex:child","parent_session_id":"claude:old","started_at":"2026-01-01T00:00:00Z"}`), 0o600))
		_, err := backend.SetSessionParent(t.Context(), "codex:child", parent)
		require.NoError(t, err)
		_, err = os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestPendingLauncherClearDuringSingleWriteWait(t *testing.T) {
	for _, parent := range []string{"", "claude:chosen"} {
		t.Run(parent, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
				engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
				backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
				require.NoError(t, database.CloseWriter())
				waiting := make(chan struct{})
				resume := make(chan struct{})
				ctx := db.WithWriterWaitNotice(t.Context(), func() { close(waiting); <-resume })
				type result struct {
					link *db.SessionExternalParent
					err  error
				}
				done := make(chan result, 1)
				go func() { link, err := backend.SetSessionParent(ctx, "child", "parent"); done <- result{link, err} }()
				<-waiting
				require.NoError(t, database.ReopenWriter())
				_, err := backend.SetSessionParent(t.Context(), "child", parent)
				require.NoError(t, err)
				close(resume)
				got := <-done
				require.NoError(t, got.err)
				require.NotNil(t, got.link)
				assert.Equal(t, "child", got.link.SessionID)
				assert.Equal(t, parent, got.link.ParentSessionID)
				link, err := database.GetSessionExternalParent(t.Context(), "child")
				if parent == "" {
					assert.ErrorIs(t, err, sql.ErrNoRows)
				} else {
					require.NoError(t, err)
					assert.Equal(t, parent, link.ParentSessionID)
				}
			})
		})
	}
}

type sessionEmitter struct{ scopes []string }

func (e *sessionEmitter) Emit(scope string) { e.scopes = append(e.scopes, scope) }

func TestParentEditsDuringSyncAndEmitOnlyOnChange(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "sessions.db"))
	emitter := &sessionEmitter{}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Emitter: emitter})
	backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
	for _, id := range []string{"manager", "worker"} {
		dbtest.SeedSession(t, database, id, "proj")
	}
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- engine.RunExclusive(func() error { close(locked); <-release; return nil }) }()
	<-locked
	t.Cleanup(func() { close(release); assert.NoError(t, <-done) })
	for _, tc := range []struct {
		id, parent string
		want       int
	}{
		{"worker", "manager", 1}, {"worker", "manager", 0}, {"worker", "", 1},
	} {
		editDone := make(chan error, 1)
		go func() { _, err := backend.SetSessionParent(t.Context(), tc.id, tc.parent); editDone <- err }()
		select {
		case err := <-editDone:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "parent edit waited for sync")
		}
		assert.Len(t, emitter.scopes, tc.want)
		emitter.scopes = nil
	}
}
