package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCompactStagedReplacementReclaimsFreePages(t *testing.T) {
	database := testDB(t)
	const payload = "0123456789abcdef0123456789abcdef"
	const rows = 256
	const repeats = 4096
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `CREATE TABLE compact_test_payload (value TEXT NOT NULL)`); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(t.Context(), `INSERT INTO compact_test_payload(value) VALUES (?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		value := strings.Repeat(payload, repeats)
		for range rows {
			if _, err := stmt.ExecContext(t.Context(), value); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM compact_test_payload`)
		return err
	}))

	before, err := database.EstimateCompact(t.Context())
	require.NoError(t, err)
	require.Positive(t, before.FreeListBytes)

	result, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.Positive(t, result.ReclaimedBytes)
	require.Less(t, result.After.DatabaseBytes, result.Before.DatabaseBytes)
	require.Zero(t, result.After.FreeListCount)
	require.Empty(t, result.BackupPath)

	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM compact_test_payload`,
	).Scan(&count))
	require.Zero(t, count)
	_, err = os.Stat(compactManifestPath(database.Path()))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCompactEstimateIncludesWALAndStagingRequirement(t *testing.T) {
	database := testDB(t)
	estimate, err := database.EstimateCompact(t.Context())
	require.NoError(t, err)
	require.Positive(t, estimate.DatabaseBytes)
	require.GreaterOrEqual(t, estimate.TotalBytes, estimate.DatabaseBytes)
	require.GreaterOrEqual(t, estimate.StagingRequiredBytes,
		estimate.DatabaseBytes+estimate.WALBytes+
			2*estimate.EstimatedDatabaseBytes)
}

func TestCompactSpaceRequirementsIncludeInstallingCopy(t *testing.T) {
	const (
		backupBytes    = int64(4 << 30)
		compactedBytes = int64(2 << 30)
	)
	requirements := compactSpaceRequirementsForSizes(
		backupBytes, compactedBytes,
	)
	sharedBase := compactByteSum(backupBytes, compactedBytes, compactedBytes)
	stagingBase := compactByteSum(backupBytes, compactedBytes)
	require.Equal(t, compactByteSum(sharedBase, compactSafetyBytes(sharedBase)),
		requirements.SharedFilesystemBytes,
	)
	require.Equal(t, compactByteSum(stagingBase, compactSafetyBytes(stagingBase)),
		requirements.StagingFilesystemBytes,
	)
	require.Equal(t, compactByteSum(compactedBytes, compactSafetyBytes(compactedBytes)),
		requirements.DatabaseFilesystemBytes,
	)
}

func TestCompactCloseFailureReopensUnchangedArchive(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			CREATE TABLE compact_close_failure (value INTEGER NOT NULL);
			INSERT INTO compact_close_failure(value) VALUES (1), (2), (3);
		`)
		return err
	}))
	require.NoError(t, database.CheckpointWALTruncateWithRetry(
		t.Context(),
	))

	rows, err := database.rawReader().QueryContext(t.Context(),
		`SELECT value FROM compact_close_failure ORDER BY value`,
	)
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	require.NoError(t, rows.Err())

	restoreTimeout := SetCloseDrainTimeoutForTest(20 * time.Millisecond)
	defer restoreTimeout()
	staging := t.TempDir()
	_, err = database.Compact(t.Context(), CompactOptions{
		StagingDir: staging,
	})
	require.ErrorContains(t, err, "database file is not safe to replace")

	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM compact_close_failure`,
	).Scan(&count))
	require.Equal(t, 3, count)
	// Service is fully restored: the write barrier is down again.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO compact_close_failure(value) VALUES (4)`)
		return err
	}))
	require.NoFileExists(t, database.Path()+".installing")
	require.NoFileExists(t, compactManifestPath(database.Path()))
	entries, readErr := os.ReadDir(staging)
	require.NoError(t, readErr)
	require.Empty(t, entries)
}

