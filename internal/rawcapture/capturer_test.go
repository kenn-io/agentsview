package rawcapture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
)

type captureTestProvider struct {
	parser.ProviderBase
	plan      parser.RawCapturePlan
	planCalls atomic.Int32
	planHook  func(int32)
}

func (p *captureTestProvider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	panic("raw capture must not invoke Parse")
}

func (p *captureTestProvider) PlanRawCapture(
	context.Context,
	parser.SourceRef,
) (parser.RawCapturePlan, error) {
	call := p.planCalls.Add(1)
	if p.planHook != nil {
		p.planHook(call)
	}
	return p.plan, nil
}

func openCapturerTestStore(
	t *testing.T,
	maxBytes int64,
) (*rawcheckpoint.Store, string) {
	t.Helper()
	base := t.TempDir()
	store, err := rawcheckpoint.OpenWithOptions(
		t.Context(),
		filepath.Join(base, "checkpoint.db"),
		rawcheckpoint.Options{
			SpoolDir:       filepath.Join(base, "spool"),
			MaxOutboxBytes: maxBytes,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store, base
}

func captureFileProvider(
	t *testing.T,
	content string,
) (*captureTestProvider, parser.SourceRef, string) {
	t.Helper()

	root := t.TempDir()
	path := filepath.Join(root, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	var err error
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)
	path, err = filepath.EvalSymlinks(path)
	require.NoError(t, err)
	provider := &captureTestProvider{
		Def: parser.AgentDef{Type: parser.AgentClaude},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support:  parser.CapabilitySupported,
			Shape:    parser.RawCaptureShapeFiles,
			Append:   parser.RawCaptureAppendOne,
			Snapshot: parser.RawCaptureSnapshotNone,
		}},
		plan: parser.RawCapturePlan{
			ConfiguredRoot: root,
			CaptureRoot:    root,
			SourceKey:      "source-1",
			Entries: []parser.RawCaptureEntry{{
				Path:       "project/session.jsonl",
				LocalPath:  path,
				Appendable: true,
			}},
		},
	}
	return provider, parser.SourceRef{
		Provider: parser.AgentClaude,
		Key:      "source-1",
	}, path
}

func TestCapturerPersistsStableGenerationWithoutParsing(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	assert.NotEmpty(t, result.CaptureID)
	queued, ok, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, result.CaptureID, queued.CaptureID)
	assert.Equal(t, source.Key, queued.Source.SourceKey)
	require.Len(t, queued.Entries, 1)
	entry := queued.Entries[0]
	assert.Equal(t, "project/session.jsonl", entry.Path)
	assert.Equal(t, int64(4), entry.Length)
	assert.NotEmpty(t, entry.FileIdentity)
	assert.Equal(t, "2c8b08da5ce60398e1f19af0e5dccc744df274b826abe585eaba68c525434806", entry.PrefixSHA256)
	require.Len(t, entry.Objects, 1)
	assert.Equal(t, entry.PrefixSHA256, entry.Objects[0].SHA256)
	assert.Equal(t, int64(4), entry.Objects[0].Length)
	content, err := os.ReadFile(store.ObjectPath(entry.Objects[0]))
	require.NoError(t, err)
	assert.Equal(t, []byte("one\n"), content)
}

