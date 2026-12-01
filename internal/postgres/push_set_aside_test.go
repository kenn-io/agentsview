package postgres

import (
	"errors"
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
