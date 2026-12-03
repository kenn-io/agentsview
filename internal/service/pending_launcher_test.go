package service_test

import (
	"context"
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
		require.NoError(t, os.WriteFile(path, []byte(`{"session_id":"codex:child","parent_session_id":"claude:old"}`), 0o600))
		_, err := backend.SetSessionParent(t.Context(), "codex:child", parent)
		require.NoError(t, err)
		_, err = os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"session_id":"codex:child","parent_session_id":"claude:old"}`), 0o600))
	started := time.Now()
	_, err := backend.SetSessionParent(t.Context(), "codex:child", "codex:child")
	require.Error(t, err)
	_, err = os.Stat(path)
	require.NoError(t, err)
	assert.False(t, service.PendingLauncherEditedSince(dir, "codex:child", started), "a failed edit must not supersede a launcher link")
}

func TestParentClearReportsCancellationFailure(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	_, err := database.SetSessionExternalParent(t.Context(), "codex:child", "claude:parent")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(service.PendingLauncherDir(dir), []byte("blocked"), 0o600))
	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	_, err = backend.SetSessionParent(t.Context(), "codex:child", "")
	require.Error(t, err)
}

func TestParentClearReportsPendingRemovalFailure(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	path := service.PendingLauncherPath(dir, "codex:child")
	require.NoError(t, os.MkdirAll(path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "block"), nil, 0o600))
	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	_, err := backend.SetSessionParent(t.Context(), "codex:child", "")
	require.Error(t, err)
}

func TestCanceledParentEditLeavesLauncherLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
		backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
		require.NoError(t, database.CloseWriter())
		started := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		_, err := backend.SetSessionParent(db.WithWriterWaitNotice(ctx, cancel), "codex:child", "claude:chosen")
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, service.PendingLauncherEditedSince(dir, "codex:child", started))
	})
}

// TestNewerParentEditWins holds an older edit behind a writer handoff while a
// newer set or clear lands, then checks the older edit leaves it in place.
func TestNewerParentEditWins(t *testing.T) {
	for _, parent := range []string{"claude:chosen", ""} {
		t.Run(parent, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
				engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
				backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
				_, err := backend.SetSessionParent(t.Context(), "codex:child", "claude:first")
				require.NoError(t, err)
				time.Sleep(time.Millisecond) // the older edit starts after the setup edit
				require.NoError(t, database.CloseWriter())
				waiting, resume := make(chan struct{}), make(chan struct{})
				ctx := db.WithWriterWaitNotice(t.Context(), func() { close(waiting); <-resume })
				type result struct {
					link *db.SessionExternalParent
					err  error
				}
				older := make(chan result, 1)
				go func() {
					link, err := backend.SetSessionParent(ctx, "codex:child", "claude:older")
					older <- result{link, err}
				}()
				<-waiting
				require.NoError(t, database.ReopenWriter())
				_, err = backend.SetSessionParent(t.Context(), "codex:child", parent)
				require.NoError(t, err)
				close(resume)
				got := <-older
				require.NoError(t, got.err)
				assert.Equal(t, parent, got.link.ParentSessionID)
				link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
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

func TestParentEditsEmitOnlyOnChange(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "sessions.db"))
	emitter := &sessionEmitter{}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Emitter: emitter})
	backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
	for _, id := range []string{"manager", "worker"} {
		dbtest.SeedSession(t, database, id, "proj")
	}
	for _, tc := range []struct {
		id, parent string
		want       int
	}{
		{"worker", "manager", 1}, {"worker", "manager", 0}, {"worker", "", 1},
	} {
		_, err := backend.SetSessionParent(t.Context(), tc.id, tc.parent)
		require.NoError(t, err)
		assert.Len(t, emitter.scopes, tc.want)
		emitter.scopes = nil
	}
}