func TestCompactKeepsBarrierWhenAbortLeavesManifest(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			CREATE TABLE compact_manifest_probe (value INTEGER NOT NULL);
			INSERT INTO compact_manifest_probe(value) VALUES (1);
		`)
		return err
	}))
	// Truncate the WAL first so the build's checkpoint succeeds despite the
	// held reader below; the reader then makes the swap's connection drain
	// time out after the prepared manifest is already durable, routing into
	// the abort path.
	require.NoError(t, database.CheckpointWALTruncateWithRetry(
		t.Context(),
	))
	rows, err := database.rawReader().QueryContext(t.Context(),
		`SELECT value FROM compact_manifest_probe`,
	)
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	require.NoError(t, rows.Err())
	restoreTimeout := SetCloseDrainTimeoutForTest(20 * time.Millisecond)
	defer restoreTimeout()

	injected := errors.New("injected manifest removal failure")
	prevRemove := removeCompactManifest
	removeCompactManifest = func(string) error { return injected }
	defer func() { removeCompactManifest = prevRemove }()

	_, err = database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.ErrorIs(t, err, injected)
	require.ErrorContains(t, err, "writes stay barred")
	require.FileExists(t, compactManifestPath(database.Path()))

	writeErr := database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO compact_manifest_probe(value) VALUES (2)`)
		return err
	})
	require.ErrorIs(t, writeErr, ErrWriterClosed,
		"a surviving prepared manifest must keep writes barred: startup "+
			"recovery is allowed to discard anything written past it")

	// Reads keep serving the unchanged archive while the barrier holds.
	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM compact_manifest_probe`,
	).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, removeIfExists(compactManifestPath(database.Path())))
}

func TestCompactKeepBackupRetainsOnlyOriginal(t *testing.T) {
	database := testDB(t)
	staging := t.TempDir()
	result, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: staging,
		KeepBackup: true,
	})
	require.NoError(t, err)
	require.FileExists(t, result.BackupPath)
	require.NotContains(t, result.BackupPath, compactCandidateName)
	require.NoFileExists(t, filepath.Join(filepath.Dir(result.BackupPath), compactCandidateName))
	require.NoFileExists(t, database.Path()+".installing")
	require.NoFileExists(t, compactManifestPath(database.Path()))
}

func TestCompactBarsWritesDuringBuildAndRestoresThem(t *testing.T) {
	database := testDB(t)
	ctx := t.Context()
	var duringErr, rawErr error
	compactTestHookDuringBuild = func() {
		duringErr = database.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `CREATE TABLE compact_barrier_probe (x INTEGER)`)
			return err
		})
		// A raw writer path that never takes db.mu must hit the same barrier.
		rawErr = database.UpsertProviderStatHash(ctx, parser.AgentCodex, "probe.jsonl", 1)
	}
	defer func() { compactTestHookDuringBuild = nil }()

	_, err := database.Compact(ctx, CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.ErrorIs(t, duringErr, ErrWriterClosed,
		"a write during the staged build must fail fast, not park or succeed")
	require.ErrorIs(t, rawErr, ErrWriterClosed,
		"raw writer paths without db.mu must honor the compact barrier")
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE compact_barrier_probe (x INTEGER)`)
		return err
	}), "writes must flow again after the compaction commits")
	require.NoError(t, database.UpsertProviderStatHash(ctx, parser.AgentCodex, "probe.jsonl", 1),
		"raw writer paths must flow again after the compaction commits")
}

func TestCompactBarsRawWritesBetweenInstallAndCommit(t *testing.T) {
	database := testDB(t)
	// After the swap the pools are reopened on the installed candidate but
	// the compaction has not committed; a write landing here would be lost
	// by a rollback, so the barrier must hold even with a live writer pool.
	var rawErr error
	compactTestHookAfterInstall = func() {
		rawErr = database.UpsertProviderStatHash(
			t.Context(), parser.AgentCodex, "probe.jsonl", 1)
	}
	defer func() { compactTestHookAfterInstall = nil }()

	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.ErrorIs(t, rawErr, ErrWriterClosed,
		"raw writes must stay barred between install and commit")
}