func TestCapturerClaudeLineageParentGrowthReusesFork(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	parentPath := filepath.Join(project, "parent.jsonl")
	forkPath := filepath.Join(project, "fork.jsonl")
	require.NoError(t, os.WriteFile(parentPath, []byte(`{"type":"user","uuid":"u1","parentUuid":null,"message":{"content":"question"}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(forkPath, []byte(`{"type":"user","uuid":"u1","parentUuid":null,"sessionKind":"bg","message":{"content":"question"}}`+"\n"), 0o600))
	provider, supported := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, supported)
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: forkPath})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, sources[0])
	require.NoError(t, err)
	before, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, appendFile(parentPath, `{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"content":"answer"}}`+"\n"))
	second, err := capturer.Capture(t.Context(), provider, sources[0])
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, second.Status)
	after, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, after.Entries, 2)
	assert.Equal(t, before.Entries[0].Objects, after.Entries[0].Objects)
	require.Len(t, after.Entries[1].Objects, 2)
	assert.Equal(t, before.Entries[1].Objects[0], after.Entries[1].Objects[0])
}

func TestCapturerEvenerLineageParentGrowthReusesFork(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	parentPath := filepath.Join(sessions, "parent.transcript.jsonl")
	forkPath := filepath.Join(sessions, "fork.transcript.jsonl")
	metaPath := filepath.Join(sessions, "fork.meta.json")
	require.NoError(t, os.WriteFile(parentPath, []byte("parent prefix\n"), 0o600))
	require.NoError(t, os.WriteFile(forkPath, []byte("fork transcript\n"), 0o600))
	require.NoError(t, os.WriteFile(metaPath, []byte(`{"id":"fork","parent_session_id":"parent","divergence_turn":2}`), 0o600))
	provider, supported := parser.NewProvider(parser.AgentEvener, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, supported)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "fork"})
	require.NoError(t, err)
	require.True(t, found)
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	before, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, before.Entries, 3)

	require.NoError(t, appendFile(parentPath, "parent suffix\n"))
	_, err = capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	after, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, after.Entries, 3)
	assert.Equal(t, before.Entries[1].Objects, after.Entries[1].Objects)
	require.Len(t, after.Entries[2].Objects, 2)
	assert.Equal(t, before.Entries[2].Objects[0], after.Entries[2].Objects[0])

	require.NoError(t, os.WriteFile(metaPath, []byte(`{"id":"fork","name":"Renamed","parent_session_id":"parent","divergence_turn":2}`), 0o600))
	_, err = capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	renamed, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, renamed.Entries, 3)
	require.Len(t, renamed.Entries[0].Objects, 1)
	assert.NotEqual(t, after.Entries[0].Objects, renamed.Entries[0].Objects)
}

func TestConcurrentCapturesDoNotDiscardAnotherCaptureSharedObject(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	providerA, sourceA, _ := captureFileProvider(t, "shared\n")
	providerB, sourceB, _ := captureFileProvider(t, "shared\n")
	providerB.plan.SourceKey = "source-2"
	sourceB.Key = "source-2"
	digest := sha256.Sum256([]byte("shared\n"))
	ref := rawsync.ObjectRef{SHA256: hex.EncodeToString(digest[:]), Length: 7}
	objectDir := filepath.Dir(store.ObjectPath(ref))
	installedA := make(chan struct{})
	releaseA := make(chan struct{})
	capturerA := New(store)
	capturerA.files.syncDir = func(path string) error {
		if filepath.Clean(path) == filepath.Clean(objectDir) {
			close(installedA)
			<-releaseA
			return errors.New("forced directory sync failure")
		}
		return syncDirectory(path)
	}
	startedB := make(chan struct{})
	beforeCommitB := make(chan struct{})
	releaseB := make(chan struct{})
	providerB.planHook = func(call int32) {
		switch call {
		case 1:
			close(startedB)
		case 2:
			close(beforeCommitB)
			<-releaseB
		}
	}
	type captureOutcome struct {
		result Result
		err    error
	}
	outcomeA := make(chan captureOutcome, 1)
	outcomeB := make(chan captureOutcome, 1)
	go func() {
		result, err := capturerA.Capture(t.Context(), providerA, sourceA)
		outcomeA <- captureOutcome{result: result, err: err}
	}()
	<-installedA
	go func() {
		result, err := New(store).Capture(t.Context(), providerB, sourceB)
		outcomeB <- captureOutcome{result: result, err: err}
	}()
	<-startedB
	select {
	case <-beforeCommitB:
		close(releaseA)
		first := <-outcomeA
		require.Error(t, first.err)
		close(releaseB)
	case <-time.After(500 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; when A's held directory sync keeps B from reaching commit, the timer releases A, and either order passes
		close(releaseA)
		first := <-outcomeA
		require.Error(t, first.err)
		<-beforeCommitB
		close(releaseB)
	}

	second := <-outcomeB

	require.NoError(t, second.err)
	assert.Equal(t, StatusCaptured, second.result.Status)
	assert.FileExists(t, store.ObjectPath(ref))
}

func TestCapturerReturnsUnchangedWithoutAnotherGeneration(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)

	second, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, second.Status)
	assert.Empty(t, second.CaptureID)
	base, ok, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
		Provider:         source.Provider,
		ConfiguredRootID: first.Source.ConfiguredRootID,
		SourceKey:        source.Key,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, first.CaptureID, base.CaptureID)
}

func TestCapturerReplacesPermanentFailureWhenSourceIsUnchanged(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, appendFile(sourcePath, "two\n"))
	second, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	_, found, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, store.RecordGenerationFailure(
		t.Context(), "device-a", first.CaptureID,
		rawcheckpoint.GenerationFailurePermanent, time.Time{},
	))

	base, ok, err := store.CaptureBase(t.Context(), second.Source)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, second.CaptureID, base.CaptureID,
		"replacement must compare the newest rejected suffix content")
	assert.True(t, base.PermanentlyRejected)
	var rejectedRefs []rawsync.ObjectRef
	for _, entry := range base.Entries {
		rejectedRefs = append(rejectedRefs, entry.Objects...)
	}

	replacement, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, replacement.Status)
	assert.NotEqual(t, second.CaptureID, replacement.CaptureID)
	manifest, found, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement.CaptureID, manifest.CaptureID)
	require.Len(t, manifest.Entries, 1)
	assert.Len(t, manifest.Entries[0].Objects, 1,
		"a source revision must replace the rejected generation with a full snapshot")
	replacementRef := manifest.Entries[0].Objects[0]
	for _, ref := range rejectedRefs {
		if ref != replacementRef {
			assert.NoFileExists(t, store.ObjectPath(ref))
		}
	}
	usage, err := store.OutboxUsage(t.Context())
	require.NoError(t, err)
	assert.Equal(t, replacementRef.Length+rawcheckpoint.CaptureMetadataCharge(1, 1),
		usage.UsedBytes,
	)
	status, err := store.ClientStatus(t.Context())
	require.NoError(t, err)
	assert.Zero(t, status.PermanentFailures)
}

func TestCapturerReplacesPermanentFailureWithinOneGenerationCapacity(t *testing.T) {
	store, _ := openCapturerTestStore(t, 2000)
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	_, found, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, store.RecordGenerationFailure(
		t.Context(), "device-a", first.CaptureID,
		rawcheckpoint.GenerationFailurePermanent, time.Time{},
	))
	require.NoError(t, appendFile(sourcePath, "two\n"))

	replacement, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, replacement.Status)
	manifest, found, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement.CaptureID, manifest.CaptureID)
	usage, err := store.OutboxUsage(t.Context())
	require.NoError(t, err)
	assert.LessOrEqual(t, usage.UsedBytes, int64(2000))
}

func TestCapturerRejectsSameSizeMutationBeforeUnchangedDecision(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	initialPlanCalls := provider.planCalls.Load()
	provider.planHook = func(call int32) {
		if call == initialPlanCalls+2 {
			require.NoError(t, os.WriteFile(sourcePath, []byte("two\n"), 0o600))
		}
	}

	_, err = capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
}

func TestCapturerRejectsMutationWithoutPublishingGeneration(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.capturePhase = func(phase capturePhase, _ string) {
		if phase == capturePhaseAfterRead {
			require.NoError(t, os.WriteFile(sourcePath, []byte("changed\n"), 0o600))
		}
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerRejectsGrowthAfterCapacityReservation(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.capturePhase = func(phase capturePhase, _ string) {
		if phase == capturePhaseBeforeRead {
			require.NoError(t, appendFile(sourcePath, "two\n"))
		}
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerReleasesReservationWhenObjectInstallFails(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	want := errors.New("rename failed")
	capturer.files.rename = func(string, string) error { return want }

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, want)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
}

func TestCapturerRemovesEarlierObjectsWhenLaterInstallFails(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, transcript := captureFileProvider(t, "one\n")
	companionPath := filepath.Join(filepath.Dir(transcript), "companion.json")
	require.NoError(t, os.WriteFile(companionPath, []byte("companion\n"), 0o600))
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path: "project/companion.json", LocalPath: companionPath,
	})
	capturer := New(store)
	renames := 0
	capturer.files.rename = func(source, destination string) error {
		renames++
		if renames == 2 {
			return errors.New("second rename failed")
		}
		return os.Rename(source, destination)
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorContains(t, err, "second rename failed")
	firstRef := rawsync.ObjectRef{
		SHA256: "2c8b08da5ce60398e1f19af0e5dccc744df274b826abe585eaba68c525434806",
		Length: 4,
	}
	assert.NoFileExists(t, store.ObjectPath(firstRef))
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerRejectsEarlierEntryMutationDuringLaterCapture(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, transcript := captureFileProvider(t, "one\n")
	provider.plan.Entries[0].Path = "a-transcript.jsonl"
	companionPath := filepath.Join(filepath.Dir(transcript), "b-companion.json")
	require.NoError(t, os.WriteFile(companionPath, []byte("companion\n"), 0o600))
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path: "b-companion.json", LocalPath: companionPath,
	})
	capturer := New(store)
	capturer.capturePhase = func(phase capturePhase, path string) {
		if phase == capturePhaseAfterRead && path == companionPath {
			require.NoError(t, os.WriteFile(transcript, []byte("changed\n"), 0o600))
		}
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerRejectsEntryThatEscapesRootAfterPlanValidation(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "safe\n")
	projectDir := filepath.Dir(sourcePath)
	originalDir := projectDir + "-original"
	outsideDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(outsideDir, filepath.Base(sourcePath)), []byte("leak\n"), 0o600,
	))
	capturer := New(store)
	originalStat := capturer.files.stat
	swapped := false
	capturer.files.stat = func(path string) (os.FileInfo, error) {
		if path == sourcePath && !swapped {
			swapped = true
			require.NoError(t, os.Rename(projectDir, originalDir))
			if err := os.Symlink(outsideDir, projectDir); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
		}
		return originalStat(path)
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
}

func TestCapturerRejectsCompanionAddedDuringCapture(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	companionPath := filepath.Join(filepath.Dir(sourcePath), "session_index.jsonl")
	capturer := New(store)
	capturer.capturePhase = func(phase capturePhase, _ string) {
		if phase != capturePhaseAfterRead || len(provider.plan.Entries) != 1 {
			return
		}
		require.NoError(t, os.WriteFile(companionPath, []byte("index\n"), 0o600))
		provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
			Path: "project/session_index.jsonl", LocalPath: companionPath,
		})
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
}

func TestCapturerRejectsCompanionAddedBeforeUnchangedDecision(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	companionPath := filepath.Join(filepath.Dir(sourcePath), "session_index.jsonl")
	originalStat := capturer.files.stat
	added := false
	capturer.files.stat = func(path string) (os.FileInfo, error) {
		if path == sourcePath && !added {
			added = true
			require.NoError(t, os.WriteFile(companionPath, []byte("index\n"), 0o600))
			provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
				Path: "project/session_index.jsonl", LocalPath: companionPath,
			})
		}
		return originalStat(path)
	}

	_, err = capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	base, ok, readErr := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, readErr)
	require.True(t, ok)
	assert.Equal(t, first.CaptureID, base.CaptureID)
}

func TestCapturerRetainsReservationWhenFailedObjectCleanupFails(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, transcript := captureFileProvider(t, "one\n")
	companionPath := filepath.Join(filepath.Dir(transcript), "companion.json")
	require.NoError(t, os.WriteFile(companionPath, []byte("companion\n"), 0o600))
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path: "project/companion.json", LocalPath: companionPath,
	})
	capturer := New(store)
	renames := 0
	capturer.files.rename = func(source, destination string) error {
		renames++
		if renames == 2 {
			return errors.New("second rename failed")
		}
		return os.Rename(source, destination)
	}
	wantCleanup := errors.New("cleanup failed")
	capturer.discardObjects = func(context.Context, []rawsync.ObjectRef) error {
		return wantCleanup
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, wantCleanup)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Positive(t, usage.ReservedBytes)
}

func TestCapturerDiscardsRenamedObjectWhenDirectorySyncFails(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	objectDir := filepath.Dir(store.ObjectPath(rawsync.ObjectRef{
		SHA256: "2c8b08da5ce60398e1f19af0e5dccc744df274b826abe585eaba68c525434806",
		Length: 4,
	}))
	capturer.files.syncDir = func(path string) error {
		if filepath.Clean(path) == filepath.Clean(objectDir) {
			return errors.New("sync failed")
		}
		return syncDirectory(path)
	}
	var discarded []rawsync.ObjectRef
	capturer.discardObjects = func(_ context.Context, refs []rawsync.ObjectRef) error {
		discarded = append(discarded, refs...)
		for _, ref := range refs {
			require.NoError(t, os.Remove(store.ObjectPath(ref)))
		}
		return nil
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorContains(t, err, "sync object directory")
	require.Len(t, discarded, 1)
	assert.NoFileExists(t, store.ObjectPath(discarded[0]))
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerSyncsEveryObjectDirectoryEntryBeforeCommit(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	var synced []string
	capturer.files.syncDir = func(path string) error {
		synced = append(synced, filepath.Clean(path))
		return syncDirectory(path)
	}

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	objectDir := filepath.Dir(store.ObjectPath(base.Entries[0].Objects[0]))
	shaDir := filepath.Dir(objectDir)
	objectsDir := filepath.Dir(shaDir)
	spoolDir := filepath.Dir(objectsDir)
	assert.Subset(t, synced, []string{
		filepath.Dir(spoolDir), spoolDir, objectsDir, shaDir, objectDir,
	})
}

func TestCapturerRetainsReservationWhenTemporaryCleanupFails(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.files.rename = func(string, string) error { return errors.New("rename failed") }
	wantCleanup := errors.New("temporary cleanup failed")
	capturer.files.remove = func(string) error { return wantCleanup }

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, wantCleanup)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Positive(t, usage.ReservedBytes)
}

func TestCapturerHonorsCancellation(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := New(store).Capture(ctx, provider, source)

	require.ErrorIs(t, err, context.Canceled)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerSnapshotsSQLiteWithOnlineBackup(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	root := t.TempDir()
	dbPath := filepath.Join(root, "live.db")
	db, err := sql.Open(sqliteSnapshotDriverName, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(2)
	_, err = db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE items (value TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO items (value) VALUES ('committed')`)
	require.NoError(t, err)
	requestedModTime := time.Date(2024, time.January, 2, 3, 4, 5, 678_000_000, time.UTC)
	require.NoError(t, os.Chtimes(dbPath, requestedModTime, requestedModTime))
	sourceInfo, err := os.Stat(dbPath)
	require.NoError(t, err)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `INSERT INTO items (value) VALUES ('uncommitted')`)
	require.NoError(t, err)

	provider := &captureTestProvider{
		Def: parser.AgentDef{Type: parser.AgentForge},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support:  parser.CapabilitySupported,
			Shape:    parser.RawCaptureShapeSQLite,
			Append:   parser.RawCaptureAppendReplaceOnly,
			Snapshot: parser.RawCaptureSnapshotOnlineBackup,
		}},
		plan: parser.RawCapturePlan{
			ConfiguredRoot: root,
			CaptureRoot:    root,
			SourceKey:      "live.db",
			Entries: []parser.RawCaptureEntry{{
				Path: "live.db", LocalPath: dbPath,
			}},
		},
	}
	source := parser.SourceRef{Provider: parser.AgentForge, Key: "live.db"}
	provider.Caps.RawCapture.Shape = parser.RawCaptureShapeSQLite
	provider.Caps.RawCapture.Snapshot = parser.RawCaptureSnapshotOnlineBackup

	result, err := New(store).Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	generation, ok, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, generation.Entries, 1)
	assert.Equal(t, "live.db", generation.Entries[0].Path)
	assert.Equal(t, sourceInfo.ModTime().UnixNano(), generation.Entries[0].ModTimeNS)
	require.Len(t, generation.Entries[0].Objects, 1)
	snapshot, err := sql.Open(
		sqliteSnapshotDriverName, store.ObjectPath(generation.Entries[0].Objects[0]),
	)
	require.NoError(t, err)
	defer snapshot.Close()
	var values string
	err = snapshot.QueryRowContext(t.Context(), `SELECT group_concat(value, ',') FROM items`).Scan(&values)
	require.NoError(t, err)
	assert.Equal(t, "committed", values)
	temporary, err := os.ReadDir(store.CaptureTempDir())
	require.NoError(t, err)
	assert.Empty(t, temporary)

	unchanged, err := New(store).Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, unchanged.Status)
	require.NoError(t, tx.Rollback())
	_, err = db.ExecContext(t.Context(), `INSERT INTO items (value) VALUES ('later')`)
	require.NoError(t, err)
	changed, err := New(store).Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, changed.Status)
	assert.NotEqual(t, result.CaptureID, changed.CaptureID)
	base, ok, err := store.CaptureBase(t.Context(), changed.Source)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, changed.CaptureID, base.CaptureID)
}

