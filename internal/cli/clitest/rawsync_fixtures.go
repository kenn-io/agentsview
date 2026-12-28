package clitest

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
)

func DecodeRawSyncBackfillProgress(t *testing.T, output string) rawcheckpoint.BackfillProgress {
	t.Helper()
	var progress rawcheckpoint.BackfillProgress
	require.NoError(t, json.Unmarshal([]byte(output), &progress))
	return progress
}
