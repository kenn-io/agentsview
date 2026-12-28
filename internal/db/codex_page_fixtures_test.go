package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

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
	d := coretest.Open(t)
	ctx := t.Context()
	_, err := d.Writer().Exec(ctx,
		`INSERT INTO excluded_sessions (id, file_path) VALUES (?, NULL)`,
		"codex:"+coretest.LegacyRoll1)
	require.NoError(t, err)

	page := db.Session{ID: "codex:" + coretest.LegacyThread + "_" + coretest.LegacyRoll1, Agent: "codex", Project: "sample", Machine: "local"}
	assert.True(t, d.IsSessionExcluded(ctx, page.ID))
	assert.False(t, d.IsSessionExcluded(ctx, "codex:"+coretest.LegacyThread+"_"+coretest.LegacyRoll2))
	assert.False(t, d.IsSessionExcluded(ctx, "codex:"+coretest.LegacyThread))
	require.ErrorIs(t, d.UpsertSession(ctx, page), db.ErrSessionExcluded)
	got, err := d.GetSession(ctx, page.ID)
	require.NoError(t, err)
	assert.Nil(t, got, "the returned page is not re-admitted")
}
