package testutil

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/safefileio"
)

// WritePrivateFile writes a file only the current user can read, which secret
// files must be on every platform. It replaces any existing file.
func WritePrivateFile(tb testing.TB, path, contents string) {
	tb.Helper()
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		require.NoError(tb, err)
	}
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(tb, err)
	_, err = file.WriteString(contents)
	require.NoError(tb, err)
	require.NoError(tb, file.Close())
}
