//go:build pgtest

package postgres

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/docbank/document/ocr"
)

func newExistingSessionBatchSync(
	t *testing.T, pgURL, schema string, local *db.DB, sequential bool,
) (*Sync, *latencyProxy) {
	t.Helper()
	proxy := startLatencyProxy(t, pgURL, roundTripCountDelay)
	syncer, err := New(t.Context(), proxy.url(t, pgURL), schema, local, "latency", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	require.NoError(t, syncer.EnsureSchema(t.Context()))
	syncer.pushBatchSize = 5
	syncer.sequentialExistingSessions = sequential
	return syncer, proxy
}

func TestPGPushExistingMetadataUpdateTakesFewRoundTrips(t *testing.T) {
	t.Parallel()
	const sessions, messages = 100, 10
	ctx := t.Context()
	pgURL := testPGURL(t)

	for _, sequential := range []bool{false, true} {
		local := testDB(t)
		schema := fmt.Sprintf("existing_round_trips_seq_%t", sequential)
		dropLatencySchema(t, pgURL, schema)
		syncer, proxy := newExistingSessionBatchSync(t, pgURL, schema, local, sequential)
		syncer.pushBatchSize = 0
		seedLatencyFixture(t, local, "meta", sessions, messages)

		initial, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, sessions, initial.SessionsPushed)
		require.Zero(t, initial.Errors)

		// Simulate a post-upgrade signal/data version metadata refresh across
		// all 100 sessions without altering any message content.
		for i := range sessions {
			id := fmt.Sprintf("meta-%d", i)
			require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
				Outcome:           "completed",
				OutcomeConfidence: "high",
				QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
			}))
			require.NoError(t, local.SetSessionDataVersion(ctx, id, db.CurrentDataVersion()))
		}

		before := proxy.roundTrips.Load()
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		trips := proxy.roundTrips.Load() - before
		require.Zero(t, result.Errors)
		require.Equal(t, sessions, result.SessionsPushed)
		require.Zero(t, result.MessagesPushed)
		t.Logf("sequential=%t: %d round trips for %d existing metadata-only sessions", sequential, trips, sessions)
		if sequential {
			assert.Greater(t, trips, int64(5*sessions))
		} else {
			assert.Less(t, trips, int64(sessions))
		}

		var updatedCount int
		require.NoError(t, syncer.pg.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sessions WHERE quality_signal_version = $1 AND data_version = $2`,
			db.CurrentQualitySignalVersion, db.CurrentDataVersion(),
		).Scan(&updatedCount))
		assert.Equal(t, sessions, updatedCount)
	}
}

func TestPGPushExistingSessionBatchMatchesSequentialWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pgURL := testPGURL(t)
	batchedLocal, sequentialLocal := twinNewSessionBatchArchives(t)
	dropLatencySchema(t, pgURL, "existing_batched")
	dropLatencySchema(t, pgURL, "existing_sequential")
	batched, batchedProxy := newExistingSessionBatchSync(t, pgURL, "existing_batched", batchedLocal, false)
	sequential, sequentialProxy := newExistingSessionBatchSync(t, pgURL, "existing_sequential", sequentialLocal, true)
	seedNewSessionBatchPGState(t, batched)
	seedNewSessionBatchPGState(t, sequential)

	// Initial load populates every table.
	for _, s := range []*Sync{batched, sequential} {
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Zero(t, res.Errors)
	}
	assertNewSessionBatchTablesEqual(t, sequential, batched)

	// Apply a mixed set of post-upgrade updates identically to both local DBs:
	// metadata-only updates, no-op local_modified_at bump, child-table updates
	// (secret findings, friction, plan usage, session totals, image text),
	// one transcript append, and one brand-new session.
	for _, local := range []*db.DB{batchedLocal, sequentialLocal} {
		// Metadata-only update on plain-0.
		require.NoError(t, local.UpdateSessionSignals(ctx, "plain-0", db.SessionSignalUpdate{
			Outcome:           "completed",
			OutcomeConfidence: "high",
			QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		}))
		// Update secret findings on plain-1.
		require.NoError(t, local.ReplaceSessionSecretFindings(ctx, "plain-1", []db.SecretFinding{{
			SessionID: "plain-1", RuleName: "gh-token", Confidence: "high", LocationKind: "message",
			MessageOrdinal: 1, MatchStart: 0, MatchEnd: 4, RedactedMatch: "ghp_****", RulesVersion: "v2",
		}}, 1, "v2"))
		// Update friction on plain-2.
		updatedFriction := testFrictionRows("plain-2")
		updatedFriction[0].Title = "Updated friction title"
		require.NoError(t, local.UpdateSessionSignals(ctx, "plain-2", db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{
				Findings: updatedFriction, RulesVersion: friction.RulesVersion, Hash: db.FrictionHash(updatedFriction, friction.RulesVersion),
			},
		}))
		// Update plan usage on plain-3.
		updatedPlan := fullPlanUsage()
		updatedPlan.WeeklyPercent = new(42.5)
		require.NoError(t, local.ReplaceSessionPlanUsage(ctx, "plain-3", updatedPlan))
		// Update session total on plain-4.
		require.NoError(t, local.ReplaceSessionUsageTotal(ctx, "plain-4", &db.SessionUsageTotal{
			Source: "agent", Models: []db.SessionUsageTotalModel{{Model: "model-a", InputTokens: 25, OutputTokens: 12}},
		}))
		// Unchanged metadata bump (0-row upsert path) on plain-5.
		require.NoError(t, local.SetSessionDataVersion(ctx, "plain-5", 0))
		// Update image text on image session.
		rawImg := `[{"type":"input_image","image_url":"data:image/png;base64,` +
			base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimage")) + `"}]`
		require.NoError(t, local.SaveImageText(ctx, db.RetainedToolResultImages(rawImg)[0].SHA256,
			ocr.Identity{Fingerprint: "proc-a", Provider: "test", Model: "model", Revision: "r2"}, "invoice 9999", false))
		// Bump vibe session with alias unchanged.
		require.NoError(t, local.SetSessionDataVersion(ctx, "vibe:abc", db.CurrentDataVersion()))
		// Append a transcript message to commit-live so the same batch mixes
		// existing metadata-only sessions and a transcript-changed session.
		require.NoError(t, local.InsertMessages(ctx, []db.Message{{
			SessionID: "commit-live", Ordinal: 99, Role: "user", Content: "follow-up", ContentLength: 9,
		}}))
		// Add a brand-new session in the same push.
		seedLatencyFixture(t, local, "added-later", 1, 2)
	}

	push := func(syncer *Sync, proxy *latencyProxy) (storage.PushResult, int64) {
		t.Helper()
		before := proxy.roundTrips.Load()
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		return result, proxy.roundTrips.Load() - before
	}
	batchedResult, batchedTrips := push(batched, batchedProxy)
	sequentialResult, sequentialTrips := push(sequential, sequentialProxy)
	assert.Equal(t, sequentialResult.SessionsPushed, batchedResult.SessionsPushed)
	assert.Equal(t, sequentialResult.MessagesPushed, batchedResult.MessagesPushed)
	assert.Equal(t, sequentialResult.SkippedConflicts, batchedResult.SkippedConflicts)
	assert.Equal(t, sequentialResult.Errors, batchedResult.Errors)
	t.Logf("existing update push: %d round trips batched, %d one statement at a time", batchedTrips, sequentialTrips)
	assert.Less(t, batchedTrips, sequentialTrips)
	assertNewSessionBatchTablesEqual(t, sequential, batched)

	// Second pass: exercise metadata-only commit-link diff (without transcript
	// append) and child-row deletions across secret findings, friction, plan
	// usage, and session totals.
	for _, local := range []*db.DB{batchedLocal, sequentialLocal} {
		_, err := local.StoreTrailerCommitLinks(ctx, "trailer-repo", "https://github.com/example/trailer-repo.git", []gitlog.TrailerCommit{{
			SHA:         strings.Repeat("9", 40),
			Sessions:    []string{"claude:commit-trailer"},
			Subject:     "metadata-only commit link",
			CommittedAt: "2026-10-01T00:01:00Z",
		}})
		require.NoError(t, err)
		require.NoError(t, local.BumpLocalModifiedAt(ctx, "commit-trailer"))
		require.NoError(t, local.ReplaceSessionSecretFindings(ctx, "plain-1", nil, 1, "v3"))
		require.NoError(t, local.UpdateSessionSignals(ctx, "plain-2", db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{
				Findings: nil, RulesVersion: friction.RulesVersion, Hash: db.FrictionHash(nil, friction.RulesVersion),
			},
		}))
		require.NoError(t, local.ReplaceSessionPlanUsage(ctx, "plain-3", nil))
		require.NoError(t, local.ReplaceSessionUsageTotal(ctx, "plain-4", nil))
	}
	batchedDeleteRes, _ := push(batched, batchedProxy)
	sequentialDeleteRes, _ := push(sequential, sequentialProxy)
	assert.Equal(t, sequentialDeleteRes.SessionsPushed, batchedDeleteRes.SessionsPushed)
	assert.Equal(t, sequentialDeleteRes.Errors, batchedDeleteRes.Errors)
	assertNewSessionBatchTablesEqual(t, sequential, batched)
}

func TestPGPushExistingSessionBatchHandlesConcurrentOwnershipAndExclusion(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		inject         func(t *testing.T, s *Sync) <-chan error
		wantConflicts  int
		wantStillInPG  bool
		wantOwnerAfter string
	}{
		{
			name: "concurrent_owner_takeover_waits_for_push_lock",
			inject: func(t *testing.T, s *Sync) <-chan error {
				done := make(chan error, 1)
				go func() {
					_, err := s.pg.ExecContext(t.Context(),
						`UPDATE sessions SET machine = 'other-machine', owner_marker = 'other-marker' WHERE id = 'race-0'`)
					done <- err
				}()
				// The push holds the session lock until commit. Wait for the
				// takeover to reach that lock, then let the push finish.
				require.Eventually(t, func() bool {
					var waiting bool
					err := s.pg.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'UPDATE sessions SET machine%' AND pid <> pg_backend_pid())`).Scan(&waiting)
					return err == nil && waiting
				}, 10*time.Second, time.Second)
				return done
			},
			wantConflicts:  0,
			wantStillInPG:  true,
			wantOwnerAfter: "other-marker",
		},
		{
			name: "concurrent_exclusion",
			inject: func(t *testing.T, s *Sync) <-chan error {
				_, err := s.pg.ExecContext(t.Context(), `INSERT INTO excluded_sessions (id) VALUES ('race-0')`)
				require.NoError(t, err)
				return nil
			},
			wantConflicts: 0,
			wantStillInPG: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pgURL := testPGURL(t)
			local := testDB(t)
			schema := "existing_race_" + tc.name
			dropLatencySchema(t, pgURL, schema)
			syncer, _ := newExistingSessionBatchSync(t, pgURL, schema, local, false)
			seedLatencyFixture(t, local, "race", 3, 2)

			initial, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			require.Equal(t, 3, initial.SessionsPushed)

			for _, id := range []string{"race-0", "race-1", "race-2"} {
				require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
					Outcome:           "completed",
					OutcomeConfidence: "high",
					QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
				}))
			}

			var once sync.Once
			var injected <-chan error
			syncer.beforeExistingSessionBatch = func() {
				once.Do(func() { injected = tc.inject(t, syncer) })
			}

			res, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Zero(t, res.Errors)
			assert.Equal(t, tc.wantConflicts, res.SkippedConflicts)
			if injected != nil {
				require.NoError(t, <-injected)
			}

			// Sibling sessions in the same batch must still receive their update.
			for _, id := range []string{"race-1", "race-2"} {
				var v int
				require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT quality_signal_version FROM sessions WHERE id = $1`, id).Scan(&v))
				assert.Equal(t, db.CurrentQualitySignalVersion, v, id)
			}

			var owner string
			err = syncer.pg.QueryRowContext(ctx, `SELECT owner_marker FROM sessions WHERE id = 'race-0'`).Scan(&owner)
			if tc.wantStillInPG {
				require.NoError(t, err)
				assert.Equal(t, tc.wantOwnerAfter, owner)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestPGPushCorruptPlanUsageJSONDoesNotWedgePush(t *testing.T) {
	t.Parallel()

	t.Run("local_corrupt_json_counts_error_and_pushes_siblings", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		pgURL := testPGURL(t)
		local := testDB(t)
		const schema = "corrupt_local_json"
		dropLatencySchema(t, pgURL, schema)
		syncer, _ := newExistingSessionBatchSync(t, pgURL, schema, local, false)
		syncer.pushBatchSize = 5
		seedLatencyFixture(t, local, "corrupt", 3, 2)
		for _, id := range []string{"corrupt-0", "corrupt-1", "corrupt-2"} {
			require.NoError(t, local.ReplaceSessionPlanUsage(ctx, id, fullPlanUsage()))
		}
		initial, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, initial.SessionsPushed)

		// Corrupt one local session's groups_json so encoding/json/v2 returns
		// jsontext: unexpected EOF (wrapping io.ErrUnexpectedEOF). It must be
		// isolated to that session rather than retried as a transient PG error.
		rawSQLite, err := sql.Open("sqlite3", local.Path())
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawSQLite.Close() })
		_, err = rawSQLite.ExecContext(ctx, `UPDATE session_plan_usage SET groups_json = '' WHERE session_id = 'corrupt-0'`)
		require.NoError(t, err)
		for _, id := range []string{"corrupt-0", "corrupt-1", "corrupt-2"} {
			require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
				Outcome:           "completed",
				OutcomeConfidence: "high",
				QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
			}))
		}

		res, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, res.Errors)
		assert.Equal(t, 2, res.SessionsPushed)
		for _, id := range []string{"corrupt-1", "corrupt-2"} {
			var v int
			require.NoError(t, syncer.pg.QueryRowContext(ctx,
				`SELECT quality_signal_version FROM sessions WHERE id = $1`, id,
			).Scan(&v))
			assert.Equal(t, db.CurrentQualitySignalVersion, v, id)
		}
	})

	t.Run("pg_corrupt_json_falls_back_to_sequential_and_repairs", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		pgURL := testPGURL(t)
		local := testDB(t)
		const schema = "corrupt_pg_json"
		dropLatencySchema(t, pgURL, schema)
		syncer, _ := newExistingSessionBatchSync(t, pgURL, schema, local, false)
		syncer.pushBatchSize = 5
		seedLatencyFixture(t, local, "pgcorrupt", 3, 2)
		for _, id := range []string{"pgcorrupt-0", "pgcorrupt-1", "pgcorrupt-2"} {
			require.NoError(t, local.ReplaceSessionPlanUsage(ctx, id, fullPlanUsage()))
		}
		initial, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, initial.SessionsPushed)

		// Corrupt one PG row's groups_json; the preload scan must fall back to
		// sequential writes (which replace the row) instead of aborting.
		_, err = syncer.pg.ExecContext(ctx, `UPDATE session_plan_usage SET groups_json = '' WHERE session_id = 'pgcorrupt-0'`)
		require.NoError(t, err)
		for _, id := range []string{"pgcorrupt-0", "pgcorrupt-1", "pgcorrupt-2"} {
			require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
				Outcome:           "completed",
				OutcomeConfidence: "high",
				QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
			}))
		}

		res, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res.Errors)
		assert.Equal(t, 3, res.SessionsPushed)

		var groupsJSON string
		require.NoError(t, syncer.pg.QueryRowContext(ctx,
			`SELECT groups_json FROM session_plan_usage WHERE session_id = 'pgcorrupt-0'`,
		).Scan(&groupsJSON))
		assert.NotEmpty(t, groupsJSON)
	})
}
