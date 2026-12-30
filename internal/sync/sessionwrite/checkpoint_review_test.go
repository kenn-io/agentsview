package sessionwrite

import (
	"crypto/sha256"
	"encoding"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestBuildCodexFullParseCheckpointUsesParseSnapshotIdentity(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local"})

	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("session\n"), 0o600))

	h := sha256.New()
	h.Write([]byte("parsed prefix"))
	hashState, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	require.NoError(t, err)

	pw := PendingWrite{
		Sess: parser.ParsedSession{
			ID:    "codex:snapshot",
			Agent: parser.AgentCodex,
			File: parser.FileInfo{
				Path:       path,
				Size:       8,
				Mtime:      111,
				Inode:      222,
				Device:     333,
				ChangeTime: 444,
			},
			MessageCount: 2,
		},
		Checkpoint:             []byte("cursor"),
		CheckpointHashState:    hashState,
		CheckpointAnchorDigest: "anchor",
	}
	cp, blobs, err := writer.buildCodexFullParseCheckpoint(path, pw)
	require.NoError(t, err)
	require.NotNil(t, cp)
	require.NotNil(t, blobs)
	require.Equal(t, uint64(222), cp.FileInode,
		"identity must come from the parse snapshot, not a later stat")
	require.Equal(t, uint64(333), cp.FileDevice)
	require.Equal(t, int64(111), cp.FileMTime)
	require.Equal(t, int64(444), cp.FileChangeTime)
	require.Equal(t, int64(8), cp.Offset)
}