func TestCompactKeepsGitCacheReadOnlyBetweenInstallAndCommit(t *testing.T) {
	skipIfNoGit(t)
	database := testDB(t)
	repo := statsOutcomeRepo(t)
	insertSessionFixture(t, database, sessionFixture{
		id: "compact-git-cache", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: repo,
	})

	var stats *SessionStats
	var statsErr error
	compactTestHookAfterInstall = func() {
		require.True(t, database.WriterClosed(),
			"the compaction barrier must remain active before commit")
		require.NotNil(t, database.rawWriter(),
			"the installed archive must already have a reopened writer pool")
		stats, statsErr = database.GetSessionStats(t.Context(), StatsFilter{
			Since: "28d", IncludeGitOutcomes: true,
		})
	}
	defer func() { compactTestHookAfterInstall = nil }()

	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.NoError(t, statsErr, "compute outcome stats before compact commit")
	require.NotNil(t, stats, "session stats")
	require.NotNil(t, stats.OutcomeStats, "outcome stats")
	assert.Equal(t, 3, stats.OutcomeStats.Commits, "Commits")

	var cacheRows int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM git_cache`,
	).Scan(&cacheRows))
	assert.Zero(t, cacheRows,
		"git cache misses must not write until the compact commit point")
}

func TestCompactConcurrentAttemptReturnsBusy(t *testing.T) {
	database := testDB(t)
	secondStaging := t.TempDir()
	var secondErr error
	compactTestHookDuringBuild = func() {
		_, secondErr = database.Compact(t.Context(), CompactOptions{
			StagingDir: secondStaging,
		})
	}
	defer func() { compactTestHookDuringBuild = nil }()

	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err, "the first compaction must complete")
	require.ErrorIs(t, secondErr, ErrCompactInProgress,
		"a concurrent compaction must fail fast, not share staging paths")
}

func TestCompactSurvivesCallerCancelAfterInstall(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			CREATE TABLE compact_cancel_probe (value INTEGER NOT NULL);
			INSERT INTO compact_cancel_probe(value) VALUES (7);
		`)
		return err
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	compactTestHookAfterInstall = func() { cancel() }
	defer func() { compactTestHookAfterInstall = nil }()

	result, err := database.Compact(ctx, CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err,
		"cancellation after the swap must not roll back a good compaction")
	require.Positive(t, result.After.DatabaseBytes)

	var value int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT value FROM compact_cancel_probe`,
	).Scan(&value))
	require.Equal(t, 7, value)
	require.NoFileExists(t, compactManifestPath(database.Path()))
}

func TestCompactRollbackHoldsReadsUntilOriginalReopens(t *testing.T) {
	database := testDB(t)
	insertSession(t, database, "s1", "proj")

	type readResult struct {
		session *Session
		err     error
	}
	readDone := make(chan readResult, 1)
	pausedReadReturned := make(chan bool, 1)
	compactTestHookAfterInstall = func() {
		// An open read transaction keeps a reader connection leased, so the
		// rollback's close blocks in its drain until it is released.
		held, err := database.getReader().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			readDone <- readResult{err: fmt.Errorf("hold reader connection: %w", err)}
			return
		}
		// A non-empty directory at the manifest's temporary path makes the
		// commit record fail, forcing the rollback.
		blocker := compactManifestPath(database.Path()) + ".tmp"
		if err := os.MkdirAll(filepath.Join(blocker, "child"), 0o700); err != nil {
			_ = held.Rollback()
			readDone <- readResult{err: fmt.Errorf("block manifest write: %w", err)}
			return
		}
		go func() {
			defer func() { _ = held.Rollback() }()
			closedPool := database.rawReader()
			if !assert.Eventually(t, func() bool {
				return closedPool.PingContext(t.Context()) != nil
			}, 10*time.Second, time.Millisecond, "rollback never closed the reader pool") {
				pausedReadReturned <- true
				return
			}
			go func() {
				s, err := database.GetSession(t.Context(), "s1")
				readDone <- readResult{session: s, err: err}
			}()
			select {
			case res := <-readDone:
				readDone <- res
				pausedReadReturned <- true
			case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the read must stay paused while the rollback drain waits on the leased connection
				pausedReadReturned <- false
			}
		}()
	}
	defer func() { compactTestHookAfterInstall = nil }()

	_, err := database.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir()})
	require.ErrorContains(t, err, "record committed archive compaction")

	select {
	case returned := <-pausedReadReturned:
		assert.False(t, returned, "a read during rollback must wait for the reopened archive")
	case <-time.After(10 * time.Second):
		require.Fail(t, "rollback never closed the reader pool")
	}
	select {
	case res := <-readDone:
		require.NoError(t, res.err, "read during rollback")
		require.NotNil(t, res.session)
		assert.Equal(t, "s1", res.session.ID)
	case <-time.After(10 * time.Second):
		require.Fail(t, "paused read did not wake after the rollback reopened the archive")
	}
}

func TestCompactRestartsUsageCacheBackfill(t *testing.T) {
	database := testDB(t)
	started := make(chan struct{}, 4)
	database.SetUsageCacheBackfillStarted(func() { started <- struct{}{} })
	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		require.Fail(t, "initial backfill pass did not start")
	}
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))

	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		require.Fail(t, "compaction did not restart the usage cache backfill")
	}
}

func TestCompactRefusedWhileWriterBarrierHeld(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.CloseWriter())
	defer func() { require.NoError(t, database.ReopenWriter()) }()

	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.ErrorIs(t, err, ErrWriterClosed)
	require.True(t, database.WriterClosed(),
		"a refused compaction must leave the outer barrier owner intact")
}

func TestCompactPreservesRecallFTSSearchable(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "s1", "agentsview", func(s *Session) {
		s.Agent = "codex"
	})
	// Free low rowids before compacting, the scenario in which VACUUM INTO
	// would renumber the survivor's rowid if it renumbered at all (see
	// TestVacuumPreservesRecallEntriesFTSSearchable for the in-place twin).
	bodies := []string{
		"alpha aardvark", "beta barnacle", "gamma heliotrope overflow",
	}
	for i, body := range bodies {
		_, err := d.InsertRecallEntry(ctx, RecallEntry{
			ID: fmt.Sprintf("m%d", i+1), Type: "fact", Scope: "project",
			Status: "accepted", Title: "t", Body: body,
			Project: "agentsview", Agent: "codex", SourceSessionID: "s1",
		})
		require.NoError(t, err, "insert recall")
	}
	_, err := d.getWriter().Exec(ctx,
		`DELETE FROM recall_entries WHERE id IN ('m1', 'm2')`,
	)
	require.NoError(t, err, "delete earlier entries")

	q := RecallQuery{Text: "heliotrope"}
	terms := recallQueryTerms(q.Text)
	pre, err := d.listRecallFTSCandidates(ctx, q, terms)
	require.NoError(t, err, "fts5 search before compact")
	require.Len(t, pre, 1, "fts join finds survivor before compact")

	_, err = d.Compact(ctx, CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err, "compact")

	post, err := d.listRecallFTSCandidates(ctx, q, terms)
	require.NoError(t, err, "fts5 search after compact")
	require.Len(t, post, 1, "fts join still finds survivor after compact")
	assert.Equal(t, "m3", post[0].ID)
}

func TestRecoverCompactCommittedManifestPreservesLaterWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d := testDBAtPath(t, path, "archive")
	ctx := t.Context()
	require.NoError(t, d.CheckpointWALTruncateWithRetry(ctx))

	opDir := filepath.Join(dir, compactStagingName, "agentsview-compact-crashed")
	require.NoError(t, os.MkdirAll(opDir, 0o755))
	backupPath := filepath.Join(opDir, compactBackupName)
	backupHash, backupBytes, err := copyFileSHA256(ctx, path, backupPath)
	require.NoError(t, err, "snapshot pre-compaction backup")

	// A write that landed after the commit record but before cleanup
	// finished. Recovery must never take it away.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TABLE compact_committed_probe (value INTEGER NOT NULL);
			INSERT INTO compact_committed_probe(value) VALUES (42);
		`)
		return err
	}))
	require.NoError(t, d.Close())

	// The stale DatabasePath simulates a data directory that was moved after
	// the crash; the base name still identifies the manifest as this
	// archive's.
	require.NoError(t, writeCompactManifest(compactManifestPath(path), compactManifest{
		Version:                compactManifestVersion,
		Phase:                  compactPhaseCommitted,
		DatabasePath:           "/moved/away/test.db",
		OriginalBackupPath:     backupPath,
		CompactedPath:          filepath.Join(opDir, compactCandidateName),
		InstallingPath:         "/moved/away/test.db.installing",
		OriginalSHA256:         backupHash,
		OriginalBytes:          backupBytes,
		CompactedSHA256:        backupHash,
		ExpectedCompactedBytes: backupBytes,
	}))

	require.NoError(t, RecoverCompactManifest(path))
	require.NoFileExists(t, compactManifestPath(path))
	require.NoDirExists(t, opDir, "committed recovery removes the operation directory")

	reopened, err := OpenReadOnly(ctx, path)
	require.NoError(t, err, "reopen recovered archive")
	defer reopened.Close()
	var value int
	require.NoError(t, reopened.Reader().QueryRow(ctx,
		`SELECT value FROM compact_committed_probe`,
	).Scan(&value))
	require.Equal(t, 42, value,
		"a row written after the commit point must survive recovery")
}

