package sync

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestReconciliationSpoolReusesSQL(t *testing.T) {
	t.Parallel()
	spool, err := newReconciliationSpool(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(context.WithoutCancel(t.Context()))) })
	preparations := syncfixture.CountSQLiteQueryPreparations(t, spool.db)

	for i := range PageSizeForTest {
		id := fmt.Sprintf("session-%02d", i)
		require.NoError(t, spool.Add(t.Context(), reconciliationCandidate{
			Provider: parser.AgentCodex, Identity: id, Path: id + ".jsonl",
			StoredPath: id + ".jsonl", Project: fmt.Sprintf("project-%d", i),
		}))
		if i == 1 {
			preparations.Store(0)
		}
	}
	assert.Zero(t, preparations.Load(), "later candidates must reuse their compiled lookup")
	page, err := spool.Page(t.Context(), reconciliationCursor{}, PageSizeForTest)
	require.NoError(t, err)
	require.Len(t, page, PageSizeForTest)
	assert.Equal(t, "session-15.jsonl", page[15].Path)
	assert.Equal(t, "project-15", page[15].Project)

	for i := range PageSizeForTest {
		found, err := spool.ContainsSource(t.Context(), parser.AgentCodex, fmt.Sprintf("session-%02d.jsonl", i))
		require.NoError(t, err)
		require.True(t, found)
		if i == 1 {
			preparations.Store(0)
		}
	}
	assert.Zero(t, preparations.Load(), "later membership checks must reuse compiled SQL")
}
