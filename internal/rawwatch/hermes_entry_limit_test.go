package rawwatch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// tinyIncompleteHermesProfiles builds a container whose alpha profile links
// its sessions outside its home, leaving discovery incomplete while alpha's
// database and its beta sibling still capture, in very few traversal steps.
func tinyIncompleteHermesProfiles(t *testing.T) (container string, captured []string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	container = filepath.Join(base, ".hermes", "profiles")
	alpha := filepath.Join(container, "alpha")
	require.NoError(t, os.MkdirAll(alpha, 0o700))
	require.NoError(t, hermesRawSeedState(t, alpha).Close())
	outside := filepath.Join(base, "outside", "sessions")
	hermesRawWrite(t, outside, "one.jsonl", `{"role":"user","content":"outside"}`+"\n")
	if err := os.Symlink(outside, filepath.Join(alpha, "sessions")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	beta := filepath.Join(container, "beta")
	hermesRawWrite(t, filepath.Join(beta, "sessions"), "one.jsonl", `{"role":"user","content":"beta question"}`+"\n")
	return container, []string{filepath.Join(alpha, "state.db"), filepath.Join(beta, "state.db")}
}

// A home left out of an incomplete Hermes discovery keeps the backfill
// incomplete, but one invocation still uploads every valid capture and
// visits the other selected provider. The later-provider case runs after an
// over-limit Hermes home. In the final-provider case Hermes runs last and its
// whole pass fits one batch, so its captures are still queued when the pass
// returns and must be drained before the run reports incomplete.
func TestHermesRawBackfillOverLimitProfileKeepsSiblingProgress(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other parser.AgentType
		build func(t *testing.T) (container string, captured, omitted []string)
	}{
		{"later provider", parser.AgentOpenCode, func(t *testing.T) (string, []string, []string) {
			t.Helper()
			container, alphaKey, betaKey := overLimitHermesProfiles(t)
			return container, []string{betaKey}, []string{alphaKey}
		}},
		{"final provider", parser.AgentClaude, func(t *testing.T) (string, []string, []string) {
			t.Helper()
			container, captured := tinyIncompleteHermesProfiles(t)
			return container, captured, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			container, capturedKeys, omittedKeys := tc.build(t)
			h := newHermesBackfillHarness(t, container)
			otherRoot := t.TempDir()
			otherPath := filepath.Join(otherRoot, "source.jsonl")
			require.NoError(t, os.WriteFile(otherPath, []byte("synthetic raw fixture\n"), 0o600))
			otherProvider := &backfillShapeProvider{
				Def:  parser.AgentDef{Type: tc.other},
				Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeFiles, Append: parser.RawCaptureAppendOne, Snapshot: parser.RawCaptureSnapshotNone}},
				root: otherRoot, path: otherPath, appendable: true,
			}
			otherConfigured, err := h.store.ResolveConfiguredRoot(t.Context(), tc.other, otherRoot)
			require.NoError(t, err)
			spec := rawcheckpoint.BackfillRunSpec{
				RunID: "hermes-partial", DeviceID: "device-a", Destination: "https://ingest.example",
				Providers: []parser.AgentType{parser.AgentHermes, tc.other},
				Roots:     append(slices.Clone(h.roots), rawcheckpoint.BackfillSelection{Provider: tc.other, ConfiguredRootID: otherConfigured.ID}),
			}
			run := func() (rawcheckpoint.BackfillProgress, error) {
				// The largest batch covers the tiny container's whole pass.
				return RunBackfill(t.Context(), h.store, rawcapture.New(h.store), rawupload.New(h.store, h.transport, "device-a"), BackfillOptions{Spec: spec, Providers: []parser.Provider{h.provider, otherProvider}, BatchSize: 512})
			}
			want := int64(len(capturedKeys) + 1)

			progress, err := run()
			require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
			assert.False(t, progress.Complete, "a home left out of discovery keeps the backfill incomplete")
			assert.Equal(t, int64(1), progress.Failures["discovery_incomplete"])
			assert.Equal(t, want, progress.Captured, "every valid home and the other provider are captured")
			assert.Equal(t, want, progress.Acknowledged, "one invocation uploads every valid capture")
			assert.Zero(t, progress.Pending)
			manifests := hermesManifestsByKey(h.transport)
			for _, key := range capturedKeys {
				assert.Contains(t, manifests, key)
			}
			for _, key := range omittedKeys {
				assert.NotContains(t, manifests, key)
			}
			assert.Contains(t, manifests, filepath.Base(otherPath), "the other selected provider is visited")

			// The run stays incomplete until discovery can finish.
			progress, err = run()
			require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
			assert.False(t, progress.Complete)
			assert.Equal(t, want, progress.Acknowledged)
			assert.Zero(t, progress.Pending)
			assert.Len(t, h.transport.metadata.manifests, int(want), "an unchanged rerun uploads nothing new")
		})
	}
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
	// captures and uploads the sibling instead of failing the batch, while
	// reporting a path-free incomplete-scan warning for Hermes.
	batchReport, err := worker.HandleBatchReport(t.Context(), syncpkg.WatchBatch{Paths: []string{alphaKey}})
	require.NoError(t, err)
	assert.Empty(t, batchReport.CompletedProviders)
	assert.NotEmpty(t, batchReport.IncompleteProviders[parser.AgentHermes])
	assert.NotContains(t, batchReport.IncompleteProviders[parser.AgentHermes], container)
	manifests := hermesManifestsByKey(transport)
	assert.Contains(t, manifests, betaKey)
	assert.NotContains(t, manifests, alphaKey)

	auditReport, err := worker.AuditAllReport(t.Context())
	require.NoError(t, err, "a periodic audit treats the rejected home as partial discovery")
	assert.Empty(t, auditReport.CompletedProviders)
	assert.NotEmpty(t, auditReport.IncompleteProviders[parser.AgentHermes])
	assert.NotContains(t, auditReport.IncompleteProviders[parser.AgentHermes], container)

	// A bounded scan still in progress must not emit a premature incomplete
	// warning before the pass finishes.
	boundedAuditor := NewAuditor(store, capturer, 1)
	t.Cleanup(boundedAuditor.Close)
	boundedWorker := NewWorker([]parser.Provider{provider}, capturer, boundedAuditor, nil)
	inProgress, err := boundedWorker.AuditAllReport(t.Context())
	require.NoError(t, err)
	assert.Empty(t, inProgress.CompletedProviders)
	assert.Empty(t, inProgress.IncompleteProviders)

	err = worker.HandleBatch(t.Context(), syncpkg.WatchBatch{FullSync: true})
	require.ErrorIs(t, err, ErrFullSyncIncomplete, "a full audit reports the skipped home as incomplete")
	assert.NotContains(t, hermesManifestsByKey(transport), alphaKey)

	// Removing the over-limit profile lets the next periodic audit finish
	// cleanly and clear the incomplete-scan warning.
	require.NoError(t, os.RemoveAll(filepath.Join(container, "alpha")))
	recovered, err := worker.AuditAllReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []parser.AgentType{parser.AgentHermes}, recovered.CompletedProviders)
	assert.Empty(t, recovered.IncompleteProviders)
}
