package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	legacyThread = "11111111-1111-4111-8111-111111111111"
	legacyRoll1  = "22222222-2222-4222-8222-222222222222"
	legacyRoll2  = "33333333-3333-4333-8333-333333333333"
)

func TestLegacyBareRolloutExclusionWithoutFileNameBlocksPage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := d.Writer().Exec(ctx,
		`INSERT INTO excluded_sessions (id, file_path) VALUES (?, NULL)`,
		"codex:"+legacyRoll1)
	require.NoError(t, err)

	page := Session{ID: "codex:" + legacyThread + "_" + legacyRoll1, Agent: "codex", Project: "sample", Machine: "local"}
	assert.True(t, d.IsSessionExcluded(ctx, page.ID))
	assert.False(t, d.IsSessionExcluded(ctx, "codex:"+legacyThread+"_"+legacyRoll2))
	assert.False(t, d.IsSessionExcluded(ctx, "codex:"+legacyThread))
	require.ErrorIs(t, d.UpsertSession(ctx, page), ErrSessionExcluded)
	got, err := d.GetSession(ctx, page.ID)
	require.NoError(t, err)
	assert.Nil(t, got, "the returned page is not re-admitted")
}
