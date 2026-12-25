package artifact

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

func TestArtifactSyncTwoNodeFolderRoundTripAndReplay(t *testing.T) {
	t.Parallel()

	target := t.TempDir()
	databaseA := testDB(t)
	databaseB := testDB(t)
	repositoryA, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repositoryA.Close()) })
	repositoryB, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repositoryB.Close()) })

	originA := "laptop-a1b2c3"
	originB := "desktop-d4e5f6"
	seedSession(t, databaseA, "one", "alpha")
	total := &db.SessionUsageTotal{Source: "claude-cost-state", SubagentScope: "included", Cost: new(money.MustParseDollars("0.578755")), Models: []db.SessionUsageTotalModel{{Model: "fixture", InputTokens: 10}}}
	require.NoError(t, databaseA.ReplaceSessionUsageTotal(t.Context(), "one", total))

	published, err := SyncWithRepository(
		t.Context(),
		databaseA,
		repositoryA,
		SyncOptions{Target: target, Origin: originA},
	)
	require.NoError(t, err)
	assert.Equal(t, originA, published.Origin)
	assert.Equal(t, 1, published.ExportedSessions)
	assert.Positive(t, published.PublishedArtifacts)
	assert.False(t, published.More)

	imported, err := SyncWithRepository(
		t.Context(),
		databaseB,
		repositoryB,
		SyncOptions{Target: target, Origin: originB},
	)
	require.NoError(t, err)
	assert.Equal(t, originB, imported.Origin)
	assert.Equal(t, 1, imported.ImportedSessions)
	assert.Equal(t, 2, imported.ImportedMessages)
	assert.Positive(t, imported.ReceivedArtifacts)
	assert.False(t, imported.More)

	session, err := databaseB.GetSessionFull(t.Context(), originA+"~one")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, originA, session.Machine)
	recorded, err := databaseB.GetSessionUsageTotal(t.Context(), session.ID)
	require.NoError(t, err)
	assert.Equal(t, total, recorded)
	messages, err := databaseB.GetMessages(
		t.Context(),
		originA+"~one",
		0,
		10,
		true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "world", messages[1].Content)
	journalSequenceBeforeReplay := readTestFolderJournalSequence(t, target)

	replay, err := SyncWithRepository(
		t.Context(),
		databaseB,
		repositoryB,
		SyncOptions{Target: target, Origin: originB},
	)
	require.NoError(t, err)
	assert.Zero(t, replay.ImportedSessions)
	assert.Zero(t, replay.ImportedMessages)
	assert.False(t, replay.More)
	assert.Equal(t,
		journalSequenceBeforeReplay,
		readTestFolderJournalSequence(t, target),
		"an unchanged authoritative head must not replay its closure",
	)

	require.NoError(t, databaseA.ReplaceSessionMessages(t.Context(), "one", []db.Message{
		{
			SessionID: "one", Ordinal: 0, Role: "user",
			Content: "updated prompt", ContentLength: 14,
		},
		{
			SessionID: "one", Ordinal: 1, Role: "assistant",
			Content: "updated response", ContentLength: 16,
		},
	}))
	updatedPublish, err := SyncWithRepository(
		t.Context(),
		databaseA,
		repositoryA,
		SyncOptions{Target: target, Origin: originA},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, updatedPublish.ExportedSessions)
	updatedImport, err := SyncWithRepository(
		t.Context(),
		databaseB,
		repositoryB,
		SyncOptions{Target: target, Origin: originB},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, updatedImport.ImportedSessions)
	updatedMessages, err := databaseB.GetMessages(
		t.Context(),
		originA+"~one",
		0,
		10,
		true,
	)
	require.NoError(t, err)
	require.Len(t, updatedMessages, 2)
	assert.Equal(t, "updated response", updatedMessages[1].Content)
}

