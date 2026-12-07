//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func newDeferredPushFixture(t *testing.T) (resumeFixture, string) {
	t.Helper()
	pgURL := testPGURL(t)
	pg, err := Open(t.Context(), pgURL, pgPushTestSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	return resumeFixture{pg: pg, local: openResumeArchive(t), schema: pgPushTestSchema}, pgURL
}

func checkDeferredIndexes(t *testing.T, f resumeFixture, present bool) {
	t.Helper()
	for _, index := range contentSearchIndexesPG {
		exists, valid, err := pgServeIndexState(t.Context(), f.pg, f.schema, index.name)
		require.NoError(t, err)
		assert.Equal(t, present, exists, index.name)
		assert.Equal(t, present, valid, index.name)
	}
}

func TestPushDefersContentIndexes(t *testing.T) {
	for _, provisioned := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "provisioned"}[provisioned], func(t *testing.T) {
			f, _ := newDeferredPushFixture(t)
			if provisioned {
				require.NoError(t, EnsureSchema(t.Context(), f.pg, f.schema))
			}
			s := f.sync()
			s.schemaDone = false
			batches := 0
			s.afterPushBatch = func() {
				batches++
				checkDeferredIndexes(t, f, provisioned)
			}
			_, err := s.Push(t.Context(), false, nil)
			require.NoError(t, err)
			assert.Positive(t, batches)
			checkDeferredIndexes(t, f, true)
			assert.Len(t, f.sessionIDs(t), 3)
			var count int
			require.NoError(t, f.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM messages WHERE content LIKE '%old%'`).Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestPushDeferredIndexesAfterInterruption(t *testing.T) {
	for _, rebuild := range []string{"serve", "resume", "last_batch"} {
		t.Run(rebuild, func(t *testing.T) {
			f, pgURL := newDeferredPushFixture(t)
			s := f.sync()
			s.schemaDone = false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			batches := 0
			s.afterPushBatch = func() {
				batches++
				if rebuild != "last_batch" || batches == 3 {
					cancel()
				}
			}
			_, err := s.Push(ctx, false, nil)
			require.ErrorIs(t, err, context.Canceled)
			checkDeferredIndexes(t, f, false)
			if rebuild == "serve" {
				base, err := EnsureServeBaseSchema(t.Context(), f.pg, f.schema)
				require.NoError(t, err)
				checkDeferredIndexes(t, f, false)
				store, err := NewStore(t.Context(), pgURL, f.schema, true)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, store.Close()) })
				search := func() {
					t.Helper()
					page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "new", Mode: "substring", Sources: []string{"messages"}, IncludeOneShot: true})
					require.NoError(t, err)
					require.Len(t, page.Matches, 1)
					assert.Equal(t, "new", page.Matches[0].SessionID)
				}
				search()
				require.NoError(t, RunServeMaintenance(t.Context(), f.pg, f.schema, base))
				checkDeferredIndexes(t, f, true)
				search()
			}
			_, err = f.sync().Push(t.Context(), false, nil)
			require.NoError(t, err)
			checkDeferredIndexes(t, f, true)
			assert.Len(t, f.sessionIDs(t), 3)
		})
	}
}

func TestPushDeferredIndexesBusyLock(t *testing.T) {
	for _, cancelPush := range []bool{false, true} {
		t.Run(map[bool]string{false: "release", true: "cancel"}[cancelPush], func(t *testing.T) {
			f, _ := newDeferredPushFixture(t)
			s := f.sync()
			s.schemaDone = false
			require.NoError(t, s.EnsureSchema(t.Context()))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			err := withServeIndexAdvisoryLockPG(t.Context(), f.pg, f.schema, func(_ *sql.Conn, _ string) error {
				go func() {
					_, err := s.Push(ctx, false, nil)
					done <- err
				}()
				require.Eventually(t, func() bool {
					var saved bool
					err := f.pg.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM sync_metadata WHERE key LIKE 'push_marker:%')`).Scan(&saved)
					return err == nil && saved
				}, 10*time.Second, 100*time.Millisecond)
				select {
				case err := <-done:
					t.Fatalf("push completed while maintenance held the lock: %v", err)
				default:
				}
				if cancelPush {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				}
				return nil
			})
			require.NoError(t, err)
			if cancelPush {
				require.NoError(t, createServeTrigramIndexesPG(t.Context(), f.pg, f.schema))
			} else {
				require.NoError(t, <-done)
			}
			assert.Len(t, f.sessionIDs(t), 3)
			checkDeferredIndexes(t, f, true)
		})
	}
}