func TestCapturerKeepsReadViewAlongsideWALWriter(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	root := t.TempDir()
	path := filepath.Join(root, "live.db")
	writer, err := sql.Open(sqliteSnapshotDriverName, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE items (value TEXT NOT NULL);
INSERT INTO items VALUES ('captured');`)
	require.NoError(t, err)
	provider := &captureTestProvider{
		Def: parser.AgentDef{Type: parser.AgentForge},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLite,
			Append: parser.RawCaptureAppendReplaceOnly, Snapshot: parser.RawCaptureSnapshotOnlineBackup,
		}},
		plan: parser.RawCapturePlan{
			ConfiguredRoot: root, CaptureRoot: root, SourceKey: "live.db",
			Entries: []parser.RawCaptureEntry{{Path: "live.db", LocalPath: path}},
		},
	}
	capturer := New(store)
	capturer.sqliteBackup = func(ctx context.Context, source *sql.Conn, destination string, maxBytes int64) error {
		// Commit while the Capturer holds its read view, before copying that view.
		_, err := writer.ExecContext(ctx, `INSERT INTO items VALUES ('later')`)
		if err != nil {
			return err
		}
		return sqliteOnlineBackup(ctx, source, destination, maxBytes)
	}
	result, err := capturer.Capture(t.Context(), provider, parser.SourceRef{Provider: parser.AgentForge, Key: "live.db"})
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	generation, ok, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, generation.Entries, 1)
	require.Len(t, generation.Entries[0].Objects, 1)
	snapshot, err := sql.Open(sqliteSnapshotDriverName, sqliteSnapshotDSN(store.ObjectPath(generation.Entries[0].Objects[0]), true))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	var values string
	require.NoError(t, snapshot.QueryRowContext(t.Context(), `SELECT group_concat(value, ',') FROM items`).Scan(&values))
	assert.Equal(t, "captured", values)
	require.NoError(t, writer.QueryRowContext(t.Context(), `SELECT group_concat(value, ',') FROM items`).Scan(&values))
	assert.Equal(t, "captured,later", values)
}

func TestCapturerRejectsSQLiteSymlinkSwapAfterPlanValidation(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	root := t.TempDir()
	dbPath := filepath.Join(root, "live.db")
	writeSQLiteCaptureTestDB(t, dbPath, "validated")
	outOfRootPath := filepath.Join(t.TempDir(), "outside.db")
	writeSQLiteCaptureTestDB(t, outOfRootPath, "outside")
	provider := &captureTestProvider{
		Def: parser.AgentDef{Type: parser.AgentForge},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLite,
			Append:   parser.RawCaptureAppendReplaceOnly,
			Snapshot: parser.RawCaptureSnapshotOnlineBackup,
		}},
		plan: parser.RawCapturePlan{
			ConfiguredRoot: root, CaptureRoot: root, SourceKey: "live.db",
			Entries: []parser.RawCaptureEntry{{Path: "live.db", LocalPath: dbPath}},
		},
	}
	source := parser.SourceRef{Provider: parser.AgentForge, Key: "live.db"}
	capturer := New(store)
	swapped := false
	capturer.capturePhase = func(phase capturePhase, path string) {
		if swapped || phase != capturePhaseBeforeRead || path == "" {
			return
		}
		swapped = true
		relocated := path + ".validated"
		require.NoError(t, os.Rename(path, relocated))
		if err := os.Symlink(outOfRootPath, path); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.True(t, swapped)
	require.ErrorIs(t, err, ErrSourceChanged)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerReservesSQLiteSnapshotCapacityBeforeBackup(t *testing.T) {
	store, _ := openCapturerTestStore(t, 2048)
	root := t.TempDir()
	dbPath := filepath.Join(root, "live.db")
	db, err := sql.Open(sqliteSnapshotDriverName, dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE items (value BLOB NOT NULL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO items (value) VALUES (zeroblob(16384))`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	provider := &captureTestProvider{
		Def: parser.AgentDef{Type: parser.AgentForge},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLite,
			Append:   parser.RawCaptureAppendReplaceOnly,
			Snapshot: parser.RawCaptureSnapshotOnlineBackup,
		}},
		plan: parser.RawCapturePlan{
			ConfiguredRoot: root, CaptureRoot: root, SourceKey: "live.db",
			Entries: []parser.RawCaptureEntry{{Path: "live.db", LocalPath: dbPath}},
		},
	}
	source := parser.SourceRef{Provider: parser.AgentForge, Key: "live.db"}
	capturer := New(store)
	backupStarted := false
	capturer.sqliteBackup = func(context.Context, *sql.Conn, string, int64) error {
		backupStarted = true
		return errors.New("backup must not start")
	}

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusDegraded, result.Status)
	assert.False(t, backupStarted)
	temporary, err := os.ReadDir(store.CaptureTempDir())
	require.NoError(t, err)
	assert.Empty(t, temporary)
}

