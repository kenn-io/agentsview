package sourcefile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestProcessFileQoderSameSizeSameMtimeSidecarRewriteReparses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		seedCache bool
		freshSync bool
	}{
		{name: "skip cache", seedCache: true},
		{name: "db freshness", freshSync: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			processor := newTestProcessor(t, database, testConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentQoder: {root},
				},
				Machine: "local",
			})

			rawID := "11111111-1111-4111-8111-111111111111"
			path := filepath.Join(root, "-Users-alice-project", rawID+".jsonl")
			sidecarPath := strings.TrimSuffix(path, ".jsonl") + "-session.json"
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(`{"type":"user","uuid":"u1","timestamp":"2026-06-04T09:47:27.966Z","message":{"role":"user","content":"hello"},"sessionId":"11111111-1111-4111-8111-111111111111"}
`), 0o644))
			initialSidecar := []byte(`{"title":"Initial title","working_dir":"/tmp/qoder-a"}`)
			changedSidecar := []byte(`{"title":"Changed title","working_dir":"/tmp/qoder-a"}`)
			require.Len(t, changedSidecar, len(initialSidecar),
				"test must keep size stable so hash is the only freshness signal")
			require.NoError(t, os.WriteFile(sidecarPath, initialSidecar, 0o644))
			initialTime := time.Date(2026, time.June, 4, 10, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(path, initialTime, initialTime))
			require.NoError(t, os.Chtimes(sidecarPath, initialTime, initialTime))

			file := parser.DiscoveredFile{
				Path:            path,
				Agent:           parser.AgentQoder,
				ProviderProcess: true,
			}
			first := processor.Process(t.Context(), file)
			require.NoError(t, first.Err)
			require.Len(t, first.Results, 1)
			initialMtime := first.Results[0].Session.File.Mtime
			initialHash := first.Results[0].Session.File.Hash
			require.Equal(t, initialTime.UnixNano(), initialMtime)
			require.NotEmpty(t, initialHash)
			require.Contains(t, first.CacheKey, "?source_hash="+initialHash)
			writeProcessQoderResult(t, processor, first)

			require.NoError(t, os.WriteFile(sidecarPath, changedSidecar, 0o644))
			require.NoError(t, os.Chtimes(sidecarPath, initialTime, initialTime))

			if tt.seedCache {
				processor.Writer.CacheSkip(first.CacheKey, initialMtime)
			}
			if tt.freshSync {
				processor = newTestProcessor(t, database, testConfig{
					AgentDirs: map[parser.AgentType][]string{
						parser.AgentQoder: {root},
					},
					Machine: "local",
				})
			}

			second := processor.Process(t.Context(), file)
			require.NoError(t, second.Err)
			assert.False(t, second.Skip)
			require.Len(t, second.Results, 1)
			assert.Equal(t, "Changed title", second.Results[0].Session.SessionName)
			assert.Equal(t, "/tmp/qoder-a", second.Results[0].Session.Cwd)
			changedHash := second.Results[0].Session.File.Hash
			require.NotEmpty(t, changedHash)
			require.NotEqual(t, initialHash, changedHash)
			require.Contains(t, second.CacheKey, "?source_hash="+changedHash)
		})
	}
}

func writeProcessQoderResult(
	t *testing.T,
	processor *Processor,
	result Result,
) {
	t.Helper()
	written, _, failed, _ := processor.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{{
			Sess:         result.Results[0].Session,
			Msgs:         result.Results[0].Messages,
			UsageEvents:  result.Results[0].UsageEvents,
			ForceReplace: result.ForceReplace,
		}},
		sessionwrite.ModeDefault,
		false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
}
