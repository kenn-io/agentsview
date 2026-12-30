package searchdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestVectorUnavailableErrorSurfacesOnSemanticAndHybridSearch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)

	startingErr := fmt.Errorf("%w: search by meaning is still starting; try again in a few seconds", db.ErrSemanticTransient)
	d.SetVectorUnavailableError(startingErr)

	_, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
	require.ErrorIs(t, err, db.ErrSemanticTransient)

	_, err = d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "hello", Mode: "hybrid"})
	require.ErrorIs(t, err, db.ErrSemanticTransient)

	// Internal keyword leg must keep working while vector startup is pending.
	_, err = d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "hello", Mode: "hybrid", KeywordOnly: true})
	require.NoError(t, err)

	// Clearing the error restores the default unconfigured error.
	d.SetVectorUnavailableError(nil)
	_, err = d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
}
