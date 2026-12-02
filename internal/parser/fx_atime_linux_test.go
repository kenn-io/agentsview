//go:build linux

package parser

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestFxUnrelatedPatternDoesNotScanTranscript(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "session-a")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tool-results"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"schema_version":4}`), 0o600))
	path := filepath.Join(dir, "events.jsonl")
	content := `{"schema_version":3,"timestamp_ms":1000,"event":{"user":{"text":"hello"}}}` + "\n" + `{"schema_version":3,"timestamp_ms":2000,"event":{"tool_result":{"call_id":"one","preview":"Full","artifact_ref":"result.txt","stored_bytes":16}}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tool-results", "result.txt"), []byte("Full tool output"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(path, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(path, &before))
	provider, ok := NewProvider(AgentFx, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.NotNil(t, sources[0].ContentExcluded)
	excluded, err := sources[0].ContentExcluded(t.Context(), func(candidate string) bool { return filepath.Base(candidate) == "unrelated" })
	require.NoError(t, err)
	assert.False(t, excluded)
	require.NoError(t, unix.Stat(path, &after))
	assert.Equal(t, before.Atim, after.Atim)
}
