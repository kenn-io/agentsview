package rawwatch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawupload"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// Boundary counts come from the shared limit, so these tests also pin the
// parser's private per-home planning cap to it in both directions.
var hermesManifestMaxEntries = rawsync.DefaultManifestLimits().MaxEntries

// writeHermesSyntheticTranscripts adds count small transcripts with names shaped
// like Hermes session IDs.
func writeHermesSyntheticTranscripts(t *testing.T, home string, count int) {
	t.Helper()
	dir := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i := range count {
		name := filepath.Join(dir, fmt.Sprintf("20261128_%06d_synthetic.jsonl", i))
		require.NoError(t, os.WriteFile(name, []byte(`{"role":"user","content":"q"}`+"\n"), 0o600))
	}
}

func hermesManifestsByKey(transport *backfillCustodyTransport) map[string]rawsync.CanonicalManifest {
	out := make(map[string]rawsync.CanonicalManifest)
	for _, m := range transport.metadata.manifests {
		out[m.Manifest.SourceKey] = m
	}
	return out
}

func TestHermesRawBackfillUploadsHomeAtExactEntryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, hermesRawSeedState(t, home).Close())
	writeHermesSyntheticTranscripts(t, home, hermesManifestMaxEntries-1)

	h := newHermesBackfillHarness(t, home)
	progress := h.run(t)

	assert.Equal(t, int64(1), progress.Captured)
	manifests := hermesManifestsByKey(h.transport)
	require.Contains(t, manifests, filepath.Join(home, "state.db"))
	m := manifests[filepath.Join(home, "state.db")]
	assert.Len(t, m.Manifest.Entries, hermesManifestMaxEntries)
	t.Logf("canonical manifest bytes at the entry limit: %d of %d", len(m.CanonicalJSON), rawsync.DefaultManifestLimits().MaxCanonicalBytes)
}

// overLimitHermesProfiles builds alpha one entry past the limit and a valid
// beta sibling.
func overLimitHermesProfiles(t *testing.T) (container, alphaKey, betaKey string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	container = filepath.Join(base, ".hermes", "profiles")
	alpha := filepath.Join(container, "alpha")
	require.NoError(t, os.MkdirAll(alpha, 0o700))
	require.NoError(t, hermesRawSeedState(t, alpha).Close())
	writeHermesSyntheticTranscripts(t, alpha, hermesManifestMaxEntries)
	beta := filepath.Join(container, "beta")
	hermesRawWrite(t, filepath.Join(beta, "sessions"), "one.jsonl", `{"role":"user","content":"beta question"}`+"\n")
	return container, filepath.Join(alpha, "state.db"), filepath.Join(beta, "state.db")
}

func TestHermesRawBackfillOverLimitProfileKeepsSiblingProgress(t *testing.T) {
	container, alphaKey, betaKey := overLimitHermesProfiles(t)
	h := newHermesBackfillHarness(t, container)
	spec := rawcheckpoint.BackfillRunSpec{
		RunID: "hermes-limit", DeviceID: "device-a", Destination: "https://ingest.example",
		Providers: []parser.AgentType{parser.AgentHermes}, Roots: h.roots,
	}
	run := func() (rawcheckpoint.BackfillProgress, error) {
		return RunBackfill(t.Context(), h.store, rawcapture.New(h.store), rawupload.New(h.store, h.transport, "device-a"), BackfillOptions{Spec: spec, Providers: []parser.Provider{h.provider}, BatchSize: 1})
	}

	progress, err := run()
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
	assert.False(t, progress.Complete, "an over-limit home keeps the backfill incomplete")
	assert.Equal(t, int64(1), progress.Captured, "only the valid sibling is captured")
	assert.Equal(t, int64(1), progress.Failures["discovery_incomplete"])

	// A rerun uploads anything still queued and stays incomplete.
	progress, err = run()
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
	assert.False(t, progress.Complete)
	assert.Equal(t, int64(1), progress.Acknowledged)
	assert.Zero(t, progress.Pending)
	manifests := hermesManifestsByKey(h.transport)
	assert.Contains(t, manifests, betaKey)
	assert.NotContains(t, manifests, alphaKey)
}

func TestHermesRawWatchOverLimitProfileKeepsSiblingUploads(t *testing.T) {
	container, alphaKey, betaKey := overLimitHermesProfiles(t)
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"), rawcheckpoint.Options{
		SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 8 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider, ok := parser.NewProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{container}})
	require.True(t, ok)
	transport := newBackfillCustody(t)
	capturer := rawcapture.New(store)
	// One bounded audit pass must traverse both profiles whatever order the
	// filesystem lists them in: alpha alone streams more entries than one
	// manifest allows before it is rejected, so the budget covers two homes'
	// worth of entries and the event's fallback audit reaches beta.
	auditor := NewAuditor(store, capturer, 2*hermesManifestMaxEntries)
	// Close stops any paused discovery scan before the store closes.
	t.Cleanup(auditor.Close)
	worker := NewWorker([]parser.Provider{provider}, capturer, auditor, rawupload.New(store, transport, "device-a"))

	// An event inside the over-limit profile falls back to an audit that
	// captures and uploads the sibling instead of failing the batch.
	require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{alphaKey}}))
	manifests := hermesManifestsByKey(transport)
	assert.Contains(t, manifests, betaKey)
	assert.NotContains(t, manifests, alphaKey)

	require.NoError(t, worker.AuditAll(t.Context()), "a periodic audit treats the rejected home as partial discovery")
	err = worker.HandleBatch(t.Context(), syncpkg.WatchBatch{FullSync: true})
	require.ErrorIs(t, err, ErrFullSyncIncomplete, "a full audit reports the skipped home as incomplete")
	assert.NotContains(t, hermesManifestsByKey(transport), alphaKey)
}