func TestCapturerKeepsCommittedSQLiteCaptureWhenSnapshotCleanupFails(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	root := t.TempDir()
	dbPath := filepath.Join(root, "live.db")
	writeSQLiteCaptureTestDB(t, dbPath, "captured")
	provider := &captureTestProvider{
		Def: parser.AgentDef{Type: parser.AgentForge},
		Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLite,
			Append:   parser.RawCaptureAppendReplaceOnly,
			Snapshot: parser.RawCaptureSnapshotOnlineBackup,
		}},
		plan: parser.RawCapturePlan{
			ConfiguredRoot: root, CaptureRoot: root, SourceKey: "live.db",
			Entries: []parser.RawCaptureEntry{{Path: "live.db", LocalPath: dbPath}},
		},
	}
	capturer := New(store)
	capturer.files.removeAll = func(string) error { return errors.New("cleanup failed") }

	result, err := capturer.Capture(
		t.Context(), provider,
		parser.SourceRef{Provider: parser.AgentForge, Key: "live.db"},
	)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	generation, ok, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, result.CaptureID, generation.CaptureID)
}

func writeSQLiteCaptureTestDB(t *testing.T, path, value string) {
	t.Helper()

	database, err := sql.Open(sqliteSnapshotDriverName, path)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `CREATE TABLE items (value TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO items (value) VALUES (?)`, value)
	require.NoError(t, err)
	require.NoError(t, database.Close())
}

func TestCapturerStoresOnlySuffixObjectForVerifiedAppend(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, appendFile(sourcePath, "two\n"))

	second, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, second.Status)
	assert.NotEqual(t, first.CaptureID, second.CaptureID)
	base, ok, err := store.CaptureBase(t.Context(), second.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	entry := base.Entries[0]
	assert.Equal(t, int64(8), entry.Length)
	assert.Equal(t, "c3f9c8c283a2b1f2f1896f27a01cbe3cddc0c9d93f752e4639035a0f5b36f6e8", entry.PrefixSHA256)
	require.Len(t, entry.Objects, 2)
	assert.Equal(t, "2c8b08da5ce60398e1f19af0e5dccc744df274b826abe585eaba68c525434806", entry.Objects[0].SHA256)
	assert.Equal(t, int64(4), entry.Objects[0].Length)
	assert.Equal(t, "27dd8ed44a83ff94d557f9fd0412ed5a8cbca69ea04922d88c01184a07300a5a", entry.Objects[1].SHA256)
	assert.Equal(t, int64(4), entry.Objects[1].Length)
	suffix, err := os.ReadFile(store.ObjectPath(entry.Objects[1]))
	require.NoError(t, err)
	assert.Equal(t, []byte("two\n"), suffix)
}

