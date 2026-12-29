package sourcefile

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestStoredMemberFreshnessPagerEmitsOnlyVouchableRows(t *testing.T) {
	t.Parallel()
	for _, allStale := range []bool{false, true} {
		t.Run(strconv.FormatBool(allStale), func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			const container = "/data/opencode.db"
			for _, id := range []string{"a", "b", "c"} {
				path := container + "#" + id
				mtime := int64(100) * 1_000_000
				hash := ""
				if id == "b" && !allStale {
					mtime, hash = 900*1_000_000, "opencode-child:v1:900:20:30:1:2:abcd"
				}
				if id == "c" && allStale {
					mtime = 500 * 1_000_000
				}
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: "opencode:" + id, Agent: "opencode", Project: "project", Machine: "local",
					FilePath: &path, FileMtime: &mtime, FileHash: &hash,
				}))
				current := id != "c"
				if allStale {
					current = id == "c"
				}
				if current {
					require.NoError(t, database.SetSessionDataVersion(t.Context(), "opencode:"+id, db.CurrentDataVersion()))
				}
			}
			limit := 10
			if allStale {
				limit = 2
			}
			e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "local"}}
			rows, done, err := e.StoredMemberFreshnessPager(container, "opencode:", nil)(t.Context(), "", limit)
			require.NoError(t, err)
			assert.True(t, done)
			if allStale {
				require.Len(t, rows, 1, "advance past the all-stale first page")
				assert.Equal(t, container+"#c", rows[0].Path)
				assert.Equal(t, int64(500)*1_000_000, rows[0].CoveredThroughNS)
			} else {
				require.Len(t, rows, 2, "omit stale-version rows")
				assert.Equal(t, container+"#a", rows[0].Path)
				assert.Equal(t, int64(100)*1_000_000, rows[0].CoveredThroughNS)
				assert.Equal(t, container+"#b", rows[1].Path)
				// Before the upgrade the digest included project time 30.
				// A session update at 25 must still reach the watcher.
				assert.Equal(t, int64(20)*1_000_000, rows[1].CoveredThroughNS)
			}
		})
	}
}

// A write during a pass blocks promotion but keeps prior authority, so active
// use does not force the next worker into a full child scan.
func TestOpenCodeWriteDuringPassKeepsVerification(t *testing.T) {
	now := time.Unix(1000, 0)
	prior := now.Add(-time.Minute)
	origNow := OpenCodeContainerDigestVerifyNow
	t.Cleanup(func() { OpenCodeContainerDigestVerifyNow = origNow })
	OpenCodeContainerDigestVerifyNow = func() time.Time { return now }

	for _, tc := range []struct {
		name                   string
		incomplete, digestList bool
	}{
		{name: "watcher pass", incomplete: true},
		{name: "watermark pass"},
		{name: "digest pass", digestList: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, conn := syncfixture.NewContainerTestDB(t)
			capture, ok := parser.StatSQLiteContainerState(dbPath)
			require.True(t, ok)
			states := map[string]parser.SQLiteContainerState{dbPath: capture}
			e := &Processor{Writer: &sessionwrite.Writer{DB: dbtest.OpenTestDB(t)}}
			syncfixture.WriteSyncState(t, e.Writer.DB, SqliteContainerSyncStatePrefix+dbPath, SqliteContainerVerification{Version: 1, State: capture, VerifiedAt: prior})
			require.NoError(t, e.PrepareSQLiteContainerVerification(t.Context(), states))
			file := parser.DiscoveredFile{Agent: parser.AgentOpenCode, Path: dbPath + "#ses-1"}
			e.BeginSQLiteContainerPass([]parser.DiscoveredFile{file}, states)
			e.ContainerPass.FullDigestListed[dbPath] = tc.digestList
			e.NoteSQLiteContainerResult(file.Path, true)
			_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('during')")
			require.NoError(t, err)
			e.FinishSQLiteContainerPass(t.Context(), tc.incomplete, false)

			record, found := syncfixture.ReadSyncState[SqliteContainerVerification](t, e.Writer.DB, SqliteContainerSyncStatePrefix+dbPath)
			require.True(t, found)
			assert.Equal(t, capture, record.State, "a write during the pass must not advance trust")
			assert.True(t, prior.Equal(record.VerifiedAt), "a write during the pass must not renew verification")
			current, ok := parser.StatSQLiteContainerState(dbPath)
			require.True(t, ok)
			require.NotEqual(t, capture, current)
			next := map[string]parser.SQLiteContainerState{dbPath: current}
			restarted := &Processor{Writer: &sessionwrite.Writer{DB: e.Writer.DB}}
			require.NoError(t, restarted.PrepareSQLiteContainerVerification(t.Context(), next))
			assert.True(t, restarted.SqliteContainerListsWatermarkOnly(next)(dbPath),
				"the next worker keeps timestamp-first discovery within the original window")
		})
	}
}