func TestPushDeferredIndexesRestrictedWriter(t *testing.T) {
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("PostgreSQL roles required")
	}
	f, pgURL := newDeferredPushFixture(t)
	s := f.sync()
	s.schemaDone = false
	require.NoError(t, s.EnsureSchema(t.Context()))
	const role = "agentsview_defer_schema_writer"
	_, err := f.pg.ExecContext(t.Context(), `CREATE ROLE `+role+` LOGIN PASSWORD 'test-password'`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pg.ExecContext(context.WithoutCancel(t.Context()), `DROP OWNED BY `+role+`; DROP ROLE `+role)
		assert.NoError(t, err)
	})
	_, err = f.pg.ExecContext(t.Context(), `GRANT USAGE ON SCHEMA `+f.schema+` TO `+role+`; GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA `+f.schema+` TO `+role+`; GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA `+f.schema+` TO `+role)
	require.NoError(t, err)
	parsed, err := url.Parse(pgURL)
	require.NoError(t, err)
	parsed.User = url.UserPassword(role, "test-password")
	writer, err := Open(t.Context(), parsed.String(), f.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	s.pg = writer
	result, err := s.Push(t.Context(), false, nil)
	require.ErrorContains(t, err, "building content search indexes")
	require.True(t, isInsufficientPrivilege(err))
	assert.Len(t, f.sessionIDs(t), 3)
	marker, err := f.local.GetSyncState(t.Context(), messageDialogueBackfillStateKey)
	require.NoError(t, err)
	assert.Equal(t, "1", marker)
	assert.True(t, result.Vectors.Skipped)
	checkDeferredIndexes(t, f, false)
	result, err = f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Zero(t, result.SessionsPushed)
	checkDeferredIndexes(t, f, true)
}

func TestPushDeferredIndexesReturnsBuildFailure(t *testing.T) {
	f, _ := newDeferredPushFixture(t)
	s := f.sync()
	s.schemaDone = false
	batches := 0
	s.afterPushBatch = func() {
		batches++
		if batches == 3 {
			_, err := f.pg.ExecContext(t.Context(), `ALTER TABLE messages RENAME TO messages_offline`)
			require.NoError(t, err)
		}
	}
	_, err := s.Push(t.Context(), false, nil)
	require.ErrorContains(t, err, "building content search indexes")
	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE messages_offline RENAME TO messages`)
	require.NoError(t, err)
}

func TestPushDeferredIndexBuildAllowsOtherWrites(t *testing.T) {
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("PostgreSQL concurrent index builds required")
	}
	f, _ := newDeferredPushFixture(t)
	s := f.sync()
	s.schemaDone = false
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	for _, index := range contentSearchIndexesPG {
		_, err := f.pg.ExecContext(t.Context(), `DROP INDEX `+index.name)
		require.NoError(t, err)
	}
	tx, err := f.pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), `UPDATE messages SET content = content WHERE session_id = 'old'`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.restoreContentSearchIndexes(ctx) }()
	require.Eventually(t, func() bool {
		var building bool
		err := f.pg.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index WHERE relid = 'messages'::regclass)`).Scan(&building)
		return err == nil && building
	}, 10*time.Second, 100*time.Millisecond)
	writeCtx, stopWrite := context.WithTimeout(t.Context(), 10*time.Second)
	defer stopWrite()
	_, err = f.pg.ExecContext(writeCtx, `UPDATE messages SET content = content WHERE session_id = 'new'`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)
	checkDeferredIndexes(t, f, true)
}

// An unavailable extension and a failing index build can share SQLSTATE
// 0A000, so exercise the actual DDL paths rather than classifying the code alone.
func TestPushDeferredIndexesUnavailableExtension(t *testing.T) {
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("PostgreSQL event triggers required")
	}
	for _, tc := range []struct{ tag, code string }{
		{"CREATE EXTENSION", "0A000"},
		{"CREATE EXTENSION", "58P01"},
		{"CREATE EXTENSION", "42501"},
		{"CREATE EXTENSION", "40P01"},
		{"CREATE INDEX", "0A000"},
	} {
		t.Run(tc.tag+"/"+tc.code, func(t *testing.T) {
			f, _ := newDeferredPushFixture(t)
			s := f.sync()
			s.schemaDone = false
			batches := 0
			s.afterPushBatch = func() {
				batches++
				if batches != 3 {
					return
				}
				_, err := f.pg.ExecContext(t.Context(), `CREATE FUNCTION reject_deferred_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated unavailable operation' USING ERRCODE = '`+tc.code+`'; END $$`)
				require.NoError(t, err)
				_, err = f.pg.ExecContext(t.Context(), `CREATE EVENT TRIGGER reject_deferred_ddl ON ddl_command_start WHEN TAG IN ('`+tc.tag+`') EXECUTE FUNCTION reject_deferred_ddl()`)
				require.NoError(t, err)
			}
			_, err := s.Push(t.Context(), false, nil)
			if tc.tag == "CREATE EXTENSION" && (tc.code == "58P01" || tc.code == "0A000") {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "building content search indexes")
			}
			assert.Len(t, f.sessionIDs(t), 3)
			checkDeferredIndexes(t, f, false)
		})
	}
}

func TestPushDeferredIndexesCockroachSchema(t *testing.T) {
	server, _ := testPGServer(t)
	if !server.cockroach {
		t.Skip("CockroachDB required")
	}
	f, _ := newDeferredPushFixture(t)
	s := f.sync()
	s.schemaDone = false
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Len(t, f.sessionIDs(t), 3)
}