func TestRecoverCompactPreparedManifestKeepsVerifiedArchive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d := testDBAtPath(t, path, "archive")
	ctx := t.Context()
	require.NoError(t, d.CheckpointWALTruncateWithRetry(ctx))

	opDir := filepath.Join(dir, compactStagingName, "agentsview-compact-crashed")
	require.NoError(t, os.MkdirAll(opDir, 0o755))
	backupPath := filepath.Join(opDir, compactBackupName)
	backupHash, backupBytes, err := copyFileSHA256(ctx, path, backupPath)
	require.NoError(t, err, "snapshot older backup")

	// Advance the archive past the backup so a wrong restore is detectable,
	// then record its verification as the manifest's expectation.
	insertSession(t, d, "s1", "agentsview")
	require.NoError(t, d.CheckpointWALTruncateWithRetry(ctx))
	verification, err := d.captureVerification(ctx)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	archiveHashBefore, archiveBytes, err := sha256File(path)
	require.NoError(t, err)

	// The recorded candidate hash matches nothing on disk: the crash happened
	// after the reopen already rewrote the installed file's header. Content
	// verification, not the hash, must decide.
	staleHash := sha256.Sum256([]byte("candidate before header rewrite"))
	require.NoError(t, writeCompactManifest(compactManifestPath(path), compactManifest{
		Version:                compactManifestVersion,
		Phase:                  compactPhasePrepared,
		DatabasePath:           path,
		OriginalBackupPath:     backupPath,
		CompactedPath:          filepath.Join(opDir, compactCandidateName),
		InstallingPath:         path + ".installing",
		OriginalSHA256:         backupHash,
		OriginalBytes:          backupBytes,
		CompactedSHA256:        hex.EncodeToString(staleHash[:]),
		ExpectedCompactedBytes: archiveBytes,
		ExpectedUserVersion:    verification.UserVersion,
		ExpectedSchemaHash:     verification.SchemaHash,
		ExpectedCounts:         verification.Counts,
	}))

	require.NoError(t, RecoverCompactManifest(path))
	archiveHashAfter, _, err := sha256File(path)
	require.NoError(t, err)
	require.Equal(t, archiveHashBefore, archiveHashAfter,
		"a content-verified archive must not be replaced by the older backup")
	require.NoFileExists(t, compactManifestPath(path))
	require.NoDirExists(t, opDir)
}

