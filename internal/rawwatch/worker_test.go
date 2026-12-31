package rawwatch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawupload"
)

type recordingRawUploadTransport struct {
	commits    int
	commitErrs []error
}

func (t *recordingRawUploadTransport) MissingObjects(
	context.Context,
	parser.AgentType,
	[]rawsync.ObjectRef,
) ([]rawsync.ObjectRef, error) {
	return nil, nil
}

func (t *recordingRawUploadTransport) UploadObject(
	context.Context,
	parser.AgentType,
	rawsync.ObjectRef,
	io.ReaderAt,
) error {
	return nil
}

func (t *recordingRawUploadTransport) CommitManifest(
	_ context.Context,
	_ rawsync.Manifest,
) (rawsync.CommitResult, error) {
	t.commits++
	if t.commits <= len(t.commitErrs) && t.commitErrs[t.commits-1] != nil {
		return rawsync.CommitResult{}, t.commitErrs[t.commits-1]
	}
	return rawsync.CommitResult{
		ManifestID: fmt.Sprintf("%064x", t.commits),
		Receipt:    fmt.Sprintf("%064x", t.commits+100),
		Generation: 1,
		Created:    true,
	}, nil
}

func TestWorkerDrainSkipsPermanentlyRejectedGeneration(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"first.jsonl", "second.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider := newAuditProvider(root)
	capturer := rawcapture.New(store)
	transport := &recordingRawUploadTransport{commitErrs: []error{
		&rawclient.APIError{
			Status: http.StatusBadRequest, Code: rawclient.CodeInvalidRequest,
		},
	}}
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 16), rawupload.New(store, transport, "device-a"),
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true})

	require.NoError(t, err)
	assert.Equal(t, 2, transport.commits,
		"a rejected source must not prevent another source from uploading")
	status, err := store.ClientStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, status.PermanentFailures)
}

func (p *auditProvider) SourcesForChangedPath(
	_ context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if _, err := os.Stat(req.Path); err != nil {
		if os.IsNotExist(err) {
			if !p.missingPathFallback {
				return nil, nil
			}
			return []parser.SourceRef{{
				Provider: parser.AgentClaude,
				Key:      filepath.Base(req.Path), DisplayPath: req.Path,
			}}, nil
		}
		return nil, err
	}
	return []parser.SourceRef{{
		Provider: parser.AgentClaude,
		Key:      filepath.Base(req.Path), DisplayPath: req.Path,
	}}, nil
}

type collidingRootProvider struct {
	parser.ProviderBase
	roots []string
}

func newCollidingRootProvider(roots ...string) *collidingRootProvider {
	return &collidingRootProvider{
		Def: parser.AgentDef{Type: parser.AgentForge},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeFiles,
			Append:   parser.RawCaptureAppendReplaceOnly,
			Snapshot: parser.RawCaptureSnapshotNone,
		}},
		roots: roots,
	}
}

func (p *collidingRootProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	panic("raw watch must not parse")
}

func (p *collidingRootProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	return nil, nil
}

func (p *collidingRootProvider) WatchPlan(context.Context) (parser.WatchPlan, error) {
	plan := parser.WatchPlan{}
	for _, root := range p.roots {
		plan.Roots = append(plan.Roots, parser.WatchRoot{Path: root})
	}
	return plan, nil
}

func (p *collidingRootProvider) SourcesForChangedPath(
	_ context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return []parser.SourceRef{{
		Provider: parser.AgentForge, Key: "state.db", DisplayPath: req.Path,
		FingerprintKey: req.Path,
	}}, nil
}

func (p *collidingRootProvider) PlanRawCapture(
	_ context.Context, source parser.SourceRef,
) (parser.RawCapturePlan, error) {
	root := filepath.Dir(source.DisplayPath)
	return parser.RawCapturePlan{
		ConfiguredRoot: root, CaptureRoot: root, SourceKey: source.Key,
		Entries: []parser.RawCaptureEntry{{
			Path: "state.db", LocalPath: source.DisplayPath,
		}},
	}, nil
}

