package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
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