func TestArtifactSyncFullRepairRejournalsMissingObjectForAdvancedPeer(
	t *testing.T,
) {
	t.Parallel()

	target := t.TempDir()
	databaseA := testDB(t)
	databaseB := testDB(t)
	repositoryA, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repositoryA.Close()) })
	repositoryB, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repositoryB.Close()) })
	originA := "laptop-a1b2c3"
	originB := "desktop-d4e5f6"
	seedSession(t, databaseA, "one", "alpha")
	opts := SyncOptions{Target: target, Origin: originA}

	initial, err := SyncWithRepository(t.Context(), databaseA, repositoryA, opts)
	require.NoError(t, err)
	assert.Positive(t, initial.PublishedArtifacts)
	segmentPaths, err := filepath.Glob(filepath.Join(
		target,
		originA,
		string(KindSegments),
		"*"+segmentExtension,
	))
	require.NoError(t, err)
	require.Len(t, segmentPaths, 1)
	segmentPath := segmentPaths[0]
	require.NoError(t, os.WriteFile(segmentPath, []byte("not zstd"), 0o600))

	advanced, err := SyncWithRepository(
		t.Context(),
		databaseB,
		repositoryB,
		SyncOptions{Target: target, Origin: originB},
	)
	require.NoError(t, err)
	assert.Zero(t, advanced.ImportedSessions)
	assert.NoFileExists(t, segmentPath)
	journalSequence := readTestFolderJournalSequence(t, target)

	noOp, err := SyncWithRepository(t.Context(), databaseA, repositoryA, opts)
	require.NoError(t, err)
	assert.Zero(t, noOp.PublishedArtifacts)
	assert.NoFileExists(t, segmentPath)

	opts.Full = true
	repaired, err := SyncWithRepository(t.Context(), databaseA, repositoryA, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, repaired.PublishedArtifacts)
	assert.FileExists(t, segmentPath)
	assert.Equal(t, journalSequence+1, readTestFolderJournalSequence(t, target))

	imported, err := SyncWithRepository(
		t.Context(),
		databaseB,
		repositoryB,
		SyncOptions{Target: target, Origin: originB},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, imported.ImportedSessions)
	assert.Equal(t, 2, imported.ImportedMessages)
}

func readTestFolderJournalSequence(t *testing.T, target string) int64 {
	t.Helper()

	root, err := os.OpenRoot(filepath.Join(target, folderJournalDirectory))
	require.NoError(t, err)
	head, err := readFolderJournalHead(root)
	require.NoError(t, err)
	require.NoError(t, root.Close())
	return head.Sequence
}

func TestArtifactSyncDoesNotIngestOrRepublishSpoofedLocalOrigin(
	t *testing.T,
) {
	t.Parallel()

	targetA := t.TempDir()
	transportA, err := OpenFolderTransport(targetA, FolderTransportOptions{})
	require.NoError(t, err)
	require.NoError(t, transportA.Close())

	localOrigin := "local-d4e5f6"
	spoofedBody := []byte("{\"content\":\"spoofed local session\"}\n")
	spoofedRef := testContentRef(
		t,
		localOrigin,
		KindSegments,
		spoofedBody,
		".ndjson",
	)
	writeFolderWire(t, targetA, spoofedRef, spoofedBody)

	database := testDB(t)
	repository, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repository.Close()) })
	opts := SyncOptions{Origin: localOrigin}

	opts.Target = targetA
	_, err = SyncWithRepository(t.Context(), database, repository, opts)
	require.NoError(t, err)
	_, err = repository.Content().Stat(t.Context(), spoofedRef)
	require.ErrorIs(t, err, ErrArtifactNotFound)

	targetB := t.TempDir()
	opts.Target = targetB
	_, err = SyncWithRepository(t.Context(), database, repository, opts)
	require.NoError(t, err)

	spoofedWire, err := ToWireRef(spoofedRef)
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(
		targetB,
		spoofedWire.Origin,
		string(spoofedWire.Kind),
		spoofedWire.Name,
	))
}

