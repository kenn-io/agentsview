package rawsynccmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
)

func TestRawSyncRegistersCleanUploads(t *testing.T) {
	t.Parallel()
	help, err := clitest.ExecuteCommand(newRootCommand(), "source", "raw", "--help")

	require.NoError(t, err)
	assert.Contains(t, help, "clean-uploads")
}

func TestRawSyncCleanUploadsRejectsArguments(t *testing.T) {
	clitest.DataDir(t)

	output, err := clitest.ExecuteCommand(
		newRootCommand(), "source", "raw", "clean-uploads", "unexpected",
	)

	require.Error(t, err)
	assert.Empty(t, output)
	assert.Contains(t, err.Error(), "unknown command \"unexpected\"")
}

func TestRawSyncCleanUploadsRequiresPostgreSQL(t *testing.T) {
	clitest.DataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "")

	output, err := clitest.ExecuteCommand(newRootCommand(), "source", "raw", "clean-uploads")

	require.Error(t, err)
	assert.Empty(t, output)
	assert.Contains(t, err.Error(), "postgres URL is required")
	assert.NotContains(t, err.Error(), RawSyncCleanUploadsCompletion)
}