// Preparation needs the writer only to consume live authority, so passes
// during a writer handoff still run when every record is already revoked.
func TestOpenCodePrepareWritesOnlyToConsumeAuthority(t *testing.T) {
	now := time.Unix(1000, 0)
	prior := now.Add(-time.Minute)
	origNow := OpenCodeContainerDigestVerifyNow
	t.Cleanup(func() { OpenCodeContainerDigestVerifyNow = origNow })
	OpenCodeContainerDigestVerifyNow = func() time.Time { return now }

	for _, authority := range []bool{false, true} {
		t.Run(strconv.FormatBool(authority), func(t *testing.T) {
			dbPath, _ := syncfixture.NewContainerTestDB(t)
			capture, ok := parser.StatSQLiteContainerState(dbPath)
			require.True(t, ok)
			stored := parser.SQLiteContainerState{}
			if authority {
				stored = capture
			}
			archive := dbtest.OpenTestDB(t)
			syncfixture.WriteSyncState(t, archive, SqliteContainerSyncStatePrefix+dbPath, SqliteContainerVerification{Version: 1, State: stored, VerifiedAt: prior})
			require.NoError(t, archive.CloseWriter())
			t.Cleanup(func() { require.NoError(t, archive.ReopenWriter()) })

			e := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
			err := e.PrepareSQLiteContainerVerification(t.Context(), map[string]parser.SQLiteContainerState{dbPath: capture})
			if authority {
				require.ErrorIs(t, err, db.ErrWriterClosed)
				return
			}
			require.NoError(t, err)
			assert.True(t, prior.Equal(e.DigestVerifiedAt[dbPath]), "revoked records still restore verification history")
			assert.NotContains(t, e.trustedSQLiteContainers, dbPath)
		})
	}
}