func TestWorkerCapturesCollidingSourceKeysFromSeparateRoots(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	firstPath := filepath.Join(firstRoot, "state.db")
	secondPath := filepath.Join(secondRoot, "state.db")
	require.NoError(t, os.WriteFile(firstPath, []byte("first"), 0o600))
	require.NoError(t, os.WriteFile(secondPath, []byte("second"), 0o600))
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider := newCollidingRootProvider(firstRoot, secondRoot)
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 16), nil,
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{
		Paths: []string{firstPath, secondPath},
	})

	require.NoError(t, err)
	for _, rootPath := range []string{firstRoot, secondRoot} {
		root, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentForge, rootPath)
		require.NoError(t, err)
		_, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
			Provider: parser.AgentForge, ConfiguredRootID: root.ID, SourceKey: "state.db",
		})
		require.NoError(t, err)
		assert.True(t, ok, rootPath)
	}
}

func TestWorkerFullSyncAuditsBeyondBoundedLimit(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"first.jsonl", "second.jsonl", "third.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider := newAuditProvider(root)
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 1), nil,
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true})
	require.NoError(t, err)
	configured, err := store.ResolveConfiguredRoot(
		t.Context(), parser.AgentClaude, root,
	)
	require.NoError(t, err)
	for _, name := range []string{"first.jsonl", "second.jsonl", "third.jsonl"} {
		baseState, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
			Provider: parser.AgentClaude, ConfiguredRootID: configured.ID, SourceKey: name,
		})
		require.NoError(t, err)
		require.True(t, ok, name)
		assert.Equal(t, rawsync.ManifestSnapshot, baseState.Kind)
	}
}

func TestWorkerPromotesUncertainWatchBatchesToAudit(t *testing.T) {
	tests := map[string]filewatch.WatchBatch{
		"reconcile root": {ReconcileRoots: []string{"lost-event-root"}},
		"rename":         {Renames: []filewatch.WatchRename{{Path: "renamed-source"}}},
	}
	for name, batch := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "session.jsonl")
			require.NoError(t, os.WriteFile(path, []byte("session\n"), 0o600))
			base := t.TempDir()
			store, err := rawcheckpoint.OpenWithOptions(
				t.Context(), filepath.Join(base, "checkpoint.db"),
				rawcheckpoint.Options{
					SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
				},
			)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			provider := newAuditProvider(root)
			capturer := rawcapture.New(store)
			worker := NewWorker(
				[]parser.Provider{provider}, capturer,
				NewAuditor(store, capturer, 16), nil,
			)

			require.NoError(t, worker.HandleBatch(t.Context(), batch))

			configured, err := store.ResolveConfiguredRoot(
				t.Context(), parser.AgentClaude, root,
			)
			require.NoError(t, err)
			_, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
				Provider: parser.AgentClaude, ConfiguredRootID: configured.ID,
				SourceKey: "session.jsonl",
			})
			require.NoError(t, err)
			assert.True(t, ok, "the audit must capture sources absent from batch.Paths")
		})
	}
}

func TestWorkerFullSyncReportsOutboxBackpressure(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"first.jsonl", "second.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 2000,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider := newAuditProvider(root)
	capturer := rawcapture.New(store)
	transport := &recordingRawUploadTransport{}
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 1), rawupload.New(store, transport, "device-a"),
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true})

	require.ErrorIs(t, err, ErrFullSyncIncomplete)
	assert.Equal(t, 1, transport.commits, "queued work must drain before the retry")
	require.NoError(t, worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true}))
	assert.Equal(t, 2, transport.commits, "the retry must capture and drain deferred work")
	configured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentClaude, root)
	require.NoError(t, err)
	for _, name := range []string{"first.jsonl", "second.jsonl"} {
		_, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
			Provider: parser.AgentClaude, ConfiguredRootID: configured.ID, SourceKey: name,
		})
		require.NoError(t, err)
		assert.True(t, ok, name)
	}
}

