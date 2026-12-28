package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestRecallListFilterHashRejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	// Two such queries must not share one hash, or a cursor from one would be
	// accepted by the other.
	hash, err := RecallListFilterHash(db.RecallQuery{Text: "\xff"})
	require.ErrorIs(t, err, db.ErrInvalidRecallQuery)
	assert.Empty(t, hash)
}
