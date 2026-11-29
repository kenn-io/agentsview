package rawwatch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawupload"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// hermesLongTranscriptName returns a transcript-shaped name near the common
// 255-byte filesystem name limit, so a home outgrows the canonical manifest
// byte limit well before the shared entry count limit.
func hermesLongTranscriptName(i int) string {
	prefix := fmt.Sprintf("20261128_%06d_", i)
	const suffix = ".jsonl"
	return prefix + strings.Repeat("x", 240-len(prefix)-len(suffix)) + suffix
}

// hermesByteLimitTranscripts long-named transcripts beside state.db exceed
// the 1 MiB canonical manifest with an entry count well below the shared
// count limit. requireHermesCanonicalByteRejection proves that with the exact
// shared upload validator.
const hermesByteLimitTranscripts = 3000

// requireHermesCanonicalByteRejection runs one check of the exact shared
// upload validator on alpha's first-capture shape: placeholder objects as
// rawcapture's full assessment builds them, and the production source key.
func requireHermesCanonicalByteRejection(t *testing.T, sourceKey string) {
	t.Helper()
	limits := rawsync.DefaultManifestLimits()
	modTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC).UnixNano()
	entry := func(index int, path string, length int64) rawsync.Entry {
		return rawsync.Entry{
			Path: path, Type: "file", Length: length, ModTimeNS: modTime,
			Objects: []rawsync.ObjectRef{{SHA256: fmt.Sprintf("%064x", index+1), Length: length}},
		}
	}
	entries := []rawsync.Entry{entry(0, "state.db", 1<<20)}
	for i := range hermesByteLimitTranscripts {
		entries = append(entries, entry(i+1, "sessions/"+hermesLongTranscriptName(i), 64))
	}
	require.Less(t, len(entries), limits.MaxEntries, "alpha must pass the shared count limit")
	err := rawsync.ValidateManifestForUpload(rawsync.Manifest{
		SchemaVersion: rawsync.ManifestSchemaVersion, Provider: parser.AgentHermes,
		ConfiguredRootID: strings.Repeat("0", 32), SourceKey: sourceKey,
		CaptureID: strings.Repeat("0", 32), CapturedAt: time.Unix(0, modTime).UTC(),
		Kind: rawsync.ManifestSnapshot, Entries: entries,
	}, limits)
	require.ErrorIs(t, err, rawsync.ErrInvalid)
	require.ErrorContains(t, err, fmt.Sprintf("canonical manifest exceeds %d bytes", limits.MaxCanonicalBytes))
}

// overByteLimitHermesHomes builds alpha, whose exact canonical manifest
// exceeds the shared byte limit with an entry count below the shared count
// limit, and valid beta and gamma siblings. The homes are returned as
// explicitly configured roots in scan order, so both siblings follow alpha
// in the same provider scan on every filesystem.
func overByteLimitHermesHomes(t *testing.T) (roots []string, alphaKey string, siblingKeys []string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	alpha := filepath.Join(base, "alpha")
	alphaKey = filepath.Join(alpha, "state.db")
	requireHermesCanonicalByteRejection(t, alphaKey)
	require.NoError(t, os.MkdirAll(alpha, 0o700))
	require.NoError(t, hermesRawSeedState(t, alpha).Close())
	dir := filepath.Join(alpha, "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i := range hermesByteLimitTranscripts {
		require.NoError(t, os.WriteFile(filepath.Join(dir, hermesLongTranscriptName(i)), []byte(`{"role":"user","content":"q"}`+"\n"), 0o600))
	}
	roots = []string{alpha}
	for _, name := range []string{"beta", "gamma"} {
		home := filepath.Join(base, name)
		hermesRawWrite(t, filepath.Join(home, "sessions"), "one.jsonl", `{"role":"user","content":"`+name+` question"}`+"\n")
		roots = append(roots, home)
		siblingKeys = append(siblingKeys, filepath.Join(home, "state.db"))
	}
	return roots, alphaKey, siblingKeys
}

