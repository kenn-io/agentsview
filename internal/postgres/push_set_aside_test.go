package postgres

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestSetAsideFailureRetryOnChange(t *testing.T) {
	entries := make(setAsideSessions)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < setAsideLimit; i++ {
		entries.recordFailure("session", "first", errors.New("refused"), now.Add(time.Duration(i)*time.Minute))
		assert.Equal(t, i == setAsideLimit-1, entries.isSetAside("session", "first"))
	}
	assert.Equal(t, now, entries["session"].Since)
	assert.False(t, entries.isSetAside("session", "changed"))
	entries.recordFailure("session", "changed", errors.New("new error"), now.Add(time.Hour))
	assert.Equal(t, 1, entries["session"].Failures)
	assert.Equal(t, now.Add(time.Hour), entries["session"].Since)
	assert.Equal(t, "new error", entries["session"].LastError)
}

func TestSetAsidePrunesChangedProject(t *testing.T) {
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{ID: "mid", Project: "proj", Machine: "machine", Agent: "claude"}))
	entries := make(setAsideSessions)
	for i := 0; i < setAsideLimit; i++ {
		entries.recordFailure("mid", "fingerprint", errors.New("refused"), time.Now())
	}
	sess, err := local.GetSession(t.Context(), "mid")
	require.NoError(t, err)
	require.NotNil(t, sess)
	sess.Project = "other"
	require.NoError(t, local.UpsertSession(t.Context(), *sess))
	require.NoError(t, entries.prune(t.Context(), local, []string{"proj"}, nil))
	require.Empty(t, entries)
}

func TestSessionRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"constraint", &pgconn.PgError{Code: "23514"}, true},
		{"invalid data", &pgconn.PgError{Code: "22001"}, true},
		{"trigger", &pgconn.PgError{Code: "P0001"}, true},
		{"permission", &pgconn.PgError{Code: "42501"}, false},
		{"connection", &pgconn.PgError{Code: "08006"}, false},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, false},
		{"canceled", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, isSessionRefusal(tc.err)) })
	}
}
