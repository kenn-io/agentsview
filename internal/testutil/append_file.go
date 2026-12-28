package testutil

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// AppendFile adds content to the end of an existing file.
func AppendFile(t *testing.T, path string, content string) {
	t.Helper()

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}
