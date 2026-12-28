package coretest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

// AssertStringSetsEqual checks that two slices contain the same
// elements regardless of order.
func AssertStringSetsEqual(t *testing.T, got, want []string) {
	t.Helper()
	assert.ElementsMatch(t, want, got)
}

// GetSessionRow reads display_name and session_name directly from the
// sessions table without going through scanSessionRow.
func GetSessionRow(t *testing.T, d *db.DB, id string) db.Session {
	t.Helper()
	var s db.Session
	s.ID = id
	RequireNoError(t, d.Writer().QueryRow(t.Context(),
		"SELECT display_name, session_name FROM sessions WHERE id = ?", id).
		Scan(&s.DisplayName, &s.SessionName), "get session row")
	return s
}