func TestCapturerRefreshesReusedCompanionMetadataForAppend(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, transcriptPath := captureFileProvider(t, "one\n")
	companionPath := filepath.Join(filepath.Dir(transcriptPath), "session_index.jsonl")
	require.NoError(t, os.WriteFile(companionPath, []byte("index\n"), 0o600))
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path: "project/session_index.jsonl", LocalPath: companionPath,
	})
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	initialInfo, err := os.Stat(companionPath)
	require.NoError(t, err)
	touchedAt := initialInfo.ModTime().Add(time.Hour)
	require.NoError(t, os.Chtimes(companionPath, touchedAt, touchedAt))
	currentInfo, err := os.Stat(companionPath)
	require.NoError(t, err)
	require.NotEqual(t, initialInfo.ModTime(), currentInfo.ModTime())
	require.NoError(t, appendFile(transcriptPath, "two\n"))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 2)
	assert.Equal(t, currentInfo.ModTime().UnixNano(), base.Entries[1].ModTimeNS)
}

func TestCapturerAppendsFromAcknowledgedBaseAfterLocalObjectGC(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	_, ok, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, ok)
	commit := rawsync.CommitResult{
		ManifestID: strings.Repeat("a", 64),
		Receipt:    strings.Repeat("b", 64),
		Generation: 1,
		Created:    true,
	}
	require.NoError(t, store.BindFinalizedCommit(
		t.Context(), "device-a", first.CaptureID, commit,
	))
	_, err = store.AcknowledgeGeneration(t.Context(), "device-a", first.CaptureID, commit)
	require.NoError(t, err)
	firstRef := rawsync.ObjectRef{
		SHA256: "2c8b08da5ce60398e1f19af0e5dccc744df274b826abe585eaba68c525434806",
		Length: 4,
	}
	assert.NoFileExists(t, store.ObjectPath(firstRef))
	require.NoError(t, appendFile(sourcePath, "two\n"))

	second, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, second.Status)
	base, ok, err := store.CaptureBase(t.Context(), second.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	assert.Equal(t, []rawsync.ObjectRef{
		firstRef,
		{SHA256: "27dd8ed44a83ff94d557f9fd0412ed5a8cbca69ea04922d88c01184a07300a5a", Length: 4},
	}, base.Entries[0].Objects)
}

func TestCapturerFallsBackToFullObjectAfterTruncation(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\ntwo\n")
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sourcePath, []byte("x\n"), 0o600))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	require.Len(t, base.Entries[0].Objects, 1)
	assert.Equal(t, "73cb3858a687a8494ca3323053016282f3dad39d42cf62ca4e79dda2aac7d9ac", base.Entries[0].Objects[0].SHA256)
	assert.Equal(t, int64(2), base.Entries[0].Objects[0].Length)
}

func TestCapturerFallsBackToFullObjectAfterSameSizeRewrite(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sourcePath, []byte("two\n"), 0o600))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	require.Len(t, base.Entries[0].Objects, 1)
	assert.Equal(t, "27dd8ed44a83ff94d557f9fd0412ed5a8cbca69ea04922d88c01184a07300a5a", base.Entries[0].Objects[0].SHA256)
}

func TestCapturerFallsBackWhenEarlyPrefixWasRewrittenBeforeAppend(t *testing.T) {
	store, _ := openCapturerTestStore(t, 2<<20)
	initial := bytes.Repeat([]byte("a"), 128<<10)
	provider, source, sourcePath := captureFileProvider(t, string(initial))
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	file, err := os.OpenFile(sourcePath, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte("b"), 0)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, appendFile(sourcePath, "tail\n"))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	assert.Len(t, base.Entries[0].Objects, 1,
		"a prefix rewrite outside the old 64 KiB boundary must force replacement")
	assert.Equal(t, int64(len(initial)+5), base.Entries[0].Objects[0].Length)
}

func TestCapturerFallsBackWhenSamePathWasReplacedBeforeAppend(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, os.Rename(sourcePath, sourcePath+".old"))
	require.NoError(t, os.WriteFile(sourcePath, []byte("one\ntwo\n"), 0o600))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	assert.Len(t, base.Entries[0].Objects, 1)
	assert.Equal(t, int64(8), base.Entries[0].Objects[0].Length)
}

func TestCapturerReplacesWholeSourceWhenCompanionChanges(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, transcript := captureFileProvider(t, "one\n")
	indexPath := filepath.Join(filepath.Dir(filepath.Dir(transcript)), "index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, []byte("index\n"), 0o600))
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path:      "index.jsonl",
		LocalPath: indexPath,
	})
	capturer := New(store)
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(indexPath, []byte("index two\n"), 0o600))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 2)
	for _, entry := range base.Entries {
		assert.Len(t, entry.Objects, 1)
	}
}

func TestCapturerDegradesBeforeInstallingSuffixWhenMetadataDoesNotFit(t *testing.T) {
	store, _ := openCapturerTestStore(t, 3847)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, appendFile(sourcePath, "two\n"))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusDegraded, result.Status)
	base, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, first.CaptureID, base.CaptureID)
	suffixRef := rawsync.ObjectRef{
		SHA256: "27dd8ed44a83ff94d557f9fd0412ed5a8cbca69ea04922d88c01184a07300a5a",
		Length: 4,
	}
	assert.NoFileExists(t, store.ObjectPath(suffixRef))
}

func TestSuccessfulSourceDoesNotClearAnotherSourceCoverageGap(t *testing.T) {
	store, _ := openCapturerTestStore(t, 2000)
	root := t.TempDir()
	largePath := filepath.Join(root, "large.jsonl")
	smallPath := filepath.Join(root, "small.jsonl")
	require.NoError(t, os.WriteFile(largePath, bytes.Repeat([]byte("x"), 1000), 0o600))
	require.NoError(t, os.WriteFile(smallPath, []byte("x"), 0o600))
	newProvider := func(sourceKey, path string) *captureTestProvider {
		return &captureTestProvider{
			Def: parser.AgentDef{Type: parser.AgentClaude},
			Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
				Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeFiles,
				Append: parser.RawCaptureAppendOne, Snapshot: parser.RawCaptureSnapshotNone,
			}},
			plan: parser.RawCapturePlan{
				ConfiguredRoot: root, CaptureRoot: root, SourceKey: sourceKey,
				Entries: []parser.RawCaptureEntry{{
					Path: filepath.Base(path), LocalPath: path, Appendable: true,
				}},
			},
		}
	}
	largeSource := parser.SourceRef{Provider: parser.AgentClaude, Key: "large"}
	smallSource := parser.SourceRef{Provider: parser.AgentClaude, Key: "small"}

	degraded, err := New(store).Capture(
		t.Context(), newProvider("large", largePath), largeSource,
	)
	require.NoError(t, err)
	require.Equal(t, StatusDegraded, degraded.Status)
	captured, err := New(store).Capture(
		t.Context(), newProvider("small", smallPath), smallSource,
	)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, captured.Status)

	coverage, ok, err := store.Coverage(
		t.Context(), parser.AgentClaude, degraded.Source.ConfiguredRootID,
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawcheckpoint.CoverageDegraded, coverage.State)
	assert.Equal(t, "outbox_full", coverage.Reason)
}