func TestArtifactSyncDoesNotPublishUnrecordedLocalOriginObjects(t *testing.T) {
	t.Parallel()

	origin := "local-a1b2c3"
	database := testDB(t)
	seedSession(t, database, "owned", "alpha")
	repository, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repository.Close()) })

	unrecordedBody := []byte("{\"content\":\"unrecorded local object\"}\n")
	unrecordedRef := testContentRef(
		t,
		origin,
		KindSegments,
		unrecordedBody,
		".ndjson",
	)
	createTestStoreArtifact(
		t,
		repository.Content(),
		unrecordedRef,
		unrecordedBody,
	)

	target := t.TempDir()
	result, err := SyncWithRepository(
		t.Context(),
		database,
		repository,
		SyncOptions{Target: target, Origin: origin},
	)

	require.NoError(t, err)
	assert.Equal(t, 1, result.ExportedSessions)
	assert.Positive(t, result.PublishedArtifacts)
	unrecordedWire, err := ToWireRef(unrecordedRef)
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(
		target,
		unrecordedWire.Origin,
		string(unrecordedWire.Kind),
		unrecordedWire.Name,
	))
}

func TestArtifactSyncValidatesBeforeCreatingOwnedStorage(t *testing.T) {
	t.Parallel()

	t.Run("missing target", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		_, err := Sync(
			t.Context(),
			testDB(t),
			SyncOptions{DataDir: dataDir, Origin: "local-a1b2c3"},
		)
		require.ErrorIs(t, err, ErrArtifactInvalid)
		assert.NoDirExists(t, filepath.Join(dataDir, repositoryDirectory))
	})

	t.Run("invalid origin", func(t *testing.T) {
		t.Parallel()

		target := filepath.Join(t.TempDir(), "target")
		repository, err := OpenRepository(t.Context(), t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, repository.Close()) })

		_, err = SyncWithRepository(
			t.Context(),
			testDB(t),
			repository,
			SyncOptions{Target: target, Origin: "BAD"},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid artifact origin")
		assert.NoDirExists(t, target)
	})
}

func TestArtifactSyncQuarantinesInvalidCheckpointInFolderAndDocbank(
	t *testing.T,
) {
	t.Parallel()

	target := t.TempDir()
	transport, err := OpenFolderTransport(target, FolderTransportOptions{})
	require.NoError(t, err)
	require.NoError(t, transport.Close())

	origin := "peer-a1b2c3"
	ref, err := NewRef(origin, KindCheckpoints, "cp-0000000001.json")
	require.NoError(t, err)
	writeFolderWire(t, target, ref, []byte(`{"v":1}`))
	wire, err := ToWireRef(ref)
	require.NoError(t, err)
	wirePath := filepath.Join(target, origin, string(KindCheckpoints), wire.Name)

	database := testDB(t)
	repository, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repository.Close()) })
	result, err := SyncWithRepository(
		t.Context(),
		database,
		repository,
		SyncOptions{Target: target, Origin: "local-d4e5f6"},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Quarantined)
	assert.NoFileExists(t, wirePath)
	quarantined, err := filepath.Glob(wirePath + folderCorruptSeparator + "*")
	require.NoError(t, err)
	require.Len(t, quarantined, 1)
	_, err = repository.Content().Stat(t.Context(), ref)
	assert.ErrorIs(t, err, ErrArtifactNotFound)
}

func TestArtifactSyncCountsTransportQuarantine(t *testing.T) {
	t.Parallel()

	target := t.TempDir()
	transport, err := OpenFolderTransport(target, FolderTransportOptions{})
	require.NoError(t, err)
	require.NoError(t, transport.Close())

	origin := "peer-a1b2c3"
	body := []byte(`{"v":2}`)
	ref := testContentRef(t, origin, KindManifests, body, ".json")
	wire, err := ToWireRef(ref)
	require.NoError(t, err)
	wireDirectory := filepath.Join(target, origin, string(KindManifests))
	require.NoError(t, os.MkdirAll(wireDirectory, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(wireDirectory, wire.Name),
		[]byte("not zstd"),
		0o600,
	))
	appendFolderJournalTestEntry(t, target, Entry{
		Ref: ref, Identity: identityForBytes(t, body),
	})

	repository, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repository.Close()) })
	result, err := SyncWithRepository(
		t.Context(),
		testDB(t),
		repository,
		SyncOptions{Target: target, Origin: "local-d4e5f6"},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Quarantined)
}

