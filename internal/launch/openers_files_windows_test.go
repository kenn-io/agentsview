//go:build windows

package launch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilesOpenerCommandQuotesFolder(t *testing.T) {
	t.Parallel()
	cmd := filesOpenerCommand(t.Context(), `C:\Windows\explorer.exe`, `C:\work\a,b`)

	require.NotNil(t, cmd.SysProcAttr)
	assert.Equal(t, `C:\Windows\explorer.exe "C:\work\a,b"`, cmd.SysProcAttr.CmdLine)
}
