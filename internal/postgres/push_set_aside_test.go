package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
