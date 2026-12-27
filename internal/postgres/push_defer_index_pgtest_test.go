//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"log"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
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
		})
	}
}

func TestPushDeferredIndexesAfterInterruption(t *testing.T) {
	f, pgURL := newDeferredPushFixture(t)
	s := f.sync()
	s.schemaDone = false
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.afterPushBatch = cancel
	_, err := s.Push(ctx, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	checkDeferredIndexes(t, f, false)
	base, err := EnsureServeBaseSchema(t.Context(), f.pg, f.schema)
	require.NoError(t, err)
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
}

func TestPushDeferredIndexesAfterCachedSchema(t *testing.T) {
	f, pgURL := newDeferredPushFixture(t)
	first := newCacheTestSync(t, pgURL, f.schema, f.local)
	require.NoError(t, first.EnsureSchema(t.Context()))
	checkDeferredIndexes(t, f, false)

	second := newCacheTestSync(t, pgURL, f.schema, f.local)
	_, err := second.Push(t.Context(), false, nil)
	require.NoError(t, err)
	checkDeferredIndexes(t, f, true)
}

type busyLockLog chan struct{}

func (c busyLockLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "another process is building indexes") {
		select {
		case c <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestPushDeferredIndexesBusyLock(t *testing.T) {
	f, _ := newDeferredPushFixture(t)
	s := f.sync()
	s.schemaDone = false
	require.NoError(t, s.EnsureSchema(t.Context()))
	done := make(chan error, 1)
	busy := make(busyLockLog, 1)
	previousOutput := log.Writer()
	log.SetOutput(busy)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	err := withServeIndexAdvisoryLockPG(t.Context(), f.pg, f.schema, func(_ *sql.Conn, _ string) error {
		go func() {
			_, err := s.Push(t.Context(), false, nil)
			done <- err
		}()
		select {
		case <-busy:
		case err := <-done:
			t.Fatalf("push completed while maintenance held the lock: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("push did not report the busy index lock")
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, <-done)
	assert.Len(t, f.sessionIDs(t), 3)
	checkDeferredIndexes(t, f, true)
}

func TestPushExistingSchemaMissingIndexRestrictedWriter(t *testing.T) {
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("PostgreSQL roles required")
	}
	f, pgURL := newDeferredPushFixture(t)
	require.NoError(t, EnsureSchema(t.Context(), f.pg, f.schema))
	// Only the owner can widen the counters of an older schema.
	_, err := f.pg.ExecContext(t.Context(), `DROP INDEX idx_messages_thinking_trgm;
		ALTER TABLE sessions ALTER COLUMN peak_context_tokens TYPE INT`)
	require.NoError(t, err)
	const role = "agentsview_existing_schema_writer"
	_, err = f.pg.ExecContext(t.Context(), `CREATE ROLE `+role+` LOGIN PASSWORD 'test-password'`)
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
	s := f.sync()
	s.schemaDone = false
	s.pg = writer
	_, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Len(t, f.sessionIDs(t), 3)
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
	dbtest.SeedRetainedCommitLink(t, f.local, "retained", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	result, err := s.Push(t.Context(), false, nil)
	require.ErrorContains(t, err, "building content search indexes")
	require.True(t, isInsufficientPrivilege(err))
	assert.Len(t, f.sessionIDs(t), 3)
	marker, err := f.local.GetSyncState(t.Context(), messageDialogueBackfillStateKey)
	require.NoError(t, err)
	assert.Equal(t, "1", marker)
	assert.True(t, result.Vectors.Skipped)
	var retained int
	require.NoError(t, f.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM retained_commit_links WHERE session_id = $1`, "retained").Scan(&retained))
	assert.Equal(t, 1, retained)
	checkDeferredIndexes(t, f, false)
	require.NoError(t, createServeTrigramIndexesPG(t.Context(), f.pg, f.schema))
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
