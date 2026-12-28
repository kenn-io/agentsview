package rawwatch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawupload"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestPiBackfillUploadsHealthyTranscriptsAndAdvancesPastUnsafeSymlink(t *testing.T) {
	piRoot := t.TempDir()
	stepRoot := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	require.NoError(t, os.WriteFile(outside, []byte(`{"type":"session","id":"outside"}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(piRoot, "healthy.jsonl"), []byte(`{"type":"session","id":"pi-healthy"}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(stepRoot, "healthy.jsonl"), []byte(`{"type":"session","id":"step-healthy"}`+"\n"), 0o600))
	if err := os.Symlink(outside, filepath.Join(piRoot, "unsafe.jsonl")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))

	piConfigured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentPi, piRoot)
	require.NoError(t, err)
	stepConfigured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentStepCode, stepRoot)
	require.NoError(t, err)

	piProvider, ok := providers.New(parser.AgentPi, parser.ProviderConfig{Roots: []string{piRoot}})
	require.True(t, ok)
	stepProvider, ok := providers.New(parser.AgentStepCode, parser.ProviderConfig{Roots: []string{stepRoot}})
	require.True(t, ok)

	transport := &recordingRawUploadTransport{}
	spec := rawcheckpoint.BackfillRunSpec{
		RunID:       "pi-omission-run",
		DeviceID:    "device-a",
		Destination: "https://ingest.example",
		Providers:   []parser.AgentType{parser.AgentPi, parser.AgentStepCode},
		Roots: []rawcheckpoint.BackfillSelection{
			{Provider: parser.AgentPi, ConfiguredRootID: piConfigured.ID},
			{Provider: parser.AgentStepCode, ConfiguredRootID: stepConfigured.ID},
		},
	}

	progress, err := RunBackfill(
		t.Context(), store, rawcapture.New(store), rawupload.New(store, transport, "device-a"),
		BackfillOptions{Spec: spec, Providers: []parser.Provider{piProvider, stepProvider}, BatchSize: 16},
	)
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillIncomplete)
	assert.False(t, progress.Complete)
	assert.Equal(t, int64(2), progress.Captured)
	assert.Equal(t, int64(2), progress.Acknowledged)
	assert.Zero(t, progress.Pending)
	assert.Equal(t, 2, transport.commits)
}

func TestPiWorkerHandleBatchSkipsEscapingSymlinkAndCapturesHealthySibling(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	require.NoError(t, os.WriteFile(outside, []byte(`{"type":"session","id":"outside"}`+"\n"), 0o600))
	unsafe := filepath.Join(root, "unsafe.jsonl")
	if err := os.Symlink(outside, unsafe); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	healthy := filepath.Join(root, "healthy.jsonl")
	require.NoError(t, os.WriteFile(healthy, []byte(`{"type":"session","id":"healthy"}`+"\n"), 0o600))

	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))

	provider, ok := providers.New(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	capturer := rawcapture.New(store)
	transport := &recordingRawUploadTransport{}
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 16), rawupload.New(store, transport, "device-a"),
	)

	err = worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{unsafe, healthy}})
	require.NoError(t, err)
	assert.Equal(t, 1, transport.commits, "healthy sibling must still upload when a watch batch includes an escaping symlink")
}
