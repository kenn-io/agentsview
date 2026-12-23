package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRawSyncRegistersCleanUploads(t *testing.T) {
	t.Parallel()
	help, err := executeCommand(newRootCommand(), "source", "raw", "--help")

	require.NoError(t, err)
	assert.Contains(t, help, "clean-uploads")
}

func TestRawSyncCleanUploadsRejectsArguments(t *testing.T) {
	testDataDir(t)

	output, err := executeCommand(
		newRootCommand(), "source", "raw", "clean-uploads", "unexpected",
	)

	require.Error(t, err)
	assert.Empty(t, output)
	assert.Contains(t, err.Error(), "unknown command \"unexpected\"")
}

func TestRawSyncCleanUploadsRequiresPostgreSQL(t *testing.T) {
	testDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "")

	output, err := executeCommand(newRootCommand(), "source", "raw", "clean-uploads")

	require.Error(t, err)
	assert.Empty(t, output)
	assert.Contains(t, err.Error(), "postgres URL is required")
	assert.NotContains(t, err.Error(), rawSyncCleanUploadsCompletion)
}
