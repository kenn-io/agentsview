package sourcefile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestProviderSourceFreshBeforeFingerprintRejectsUnverifiedStatDigest(
	t *testing.T,
) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("unchanged\n"), 0o644))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "session",
		Agent:     string(parser.AgentClaude),
		Project:   "project-a",
		Machine:   "local",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(info.Size()),
		FileMtime: sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"session", db.CurrentDataVersion(),
	))
	require.NoError(t, database.UpsertProviderStatHash(
		t.Context(), parser.AgentClaude, path, 0,
	))

	processor := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	_, fresh := processor.providerSourceFreshBeforeFingerprint(
		t.Context(),
		parser.SourceRef{Provider: parser.AgentClaude, DisplayPath: path},
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		&sessionwrite.PendingProviderStatHash{
			Agent:        parser.AgentClaude,
			PhysicalPath: path,
			TargetKey:    path,
			Digest:       0,
		},
	)

	assert.False(t, fresh,
		"an unverified stat digest must not accept persisted freshness")
}