// writeCodexByteLimitSibling adds a valid source for a provider that runs
// after Hermes, so a Hermes rejection cannot starve later providers.
func writeCodexByteLimitSibling(t *testing.T) (root, path, key string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	const sessionID = "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	root = filepath.Join(base, "sessions")
	path = filepath.Join(root, "2026", "11", "28", "rollout-2026-11-28T12-00-00-"+sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"`+sessionID+`"}}`+"\n"), 0o600))
	return root, path, "codex:" + sessionID
}

func TestHermesRawBackfillCanonicalByteLimitKeepsSiblingProgress(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	roots, alphaKey, siblingKeys := overByteLimitHermesHomes(t)
	h := newHermesBackfillHarness(t, roots...)
	spec := rawcheckpoint.BackfillRunSpec{
		RunID: "hermes-byte-limit", DeviceID: "device-a", Destination: "https://ingest.example",
		Providers: []parser.AgentType{parser.AgentHermes}, Roots: h.roots,
	}
	run := func() (rawcheckpoint.BackfillProgress, error) {
		return RunBackfill(t.Context(), h.store, rawcapture.New(h.store), rawupload.New(h.store, h.transport, "device-a"), BackfillOptions{Spec: spec, Providers: []parser.Provider{h.provider}, BatchSize: 1})
	}

	progress, err := run()
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
	assert.False(t, progress.Complete, "a byte-rejected home keeps the backfill incomplete")
	assert.Equal(t, int64(len(siblingKeys)), progress.Captured, "valid siblings in later batches are captured")
	assert.Positive(t, progress.Failures["discovery_incomplete"], "the rejection uses the sanitized incomplete class")
	assert.NotContains(t, progress.Failures, "capture", "a byte rejection is not a capture failure")

	// A resumed run uploads queued siblings and stays incomplete.
	progress, err = run()
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
	assert.False(t, progress.Complete)
	assert.Equal(t, int64(len(siblingKeys)), progress.Acknowledged)
	assert.Zero(t, progress.Pending)
	assert.Positive(t, progress.Failures["discovery_incomplete"])
	assert.NotContains(t, progress.Failures, "capture")
	encoded, err := json.Marshal(progress)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), filepath.Dir(alphaKey), "backfill progress JSON carries no source path")

	manifests := hermesManifestsByKey(h.transport)
	for _, key := range siblingKeys {
		assert.Contains(t, manifests, key)
	}
	assert.NotContains(t, manifests, alphaKey, "the rejected home is never partially uploaded")
}

func TestHermesRawWatchCanonicalByteLimitKeepsSiblingUploads(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	roots, alphaKey, siblingKeys := overByteLimitHermesHomes(t)
	codexRoot, codexPath, codexKey := writeCodexByteLimitSibling(t)
	valid := append(append([]string(nil), siblingKeys...), codexKey)

	newWorker := func(t *testing.T) (*Worker, *backfillCustodyTransport) {
		t.Helper()
		base := t.TempDir()
		store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"), rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 8 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		require.NoError(t, store.SetDevice(t.Context(), "device-a"))
		hermes, ok := parser.NewProvider(parser.AgentHermes, parser.ProviderConfig{Roots: roots})
		require.True(t, ok)
		codex, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{codexRoot}})
		require.True(t, ok)
		transport := newBackfillCustody(t)
		capturer := rawcapture.New(store)
		// A small bounded audit makes siblings depend on resuming the same
		// scan after the rejected home. Planning alpha reports traversal
		// progress per entry, so a budget of 1 would spend thousands of
		// passes on traversal before any capture.
		return NewWorker([]parser.Provider{hermes, codex}, capturer, NewAuditor(store, capturer, 16), rawupload.New(store, transport, "device-a")), transport
	}
	assertUploads := func(t *testing.T, transport *backfillCustodyTransport) {
		t.Helper()
		manifests := hermesManifestsByKey(transport)
		for _, key := range valid {
			assert.Contains(t, manifests, key)
		}
		assert.NotContains(t, manifests, alphaKey, "the rejected home is never partially uploaded")
	}

	t.Run("changed paths", func(t *testing.T) {
		worker, transport := newWorker(t)
		batch := syncpkg.WatchBatch{Paths: []string{
			alphaKey,
			filepath.Join(filepath.Dir(siblingKeys[0]), "sessions", "one.jsonl"),
			filepath.Join(filepath.Dir(siblingKeys[1]), "sessions", "one.jsonl"),
			codexPath,
		}}
		require.NoError(t, worker.HandleBatch(t.Context(), batch), "a byte-rejected source does not fail the event batch")
		assertUploads(t, transport)
	})

	t.Run("periodic audit", func(t *testing.T) {
		worker, transport := newWorker(t)
		// Each bounded pass spends its budget on traversal steps or
		// captures, so keep auditing until every valid source is uploaded.
		uploaded := func() bool {
			manifests := hermesManifestsByKey(transport)
			for _, key := range valid {
				if _, ok := manifests[key]; !ok {
					return false
				}
			}
			return true
		}
		for pass := 0; pass < 1000 && !uploaded(); pass++ {
			require.NoError(t, worker.AuditAll(t.Context()), "audit pass %d", pass)
		}
		assertUploads(t, transport)
	})

	t.Run("full sync", func(t *testing.T) {
		worker, transport := newWorker(t)
		err := worker.HandleBatch(t.Context(), syncpkg.WatchBatch{FullSync: true})
		require.ErrorIs(t, err, ErrFullSyncIncomplete, "a full audit reports the byte-rejected home as incomplete")
		assertUploads(t, transport)
	})
}

func TestHermesRawWatchCanonicalByteLimitReportsIncompletePass(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	roots, _, siblingKeys := overByteLimitHermesHomes(t)
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"), rawcheckpoint.Options{
		SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 8 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	hermes, ok := parser.NewProvider(parser.AgentHermes, parser.ProviderConfig{Roots: roots})
	require.True(t, ok)
	auditor := NewAuditor(store, rawcapture.New(store), 16)
	t.Cleanup(auditor.Close)

	var result AuditResult
	captured := 0
	for pass := 0; pass < 1000 && !result.PassFinished; pass++ {
		result, err = auditor.AuditProvider(t.Context(), hermes)
		require.NoError(t, err, "audit pass %d", pass)
		captured += result.Captured
	}

	require.True(t, result.PassFinished)
	assert.False(t, result.Complete, "the terminal watch result reports the rejected source")
	assert.Zero(t, result.Tombstoned, "a rejection does not change tombstone decisions")
	assert.Equal(t, len(siblingKeys), captured, "valid siblings are captured")
}