func TestUnchangedSourcesClearOnlyTheirOwnCoverageFailures(t *testing.T) {
	const maxBytes = int64(1 << 20)
	store, _ := openCapturerTestStore(t, maxBytes)
	root := t.TempDir()
	firstPath := filepath.Join(root, "first.jsonl")
	secondPath := filepath.Join(root, "second.jsonl")
	require.NoError(t, os.WriteFile(firstPath, []byte("first\n"), 0o600))
	require.NoError(t, os.WriteFile(secondPath, []byte("second\n"), 0o600))
	newProvider := func(sourceKey, path string) *captureTestProvider {
		return &captureTestProvider{
			Def: parser.AgentDef{Type: parser.AgentClaude},
			Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
				Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeFiles,
				Append: parser.RawCaptureAppendOne, Snapshot: parser.RawCaptureSnapshotNone,
			}},
			plan: parser.RawCapturePlan{
				ConfiguredRoot: root, CaptureRoot: root, SourceKey: sourceKey,
				Entries: []parser.RawCaptureEntry{{
					Path: filepath.Base(path), LocalPath: path, Appendable: true,
				}},
			},
		}
	}
	firstProvider := newProvider("first", firstPath)
	secondProvider := newProvider("second", secondPath)
	firstSource := parser.SourceRef{Provider: parser.AgentClaude, Key: "first"}
	secondSource := parser.SourceRef{Provider: parser.AgentClaude, Key: "second"}
	first, err := New(store).Capture(t.Context(), firstProvider, firstSource)
	require.NoError(t, err)
	second, err := New(store).Capture(t.Context(), secondProvider, secondSource)
	require.NoError(t, err)
	_, err = store.ReserveSourceCapture(t.Context(), first.Source, maxBytes)
	require.ErrorIs(t, err, rawcheckpoint.ErrOutboxFull)
	_, err = store.ReserveSourceCapture(t.Context(), second.Source, maxBytes)
	require.ErrorIs(t, err, rawcheckpoint.ErrOutboxFull)

	firstRetry, err := New(store).Capture(t.Context(), firstProvider, firstSource)

	require.NoError(t, err)
	require.Equal(t, StatusUnchanged, firstRetry.Status)
	coverage, ok, err := store.Coverage(
		t.Context(), parser.AgentClaude, first.Source.ConfiguredRootID,
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawcheckpoint.CoverageDegraded, coverage.State)

	secondRetry, err := New(store).Capture(t.Context(), secondProvider, secondSource)

	require.NoError(t, err)
	require.Equal(t, StatusUnchanged, secondRetry.Status)
	coverage, ok, err = store.Coverage(
		t.Context(), parser.AgentClaude, second.Source.ConfiguredRootID,
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawcheckpoint.CoverageComplete, coverage.State)
}

func TestCapturerReservesOnlyVerifiedSuffixForAcknowledgedLargeSource(t *testing.T) {
	baseDir := t.TempDir()
	checkpointPath := filepath.Join(baseDir, "checkpoint.db")
	spoolDir := filepath.Join(baseDir, "spool")
	store, err := rawcheckpoint.OpenWithOptions(t.Context(), checkpointPath,
		rawcheckpoint.Options{SpoolDir: spoolDir, MaxOutboxBytes: 1 << 20})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider, source, sourcePath := captureFileProvider(t, strings.Repeat("x", 4096))
	first, err := New(store).Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	manifest, ok, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, ok)
	commit := rawsync.CommitResult{
		ManifestID: strings.Repeat("a", 64), Receipt: strings.Repeat("b", 64),
		Generation: 1, Created: true,
	}
	require.NoError(t, store.BindFinalizedCommit(
		t.Context(), "device-a", manifest.CaptureID, commit,
	))
	_, err = store.AcknowledgeGeneration(t.Context(), "device-a", manifest.CaptureID, commit)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	store, err = rawcheckpoint.OpenWithOptions(t.Context(), checkpointPath,
		rawcheckpoint.Options{SpoolDir: spoolDir, MaxOutboxBytes: 2049})
	require.NoError(t, err)
	require.NoError(t, appendFile(sourcePath, "y"))

	result, err := New(store).Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	assert.NotEqual(t, first.CaptureID, result.CaptureID)
	usage, err := store.OutboxUsage(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2049), usage.UsedBytes)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerRequiresFullReservationAfterAppendVerificationFallsBack(t *testing.T) {
	const maxBytes = int64(1 << 20)
	store, _ := openCapturerTestStore(t, maxBytes)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	usage, err := store.OutboxUsage(t.Context())
	require.NoError(t, err)
	const provisionalBytes = int64(1792)
	_, err = store.ReserveCapture(
		t.Context(), first.Source.ConfiguredRootID,
		maxBytes-usage.UsedBytes-provisionalBytes,
	)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sourcePath, []byte("two\n"), 0o600))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusDegraded, result.Status)
	base, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, first.CaptureID, base.CaptureID)
}

func TestCapturerDoesNotReturnDegradedStatusWithCleanupError(t *testing.T) {
	const maxBytes = int64(1 << 20)
	store, _ := openCapturerTestStore(t, maxBytes)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	usage, err := store.OutboxUsage(t.Context())
	require.NoError(t, err)
	const provisionalBytes = int64(1792)
	_, err = store.ReserveCapture(
		t.Context(), first.Source.ConfiguredRootID,
		maxBytes-usage.UsedBytes-provisionalBytes,
	)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sourcePath, []byte("two\n"), 0o600))
	cleanupErr := errors.New("injected cleanup failure")
	capturer.discardObjects = func(context.Context, []rawsync.ObjectRef) error {
		return cleanupErr
	}

	result, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, cleanupErr)
	assert.Empty(t, result)
}

func TestCapturerPreservesAndSanitizesObservationIOErrors(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.files.stat = func(path string) (os.FileInfo, error) {
		if path == sourcePath {
			return nil, &os.PathError{Op: "stat", Path: path, Err: syscall.EIO}
		}
		return os.Stat(path)
	}

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, syscall.EIO)
	require.NotErrorIs(t, err, ErrSourceChanged)
	assert.NotContains(t, err.Error(), sourcePath)
	assert.Contains(t, err.Error(), `project/session.jsonl`)
}

func TestAssessCaptureSanitizesOpenFileErrors(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	file, err := os.Open(path)
	require.NoError(t, err)
	info, err := file.Stat()
	require.NoError(t, err)
	identity := stableFileIdentity(file, info)
	require.NotEmpty(t, identity)
	require.NoError(t, file.Close())
	rootHandle, err := os.OpenRoot(root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rootHandle.Close()) })
	want := syscall.EIO
	capturer := &Capturer{files: defaultFileOperations()}
	capturer.files.openRoot = func(*os.Root, string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: path, Err: want}
	}
	observed := []observedCaptureEntry{{
		planned: parser.RawCaptureEntry{Path: "session.jsonl", Appendable: true},
		root:    rootHandle, relative: "session.jsonl", info: info, identity: identity,
	}}
	base := rawcheckpoint.CaptureBaseState{Entries: []rawcheckpoint.CapturedEntry{{
		Path: "session.jsonl", Length: info.Size(), FileIdentity: identity,
		PrefixSHA256: strings.Repeat("a", 64), Appendable: true,
	}}}

	_, err = capturer.assessCapture(t.Context(), observed, info.Size(), base, true, nil, false)

	require.ErrorIs(t, err, want)
	assert.NotContains(t, err.Error(), path)
	assert.Contains(t, err.Error(), `session.jsonl`)
}

func TestCapturerRejectsMutationDuringSuffixRead(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, appendFile(sourcePath, "two\n"))
	capturer.capturePhase = func(phase capturePhase, _ string) {
		if phase == capturePhaseAfterRead {
			require.NoError(t, appendFile(sourcePath, "three\n"))
		}
	}

	_, err = capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, ErrSourceChanged)
	base, ok, readErr := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, readErr)
	require.True(t, ok)
	assert.Equal(t, first.CaptureID, base.CaptureID)
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.ReservedBytes)
}