func TestRestoreOriginalArchiveReinstatesSidelinedOriginal(t *testing.T) {
	// A Windows install failure leaves the original renamed aside as .failed.
	// The restore must move that file back intact — on Windows the generic
	// replace helper clears target+".failed" as scratch, so routing the
	// sidelined source through it would delete the only original.
	for name, targetPresent := range map[string]bool{
		"invalid file at target": true,
		"target missing":         false,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test.db")
			original := []byte("original archive bytes")
			require.NoError(t, os.WriteFile(path+".failed", original, 0o600))
			if targetPresent {
				require.NoError(t, os.WriteFile(
					path, []byte("half-installed candidate"), 0o600))
			}
			sum := sha256.Sum256(original)
			manifest := compactManifest{
				OriginalSHA256: hex.EncodeToString(sum[:]),
				// No backup on disk: success proves the sidelined file was used.
				OriginalBackupPath: filepath.Join(dir, "missing-backup"),
			}

			require.NoError(t, restoreOriginalArchive(path, manifest))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, original, got,
				"the sidelined original must be reinstated intact")
			require.NoFileExists(t, path+".failed")
		})
	}
}

func TestRecoverCompactManifestRejectsForeignDatabaseName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	manifestPath := compactManifestPath(path)
	require.NoError(t, writeCompactManifest(manifestPath, compactManifest{
		Version:      compactManifestVersion,
		Phase:        compactPhasePrepared,
		DatabasePath: filepath.Join(dir, "other.db"),
	}))

	err := RecoverCompactManifest(path)
	require.ErrorContains(t, err, "other.db")
	require.ErrorContains(t, err, manifestPath,
		"the operator needs the manifest path to resolve the conflict")
	require.FileExists(t, manifestPath, "a foreign manifest is never deleted")
}

func TestRecoverCompactManifestSweepsAbandonedStaging(t *testing.T) {
	dir := t.TempDir()
	staging := filepath.Join(dir, compactStagingName)
	path := filepath.Join(dir, "test.db")
	prefix := compactOpDirPrefixFor(path)

	orphan := filepath.Join(staging, prefix+"orphan")
	require.NoError(t, os.MkdirAll(orphan, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(orphan, compactCandidateName), []byte("partial candidate"), 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(orphan, compactBackupName), []byte("partial backup"), 0o600))

	empty := filepath.Join(staging, prefix+"empty")
	require.NoError(t, os.MkdirAll(empty, 0o755))

	kept := filepath.Join(staging, prefix+"kept")
	require.NoError(t, os.MkdirAll(kept, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(kept, compactBackupName), []byte("retained backup"), 0o600))

	// An in-flight operation of a different archive sharing this staging
	// directory must never be swept, even mid-build with a candidate present.
	foreign := filepath.Join(staging,
		compactOpDirPrefixFor(filepath.Join(dir, "other.db"))+"active")
	require.NoError(t, os.MkdirAll(foreign, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(foreign, compactCandidateName), []byte("other archive candidate"), 0o600))

	require.NoError(t, RecoverCompactManifest(path))
	require.NoDirExists(t, orphan, "candidate-holding orphan is removed")
	require.NoDirExists(t, empty, "empty orphan is removed")
	require.FileExists(t, filepath.Join(kept, compactBackupName),
		"a --keep-backup directory is never swept")
	require.FileExists(t, filepath.Join(foreign, compactCandidateName),
		"another archive's staging is never swept")
}

