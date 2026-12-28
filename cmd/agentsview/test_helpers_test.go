package main

import (
	"io"
	"log"
	"testing"

	"github.com/stretchr/testify/require"
)

// defaultArchiveQueryPolicy builds an archiveQueryPolicy seeded with the
// defaults shared by the usage tests: skip the read-only daemon and refresh
// usage directly. mut may override any field; pass nil to use the defaults.
func defaultArchiveQueryPolicy(mut func(*archiveQueryPolicy)) archiveQueryPolicy {
	policy := archiveQueryPolicy{
		ReadOnlyDaemon:       archiveQuerySkipReadOnlyDaemon,
		DirectReadOnlyAction: "refresh usage directly",
	}
	if mut != nil {
		mut(&policy)
	}
	return policy
}

// resolveTestArchiveQueryBackend resolves an archive-query backend for policy,
// failing the test on error and registering the cleanup hook.
func resolveTestArchiveQueryBackend(
	t *testing.T, policy archiveQueryPolicy,
) archiveQueryBackend {
	t.Helper()
	backend, cleanup, err := resolveArchiveQueryBackend(t.Context(), policy)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	return backend
}

// restoreTestLogOutput saves the global log writer and restores it on cleanup,
// closing any file-backed writer installed during the test first so TempDir
// cleanup can remove it on Windows.
func restoreTestLogOutput(t *testing.T) {
	t.Helper()
	orig := log.Writer()
	t.Cleanup(func() {
		if closer, ok := log.Writer().(io.Closer); ok && log.Writer() != orig {
			_ = closer.Close()
		}
		log.SetOutput(orig)
	})
}