func TestCapturerRollsOverBeforeProspectiveObjectLimit(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.manifestLimits = rawsync.DefaultManifestLimits()
	capturer.manifestLimits.MaxObjects = 2
	_, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.NoError(t, appendFile(sourcePath, "two\n"))
	second, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	secondBase, ok, err := store.CaptureBase(t.Context(), second.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, secondBase.Entries, 1)
	assert.Len(t, secondBase.Entries[0].Objects, 2)
	require.NoError(t, appendFile(sourcePath, "three\n"))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	assert.Len(t, base.Entries[0].Objects, 1)
	assert.Equal(t, int64(14), base.Entries[0].Objects[0].Length)
}

func TestCapturerRollsOverBeforeProspectiveCanonicalLimit(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "one\n")
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	base, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	fullEntry := cloneCapturedEntry(base.Entries[0])
	fullEntry.Length = 8
	fullEntry.Objects = []rawsync.ObjectRef{placeholderObjectRef(0, 8)}
	appendEntry := cloneCapturedEntry(fullEntry)
	appendEntry.Objects = []rawsync.ObjectRef{
		base.Entries[0].Objects[0], placeholderObjectRef(1, 4),
	}
	limits := rawsync.DefaultManifestLimits()
	limits.MaxCanonicalBytes = uploadCanonicalBytes(
		t, first.Source, []rawcheckpoint.CapturedEntry{fullEntry},
	) + len(".999999999")
	require.Greater(t, uploadCanonicalBytes(t, first.Source, []rawcheckpoint.CapturedEntry{appendEntry}),
		limits.MaxCanonicalBytes,
	)
	capturer.manifestLimits = limits
	require.NoError(t, appendFile(sourcePath, "two\n"))

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	base, ok, err = store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 1)
	assert.Len(t, base.Entries[0].Objects, 1)
	assert.Equal(t, int64(8), base.Entries[0].Objects[0].Length)
}

func TestCapturerRejectsFullReplacementOutsideManifestLimits(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.manifestLimits = rawsync.DefaultManifestLimits()
	capturer.manifestLimits.MaxFileBytes = 3

	_, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, rawsync.ErrInvalid)
	_, ok, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, ok)
}

func TestCapturerRejectsOversizedCanonicalManifestWithoutFailing(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.manifestLimits = rawsync.DefaultManifestLimits()
	capturer.manifestLimits.MaxCanonicalBytes = 64
	var logged strings.Builder
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusRejected, result.Status)
	assert.Empty(t, result.CaptureID)
	require.NotEmpty(t, result.Source.SourceKey)
	assert.Contains(t, logged.String(), result.Source.SourceKey)
	assert.Contains(t, logged.String(), "manifest size measures entry metadata")
	assert.Contains(t, logged.String(), "fewer entries or shorter paths")
	assert.Contains(t, logged.String(), "canonical manifest exceeds 64 bytes")
	_, queued, readErr := store.NextGeneration(t.Context())
	require.NoError(t, readErr)
	assert.False(t, queued, "a rejected source is never queued")
	usage, readErr := store.OutboxUsage(t.Context())
	require.NoError(t, readErr)
	assert.Zero(t, usage.ReservedBytes, "the reservation is released")
}

func TestCapturerCleanupFailureOverridesRejectedManifest(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	capturer := New(store)
	capturer.manifestLimits = rawsync.DefaultManifestLimits()
	capturer.manifestLimits.MaxCanonicalBytes = 64
	wantCleanup := errors.New("cleanup failed")
	capturer.discardObjects = func(context.Context, []rawsync.ObjectRef) error {
		return wantCleanup
	}

	result, err := capturer.Capture(t.Context(), provider, source)

	require.ErrorIs(t, err, wantCleanup)
	assert.Equal(t, Result{}, result)
}

func uploadCanonicalBytes(
	t *testing.T,
	source rawcheckpoint.SourceIdentity,
	entries []rawcheckpoint.CapturedEntry,
) int {
	t.Helper()
	manifestEntries := make([]rawsync.Entry, 0, len(entries))
	for _, entry := range entries {
		manifestEntries = append(manifestEntries, rawsync.Entry{
			Path: entry.Path, Type: "file", Length: entry.Length,
			ModTimeNS: entry.ModTimeNS,
			Objects:   append([]rawsync.ObjectRef(nil), entry.Objects...),
		})
	}
	identity, err := rawsync.NewAuthIdentity(strings.Repeat(`"`, 128), strings.Repeat(`"`, 128))
	require.NoError(t, err)
	canonical, err := rawsync.ValidateAndCanonicalize(identity, rawsync.Manifest{
		SchemaVersion:         rawsync.ManifestSchemaVersion,
		Provider:              source.Provider,
		ConfiguredRootID:      source.ConfiguredRootID,
		SourceKey:             source.SourceKey,
		ExpectedParentReceipt: strings.Repeat("0", 64),
		CaptureID:             strings.Repeat("c", 32),
		CapturedAt:            time.Date(2026, 8, 25, 12, 0, 0, 999999999, time.UTC),
		Kind:                  rawsync.ManifestSnapshot,
		Entries:               manifestEntries,
	}, rawsync.DefaultManifestLimits())
	require.NoError(t, err)
	return len(canonical.CanonicalJSON)
}

func appendFile(path, content string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(content); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func TestCapturerReadsEntriesUnderSidecarRoots(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	sidecar := t.TempDir()
	sidecarIndex := filepath.Join(sidecar, "session_index.jsonl")
	require.NoError(t, os.WriteFile(sidecarIndex, []byte("{}\n"), 0o600))
	var err error
	sidecar, err = filepath.EvalSymlinks(sidecar)
	require.NoError(t, err)
	sidecarIndex, err = filepath.EvalSymlinks(sidecarIndex)
	require.NoError(t, err)
	provider.plan.SidecarRoots = []string{sidecar}
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path:      "alias-homes/1/session_index.jsonl",
		LocalPath: sidecarIndex,
	})
	capturer := New(store)

	result, err := capturer.Capture(t.Context(), provider, source)

	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, result.Status)
	queued, ok, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	paths := make([]string, 0, len(queued.Entries))
	for _, entry := range queued.Entries {
		paths = append(paths, entry.Path)
	}
	assert.ElementsMatch(t, []string{
		"project/session.jsonl", "alias-homes/1/session_index.jsonl",
	}, paths)
}

func TestCapturerRejectsSidecarEntryWithoutDeclaredRoot(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, _ := captureFileProvider(t, "one\n")
	outside := filepath.Join(t.TempDir(), "session_index.jsonl")
	require.NoError(t, os.WriteFile(outside, []byte("{}\n"), 0o600))
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{
		Path:      "alias-homes/1/session_index.jsonl",
		LocalPath: outside,
	})
	capturer := New(store)

	_, err := capturer.Capture(t.Context(), provider, source)

	require.Error(t, err)
}

