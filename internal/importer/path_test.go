package importer

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClaudeImportNonRegular(t *testing.T) {
	t.Parallel()
	_, err := ImportPath(t.Context(), testDB(t), "claude-ai", os.DevNull, "", "", time.UTC, nil)
	require.ErrorContains(t, err, "regular file")
	require.ErrorContains(t, err, os.DevNull)
}
