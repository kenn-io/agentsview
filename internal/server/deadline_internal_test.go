package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestHandlers_Internal_DeadlineExceeded(t *testing.T) {
	t.Parallel()
	s := testServer(t, 30*time.Second)

	// Seed a session just in case handlers check for existence before context.
	started := "2025-01-15T10:00:00Z"
	sess := db.Session{
		ID:        "s1",
		Project:   "test-proj",
		StartedAt: &started,
	}
	require.NoError(t, s.db.UpsertSession(t.Context(), sess))
	// Keep the scoped-upgrade marker set while requests arrive with an expired
	// context. Freshness checks must preserve the timeout response without
	// entering the SQLite read path.
	require.NoError(t, s.db.(*db.DB).Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 207)",
		)
		return err
	}))

	tests := []struct {
		name        string
		path        string
		requiresFTS bool
	}{
		{"ListSessions", "/api/v1/sessions", false},
		{"GetSession", "/api/v1/sessions/s1", false},
		{"GetMessages", "/api/v1/sessions/s1/messages", false},
		{"GetStats", "/api/v1/stats", false},
		{"ListProjects", "/api/v1/projects", false},
		{"ListMachines", "/api/v1/machines", false},
		{"Search", "/api/v1/search?q=test", true},
		{"GetSessionActivity", "/api/v1/sessions/s1/activity", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.requiresFTS && !s.db.HasFTS(t.Context()) {
				t.Skip("skipping test: no FTS support")
			}
			ctx, cancel := expiredCtx(t)
			defer cancel()

			req := httptest.NewRequestWithContext(ctx, http.MethodGet, tt.path, nil)
			req = req.WithContext(ctx)

			w := httptest.NewRecorder()

			s.mux.ServeHTTP(w, req)

			assertRecorderStatus(t, w, http.StatusGatewayTimeout)
			assertContentType(t, w, "application/json")
		})
	}
}

func TestHandler_Internal_DeadlineExceededSkipsBlockedPendingRead(t *testing.T) {
	s := testServer(t, 30*time.Second)
	database := s.db.(*db.DB)
	started := "2025-01-15T10:00:00Z"
	require.NoError(t, s.db.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "test-proj", StartedAt: &started,
	}))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 207)")
		return err
	}))

	readsPaused := make(chan struct{})
	releaseReads := make(chan struct{})
	swapDone := make(chan error, 1)
	go func() {
		swapDone <- database.WithArchiveSwap(t.Context(), func(swap *db.ArchiveSwap) error {
			if err := swap.Close(t.Context()); err != nil {
				return err
			}
			close(readsPaused)
			<-releaseReads
			return swap.Reopen()
		})
	}()
	<-readsPaused

	ctx := newExpiredNoCancelContext(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions", nil)
	// Exercise the complete request handler, including host validation.
	req.Host = "127.0.0.1:0"
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(w, req)
		close(done)
	}()
	select {
	case <-done:
		assertRecorderStatus(t, w, http.StatusGatewayTimeout)
		assertContentType(t, w, "application/json")
	case <-time.After(5 * time.Second):
		require.Fail(t, "expired request remained blocked on the pending-marker read")
	}

	close(releaseReads)
	select {
	case err := <-swapDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "archive swap did not finish after releasing reads")
	}
}

// expiredNoCancelContext has an expired deadline but leaves Done nil. A paused
// SQLite reader therefore blocks if the freshness guard attempts the marker
// read before checking Err.
type expiredNoCancelContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiredNoCancelContext(parent context.Context) *expiredNoCancelContext {
	return &expiredNoCancelContext{Context: parent, done: make(chan struct{})}
}

func (c *expiredNoCancelContext) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Hour), true
}

func (c *expiredNoCancelContext) Done() <-chan struct{} {
	select {
	case <-c.done:
		return c.done
	default:
		return nil
	}
}

func (c *expiredNoCancelContext) Err() error {
	c.once.Do(func() { close(c.done) })
	return context.DeadlineExceeded
}
