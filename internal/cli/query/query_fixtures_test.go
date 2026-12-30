package query

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// defaultArchiveQueryPolicy builds an ArchiveQueryPolicy seeded with the
// defaults shared by the usage tests: skip the read-only daemon and refresh
// usage directly. mut may override any field; pass nil to use the defaults.
func defaultArchiveQueryPolicy(mut func(*ArchiveQueryPolicy)) ArchiveQueryPolicy {
	policy := ArchiveQueryPolicy{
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
	t *testing.T, policy ArchiveQueryPolicy,
) archiveQueryBackend {
	t.Helper()
	backend, cleanup, err := resolveArchiveQueryBackend(t.Context(), policy)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	return backend
}