func TestCompactStagingSweepIgnoresOtherArchives(t *testing.T) {
	database := testDB(t)
	staging := t.TempDir()
	foreign := filepath.Join(staging,
		compactOpDirPrefixFor(filepath.Join(staging, "other.db"))+"active")
	require.NoError(t, os.MkdirAll(foreign, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(foreign, compactCandidateName), []byte("other archive candidate"), 0o600))

	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: staging,
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(foreign, compactCandidateName),
		"compacting one archive must not sweep another archive's staging")
}

func TestOpenIgnoresCompactManifestForDerivedDatabase(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, compactManifestName)
	require.NoError(t, writeCompactManifest(manifestPath, compactManifest{
		Version:      compactManifestVersion,
		Phase:        compactPhasePrepared,
		DatabasePath: filepath.Join(dir, "sessions.db"),
	}))

	// A resync builds its temp database beside the archive; the archive's
	// pending manifest must not block or confuse that open.
	derived, err := Open(t.Context(), filepath.Join(dir, "sessions.db"+"-resync"))
	require.NoError(t, err)
	require.NoError(t, derived.Close())
	require.FileExists(t, manifestPath,
		"a derived database open must leave the archive's manifest alone")
}

func TestCompactLinksStagedFilesAndKeepsBackup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses copies")
	}
	database := testDB(t)
	insertSession(t, database, "before", "project-a")
	original, err := os.Stat(database.Path())
	require.NoError(t, err)
	var backupInfo, installedInfo, candidateInfo os.FileInfo
	var expectedHash, backupHash string
	var hookErr error
	compactTestHookAfterInstall = func() {
		var manifest compactManifest
		manifest, hookErr = readCompactManifest(compactManifestPath(database.Path()))
		if hookErr != nil {
			return
		}
		backupInfo, hookErr = os.Stat(manifest.OriginalBackupPath)
		if hookErr != nil {
			return
		}
		installedInfo, hookErr = os.Stat(database.Path())
		if hookErr != nil {
			return
		}
		candidateInfo, hookErr = os.Stat(manifest.CompactedPath)
		if hookErr != nil {
			return
		}
		expectedHash = manifest.OriginalSHA256
		backupHash, _, hookErr = sha256File(manifest.OriginalBackupPath)
	}
	defer func() { compactTestHookAfterInstall = nil }()
	result, err := database.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir(), KeepBackup: true})
	require.NoError(t, err)
	require.NoError(t, hookErr)
	require.True(t, os.SameFile(original, backupInfo))
	require.True(t, os.SameFile(installedInfo, candidateInfo))
	require.Equal(t, expectedHash, backupHash)
	insertSession(t, database, "after", "project-a")
	afterHash, _, err := sha256File(result.BackupPath)
	require.NoError(t, err)
	require.Equal(t, expectedHash, afterHash)
}

func TestCompactLinkFailureFallsBackToCopies(t *testing.T) {
	for _, tt := range []struct {
		name            string
		backup, install bool
	}{
		{name: "backup", backup: true}, {name: "install", install: true}, {name: "both", backup: true, install: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			database := testDB(t)
			insertSession(t, database, "before", "project-a")
			_, err := database.InsertRecallEntry(t.Context(), RecallEntry{ID: "recall-a", Type: "fact", Scope: "project", Title: "note", Body: "heliotrope evidence", Project: "project-a", SourceSessionID: "before"})
			require.NoError(t, err)
			original, err := os.Stat(database.Path())
			require.NoError(t, err)
			previous := linkCompactFile
			calls := 0
			linkCompactFile = func(source, target string) error {
				calls++
				if calls == 1 && tt.backup || calls == 2 && tt.install {
					return errors.New("injected link failure")
				}
				return previous(source, target)
			}
			defer func() { linkCompactFile = previous }()
			var backupInfo, installedInfo, candidateInfo os.FileInfo
			var expectedHash string
			var hookErr error
			compactTestHookAfterInstall = func() {
				var m compactManifest
				m, hookErr = readCompactManifest(compactManifestPath(database.Path()))
				if hookErr != nil {
					return
				}
				expectedHash = m.OriginalSHA256
				backupInfo, hookErr = os.Stat(m.OriginalBackupPath)
				if hookErr != nil {
					return
				}
				installedInfo, hookErr = os.Stat(database.Path())
				if hookErr != nil {
					return
				}
				candidateInfo, hookErr = os.Stat(m.CompactedPath)
			}
			defer func() { compactTestHookAfterInstall = nil }()
			result, err := database.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir(), KeepBackup: true})
			require.NoError(t, err)
			require.NoError(t, hookErr)
			require.Equal(t, 2, calls)
			if tt.backup || runtime.GOOS == "windows" {
				require.False(t, os.SameFile(original, backupInfo))
			}
			if tt.install || runtime.GOOS == "windows" {
				require.False(t, os.SameFile(installedInfo, candidateInfo))
			}
			hash, _, err := sha256File(result.BackupPath)
			require.NoError(t, err)
			require.Equal(t, expectedHash, hash)
			insertSession(t, database, "after", "project-a")
			hash, _, err = sha256File(result.BackupPath)
			require.NoError(t, err)
			require.Equal(t, expectedHash, hash)
			session, err := database.GetSession(t.Context(), "before")
			require.NoError(t, err)
			require.NotNil(t, session)
			query := RecallQuery{Text: "heliotrope"}
			entries, err := database.listRecallFTSCandidates(t.Context(), query, recallQueryTerms(query.Text))
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "recall-a", entries[0].ID)
		})
	}
}