func TestCapturerRejectsEscapeBetweenRootedStatAndOpen(t *testing.T) {
	store, _ := openCapturerTestStore(t, 1<<20)
	provider, source, sourcePath := captureFileProvider(t, "safe\n")
	projectDir := filepath.Dir(sourcePath)
	outsideDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, filepath.Base(sourcePath)), []byte("outside\n"), 0o600))
	capturer := New(store)
	capturer.files.openRoot = func(root *os.Root, relative string) (*os.File, error) {
		require.NoError(t, os.Rename(projectDir, projectDir+"-original"))
		if err := os.Symlink(outsideDir, projectDir); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		return root.Open(relative)
	}
	_, err := capturer.Capture(t.Context(), provider, source)
	require.ErrorIs(t, err, ErrSourceChanged)
	_, found, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	assert.False(t, found)
}

// acknowledgeNextCapture finalizes and acknowledges the oldest queued
// generation the way the upload client does after a hosted commit.
func acknowledgeNextCapture(t *testing.T, store *rawcheckpoint.Store, generation int64) {
	t.Helper()
	manifest, ok, err := store.FinalizeNextManifest(t.Context(), "device-a")
	require.NoError(t, err)
	require.True(t, ok)
	commit := rawsync.CommitResult{
		ManifestID: strings.Repeat("a", 63) + string(rune('0'+generation)),
		Receipt:    strings.Repeat("b", 63) + string(rune('0'+generation)),
		Generation: generation,
		Created:    true,
	}
	require.NoError(t, store.BindFinalizedCommit(t.Context(), "device-a", manifest.CaptureID, commit))
	_, err = store.AcknowledgeGeneration(t.Context(), "device-a", manifest.CaptureID, commit)
	require.NoError(t, err)
}

// A parent that becomes omitted, or recordable again, changes the manifest
// without changing any entry. Capture publishes that change alone, reusing the
// acknowledged objects, and the acknowledged head remembers the omission so an
// unchanged plan stays unchanged.
func TestCapturerPublishesParentOmissionChange(t *testing.T) {
	provider, source, _ := captureFileProvider(t, "one\n")
	store, _ := openCapturerTestStore(t, 1<<20)
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, first.Status)
	acknowledgeNextCapture(t, store, 1)
	before, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, before.ParentOmitted)

	provider.plan.ParentOmitted = true
	omitted, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, omitted.Status, "an omission alone must not be reported unchanged")
	queued, ok, err := store.NextGeneration(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, queued.ParentOmitted)
	require.Len(t, queued.Entries, 1)
	assert.Equal(t, before.Entries[0].Objects, queued.Entries[0].Objects)
	acknowledgeNextCapture(t, store, 2)

	acked, ok, err := store.CaptureBase(t.Context(), omitted.Source)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, acked.ParentOmitted)
	again, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, again.Status)

	provider.plan.ParentOmitted = false
	recorded, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, recorded.Status)
}

// A root alias that appears or disappears without any byte or file change
// still changes what hosted replay can resolve, so it must publish a new
// generation that reuses the acknowledged objects. A source captured for the
// first time carries its aliases in the queued generation as well. The manifest
// schema version those aliases select belongs to rawcheckpoint.
func TestCapturerPublishesAliasOnlyChangeAfterAcknowledgement(t *testing.T) {
	t.Run("first capture of a new source carries aliases", func(t *testing.T) {
		store, _ := openCapturerTestStore(t, 1<<20)
		require.NoError(t, store.SetDevice(t.Context(), "device-a"))
		provider, source, _ := captureFileProvider(t, "one\n")
		alias := filepath.Join(t.TempDir(), "sessions")
		if err := os.Symlink(provider.plan.CaptureRoot, alias); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		provider.plan.RootAliases = []string{alias}

		result, err := New(store).Capture(t.Context(), provider, source)
		require.NoError(t, err)
		assert.Equal(t, StatusCaptured, result.Status)
		generation, ok, err := store.NextGeneration(t.Context())
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, []string{alias}, generation.RootAliases)
	})

	t.Run("aliases added and removed after acknowledgement", func(t *testing.T) {
		provider, source, _ := captureFileProvider(t, "one\n")
		aliasA := filepath.Join(t.TempDir(), "a")
		aliasB := filepath.Join(t.TempDir(), "b")
		for _, alias := range []string{aliasA, aliasB} {
			if err := os.Symlink(provider.plan.CaptureRoot, alias); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}
		}
		store, _ := openCapturerTestStore(t, 1<<20)
		require.NoError(t, store.SetDevice(t.Context(), "device-a"))
		capturer := New(store)
		first, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		require.Equal(t, StatusCaptured, first.Status)
		acknowledgeNextCapture(t, store, 1)
		baseBefore, ok, err := store.CaptureBase(t.Context(), first.Source)
		require.NoError(t, err)
		require.True(t, ok)
		require.Empty(t, baseBefore.RootAliases)
		require.Len(t, baseBefore.Entries, 1)

		// Same entries and bytes, one alternate spelling added.
		provider.plan.RootAliases = []string{aliasB, aliasA}
		added, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		require.Equal(t, StatusCaptured, added.Status, "alias-only change must not be reported unchanged")
		queued, ok, err := store.NextGeneration(t.Context())
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, []string{aliasA, aliasB}, queued.RootAliases)
		require.Len(t, queued.Entries, 1)
		assert.Equal(t, baseBefore.Entries[0].Objects, queued.Entries[0].Objects)
		acknowledgeNextCapture(t, store, 2)

		// The acknowledged head now carries the aliases; plan ordering is not a change.
		acked, ok, err := store.CaptureBase(t.Context(), added.Source)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, []string{aliasA, aliasB}, acked.RootAliases)
		provider.plan.RootAliases = []string{aliasB, aliasA}
		again, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		assert.Equal(t, StatusUnchanged, again.Status)

		// Removing the last aliases publishes an empty queued base.
		provider.plan.RootAliases = nil
		removed, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		require.Equal(t, StatusCaptured, removed.Status)
		queuedBase, ok, err := store.CaptureBase(t.Context(), removed.Source)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Empty(t, queuedBase.RootAliases)
		unchangedQueued, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		assert.Equal(t, StatusUnchanged, unchangedQueued.Status)
		acknowledgeNextCapture(t, store, 3)
		final, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		assert.Equal(t, StatusUnchanged, final.Status)
	})

	// Staging "one\n" again for an alias-only change is invisible on disk: the
	// store deletes the restaged copy of an acknowledged object when the
	// generation commits. The reservation still shows it, so the outbox below
	// holds the first capture and exactly the alias-only generation's metadata,
	// with no room for the 4 object bytes on top.
	t.Run("alias-only change reserves no object bytes", func(t *testing.T) {
		provider, source, _ := captureFileProvider(t, "one\n")
		alias := filepath.Join(t.TempDir(), "sessions")
		if err := os.Symlink(provider.plan.CaptureRoot, alias); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		store, _ := openCapturerTestStore(t, rawcheckpoint.CaptureMetadataCharge(1, 1, alias))
		require.NoError(t, store.SetDevice(t.Context(), "device-a"))
		capturer := New(store)
		first, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		require.Equal(t, StatusCaptured, first.Status)
		acknowledgeNextCapture(t, store, 1)

		provider.plan.RootAliases = []string{alias}
		added, err := capturer.Capture(t.Context(), provider, source)
		require.NoError(t, err)
		assert.Equal(t, StatusCaptured, added.Status,
			"an alias-only change must fit without reserving the acknowledged object's bytes")
	})
}
