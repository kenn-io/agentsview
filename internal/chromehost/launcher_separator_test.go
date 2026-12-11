package chromehost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissingLauncherProgramWithSeparatorInPath(t *testing.T) {
	for _, platform := range []string{"linux", "darwin", "windows"} {
		t.Run(platform, func(t *testing.T) {
			dir := t.TempDir()
			program := filepath.Join(dir, "agentsview chrome-host --socket old 100%")
			require.NoError(t, os.WriteFile(program, nil, 0o700))
			launcher := BuildLauncher(program, filepath.Join(dir, "host.sock"), platform)

			assert.Empty(t, missingLauncherProgram(launcher, platform))
			require.NoError(t, os.Rename(program, filepath.Join(dir, "moved")))
			assert.Equal(t, program, missingLauncherProgram(launcher, platform))
			assert.Empty(t, missingLauncherProgram(launcher+"custom", platform))
		})
	}
}