func TestWorkerFullSyncRetriesChangedSource(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "session.jsonl"), []byte("session\n"), 0o600))
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider := newAuditProvider(root)
	provider.planErrorAt = 2 // Fail capture after discovery resolves the source identity.
	provider.planError = rawcapture.ErrSourceChanged
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 1), nil,
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true})

	require.ErrorIs(t, err, ErrFullSyncIncomplete)
	configured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentClaude, root)
	require.NoError(t, err)
	identity := rawcheckpoint.SourceIdentity{
		Provider: parser.AgentClaude, ConfiguredRootID: configured.ID, SourceKey: "session.jsonl",
	}
	_, ok, err := store.CaptureBase(t.Context(), identity)
	require.NoError(t, err)
	assert.False(t, ok, "the changed source must remain uncaptured")

	require.NoError(t, worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true}))
	capture, ok, err := store.CaptureBase(t.Context(), identity)
	require.NoError(t, err)
	require.True(t, ok, "the retry must capture the source")
	assert.Equal(t, rawsync.ManifestSnapshot, capture.Kind)
}

func TestWorkerFullSyncReportsIncompleteDiscovery(t *testing.T) {
	healthyRoot := t.TempDir()
	healthyPath := filepath.Join(healthyRoot, "session.jsonl")
	require.NoError(t, os.WriteFile(healthyPath, []byte("healthy"), 0o600))
	unavailableRoot := filepath.Join(t.TempDir(), "unavailable")
	provider := newPartialAuditProvider(healthyRoot, unavailableRoot)
	provider.unavailableRoot = unavailableRoot
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 16), nil,
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{FullSync: true})

	require.ErrorIs(t, err, ErrFullSyncIncomplete)
	configured, err := store.ResolveConfiguredRoot(
		t.Context(), parser.AgentClaude, healthyRoot,
	)
	require.NoError(t, err)
	_, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
		Provider: parser.AgentClaude, ConfiguredRootID: configured.ID,
		SourceKey: "session.jsonl",
	})
	require.NoError(t, err)
	assert.True(t, ok, "healthy sources must still be captured")
}

func TestWorkerAuditsMissingFallbackAndContinuesBatch(t *testing.T) {
	root := t.TempDir()
	deletedPath := filepath.Join(root, "deleted.jsonl")
	changedPath := filepath.Join(root, "changed.jsonl")
	require.NoError(t, os.WriteFile(deletedPath, []byte("old\n"), 0o600))
	require.NoError(t, os.WriteFile(changedPath, []byte("one\n"), 0o600))
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider := newAuditProvider(root)
	provider.missingPathFallback = true
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 16), nil,
	)
	require.NoError(t, worker.AuditAll(t.Context()))
	require.NoError(t, os.Remove(deletedPath))
	require.NoError(t, os.WriteFile(changedPath, []byte("two\n"), 0o600))

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{
		Paths: []string{deletedPath, changedPath},
	})

	require.NoError(t, err)
	configured, err := store.ResolveConfiguredRoot(
		t.Context(), parser.AgentClaude, root,
	)
	require.NoError(t, err)
	deleted, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
		Provider: parser.AgentClaude, ConfiguredRootID: configured.ID,
		SourceKey: "deleted.jsonl",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawsync.ManifestTombstone, deleted.Kind)
	changed, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
		Provider: parser.AgentClaude, ConfiguredRootID: configured.ID,
		SourceKey: "changed.jsonl",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawsync.ManifestSnapshot, changed.Kind)
	assert.Equal(t, int64(4), changed.Entries[0].Length)
}

func TestWorkerCapturesChangedPathAndAuditsDeletionWithoutParsing(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider := newAuditProvider(root)
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{provider}, capturer,
		NewAuditor(store, capturer, 16), nil,
	)

	err = worker.HandleBatch(t.Context(), filewatch.WatchBatch{Paths: []string{path}})
	require.NoError(t, err)
	configured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentClaude, root)
	require.NoError(t, err)
	identity := rawcheckpoint.SourceIdentity{
		Provider: parser.AgentClaude, ConfiguredRootID: configured.ID,
		SourceKey: "session.jsonl",
	}
	first, ok, err := store.CaptureBase(t.Context(), identity)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawsync.ManifestSnapshot, first.Kind)

	require.NoError(t, os.WriteFile(path, []byte("two\n"), 0o600))
	require.NoError(t, worker.HandleBatch(
		t.Context(), filewatch.WatchBatch{Paths: []string{path}},
	))
	second, ok, err := store.CaptureBase(t.Context(), identity)
	require.NoError(t, err)
	require.True(t, ok)
	assert.NotEqual(t, first.CaptureID, second.CaptureID)

	require.NoError(t, os.Remove(path))
	require.NoError(t, worker.HandleBatch(
		t.Context(), filewatch.WatchBatch{Paths: []string{path}},
	))
	deleted, ok, err := store.CaptureBase(t.Context(), identity)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawsync.ManifestTombstone, deleted.Kind)
}

