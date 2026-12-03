package postgres

import (
	"context"
	"database/sql"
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
	for i := range setAsideLimit {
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
	for range setAsideLimit {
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
		{"check without row diagnostic", &pgconn.PgError{Code: "23514", TableName: "sessions", ConstraintName: "shared_check"}, false},
		{"check with row diagnostic", &pgconn.PgError{Code: "23514", TableName: "sessions", ColumnName: "id", ConstraintName: "refuse_session"}, true},
		{"trigger with caller-supplied row diagnostics", &pgconn.PgError{Code: "P0001", TableName: "sessions", ColumnName: "id", ConstraintName: "refuse_session"}, false},
		{"session index limit", &pgconn.PgError{Code: "54000", TableName: "sessions", ConstraintName: "idx_sessions_cwd"}, true},
		{"other program limit", &pgconn.PgError{Code: "54000", TableName: "sessions", ConstraintName: "other_index"}, false},
		{"shared trigger", &pgconn.PgError{Code: "P0001", TableName: "sessions", ConstraintName: "shared_trigger"}, false},
		{"permission", &pgconn.PgError{Code: "42501"}, false},
		{"connection", &pgconn.PgError{Code: "08006"}, false},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, false},
		{"canceled", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, isSessionRefusal(tc.err)) })
	}
}

func TestHeldCodexSiblingLookupPreservesMirrorFieldsAndProjectFilter(t *testing.T) {
	ctx := t.Context()
	local, err := db.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	conn, err := sql.Open("sqlite3", local.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const pageA = thread + "_22222222-2222-4222-8222-222222222222"
	const pageB = thread + "_33333333-3333-4333-8333-333333333333"
	_, err = conn.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,local_modified_at) VALUES
		(?, 'proj', 'machine', 'codex', '2099-01-01T00:00:00Z'),
		(?, 'proj', 'machine', 'codex', '2000-01-01T00:00:00Z')`, pageA, pageB)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `UPDATE sessions SET session_name = 'parser name' WHERE id = ?`, pageB)
	require.NoError(t, err)
	s := &Sync{local: local}
	entries := setAsideSessions{pageB: {Failures: setAsideLimit, CodexThread: thread}}
	sessions, err := s.listPushWindow(ctx, "2050-01-01T00:00:00Z", entries)
	require.NoError(t, err)
	require.Len(t, sessions, 2)
	all, err := local.ListSessionsForMirrorWindow(ctx, "", nil, nil)
	require.NoError(t, err)
	var held *db.Session
	for _, session := range all {
		if session.ID == pageB {
			held = &session
			break
		}
	}
	require.NotNil(t, held)
	assert.Contains(t, sessions, *held, "the point lookup must produce the same fingerprint inputs as the window listing")
	_, err = conn.ExecContext(ctx, `UPDATE sessions SET project = 'other' WHERE id = ?`, pageA)
	require.NoError(t, err)
	s.projects = []string{"other"}
	sessions, err = s.listPushWindow(ctx, "2050-01-01T00:00:00Z", entries)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.Equal(t, pageA, sessions[0].ID)
}
