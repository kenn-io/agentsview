package warp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func parseWarpAll(dbPath, machine string) ([]parser.ParseResult, error) {
	return parsertest.ParseDBBackedAll(NewProviderFactory, parser.AgentWarp, dbPath, machine)
}

func TestWarpProviderSourceMethodsAndParse(t *testing.T) {
	t.Parallel()
	dbPath, seeder, db := newWarpTestDB(t)
	defer db.Close()
	seedWarpConversation(t, seeder)
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentWarp, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	parsertest.AssertDBBackedWatchPlan(t, provider, root, WarpDBFilename)
	parsertest.AssertDBBackedDiscoverFindFingerprint(
		t, provider, root, dbPath, "conv-001",
	)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "warp:conv-001",
	})
	require.NoError(t, err)
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "warp:conv-001", result.Result.Session.ID)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.NotEmpty(t, result.Result.Messages)
}