// unusableAuditProvider cannot capture the sources in planErrors.
type unusableAuditProvider struct {
	*auditProvider
	planErrors map[string]error
}

func (p *unusableAuditProvider) PlanRawCapture(ctx context.Context, source parser.SourceRef) (parser.RawCapturePlan, error) {
	if err := p.planErrors[source.Key]; err != nil {
		return parser.RawCapturePlan{}, err
	}
	return p.auditProvider.PlanRawCapture(ctx, source)
}

func TestWorkerSkipsUnusableSources(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file that this user cannot read")
	}
	for _, tt := range []struct {
		name string
		run  func(ctx context.Context, w *Worker, bad string) error
		want error
	}{
		{"periodic audit", func(ctx context.Context, w *Worker, _ string) error { return w.AuditAll(ctx) }, nil},
		{"full sync", func(ctx context.Context, w *Worker, _ string) error {
			return w.HandleBatch(ctx, filewatch.WatchBatch{FullSync: true})
		}, ErrFullSyncIncomplete},
		{"changed file", func(ctx context.Context, w *Worker, bad string) error {
			dir := filepath.Dir(bad)
			return w.HandleBatch(ctx, filewatch.WatchBatch{Paths: []string{bad, filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "unreadable.jsonl"), filepath.Join(dir, "z.jsonl")}})
		}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base, root := t.TempDir(), t.TempDir()
			store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"),
				rawcheckpoint.Options{SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			for _, name := range []string{"a.jsonl", "bad.jsonl", "unreadable.jsonl", "z.jsonl"} {
				require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
			}
			provider := &unusableAuditProvider{auditProvider: newAuditProvider(root)}
			capturer := rawcapture.New(store)
			// Known from an earlier capture, so the audit could take it for removed.
			_, err = capturer.Capture(t.Context(), provider, parser.SourceRef{
				Provider: parser.AgentClaude, Key: "bad.jsonl", DisplayPath: filepath.Join(root, "bad.jsonl"),
			})
			require.NoError(t, err)
			provider.planErrors = map[string]error{"bad.jsonl": fmt.Errorf("%w: file name", parser.ErrInvalidRawCapturePlan)}
			require.NoError(t, os.Chmod(filepath.Join(root, "unreadable.jsonl"), 0))
			worker := NewWorker([]parser.Provider{provider}, capturer, NewAuditor(store, capturer, 16), nil)

			require.ErrorIs(t, tt.run(t.Context(), worker, filepath.Join(root, "bad.jsonl")), tt.want)

			configured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentClaude, root)
			require.NoError(t, err)
			for name, wantFound := range map[string]bool{"a.jsonl": true, "z.jsonl": true, "bad.jsonl": true, "unreadable.jsonl": false} {
				latest, found, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
					Provider: parser.AgentClaude, ConfiguredRootID: configured.ID, SourceKey: name,
				})
				require.NoError(t, err)
				assert.Equal(t, wantFound, found, name)
				if found {
					assert.Equal(t, rawsync.ManifestSnapshot, latest.Kind, "%s must not count as removed", name)
				}
			}
			assert.Equal(t, "capture skipped rejected sources", worker.CaptureWarning())
		})
	}
}

