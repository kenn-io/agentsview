package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/recalldb"
)

func TestRecallListFilterHashRejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	// Two such queries must not share one hash, or a cursor from one would be
	// accepted by the other.
	hash, err := RecallListFilterHash(recalldb.RecallQuery{Text: "\xff"})
	require.ErrorIs(t, err, recalldb.ErrInvalidRecallQuery)
	assert.Empty(t, hash)
}
