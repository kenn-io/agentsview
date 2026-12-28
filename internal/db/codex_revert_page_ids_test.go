package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexRevertPageSessionIDs(t *testing.T) {
	t.Parallel()
	const (
		thread  = "codex:11111111-1111-4111-8111-111111111111"
		other   = "codex:66666666-6666-4666-8666-666666666666"
		pageA   = thread + "_22222222-2222-4222-8222-222222222222"
		pageB   = thread + "_33333333-3333-4333-8333-333333333333"
		trashed = thread + "_44444444-4444-4444-8444-444444444444"
	)
	d := coretest.Open(t)
	for _, id := range []string{
		thread, pageA, pageB, trashed,
		thread + "x",
		other, other + "_22222222-2222-4222-8222-222222222222",
		"host~" + pageA,
	} {
		coretest.InsertSession(t, d, id, "project")
	}
	require.NoError(t, d.SoftDeleteSession(t.Context(), trashed))

	ids, err := d.CodexRevertPageSessionIDs(t.Context(), thread)
	require.NoError(t, err)
	assert.Equal(t, []string{pageA, pageB}, ids)

	ids, err = d.CodexRevertPageSessionIDs(t.Context(), "host~"+thread)
	require.NoError(t, err)
	assert.Equal(t, []string{"host~" + pageA}, ids)

	ids, err = d.CodexRevertPageSessionIDs(t.Context(), "")
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestCodexRevertPageSessionIDsReportsQueryError(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	require.NoError(t, d.Close())
	_, err := d.CodexRevertPageSessionIDs(t.Context(), "codex:11111111-1111-4111-8111-111111111111")
	assert.Error(t, err)
}
