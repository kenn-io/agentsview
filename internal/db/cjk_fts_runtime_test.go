package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoverSimpleFTSRuntimeFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "libsimple.so"), []byte("library"), 0o600,
	))
	dictDir := filepath.Join(dir, "dict")
	require.NoError(t, os.Mkdir(dictDir, 0o700))
	for _, name := range []string{
		"hmm_model.utf8",
		"idf.utf8",
		"jieba.dict.utf8",
		"stop_words.utf8",
		"user.dict.utf8",
	} {
		require.NoError(t, os.WriteFile(
			filepath.Join(dictDir, name), []byte(name), 0o600,
		))
	}

	got, err := discoverSimpleFTSRuntimeFrom(
		filepath.Join(t.TempDir(), "agentsview"), dir, "linux",
	)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "libsimple.so"), got.libraryPath)
	assert.Equal(t, dictDir, got.dictionaryPath)
	assert.NotEmpty(t, got.Fingerprint)

	originalFingerprint := got.Fingerprint
	require.NoError(t, os.WriteFile(
		filepath.Join(dictDir, "user.dict.utf8"), []byte("changed"), 0o600,
	))
	changed, err := discoverSimpleFTSRuntimeFrom(
		filepath.Join(t.TempDir(), "agentsview"), dir, "linux",
	)
	require.NoError(t, err)
	assert.NotEqual(t, originalFingerprint, changed.Fingerprint)
}

func TestDiscoverSimpleFTSRuntimeUnsupportedPlatformIsOptional(t *testing.T) {
	t.Parallel()
	got, err := discoverSimpleFTSRuntimeFrom(
		filepath.Join(t.TempDir(), "agentsview"), "", "freebsd",
	)
	require.NoError(t, err)
	assert.False(t, got.Available())

	_, err = discoverSimpleFTSRuntimeFrom(
		filepath.Join(t.TempDir(), "agentsview"), t.TempDir(), "freebsd",
	)
	require.Error(t, err)
}

func TestDiscoverSimpleFTSRuntimeExplicitDirIsValidated(t *testing.T) {
	t.Parallel()
	_, err := discoverSimpleFTSRuntimeFrom(
		filepath.Join(t.TempDir(), "agentsview"), t.TempDir(), "linux",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), simpleFTSDirEnv)
}

func TestCJKFTSTableCanBeDroppedWithoutExtension(t *testing.T) {
	t.Parallel()
	if !SimpleFTSRuntimeConfig.Available() {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	path := filepath.Join(t.TempDir(), "drop-without-extension.db")
	d, err := Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	raw, err := sql.Open("sqlite3", MakeDSN(path, false))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), "DROP TABLE messages_cjk_fts")
	require.NoError(t, err)
}