func TestCompactStaleInstallingLinkDoesNotTruncateSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses copies")
	}
	database := testDB(t)
	insertSession(t, database, "before", "project-a")
	require.NoError(t, os.Link(database.Path(), database.Path()+".installing"))
	_, err := database.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "before")
	require.NoError(t, err)
	require.NotNil(t, session)
}

func TestCompactRejectsSymlinkSourceForHardLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses copies")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	alias := filepath.Join(dir, "alias")
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(source, []byte("original"), 0o600))
	require.NoError(t, os.Symlink(source, alias))
	require.Error(t, linkStagedFile(alias, target))
	require.NoFileExists(t, target)
}

func TestCompactFailedBackupLinkDoesNotTruncateSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses copies")
	}
	database := testDB(t)
	insertSession(t, database, "before", "project-a")
	previous := linkCompactFile
	calls := 0
	linkCompactFile = func(source, target string) error {
		calls++
		if calls == 1 {
			if err := os.Link(source, target); err != nil {
				return err
			}
			return errors.New("injected failure after linking")
		}
		return previous(source, target)
	}
	defer func() { linkCompactFile = previous }()
	_, err := database.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "before")
	require.NoError(t, err)
	require.NotNil(t, session)
}

func TestCompactBusyBeforePreflight(t *testing.T) {
	database := testDB(t)
	busy := errors.New("sync busy")
	staging := filepath.Join(t.TempDir(), "missing", "staging")
	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir:   staging,
		RunExclusive: func(func() error) error { return busy },
	})
	require.ErrorIs(t, err, busy)
	require.NoDirExists(t, staging)
}

func TestCompactBusyAfterPreflight(t *testing.T) {
	database := testDB(t)
	busy := errors.New("sync busy")
	staging := t.TempDir()
	calls := 0
	_, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: staging,
		RunExclusive: func(work func() error) error {
			calls++
			if calls == 2 {
				return busy
			}
			return work()
		},
	})
	require.ErrorIs(t, err, busy)
	require.Equal(t, 2, calls)
	entries, err := os.ReadDir(staging)
	require.NoError(t, err)
	require.Empty(t, entries)
	insertSession(t, database, "after-refusal", "project-a")
}

func TestCompactReestimatesAtWriterBarrier(t *testing.T) {
	database := testDB(t)
	var barrier CompactEstimate
	calls := 0
	result, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
		RunExclusive: func(work func() error) error {
			calls++
			if calls == 1 {
				return work()
			}
			if err := database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `CREATE TABLE compact_preflight_growth (payload BLOB); INSERT INTO compact_preflight_growth VALUES (zeroblob(8388608)); DELETE FROM compact_preflight_growth`)
				return err
			}); err != nil {
				return err
			}
			var err error
			barrier, err = database.EstimateCompact(t.Context())
			if err != nil {
				return err
			}
			return work()
		},
	})
	require.NoError(t, err)
	require.Equal(t, barrier.PageCount, result.Before.PageCount)
	require.Equal(t, barrier.FreeListCount, result.Before.FreeListCount)
	require.GreaterOrEqual(t, result.Before.FreeListBytes, int64(8<<20))
	require.Positive(t, result.ReclaimedBytes)
}

