package clitest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// WriteExtractConfig writes a config.toml enabling extraction against url.
func WriteExtractConfig(t *testing.T, dataDir, url string, settings ...string) {
	t.Helper()
	content := fmt.Sprintf(`[recall.extract]
enabled = true
model = "test-model"
quiet_period = "0s"
%s
[recall.extract.servers.local]
endpoint = %q
`, strings.Join(settings, "\n"), url)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"), []byte(content), 0o644))
}
