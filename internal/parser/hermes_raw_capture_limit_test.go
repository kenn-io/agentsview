package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeHermesRawTranscripts adds count synthetic transcripts starting at first.
func writeHermesRawTranscripts(t *testing.T, home string, first, count int) {
	t.Helper()
	dir := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i := first; i < first+count; i++ {
		name := filepath.Join(dir, fmt.Sprintf("20261128_%06d_synthetic.jsonl", i))
		require.NoError(t, os.WriteFile(name, []byte("{}\n"), 0o600))
	}
}

func hermesRawPlanForHome(t *testing.T, home string) (RawCapturePlan, error) {
	t.Helper()
	return hermesRawCapturePlan(t.Context(), hermesRawSource{ConfiguredRoot: home, Home: home})
}

func TestHermesRawCapturePlanStopsAtPerHomeEntryLimit(t *testing.T) {
	home := canonicalRawCaptureTestPath(t, t.TempDir())
	createHermesStateDB(t, home)
	writeHermesRawTranscripts(t, home, 0, hermesRawCaptureMaxEntries-1)

	plan, err := hermesRawPlanForHome(t, home)
	require.NoError(t, err, "state.db plus 4,095 transcripts is exactly the limit")
	assert.Len(t, plan.Entries, hermesRawCaptureMaxEntries)

	writeHermesRawTranscripts(t, home, hermesRawCaptureMaxEntries-1, 1)
	_, err = hermesRawPlanForHome(t, home)
	require.ErrorIs(t, err, ErrInvalidRawCapturePlan)
	assert.ErrorContains(t, err, "at least 4097 manifest entries; the per-home limit is 4096")

	require.NoError(t, os.Remove(filepath.Join(home, "state.db")))
	plan, err = hermesRawPlanForHome(t, home)
	require.NoError(t, err, "4,096 transcripts without a database is exactly the limit")
	assert.Len(t, plan.Entries, hermesRawCaptureMaxEntries)
	assert.Empty(t, plan.SnapshotPath)
}

func TestHermesRawProfilesIsolateOverLimitAndSymlinkedProfiles(t *testing.T) {
	container := filepath.Join(canonicalRawCaptureTestPath(t, t.TempDir()), ".hermes", "profiles")
	alpha := filepath.Join(container, "alpha")
	beta := filepath.Join(container, "beta")
	require.NoError(t, os.MkdirAll(alpha, 0o700))
	createHermesStateDB(t, alpha)
	writeHermesRawTranscripts(t, alpha, 0, hermesRawCaptureMaxEntries)
	betaFile := writeHermesRawTranscript(t, beta, "one.jsonl")
	// A symlinked child is not a profile for local parsing, so raw capture
	// neither follows it nor lets it stop the container scan.
	linked := false
	if err := os.Symlink(beta, filepath.Join(container, "gamma")); err == nil {
		linked = true
	}
	p := hermesRawFixtureProvider(t, container)
	betaKey := filepath.Join(beta, "state.db")

	d, err := DiscoverRawCaptureSources(t.Context(), p)
	assert.False(t, d.Complete)
	var incomplete DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete, "a rejected profile is incomplete discovery, not a terminal error")
	assert.Contains(t, incomplete.Reason, alpha)
	assert.Contains(t, incomplete.Reason, "at least 4097 manifest entries; the per-home limit is 4096")
	require.Len(t, d.Sources, 1, "the valid sibling profile is still discovered")
	assert.Equal(t, betaKey, d.Sources[0].Key)

	for _, tc := range []struct {
		name string
		req  ChangedPathRequest
		want []string
	}{
		{
			name: "over-limit profile leaves the event to the audit",
			req:  ChangedPathRequest{Path: filepath.Join(alpha, "state.db"), WatchRoot: container},
		},
		{
			name: "container event keeps the sibling",
			req:  ChangedPathRequest{Path: container, WatchRoot: container},
			want: []string{betaKey},
		},
		{
			name: "sibling event",
			req:  ChangedPathRequest{Path: betaFile, WatchRoot: container},
			want: []string{betaKey},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources, err := RawCaptureSourcesForChangedPath(t.Context(), p, tc.req)
			require.NoError(t, err)
			var keys []string
			for _, source := range sources {
				keys = append(keys, source.Key)
			}
			assert.Equal(t, tc.want, keys)
		})
	}
	if linked {
		sources, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{
			Path: filepath.Join(container, "gamma", "sessions", "one.jsonl"), WatchRoot: container,
		})
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, betaKey, sources[0].Key, "a linked file routes only to its real profile")
	}

	require.NoError(t, os.Remove(filepath.Join(alpha, "state.db")))
	d, err = DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	assert.True(t, d.Complete, "a profile back at the limit completes discovery")
	assert.Len(t, d.Sources, 2)
}
