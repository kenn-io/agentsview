package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

type frozenSignal struct {
	*httptest.ResponseRecorder

	frozen chan struct{}
}

func (w *frozenSignal) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "frozen") {
		close(w.frozen)
	}
	return w.ResponseRecorder.Write(p)
}

func TestBackupFreezeEndsWhenItsClientDisconnects(t *testing.T) {
	limit := backupFreezeLimit
	backupFreezeLimit = 24 * time.Hour // only the disconnect can end the freeze
	t.Cleanup(func() { backupFreezeLimit = limit })
	f := newSyncRouteFixture(t)
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/data/backup-freeze", nil)
	req.Host = "127.0.0.1:0"
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.RemoteAddr = "127.0.0.1:4242"
	w := &frozenSignal{httptest.NewRecorder(), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.srv.Handler().ServeHTTP(w, req)
	}()
	select {
	case <-w.frozen:
	case <-done:
		require.FailNow(t, "no freeze", w.Body.String())
	}
	require.False(t, f.db.Mu.TryLock(), "saving must wait during the freeze")

	disconnect()
	require.NoError(t, f.db.UpsertSession(t.Context(), db.Session{ID: "after", Project: "p", Machine: "m", Agent: "claude"}))
	<-done
}