// A source can consist of more files than the one that names it.
func TestAuditSkipsAHermesHomeWithAnUnreadableTranscript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0 does not make a file unreadable on Windows")
	}
	base, root := t.TempDir(), filepath.Join(t.TempDir(), ".hermes")
	for _, profile := range []string{"alpha", "beta"} {
		dir := filepath.Join(root, "profiles", profile, "sessions")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "one.jsonl"), []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
	}
	require.NoError(t, os.Chmod(filepath.Join(root, "profiles", "alpha", "sessions", "one.jsonl"), 0))
	store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider, ok := providers.New(parser.AgentHermes, parser.ProviderConfig{
		Roots: []string{filepath.Join(root, "profiles", "alpha", "sessions"), filepath.Join(root, "profiles", "beta", "sessions")}, Machine: "local",
	})
	require.True(t, ok)
	capturer := rawcapture.New(store)
	worker := NewWorker([]parser.Provider{provider}, capturer, NewAuditor(store, capturer, 16), nil)

	require.NoError(t, worker.AuditAll(t.Context()))

	assert.Equal(t, "capture skipped rejected sources", worker.CaptureWarning())
}

func TestWorkerReportsFailuresThatStopEverySource(t *testing.T) {
	for name, planError := range map[string]error{
		"no permission for the spool": &fs.PathError{Op: "open", Path: "spool", Err: fs.ErrPermission},
		"failed cleanup":              errors.Join(fmt.Errorf("%w: %w", parser.ErrInvalidRawCapturePlan, rawsync.ErrInvalid), errors.New("checkpoint store failed")),
	} {
		t.Run(name, func(t *testing.T) {
			base, root := t.TempDir(), t.TempDir()
			store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"),
				rawcheckpoint.Options{SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			require.NoError(t, os.WriteFile(filepath.Join(root, "a.jsonl"), []byte("a"), 0o600))
			provider := &unusableAuditProvider{auditProvider: newAuditProvider(root), planErrors: map[string]error{"a.jsonl": planError}}
			capturer := rawcapture.New(store)
			worker := NewWorker([]parser.Provider{provider}, capturer, NewAuditor(store, capturer, 16), nil)
			require.ErrorIs(t, worker.AuditAll(t.Context()), planError)
		})
	}
}

// A file can come back, unusable, while a scan that has already passed it is
// paused.
func TestWorkerKeepsRestoredUnusableSource(t *testing.T) {
	base, root := t.TempDir(), t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	badPath := filepath.Join(root, "bad.jsonl")
	require.NoError(t, os.WriteFile(badPath, []byte("bad"), 0o600))
	provider := &unusableAuditProvider{auditProvider: newAuditProvider(root)}
	capturer := rawcapture.New(store)
	_, err = capturer.Capture(t.Context(), provider, parser.SourceRef{Provider: parser.AgentClaude, Key: "bad.jsonl", DisplayPath: badPath})
	require.NoError(t, err)
	require.NoError(t, os.Remove(badPath))
	for _, name := range []string{"a.jsonl", "z.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	auditor := NewAuditor(store, capturer, 1)
	worker := NewWorker([]parser.Provider{provider}, capturer, auditor, nil)
	for captured := 0; captured < 2; {
		result, err := auditor.AuditProvider(t.Context(), provider)
		require.NoError(t, err)
		require.False(t, result.PassFinished)
		captured += result.Captured
	}

	require.NoError(t, os.WriteFile(badPath, []byte("bad"), 0o600))
	provider.planErrors = map[string]error{"bad.jsonl": parser.ErrInvalidRawCapturePlan}
	require.NoError(t, worker.HandleBatch(t.Context(), filewatch.WatchBatch{Paths: []string{badPath}}))
	for {
		result, err := auditor.AuditProvider(t.Context(), provider)
		require.NoError(t, err)
		require.Zero(t, result.Tombstoned)
		if result.PassFinished {
			break
		}
	}
}

func TestWorkerAuditSkipsMissingProviderRootAndContinues(t *testing.T) {
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(), filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir: filepath.Join(base, "spool"), MaxOutboxBytes: 1 << 20,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	healthyRoot := t.TempDir()
	healthyPath := filepath.Join(healthyRoot, "session.jsonl")
	require.NoError(t, os.WriteFile(healthyPath, []byte("healthy\n"), 0o600))
	missing := newAuditProvider(filepath.Join(t.TempDir(), "missing"))
	healthy := newAuditProvider(healthyRoot)
	capturer := rawcapture.New(store)
	worker := NewWorker(
		[]parser.Provider{missing, healthy}, capturer,
		NewAuditor(store, capturer, 16), nil,
	)

	err = worker.AuditAll(t.Context())

	require.NoError(t, err)
	configured, err := store.ResolveConfiguredRoot(
		t.Context(), parser.AgentClaude, healthyRoot,
	)
	require.NoError(t, err)
	_, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
		Provider: parser.AgentClaude, ConfiguredRootID: configured.ID,
		SourceKey: "session.jsonl",
	})
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestWorkerIgnoresSQLiteReaderEvents(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, parser.GooseDBName)
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = writer.ExecContext(
		t.Context(),
		`PRAGMA journal_mode=WAL; CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('first');`,
	)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	store, err := rawcheckpoint.Open(
		t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))

	provider, ok := providers.New(
		parser.AgentGoose, parser.ProviderConfig{Roots: []string{root}},
	)
	require.True(t, ok)
	capturer := rawcapture.New(store)
	auditor := NewAuditor(store, capturer, 16)
	t.Cleanup(auditor.Close)
	worker := NewWorker([]parser.Provider{provider}, capturer, auditor, nil)

	require.NoError(t, worker.AuditAll(t.Context()))
	configured, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentGoose, root)
	require.NoError(t, err)
	identity := rawcheckpoint.SourceIdentity{
		Provider:         parser.AgentGoose,
		ConfiguredRootID: configured.ID,
		SourceKey:        parser.GooseDBName,
	}
	captureBase := func() rawcheckpoint.CaptureBaseState {
		t.Helper()
		base, ok, err := store.CaptureBase(t.Context(), identity)
		require.NoError(t, err)
		require.True(t, ok)
		return base
	}
	first := captureBase()
	require.Equal(t, rawsync.ManifestSnapshot, first.Kind)
	require.FileExists(t, dbPath+"-shm")

	// 1. Reader-created -shm and empty -wal must not trigger a recopy.
	require.NoError(t, worker.HandleBatch(
		t.Context(),
		filewatch.WatchBatch{Paths: []string{dbPath + "-shm", dbPath + "-wal"}},
	))
	afterEmptyWAL := captureBase()
	assert.Equal(t, first.ObservationRevision, afterEmptyWAL.ObservationRevision)

	// 2. Removed helper files must not trigger a recopy while the DB remains.
	for _, suffix := range []string{"-shm", "-wal"} {
		if err := os.Remove(dbPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			require.NoError(t, err)
		}
	}
	require.NoError(t, worker.HandleBatch(
		t.Context(),
		filewatch.WatchBatch{Paths: []string{dbPath + "-shm", dbPath + "-wal"}},
	))
	afterMissingHelpers := captureBase()
	assert.Equal(t, first.ObservationRevision, afterMissingHelpers.ObservationRevision)

	// 3. A real write into -wal must advance both revision and capture ID.
	writer, err = sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(
		t.Context(),
		`PRAGMA wal_autocheckpoint=0; INSERT INTO items VALUES ('second');`,
	)
	require.NoError(t, err)
	require.NoError(t, worker.HandleBatch(
		t.Context(), filewatch.WatchBatch{Paths: []string{dbPath + "-wal"}},
	))
	afterWrite := captureBase()
	assert.Greater(t, afterWrite.ObservationRevision, first.ObservationRevision)
	assert.NotEqual(t, first.CaptureID, afterWrite.CaptureID)

	// 4. Deleting the database while a stale -shm remains must tombstone it.
	require.NoError(t, writer.Close())
	require.NoError(t, os.Remove(dbPath))
	require.NoError(t, os.WriteFile(dbPath+"-shm", []byte("stale"), 0o600))
	require.NoError(t, worker.HandleBatch(
		t.Context(), filewatch.WatchBatch{Paths: []string{dbPath + "-shm"}},
	))
	deleted := captureBase()
	assert.Equal(t, rawsync.ManifestTombstone, deleted.Kind)
}
