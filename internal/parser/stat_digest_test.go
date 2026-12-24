package parser

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestFileStatTupleDigestRejectsUnavailableChangeTime(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	testkit.WriteStatDigestFile(t, path, "unchanged\n")

	digest := fileStatTupleDigestWithChangeTime(
		func(string, os.FileInfo) (int64, bool) {
			return 0, false
		},
		0xC1,
		path,
	)

	assert.Zero(t, digest,
		"size and mtime alone must not produce a trusted digest")
}

func TestFileStatTupleDigestDetectsSameStatReplacement(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	testkit.WriteStatDigestFile(t, path, "original\n")
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	// A coarse clock can give the original and its replacement the same
	// change time, so only the file identity tells them apart.
	sameTick := func(string, os.FileInfo) (int64, bool) {
		return 1, true
	}
	before := fileStatTupleDigestWithChangeTime(sameTick, 0xC1, path)
	require.NotZero(t, before)

	tmp := path + ".tmp"
	testkit.WriteStatDigestFile(t, tmp, "replaced\n")
	require.NoError(t, os.Rename(tmp, path))
	require.NoError(t, os.Chtimes(path, mtime, mtime))

	assert.NotEqual(t, before,
		fileStatTupleDigestWithChangeTime(sameTick, 0xC1, path),
		"a same-size, same-time replacement must change the digest")
}
