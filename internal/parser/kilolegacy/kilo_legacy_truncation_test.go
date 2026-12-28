package kilolegacy

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestKiloLegacySessionNameUTF8(t *testing.T) {
	t.Parallel()
	taskDir := writeKiloLegacyFixture(t)
	text := strings.Repeat("a", 76) + "\u65e5\u672c"
	testkit.MustWriteJSON(t, filepath.Join(taskDir, "ui_messages.json"), []map[string]any{
		{"ts": 1700000000000, "type": "say", "say": "text", "text": text},
	})
	sess, _, err := parseKiloLegacySession(t.Context(), taskDir, "project", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, strings.Repeat("a", 76)+"...", sess.SessionName)
	assert.Equal(t, text, sess.FirstMessage)
}
