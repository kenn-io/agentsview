package service_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	_, err := backend.SetSessionParent(t.Context(), strings.Repeat("a", 260), "parent")
	require.NoError(t, err)
}

func TestPendingLauncherEditWaitHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
	require.NoError(t, database.CloseWriter())
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	waiting := make(chan struct{})
	ctx = db.WithWriterWaitNotice(ctx, func() { close(waiting) })
	go func() { _, err := backend.SetSessionParent(ctx, "first", "parent"); first <- err }()
	<-waiting
	secondCtx, secondCancel := context.WithCancel(t.Context())
	secondCancel()
	second := make(chan error, 1)
	go func() { _, err := backend.SetSessionParent(secondCtx, "second", "parent"); second <- err }()
	select {
	case err := <-second:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second): //nolint:kennlint // deadlinetest: canceled edit must not wait behind the first request
		cancel()
		<-first
		<-second
		t.Fatal("canceled edit waited behind another request")
	}
	cancel()
	<-first
	require.NoError(t, database.ReopenWriter())
}

func TestPendingLauncherClearDuringSingleWriteWait(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
	require.NoError(t, database.CloseWriter())
	waiting := make(chan struct{})
	resume := make(chan struct{})
	ctx := db.WithWriterWaitNotice(t.Context(), func() { close(waiting); <-resume })
	done := make(chan error, 1)
	go func() { _, err := backend.SetSessionParent(ctx, "child", "parent"); done <- err }()
	<-waiting
	require.NoError(t, database.ReopenWriter())
	_, err := backend.SetSessionParent(t.Context(), "child", "")
	require.NoError(t, err)
	close(resume)
	require.NoError(t, <-done)
	_, err = database.GetSessionExternalParent(t.Context(), "child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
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
		{"worker", "manager", 1}, {"worker", "manager", 0}, {"pending", "manager", 0}, {"worker", "", 1},
	} {
		_, err := backend.SetSessionParent(t.Context(), tc.id, tc.parent)
		require.NoError(t, err)
		assert.Len(t, emitter.scopes, tc.want)
		emitter.scopes = nil
	}
}