func TestCoordinatedQuarantineDropsStaleLocalAfterRemoteReplacement(
	t *testing.T,
) {
	t.Parallel()

	repository, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repository.Close()) })
	ref, err := NewRef(
		"peer-a1b2c3",
		KindCheckpoints,
		"cp-0000000001.json",
	)
	require.NoError(t, err)
	body := []byte(`{"v":1}`)
	_, err = repository.Content().Create(
		t.Context(),
		ref,
		identityForBytes(t, body),
		canonicalArtifactMediaType(ref.Kind),
		bytes.NewReader(body),
	)
	require.NoError(t, err)
	store := &coordinatedTransportStore{
		ArtifactStore: repository.Content(),
		quarantine:    replacementQuarantineTransport{},
	}

	err = store.Quarantine(t.Context(), ref, "invalid checkpoint")

	require.NoError(t, err)
	_, err = repository.Content().Stat(t.Context(), ref)
	assert.ErrorIs(t, err, ErrArtifactNotFound)
}

type replacementQuarantineTransport struct{}

func (replacementQuarantineTransport) Prepare(
	context.Context,
	ArtifactStore,
) error {
	return nil
}

func (replacementQuarantineTransport) Exchange(
	context.Context,
	ArtifactStore,
	string,
) (ExchangeResult, error) {
	return ExchangeResult{}, nil
}

func (replacementQuarantineTransport) Close() error {
	return nil
}

func (replacementQuarantineTransport) QuarantineTransportArtifact(
	context.Context,
	Ref,
	Identity,
) error {
	return ErrArtifactConflict
}

func TestDrainArtifactSyncExportsReturnsMoreAtRoundBudget(t *testing.T) {
	t.Parallel()

	database := testDB(t)
	origin := "local-a1b2c3"
	require.NoError(t, AdoptOrigin(t.Context(), database, origin))
	for index := range artifactExportBatchSize + 1 {
		seedSession(t, database, fmt.Sprintf("session-%03d", index), "alpha")
	}
	store := newTestArtifactStore(t)

	result, more, err := drainArtifactSyncExportsWithRounds(
		t.Context(),
		database,
		store,
		origin,
		false,
		1,
	)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, artifactExportBatchSize, result.ExportedSessions)
	pending, err := database.CountPendingArtifactExports(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, pending)
}

func TestDrainArtifactSyncFullExportReturnsMoreWhenQueueDoesNotSettle(
	t *testing.T,
) {
	// Serial: this exercises the full drain cap through real SQLite and
	// Docbank writes under a fixed deadline. The race job runs other packages
	// concurrently, so leave enough headroom for cross-package I/O contention
	// while retaining a guard against a stuck drain.

	database := testExportDB(t)
	seedSession(t, database, "sess-1", "alpha")
	store := newTestArtifactStore(t)
	concurrent := &reEnqueueOnBoundaryStore{DB: database}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	result, more, err := drainArtifactSyncExportsWithRounds(
		ctx,
		concurrent,
		store,
		contractOrigin,
		true,
		1,
	)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Positive(t, result.ExportedSessions)
	assert.Positive(t, concurrent.round)
}

type repeatingImportFinalizer struct {
	calls int
}

func (f *repeatingImportFinalizer) Finalize(context.Context) (ImportResult, error) {
	f.calls++
	return ImportResult{Sessions: 1, Messages: 2, More: true}, nil
}