func TestCompactBarrierFailuresRestoreWriter(t *testing.T) {
	for _, failure := range []string{"canceled", "space"} {
		t.Run(failure, func(t *testing.T) {
			database := testDB(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			staging := t.TempDir()
			spaceErr := errors.New("injected space failure")
			originalCheck := compactCheckSpace
			checks := 0
			compactCheckSpace = func(databasePath, stagingDir string, estimate CompactEstimate) error {
				checks++
				if failure == "space" && checks == 2 {
					return spaceErr
				}
				return originalCheck(databasePath, stagingDir, estimate)
			}
			defer func() { compactCheckSpace = originalCheck }()
			var phases []string
			_, err := database.Compact(ctx, CompactOptions{StagingDir: staging, Progress: func(p CompactProgress) {
				phases = append(phases, p.Phase)
				if failure == "canceled" && p.Phase == "paused" {
					cancel()
				}
			}})
			if failure == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, spaceErr)
			}
			require.Equal(t, []string{"pruning", "paused", "resumed"}, phases)
			entries, err := os.ReadDir(staging)
			require.NoError(t, err)
			require.Empty(t, entries)
			require.NoFileExists(t, compactManifestPath(database.Path()))
			require.NoError(t, database.UpsertProviderStatHash(t.Context(), parser.AgentCodex, "probe.jsonl", 1))
		})
	}
}

func TestCompactRecoveryQuickCheckDetectsCorruptIndex(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TABLE compact_corrupt_probe (value TEXT); CREATE INDEX compact_corrupt_index ON compact_corrupt_probe(value); INSERT INTO compact_corrupt_probe VALUES ('example')`)
		return err
	}))
	expected, err := database.captureVerification(t.Context())
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "candidate.db")
	_, err = database.getWriter().Exec(t.Context(), `VACUUM INTO ?`, path)
	require.NoError(t, err)
	candidate, err := sql.Open(sqliteUsageDriverName, makeDSN(path, true))
	require.NoError(t, err)
	var root, pageSize int64
	require.NoError(t, candidate.QueryRowContext(t.Context(), `SELECT rootpage FROM sqlite_master WHERE name = 'compact_corrupt_index'`).Scan(&root))
	require.NoError(t, candidate.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&pageSize))
	require.NoError(t, candidate.Close())
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte{0}, (root-1)*pageSize)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, verifyArchiveFile(t.Context(), path, expected, false))
	require.Error(t, verifyArchiveFile(t.Context(), path, expected, true))
}

func TestCompactResultMeasuresBeforeResumedWrite(t *testing.T) {
	database := testDB(t)
	var committed CompactEstimate
	calls := 0
	result, err := database.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
		RunExclusive: func(work func() error) error {
			calls++
			if calls == 1 {
				return work()
			}
			if err := work(); err != nil {
				return err
			}
			var err error
			committed, err = database.EstimateCompact(t.Context())
			if err != nil {
				return err
			}
			return database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `CREATE TABLE compact_resumed_write (payload BLOB); INSERT INTO compact_resumed_write VALUES (zeroblob(8388608))`)
				return err
			})
		},
	})
	require.NoError(t, err)
	require.Equal(t, committed.TotalBytes, result.After.TotalBytes)
	require.Equal(t, result.Before.TotalBytes-committed.TotalBytes, result.ReclaimedBytes)
	current, err := database.EstimateCompact(t.Context())
	require.NoError(t, err)
	require.Greater(t, current.TotalBytes, result.After.TotalBytes)
}

func TestCompactRecoveryRemovesBackupLinkedToLiveArchive(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.CheckpointWALTruncateWithRetry(t.Context()))
	dir := t.TempDir()
	backup := filepath.Join(dir, compactBackupName)
	if err := os.Link(database.Path(), backup); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	hash, size, err := sha256File(database.Path())
	require.NoError(t, err)
	verification, err := database.captureVerification(t.Context())
	require.NoError(t, err)
	manifest := compactManifest{
		Version: compactManifestVersion, Phase: compactPhasePrepared, DatabasePath: database.Path(),
		CompactedPath: filepath.Join(dir, compactCandidateName), OriginalBackupPath: backup,
		OriginalSHA256: hash, OriginalBytes: size, CompactedSHA256: hash, ExpectedCompactedBytes: size,
		ExpectedUserVersion: verification.UserVersion, ExpectedSchemaHash: verification.SchemaHash,
		ExpectedCounts: verification.Counts, KeepBackup: true,
	}
	manifestPath := compactManifestPath(database.Path())
	require.NoError(t, writeCompactManifest(manifestPath, manifest))
	require.NoError(t, RecoverCompactManifest(database.Path()))
	require.NoFileExists(t, backup)
	require.NoError(t, database.UpsertProviderStatHash(t.Context(), parser.AgentCodex, "probe.jsonl", 1))
	require.NoError(t, database.CheckpointWALTruncateWithRetry(t.Context()))
}

func TestCompactProgressReportsSavingAndPhases(t *testing.T) {
	database := testDB(t)
	var phases []string
	_, err := database.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir(), Progress: func(p CompactProgress) {
		phases = append(phases, p.Phase)
	}})
	require.NoError(t, err)
	require.Equal(t, []string{"pruning", "paused", "building", "verifying", "staging", "resumed"}, phases)
}