// TestSQLiteContainerTrustLifecycle drives the gate's one trust invariant
// through a matrix: trust — promotion, verification stamps, gate skips,
// carried provider sources — is granted only by a pass that observed the
// container's current bytes, and failures, mismatches, changes,
// replacements, and resyncs clear exactly the affected containers.
//
// Prior trust is seeded with a sentinel state distinct from every capture, so
// "kept the prior state" and "promoted the capture" are distinguishable
// outcomes. Every row also scripts a sibling container where the invariant is
// per-container: attributed evidence clears only its own container, while a
// poisoned pass revokes every captured one while retaining verification history.
func TestSQLiteContainerTrustLifecycle(t *testing.T) {
	type captureKind int
	const (
		captureLive captureKind = iota
		captureStale
		captureMissing
	)
	type resultKind int
	const (
		resultComplete resultKind = iota
		resultFailed
		resultPoisoned
	)
	type finishKind int
	const (
		finishFull finishKind = iota
		finishScoped
		finishIncomplete
	)
	type stateWant int
	const (
		wantAbsent stateWant = iota
		wantPrior
		wantFresh
	)

	prior := time.Unix(100, 0)
	now := time.Unix(200, 0)
	origNow := OpenCodeContainerDigestVerifyNow
	t.Cleanup(func() { OpenCodeContainerDigestVerifyNow = origNow })
	OpenCodeContainerDigestVerifyNow = func() time.Time { return now }

	for _, tc := range []struct {
		name       string
		priorTrust bool
		// priorTrustCapture seeds trust with the capture itself, so a gate
		// probe cannot pass on mere state inequality.
		priorTrustCapture bool
		priorStamp        bool
		capture           captureKind
		digestList        bool
		// lateWrite mutates the container after discovery's recapture, so
		// only finalization revalidation can observe it.
		lateWrite        bool
		durable          bool
		writeFails       bool
		canceledWrite    bool
		watermarkAdvance bool
		unloaded         bool
		result           resultKind
		finish           finishKind
		// sibling adds a second captured, stamped container; discovered
		// siblings are digest-listed and complete cleanly.
		sibling           bool
		siblingDiscovered bool
		probeMemberStale  bool
		wantTrust         stateWant
		wantStamp         stateWant
		wantSiblingTrust  stateWant
		wantSiblingStamp  stateWant
	}{
		{
			name: "completion write fails", durable: true, priorTrustCapture: true, priorStamp: true,
			writeFails: true, capture: captureLive, finish: finishScoped, wantTrust: wantFresh, wantStamp: wantPrior,
		},
		{
			name: "expired completion canceled", durable: true, priorTrustCapture: true, priorStamp: true,
			canceledWrite: true, capture: captureLive, digestList: true, finish: finishScoped, wantTrust: wantFresh, wantStamp: wantFresh,
		},
		{
			name: "watermark publication preserves deadline", durable: true, priorTrustCapture: true, priorStamp: true,
			watermarkAdvance: true, capture: captureLive, finish: finishScoped, wantTrust: wantFresh, wantStamp: wantPrior,
		},
		{
			name: "full pass drops the undiscovered container", durable: true, priorTrustCapture: true, priorStamp: true,
			unloaded: true, sibling: true, capture: captureLive, digestList: true, wantTrust: wantFresh, wantStamp: wantFresh,
		},
		{
			name: "scoped pass keeps the entry", durable: true, priorTrustCapture: true, priorStamp: true,
			unloaded: true, sibling: true, capture: captureLive, finish: finishScoped, wantTrust: wantFresh, wantStamp: wantPrior,
			wantSiblingTrust: wantFresh, wantSiblingStamp: wantPrior,
		},
		{
			name: "incomplete pass keeps the entry", durable: true, priorTrustCapture: true, priorStamp: true,
			unloaded: true, sibling: true, capture: captureLive, finish: finishIncomplete, wantTrust: wantFresh, wantStamp: wantPrior,
			wantSiblingTrust: wantFresh, wantSiblingStamp: wantPrior,
		},
		{
			// A capture taken after discovery could be newer than the listed
			// session set; promoting it would gate-skip an unparsed write.
			name:      "complete full pass without a capture earns no trust",
			capture:   captureMissing,
			wantTrust: wantAbsent,
		},
		{
			name:      "clean complete full pass promotes exactly the pre-discovery capture",
			capture:   captureLive,
			wantTrust: wantFresh,
		},
		{
			name:       "digest-listed clean pass stamps verification",
			capture:    captureLive,
			digestList: true,
			wantTrust:  wantFresh,
			wantStamp:  wantFresh,
		},
		{
			// Matching trust must be revoked when discovery observes a stale capture.
			name:              "capture-discovery mismatch blocks gate skip under matching trust",
			priorTrustCapture: true,
			priorStamp:        true,
			capture:           captureStale,
			probeMemberStale:  true,
			wantTrust:         wantAbsent,
			wantStamp:         wantPrior,
		},
		{
			name:       "missing capture invalidates prior verification",
			priorTrust: true,
			priorStamp: true,
			capture:    captureMissing,
			wantTrust:  wantAbsent,
			wantStamp:  wantPrior,
		},
		{
			name:              "post-discovery write blocks promotion, per container",
			priorTrust:        true,
			priorStamp:        true,
			capture:           captureLive,
			digestList:        true,
			lateWrite:         true,
			sibling:           true,
			siblingDiscovered: true,
			wantTrust:         wantPrior,
			wantStamp:         wantPrior,
			wantSiblingTrust:  wantFresh,
			wantSiblingStamp:  wantFresh,
		},
		{
			name:       "failed digest pass revokes authority and preserves history",
			priorTrust: true,
			priorStamp: true,
			capture:    captureLive,
			digestList: true,
			result:     resultFailed,
			wantTrust:  wantAbsent,
			wantStamp:  wantPrior,
		},
		{
			name:       "clean incomplete pass preserves verification without promoting",
			priorStamp: true,
			capture:    captureLive,
			finish:     finishIncomplete,
			wantTrust:  wantAbsent,
			wantStamp:  wantPrior,
		},
		{
			name:              "attributed failure clears only its own container",
			priorTrustCapture: true,
			priorStamp:        true,
			capture:           captureLive,
			result:            resultFailed,
			finish:            finishIncomplete,
			sibling:           true,
			wantStamp:         wantPrior,
			wantSiblingStamp:  wantPrior,
			wantSiblingTrust:  wantFresh,
		},
		{
			name:              "poisoned incomplete pass revokes every captured authority",
			durable:           true,
			priorTrustCapture: true,
			priorStamp:        true,
			capture:           captureLive,
			result:            resultPoisoned,
			finish:            finishIncomplete,
			sibling:           true,
			wantStamp:         wantPrior,
			wantSiblingStamp:  wantPrior,
		},
		{
			name:              "poisoned complete pass clears instead of promoting",
			priorTrustCapture: true,
			priorStamp:        true,
			capture:           captureLive,
			digestList:        true,
			result:            resultPoisoned,
			finish:            finishFull,
			sibling:           true,
			wantTrust:         wantAbsent,
			wantStamp:         wantPrior,
			wantSiblingStamp:  wantPrior,
		},
		{
			name:             "clean scoped pass preserves uncovered verification",
			priorStamp:       true,
			capture:          captureLive,
			finish:           finishScoped,
			sibling:          true,
			wantTrust:        wantFresh,
			wantStamp:        wantPrior,
			wantSiblingTrust: wantAbsent,
			wantSiblingStamp: wantPrior,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = time.Unix(200, 0)
			if tc.canceledWrite {
				now = prior.Add(OpenCodeContainerDigestVerifyInterval)
			}
			dbPath, conn := syncfixture.NewContainerTestDB(t)
			capture, ok := parser.StatSQLiteContainerState(dbPath)
			require.True(t, ok, "container state must be readable")
			if tc.capture == captureStale {
				_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('w1')")
				require.NoError(t, err,
					"write inside the capture-discovery window")
			}
			sentinel := capture
			sentinel.DBChangeCounter += 100

			e := &Processor{Writer: &sessionwrite.Writer{}}
			if tc.priorTrust {
				e.trustedSQLiteContainers = map[string]trustedSQLiteContainer{
					dbPath: {state: sentinel},
				}
			}
			if tc.priorTrustCapture {
				e.trustedSQLiteContainers = map[string]trustedSQLiteContainer{
					dbPath: {state: capture},
				}
			}
			if tc.priorStamp {
				e.DigestVerifiedAt = map[string]time.Time{dbPath: prior}
			}
			states := map[string]parser.SQLiteContainerState{}
			if tc.capture != captureMissing {
				states[dbPath] = capture
			}
			var siblingPath string
			if tc.sibling {
				siblingPath, _ = syncfixture.NewContainerTestDB(t)
				siblingState, ok := parser.StatSQLiteContainerState(siblingPath)
				require.True(t, ok, "sibling state must be readable")
				states[siblingPath] = siblingState
				if tc.priorTrust || tc.priorTrustCapture {
					e.trustedSQLiteContainers[siblingPath] = trustedSQLiteContainer{state: siblingState}
				}
				if e.DigestVerifiedAt == nil {
					e.DigestVerifiedAt = map[string]time.Time{}
				}
				e.DigestVerifiedAt[siblingPath] = prior
			}

			if tc.durable {
				e.Writer.DB = dbtest.OpenTestDB(t)
				for path, state := range states {
					syncfixture.WriteSyncState(t, e.Writer.DB, SqliteContainerSyncStatePrefix+path, SqliteContainerVerification{Version: 1, State: state, VerifiedAt: prior})
				}
				require.NoError(t, e.PrepareSQLiteContainerVerification(t.Context(), states))
			}
			const unloaded = "/data/legacy/opencode.db"
			if tc.unloaded {
				syncfixture.WriteSyncState(t, e.Writer.DB, SqliteContainerSyncStatePrefix+unloaded, SqliteContainerVerification{Version: 1, State: parser.SQLiteContainerState{}, VerifiedAt: prior})
				e.DigestVerifiedAt[unloaded] = prior
			}
			if tc.watermarkAdvance {
				_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('advanced')")
				require.NoError(t, err)
				advanced, ok := parser.StatSQLiteContainerState(dbPath)
				require.True(t, ok)
				require.Greater(t, advanced.DBChangeCounter, capture.DBChangeCounter)
				states[dbPath] = advanced
			}
			fileA := parser.DiscoveredFile{
				Agent: parser.AgentOpenCode, Path: dbPath + "#ses-1",
			}
			files := []parser.DiscoveredFile{fileA}
			fileB := parser.DiscoveredFile{
				Agent: parser.AgentOpenCode, Path: siblingPath + "#ses-1",
			}
			if tc.siblingDiscovered {
				files = append(files, fileB)
			}
			e.BeginSQLiteContainerPass(files, states)
			if tc.digestList {
				e.ContainerPass.FullDigestListed[dbPath] = true
			}
			if tc.siblingDiscovered {
				e.ContainerPass.FullDigestListed[siblingPath] = true
			}
			if tc.probeMemberStale {
				assert.False(t, e.sqliteContainerSourceFresh(t.Context(), fileA),
					"an unobserved container must not gate-skip its sessions")
			}
			if tc.lateWrite {
				_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('w2')")
				require.NoError(t, err, "write after discovery")
			}
			switch tc.result {
			case resultComplete:
				e.NoteSQLiteContainerResult(fileA.Path, true)
			case resultFailed:
				e.NoteSQLiteContainerResult(fileA.Path, false)
			case resultPoisoned:
				e.NoteSQLiteContainerResult(fileA.Path, true)
				e.PoisonSQLiteContainerPass()
			}
			if tc.siblingDiscovered {
				e.NoteSQLiteContainerResult(fileB.Path, true)
			}
			if tc.writeFails {
				raw, err := sql.Open("sqlite3", e.Writer.DB.Path())
				require.NoError(t, err)
				defer raw.Close()
				_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER block_verification_write BEFORE INSERT ON pg_sync_state WHEN NEW.key LIKE 'sqlite-container:%' BEGIN SELECT RAISE(ABORT, 'blocked verification write'); END`)
				require.NoError(t, err)
			}
			ctx := t.Context()
			if tc.canceledWrite {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			switch tc.finish {
			case finishFull:
				e.FinishSQLiteContainerPass(ctx, false, true)
			case finishScoped:
				e.FinishSQLiteContainerPass(ctx, false, false)
			case finishIncomplete:
				e.FinishSQLiteContainerPass(ctx, true, false)
			}

			if tc.unloaded {
				for _, path := range []string{siblingPath, unloaded} {
					_, found := syncfixture.ReadSyncState[SqliteContainerVerification](t, e.Writer.DB, SqliteContainerSyncStatePrefix+path)
					assert.Equal(t, tc.finish != finishFull, found)
				}
				_, stamped := e.DigestVerifiedAt[unloaded]
				assert.Equal(t, tc.finish != finishFull, stamped)
			} else if tc.watermarkAdvance {
				record, found := syncfixture.ReadSyncState[SqliteContainerVerification](t, e.Writer.DB, SqliteContainerSyncStatePrefix+dbPath)
				require.True(t, found)
				assert.Equal(t, states[dbPath], record.State)
				assert.True(t, prior.Equal(record.VerifiedAt), "watermark passes preserve the original deadline")
			} else if tc.durable {
				for path := range states {
					record, found := syncfixture.ReadSyncState[SqliteContainerVerification](t, e.Writer.DB, SqliteContainerSyncStatePrefix+path)
					require.True(t, found)
					assert.Zero(t, record.State)
					assert.True(t, prior.Equal(record.VerifiedAt))
				}
				restarted := &Processor{Writer: &sessionwrite.Writer{DB: e.Writer.DB}}
				require.NoError(t, restarted.PrepareSQLiteContainerVerification(t.Context(), states))
				for path := range states {
					assert.False(t, restarted.SqliteContainerListsWatermarkOnly(states)(path))
					assert.True(t, prior.Equal(restarted.DigestVerifiedAt[path]))
				}
				if tc.writeFails {
					now = prior.Add(OpenCodeContainerDigestVerifyInterval)
					fresh := &Processor{Writer: &sessionwrite.Writer{DB: e.Writer.DB}}
					require.NoError(t, fresh.PrepareSQLiteContainerVerification(t.Context(), states))
					assert.False(t, fresh.SqliteContainerListsWatermarkOnly(states)(dbPath))
					assert.False(t, fresh.DigestVerifiedAt[dbPath].IsZero(), "failed invalidation writes cannot erase due work")
				}
			}
			assertTrust := func(path string, want stateWant, label string) {
				t.Helper()

				got, ok := e.trustedSQLiteContainers[path]
				switch want {
				case wantAbsent:
					assert.False(t, ok, "%s: trust must be absent", label)
				case wantPrior:
					require.True(t, ok, "%s: trust must survive", label)
					assert.Equal(t, sentinel, got.state,
						"%s: trust must stay the prior state", label)
				case wantFresh:
					require.True(t, ok, "%s: trust must be promoted", label)
					assert.Equal(t, states[path], got.state,
						"%s: trust must be exactly the pre-discovery capture",
						label)
				}
			}
			assertStamp := func(path string, want stateWant, label string) {
				t.Helper()

				got, ok := e.DigestVerifiedAt[path]
				switch want {
				case wantAbsent:
					assert.False(t, ok, "%s: stamp must be cleared", label)
				case wantPrior:
					require.True(t, ok, "%s: stamp must survive", label)
					assert.True(t, prior.Equal(got),
						"%s: stamp must keep its prior age", label)
				case wantFresh:
					require.True(t, ok, "%s: stamp must be written", label)
					assert.True(t, now.Equal(got),
						"%s: stamp must be refreshed", label)
				}
			}
			assertTrust(dbPath, tc.wantTrust, "container")
			assertStamp(dbPath, tc.wantStamp, "container")
			if tc.sibling {
				assertTrust(siblingPath, tc.wantSiblingTrust, "sibling")
				assertStamp(siblingPath, tc.wantSiblingStamp, "sibling")
			}
		})
	}

	// A write landing after the post-discovery recapture invalidates the
	// carried full-digest source, so the changed session re-resolves live
	// instead of skipping on its pre-change digest; once the failure is
	// recorded, both discard paths drop later carried sources without
	// another stat.
	t.Run("carried source drops on container evidence", func(t *testing.T) {
		container, conn := syncfixture.NewContainerTestDB(t)
		pre, ok := parser.StatSQLiteContainerState(container)
		require.True(t, ok, "container state must be readable")
		e := &Processor{Writer: &sessionwrite.Writer{}}
		e.BeginStreamingSQLiteContainerPass(
			map[string]parser.SQLiteContainerState{container: pre},
		)
		carried := func() parser.DiscoveredFile {
			source := parser.SourceRef{
				Provider:       parser.AgentOpenCode,
				DisplayPath:    container + "#ses_a",
				FingerprintKey: container + "#ses_a",
				Key:            container + "#ses_a",
			}
			return parser.DiscoveredFile{
				Agent:          parser.AgentOpenCode,
				Path:           source.DisplayPath,
				ProviderSource: &source,
			}
		}

		file := carried()
		e.discardStaleSQLiteProviderSource(&file)
		require.NotNil(t, file.ProviderSource,
			"an unchanged capture keeps the carried source")

		_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('ses_a')")
		require.NoError(t, err, "write container after recapture")
		e.discardStaleSQLiteProviderSource(&file)
		assert.Nil(t, file.ProviderSource,
			"a mid-pass container write must drop the carried source")
		assert.True(t, e.ContainerPass.Failed[container],
			"the recheck must fail the container for the rest of the pass")

		// The recorded failure alone must decide both discard paths: a
		// forbidden-stat stub proves neither one re-stats the container.
		origStat := StatSQLiteContainerState
		t.Cleanup(func() { StatSQLiteContainerState = origStat })
		statCalls := 0
		StatSQLiteContainerState = func(
			path string,
		) (parser.SQLiteContainerState, bool) {
			statCalls++
			return origStat(path)
		}
		next := carried()
		e.discardStaleSQLiteProviderSource(&next)
		assert.Nil(t, next.ProviderSource,
			"a recorded failure must short-circuit the stat-based recheck")
		late := carried()
		e.discardFailedSQLiteProviderSource(&late)
		assert.Nil(t, late.ProviderSource,
			"a recorded failure must drop carried sources without a stat")
		assert.Zero(t, statCalls,
			"a recorded failure must be honored before any stat")
	})

	t.Run("resync clears all trust", func(t *testing.T) {
		e := &Processor{
			Writer: &sessionwrite.Writer{},

			trustedSQLiteContainers: map[string]trustedSQLiteContainer{
				"/data/opencode.db": {},
			},
			DigestVerifiedAt: map[string]time.Time{
				"/data/opencode.db": prior,
			},
		}
		e.ClearTrustedSQLiteContainers()
		assert.Nil(t, e.trustedSQLiteContainers)
		assert.Nil(t, e.DigestVerifiedAt,
			"resync must clear the container verification timestamps")
	})
}

// TestSQLiteContainerGateParsesNewlyUnshadowedSession pins the hybrid-root
// invariant: hybrid discovery drops SQLite rows shadowed by a same-ID
// storage JSON, so the discoverable row set can grow — a storage JSON
// removed while the DB is untouched exposes its row — without the container
// state changing. Trust therefore records which session IDs the verified
// pass discovered, and only those may gate-skip; a newly exposed row was
// never verified against the archive and must parse.
func TestSQLiteContainerGateParsesNewlyUnshadowedSession(t *testing.T) {
	t.Parallel()
	archive := dbtest.OpenTestDB(t)
	e := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
	dbPath, _ := syncfixture.NewContainerTestDB(t)
	state, ok := parser.StatSQLiteContainerState(dbPath)
	require.True(t, ok, "container state must be readable")

	// A fully verified pass discovered only ses-1; ses-2's row was
	// shadowed by its storage JSON at the time.
	verified := parser.DiscoveredFile{
		Agent: parser.AgentOpenCode, Path: dbPath + "#ses-1",
	}
	verifiedPath := verified.Path
	replacementPath := filepath.Join(t.TempDir(), "ses-2.json")
	for _, session := range []db.Session{
		{ID: "opencode:ses-1", Agent: "opencode", Project: "project", Machine: "local", FilePath: &verifiedPath},
		{ID: "opencode:ses-2", Agent: "opencode", Project: "project", Machine: "local", FilePath: &replacementPath},
	} {
		require.NoError(t, archive.UpsertSession(t.Context(), session))
		require.NoError(t, archive.SetSessionDataVersion(t.Context(), session.ID, db.CurrentDataVersion()))
	}
	e.BeginSQLiteContainerPass(
		[]parser.DiscoveredFile{verified},
		map[string]parser.SQLiteContainerState{dbPath: state},
	)
	e.NoteSQLiteContainerResult(verified.Path, true)
	e.FinishSQLiteContainerPass(t.Context(), false, true)
	require.Contains(t, e.trustedSQLiteContainers, dbPath)

	// The storage JSON is removed; the DB is untouched. The next pass
	// discovers ses-2's row for the first time.
	exposed := parser.DiscoveredFile{
		Agent: parser.AgentOpenCode, Path: dbPath + "#ses-2",
	}
	e.BeginSQLiteContainerPass(
		[]parser.DiscoveredFile{verified, exposed},
		map[string]parser.SQLiteContainerState{dbPath: state},
	)
	assert.True(t, e.sqliteContainerSourceFresh(t.Context(), verified),
		"the verified session must still gate-skip")
	assert.False(t, e.sqliteContainerSourceFresh(t.Context(), exposed),
		"a newly exposed row must parse despite the unchanged container")
}

func TestSQLiteContainerGateSkipsUnchangedOpenCodeFullDiscovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath, seed, _ := opencodefixture.NewDB(t)
	seed.AddProject("project", "/project")
	seed.AddSession("ses-1", "project", "", "session", 100, 200)
	archive := dbtest.OpenTestDB(t)
	path := parser.VirtualSourcePath(dbPath, "ses-1")
	session := db.Session{
		ID: "opencode:ses-1", Agent: "opencode", Project: "project", Machine: "local", FilePath: &path,
	}
	require.NoError(t, archive.UpsertSession(ctx, session))
	require.NoError(t, archive.SetSessionDataVersion(ctx, session.ID, db.CurrentDataVersion()))

	e := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
	discover := func() parser.DiscoveredFile {
		t.Helper()
		states := make(map[string]parser.SQLiteContainerState)
		AddSQLiteContainerState(states, dbPath)
		require.NoError(t, e.PrepareSQLiteContainerVerification(ctx, states))
		set := opencode.NewOpenCodeFormatSourceSet(
			[]string{filepath.Dir(dbPath)}, opencode.OpenCodeProviderSpecForAgent(parser.AgentOpenCode),
			e.SqliteContainerListsWatermarkOnly(states),
		)
		sources, err := set.Discover(ctx)
		require.NoError(t, err)
		require.Len(t, sources, 1)
		file := parser.DiscoveredFile{
			Agent: parser.AgentOpenCode, Path: ProviderDiscoveredPath(sources[0]), ProviderSource: &sources[0],
		}
		e.BeginSQLiteContainerPass([]parser.DiscoveredFile{file}, states)
		return file
	}

	first := discover()
	e.NoteSQLiteContainerResult(first.Path, true)
	e.FinishSQLiteContainerPass(ctx, false, true)
	require.Contains(t, e.DigestVerifiedAt, dbPath)

	next := discover()
	assert.True(t, e.sqliteContainerSourceFresh(ctx, next),
		"full discovery should skip a verified session before fingerprinting when its database is unchanged")
}

func TestSQLiteContainerGateUsesCarriedSourcePath(t *testing.T) {
	t.Parallel()
	archive := dbtest.OpenTestDB(t)
	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB: archive,
		},

		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentOpenCode: parser.ProviderMigrationProviderAuthoritative,
		},
	}
	dbPath, _ := syncfixture.NewContainerTestDB(t)
	state, ok := parser.StatSQLiteContainerState(dbPath)
	require.True(t, ok, "container state must be readable")
	virtualPath := parser.VirtualSourcePath(dbPath, "ses-1")
	shadowPath := filepath.Join(t.TempDir(), "ses-1.json")
	require.NoError(t, os.WriteFile(shadowPath, []byte("{}"), 0o600))

	filePath := virtualPath
	session := db.Session{
		ID: "opencode:ses-1", Agent: string(parser.AgentOpenCode),
		Project: "project", Machine: "local", FilePath: &filePath,
	}
	require.NoError(t, archive.UpsertSession(t.Context(), session))
	require.NoError(t, archive.SetSessionDataVersion(t.Context(),
		session.ID, db.CurrentDataVersion(),
	))

	virtualSource := parser.SourceRef{
		Provider: parser.AgentOpenCode, DisplayPath: virtualPath,
		FingerprintKey: virtualPath, Key: virtualPath,
	}
	e.trustedSQLiteContainers = map[string]trustedSQLiteContainer{
		dbPath: {state: state},
	}
	e.BeginSQLiteContainerPass(
		[]parser.DiscoveredFile{{
			Agent: parser.AgentOpenCode, Path: virtualPath,
			ProviderSource: &virtualSource,
		}},
		map[string]parser.SQLiteContainerState{dbPath: state},
	)
	gateFile := parser.DiscoveredFile{
		Agent:          parser.AgentOpenCode,
		Path:           virtualPath,
		ProviderSource: &virtualSource,
	}
	require.True(t, e.sqliteContainerSourceFresh(t.Context(), gateFile), "the carried virtual source must be fresh")

	result, used := e.ProcessProviderFile(t.Context(), parser.DiscoveredFile{
		Agent:           parser.AgentOpenCode,
		Path:            virtualPath,
		ProviderSource:  &virtualSource,
		ProviderProcess: true,
	})
	require.True(t, used)
	require.NoError(t, result.Err)
	assert.True(t, result.Skip)
	assert.Equal(t, virtualPath, result.SqliteContainerResultPath,
		"an early gate return must retain its carried source path")

	shadowSource := virtualSource
	shadowSource.DisplayPath = shadowPath
	shadowSource.FingerprintKey = shadowPath
	shadowSource.Key = shadowPath
	shadow := parser.DiscoveredFile{
		Agent: parser.AgentOpenCode, Path: virtualPath,
		ProviderSource: &shadowSource,
	}
	assert.False(t, e.sqliteContainerSourceFresh(t.Context(), shadow),
		"a resolved storage shadow must not use the SQLite container gate")
}

// TestSQLiteContainerFullPassDropsUndiscoveredTrust pins the stale-trust
// cleanup: a complete full-discovery pass that finds no sources for a
// trusted container (fully shadowed by storage JSONs, or gone) must drop
// its trusted entry — the session set is no longer being maintained, and
// stale membership would gate-skip a row re-exposed by a later storage
// removal that leaves the DB untouched. Scoped and incomplete passes see
// only a subset of roots, so absence there proves nothing and the entry
// must survive.
func TestSQLiteContainerFullPassDropsUndiscoveredTrust(t *testing.T) {
	t.Parallel()
	t.Run("newer record stays untouched", func(t *testing.T) {
		t.Parallel()
		archive := dbtest.OpenTestDB(t)
		path, _ := syncfixture.NewContainerTestDB(t)
		state, ok := parser.StatSQLiteContainerState(path)
		require.True(t, ok)
		raw := `{"version":2,"verified_at":"1970-01-01T00:16:40Z"}`
		require.NoError(t, archive.SetSyncState(t.Context(), SqliteContainerSyncStatePrefix+path, raw))
		e := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
		for _, listed := range []bool{true, false} {
			e.BeginStreamingSQLiteContainerPass(map[string]parser.SQLiteContainerState{path: state})
			if listed {
				e.ContainerPass.discovered[path], e.ContainerPass.Completed[path] = 1, 1
				e.ContainerPass.FullDigestListed[path] = true
			}
			e.FinishSQLiteContainerPass(t.Context(), false, true)
			got, err := archive.GetSyncState(t.Context(), SqliteContainerSyncStatePrefix+path)
			require.NoError(t, err)
			assert.Equal(t, raw, got, "publication and cleanup preserve newer records")
		}
	})
}

func TestOpenCodeContainerDiscoveryReplacementMovesAdmission(t *testing.T) {
	t.Parallel()
	const (
		oldDB = "/data/opencode.db"
		newDB = "/data/opencode-legacy.db"
	)
	e := &Processor{Writer: &sessionwrite.Writer{}}
	e.BeginStreamingSQLiteContainerPass(map[string]parser.SQLiteContainerState{
		oldDB: {}, newDB: {},
	})
	oldFile := parser.DiscoveredFile{
		Agent: parser.AgentOpenCode,
		Path:  oldDB + "#session",
	}
	newFile := parser.DiscoveredFile{
		Agent: parser.AgentOpenCode,
		Path:  newDB + "#session",
	}
	e.NoteSQLiteContainerDiscovery(oldFile)
	e.UnNoteSQLiteContainerDiscovery(oldFile)
	e.NoteSQLiteContainerDiscovery(newFile)

	assert.Zero(t, e.ContainerPass.discovered[oldDB])
	assert.Equal(t, 1, e.ContainerPass.discovered[newDB])
}

func TestOpenCodePersistedVerificationAdmission(t *testing.T) {
	archive := dbtest.OpenTestDB(t)
	now := time.Unix(1000, 0)
	origNow := OpenCodeContainerDigestVerifyNow
	t.Cleanup(func() { OpenCodeContainerDigestVerifyNow = origNow })
	OpenCodeContainerDigestVerifyNow = func() time.Time { return now }
	for _, tc := range []struct {
		name                               string
		age                                time.Duration
		setup                              func(*Processor, *parser.SQLiteContainerState)
		absent, canceled                   bool
		localLegacy, localTimed, wantTrust bool
		raw                                string
		version                            int
		want                               bool
		wantNil, concurrent                bool
	}{
		{name: "watermark publication preserves deadline", age: time.Minute, want: true},
		{name: "force parse overrides a current stamp", wantNil: true, setup: func(e *Processor, _ *parser.SQLiteContainerState) { e.Writer.ForceParse = true }},
		{name: "force full parse overrides a current stamp", wantNil: true, setup: func(e *Processor, _ *parser.SQLiteContainerState) { e.ForceFullParse = true }},
		{name: "expired", age: OpenCodeContainerDigestVerifyInterval},
		{name: "future timestamp", age: -time.Second},
		{name: "absent", absent: true},
		{name: "untimed legacy trust", absent: true, localLegacy: true, wantTrust: true},
		{name: "timed authority without record", absent: true, localLegacy: true, localTimed: true},
		{name: "legacy trust with revoked record", raw: `{"version":1,"verified_at":"1970-01-01T00:16:40Z"}`, localLegacy: true},
		{name: "legacy trust with malformed record", raw: "{", localLegacy: true},
		{name: "changed counter", want: true, setup: func(_ *Processor, s *parser.SQLiteContainerState) { s.DBChangeCounter++ }},
		{name: "counter rollback", setup: func(_ *Processor, s *parser.SQLiteContainerState) { s.DBChangeCounter-- }},
		{name: "malformed record", raw: "{"},
		{name: "malformed timestamp", raw: `{"version":1,"verified_at":"invalid"}`},
		{name: "missing timestamp", version: 1},
		{name: "future record version", age: time.Minute, version: 2},
		{name: "replaced", setup: func(_ *Processor, s *parser.SQLiteContainerState) { s.DBInode++ }},
		{name: "missing identity", setup: func(_ *Processor, s *parser.SQLiteContainerState) { s.DBInode = 0 }},
		{name: "rewritten path", setup: func(e *Processor, _ *parser.SQLiteContainerState) {
			e.Writer.PathRewriter = func(s string) string { return s }
		}},
		{name: "read only", setup: func(e *Processor, _ *parser.SQLiteContainerState) {
			reader, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), archive.Path()))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			e.Writer.DB = reader
		}},
		{name: "read fails", canceled: true},
		{name: "one concurrent owner", concurrent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := syncfixture.NewContainerTestDB(t)
			state, ok := parser.StatSQLiteContainerState(path)
			require.True(t, ok)
			if !tc.absent {
				syncfixture.WriteSyncState(t, archive, SqliteContainerSyncStatePrefix+path, SqliteContainerVerification{Version: 1, State: state, VerifiedAt: now.Add(-tc.age)})
			}
			if tc.raw != "" {
				require.NoError(t, archive.SetSyncState(t.Context(), SqliteContainerSyncStatePrefix+path, tc.raw))
			}
			if tc.version != 0 {
				at := now.Add(-tc.age)
				if tc.name == "missing timestamp" {
					at = time.Time{}
				}
				raw, err := json.Marshal(SqliteContainerVerification{Version: tc.version, State: state, VerifiedAt: at})
				require.NoError(t, err)
				tc.raw = string(raw)
				require.NoError(t, archive.SetSyncState(t.Context(), SqliteContainerSyncStatePrefix+path, tc.raw))
			}
			e := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
			if tc.localLegacy {
				e.trustedSQLiteContainers = map[string]trustedSQLiteContainer{path: {state: state}}
				if tc.localTimed {
					e.DigestVerifiedAt = map[string]time.Time{path: now}
				}
			}
			if tc.setup != nil {
				tc.setup(e, &state)
			}
			ctx := t.Context()
			if tc.canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			states := map[string]parser.SQLiteContainerState{path: state}
			if tc.concurrent {
				results := make(chan bool, 2)
				for range 2 {
					go func() {
						processor := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
						err := processor.PrepareSQLiteContainerVerification(t.Context(), states)
						results <- err == nil && processor.SqliteContainerListsWatermarkOnly(states)(path)
					}()
				}
				owners := 0
				for range 2 {
					if <-results {
						owners++
					}
				}
				assert.Equal(t, 1, owners)
				return
			}
			err := e.PrepareSQLiteContainerVerification(ctx, states)
			if tc.canceled {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			fn := e.SqliteContainerListsWatermarkOnly(states)
			if tc.wantNil {
				assert.Nil(t, fn)
			}
			got := fn != nil && fn(path)
			assert.Equal(t, tc.want, got)
			if tc.version > 1 {
				raw, err := archive.GetSyncState(t.Context(), SqliteContainerSyncStatePrefix+path)
				require.NoError(t, err)
				assert.Equal(t, tc.raw, raw, "admission leaves unsupported records unchanged")
			}

			if tc.localLegacy {
				_, trusted := e.trustedSQLiteContainers[path]
				assert.Equal(t, tc.wantTrust, trusted)
				if tc.wantTrust {
					assert.Empty(t, e.DigestVerifiedAt)
				}
			}
			if tc.canceled {
				require.NoError(t, e.PrepareSQLiteContainerVerification(t.Context(), states))
				assert.True(t, e.SqliteContainerListsWatermarkOnly(map[string]parser.SQLiteContainerState{path: state})(path), "a successful read can restore trust after a transient error")
			}
			if tc.want {
				assert.True(t, now.Add(-tc.age).Equal(e.DigestVerifiedAt[path]))
			}
		})
	}
}