func TestDrainArtifactSyncImportsReturnsMoreAtRoundBudget(t *testing.T) {
	t.Parallel()

	finalizer := &repeatingImportFinalizer{}
	var result SyncResult

	more, err := drainArtifactSyncImportsWithRounds(
		t.Context(),
		finalizer,
		&result,
		3,
	)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, 3, finalizer.calls)
	assert.Equal(t, 3, result.ImportedSessions)
	assert.Equal(t, 6, result.ImportedMessages)
}

func TestArchiveOnlyRefusesArtifactExchange(t *testing.T) {
	database := testDB(t)
	seedSession(t, database, "archived", "project")
	require.NoError(t, database.EnableArchiveOnly(t.Context()))
	target := t.TempDir()
	dataDir := t.TempDir()
	_, err := Sync(t.Context(), database, SyncOptions{DataDir: dataDir, Target: target})
	require.ErrorIs(t, err, db.ErrArchiveOnly)
	assert.NoDirExists(t, filepath.Join(dataDir, "artifacts"))
	repository, err := OpenRepository(t.Context(), dataDir)
	require.NoError(t, err)
	defer repository.Close()
	_, err = SyncWithRepository(t.Context(), database, repository, SyncOptions{Target: target})
	require.ErrorIs(t, err, db.ErrArchiveOnly)
	entries, err := os.ReadDir(target)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestArtifactSyncPreservesPromptDialogue(t *testing.T) {
	target := t.TempDir()
	source, destination := testDB(t), testDB(t)
	repoA, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repoA.Close()) })
	repoB, err := OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repoB.Close()) })
	seedSession(t, source, "one", "alpha", func(s *db.Session) { s.MessageCount = 3; s.UserMessageCount = 3 })
	require.NoError(t, source.ReplaceSessionMessages(t.Context(), "one", []db.Message{
		{SessionID: "one", Ordinal: 0, Role: "user", Content: "https://github.com/o/r/pull/1", ContentLength: 29},
		{SessionID: "one", Ordinal: 1, Role: "user", Content: "https://github.com/o/r/pull/2", DialogueText: new(""), ContentLength: 29},
		{SessionID: "one", Ordinal: 2, Role: "user", Content: "https://github.com/o/r/pull/3 https://github.com/o/r/pull/4", DialogueText: new("https://github.com/o/r/pull/3"), ContentLength: 59},
	}))
	_, err = SyncWithRepository(t.Context(), source, repoA, SyncOptions{Target: target, Origin: "laptop-a1b2c3"})
	require.NoError(t, err)
	_, err = SyncWithRepository(t.Context(), destination, repoB, SyncOptions{Target: target, Origin: "desktop-d4e5f6"})
	require.NoError(t, err)
	got, err := destination.GetMessages(t.Context(), "laptop-a1b2c3~one", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Nil(t, got[0].DialogueText)
	assert.Equal(t, new(""), got[1].DialogueText)
	assert.Equal(t, new("https://github.com/o/r/pull/3"), got[2].DialogueText)
}

func TestDrainArtifactSyncImportsReportsWritesBeforeCancellation(t *testing.T) {
	source := testExportDB(t)
	seedSession(t, source, "one", "project")
	store := newTestArtifactStore(t)
	_, err := ExportToStore(t.Context(), source, store, ExportOptions{Origin: contractOrigin, Full: true})
	require.NoError(t, err)
	destination := testDB(t)
	coordinator := NewStoreImportCoordinator(destination, store, importLocalOrigin)
	recordAllImportEntries(t, coordinator, store, contractOrigin)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	coordinator.hooks = &importCoordinatorHooks{afterSessionWrite: func() error {
		cancel()
		return ctx.Err()
	}}
	var result SyncResult
	_, err = drainArtifactSyncImportsWithRounds(ctx, coordinator, &result, 1)
	require.ErrorIs(t, err, context.Canceled)
	session, err := destination.GetSessionFull(t.Context(), contractOrigin+"~one")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 1, result.ImportedSessions)
	assert.Equal(t, 2, result.ImportedMessages)
}
