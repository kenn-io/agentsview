//go:build pgtest

package postgres

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func prepareToolSearchSchema(t *testing.T, schema string) (string, *Store) {
	t.Helper()
	url, store := prepareUsageSchema(t, schema)
	require.NoError(t, BuildToolSearchIndexes(t.Context(), store.DB(), schema, true))
	return url, store
}

type toolIndexAttemptTracer struct{ attempts atomic.Int32 }

func (tracer *toolIndexAttemptTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "CREATE INDEX CONCURRENTLY") {
		tracer.attempts.Add(1)
	}
	return ctx
}

func (*toolIndexAttemptTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPGToolSearchRestrictedPublisherDoesNotRepeatSetup(t *testing.T) {
	const schema = "agentsview_tool_index_restricted"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	ctx := t.Context()
	_, err := pg.ExecContext(ctx, `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	role := fmt.Sprintf("tool_search_restricted_%x", rand.Uint64())
	_, err = pg.ExecContext(ctx, `CREATE ROLE `+role)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pg.ExecContext(context.WithoutCancel(ctx), `DROP OWNED BY `+role+`; DROP ROLE `+role) })
	for _, grant := range []string{
		`GRANT USAGE ON SCHEMA ` + schema + ` TO ` + role,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + schema + ` TO ` + role,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ` + schema + ` TO ` + role,
	} {
		_, err = pg.ExecContext(ctx, grant)
		require.NoError(t, err)
	}
	cfg, err := pgx.ParseConfig(pgURL)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	tracer := &toolIndexAttemptTracer{}
	cfg.Tracer = tracer
	restricted := stdlib.OpenDB(*cfg)
	defer restricted.Close()
	restricted.SetMaxOpenConns(1)
	_, err = restricted.ExecContext(ctx, `SET ROLE `+role)
	require.NoError(t, err)
	syncer := &Sync{pg: restricted, schema: schema}
	require.NoError(t, syncer.EnsureSchema(ctx))
	require.True(t, syncer.schemaDone)
	require.Zero(t, tracer.attempts.Load())
	require.NoError(t, syncer.EnsureSchema(ctx))
	require.Zero(t, tracer.attempts.Load(), "a restricted publisher must not build indexes on push")
}

func TestPGToolSearchIndexConcurrentInstallers(t *testing.T) {
	for _, state := range []string{"absent", "invalid", "midbuild"} {
		t.Run(state, func(t *testing.T) {
			const schema = "agentsview_tool_index_concurrent"
			pgURL, store := prepareToolSearchSchema(t, schema)
			pg := store.DB()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			_, err := pg.ExecContext(ctx, `INSERT INTO sessions(id,machine,project,agent) VALUES('existing','machine','project','codex')`)
			require.NoError(t, err)
			_, err = pg.ExecContext(ctx, `INSERT INTO messages(session_id,ordinal,role,content) VALUES('existing',0,'assistant','hello')`)
			require.NoError(t, err)
			for _, index := range toolSearchIndexesPG {
				_, err = pg.ExecContext(ctx, `DROP INDEX `+index.name)
				require.NoError(t, err)
			}
			if state == "invalid" {
				writer, err := pg.BeginTx(ctx, nil)
				require.NoError(t, err)
				_, err = writer.ExecContext(ctx, `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
				require.NoError(t, err)
				buildCtx, stopBuild := context.WithCancel(ctx)
				built := make(chan error, 1)
				go func() {
					_, err := pg.ExecContext(buildCtx, `CREATE INDEX CONCURRENTLY idx_tool_calls_input_trgm ON tool_calls USING gin (input_json gin_trgm_ops)`)
					built <- err
				}()
				require.Eventually(t, func() bool {
					var found bool
					err := pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relname='idx_tool_calls_input_trgm')`).Scan(&found)
					return err == nil && found
				}, 20*time.Second, 10*time.Millisecond)
				stopBuild()
				require.Error(t, <-built)
				require.NoError(t, writer.Commit())
			}
			blocker, err := pg.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = blocker.Rollback() }()
			mode := "SHARE UPDATE EXCLUSIVE"
			if state == "midbuild" {
				mode = "ROW EXCLUSIVE"
			}
			_, err = blocker.ExecContext(ctx, `LOCK TABLE tool_calls, tool_result_events IN `+mode+` MODE`)
			require.NoError(t, err)
			type result struct {
				err      error
				valid    bool
				complete bool
			}
			results := make(chan result, 2)
			start := func(name string) {
				dsn, err := appendConnParams(pgURL, map[string]string{"application_name": name})
				require.NoError(t, err)
				conn, err := Open(ctx, dsn, schema, true)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				go func() {
					complete, err := createMissingToolSearchIndexesPG(ctx, conn, schema, true)
					valid := true
					for _, index := range toolSearchIndexesPG {
						valid = pgIndexValid(ctx, conn, schema, index.name) && valid
					}
					results <- result{err, valid, complete}
				}()
			}
			start("tool-index-a")
			require.Eventually(t, func() bool {
				var waiting bool
				err := pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='tool-index-a' AND wait_event_type='Lock' AND (query LIKE 'CREATE INDEX%' OR query LIKE 'DROP INDEX CONCURRENTLY%'))`).Scan(&waiting)
				return err == nil && waiting
			}, 20*time.Second, 10*time.Millisecond)
			start("tool-index-b")
			select {
			case got := <-results:
				require.NoError(t, got.err)
				require.False(t, got.valid)
				require.False(t, got.complete, "a contended build must remain retryable")
			case <-time.After(2 * time.Second):
				t.Fatal("second publisher waited for index creation")
			}
			require.ErrorContains(t, BuildToolSearchIndexes(ctx, pg, schema, true), "another build is running")
			var contenderLocks int
			require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.application_name='tool-index-b' AND l.locktype='advisory'`).Scan(&contenderLocks))
			require.Zero(t, contenderLocks)
			insertCtx, insertCancel := context.WithTimeout(ctx, 2*time.Second)
			_, err = pg.ExecContext(insertCtx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('existing',0,'test','test','input')`)
			insertCancel()
			require.NoError(t, err)
			require.NoError(t, blocker.Commit())
			got := <-results
			require.NoError(t, got.err)
			require.True(t, got.valid)
			require.True(t, got.complete)
		})
	}
}

func TestPGToolSearchIndexUpgrade(t *testing.T) {
	const schema = "agentsview_tool_index_upgrade"
	_, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	for _, index := range toolSearchIndexesPG {
		_, err := pg.ExecContext(t.Context(), `DROP INDEX `+index.name)
		require.NoError(t, err)
	}
	pg.SetMaxOpenConns(1)
	require.True(t, pushSchemaCurrent(t.Context(), pg))
	require.NoError(t, (&Sync{pg: pg, schema: schema}).EnsureSchema(t.Context()))
	for _, index := range toolSearchIndexesPG {
		require.False(t, pgIndexValid(t.Context(), pg, schema, index.name), index.name)
	}
	require.NoError(t, BuildToolSearchIndexes(t.Context(), pg, schema, true))
	for _, index := range toolSearchIndexesPG {
		require.True(t, pgIndexValid(t.Context(), pg, schema, index.name), index.name)
	}
}

func TestPGToolSearchIndexInstallKeepsToolWritesOpen(t *testing.T) {
	const schema = "agentsview_tool_index_writes"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := pg.ExecContext(ctx, `INSERT INTO sessions(id,machine,project,agent) VALUES('existing','machine','project','codex')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO messages(session_id,ordinal,role,content) VALUES('existing',0,'assistant','hello')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	blocker, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	dsn, err := appendConnParams(pgURL, map[string]string{"application_name": "tool-index-writes"})
	require.NoError(t, err)
	installer, err := Open(ctx, dsn, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = installer.Close() })
	result := make(chan error, 1)
	go func() { result <- BuildToolSearchIndexes(ctx, installer, schema, true) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='tool-index-writes' AND wait_event_type='Lock' AND query LIKE 'CREATE INDEX%tool_calls%')`).Scan(&waiting)
		return err == nil && waiting
	}, 20*time.Second, 10*time.Millisecond)
	insertCtx, insertCancel := context.WithTimeout(ctx, 2*time.Second)
	defer insertCancel()
	_, err = pg.ExecContext(insertCtx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('existing',0,'test','test','input')`)
	require.NoError(t, err)
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-result)
}

func TestPGToolSearchIndexInterruptedBuild(t *testing.T) {
	const schema = "agentsview_tool_index_interrupted"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	_, err := pg.ExecContext(t.Context(), `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	blocker, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(t.Context(), `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	dsn, err := appendConnParams(pgURL, map[string]string{"application_name": "tool-index-interrupted"})
	require.NoError(t, err)
	installer, err := Open(t.Context(), dsn, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = installer.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- BuildToolSearchIndexes(ctx, installer, schema, true) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pg.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='tool-index-interrupted' AND wait_event_type='Lock' AND query LIKE 'CREATE INDEX%')`).Scan(&waiting)
		return err == nil && waiting
	}, 20*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	require.Eventually(t, func() bool {
		var building bool
		err := pg.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='tool-index-interrupted' AND state='active' AND query LIKE 'CREATE INDEX%')`).Scan(&building)
		return err == nil && !building
	}, 20*time.Second, 10*time.Millisecond)
	require.NoError(t, blocker.Commit())
	var valid bool
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relname='idx_tool_calls_input_trgm'`).Scan(&valid))
	require.False(t, valid)
	require.NoError(t, BuildToolSearchIndexes(t.Context(), pg, schema, true))
	require.True(t, pgIndexValid(t.Context(), pg, schema, "idx_tool_calls_input_trgm"))
}

func TestPGToolSearchIndexContendedPushContinues(t *testing.T) {
	const schema = "agentsview_tool_index_busy_push"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := pg.ExecContext(ctx, `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	blocker, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	dsn, err := appendConnParams(pgURL, map[string]string{"application_name": "tool-index-busy-builder"})
	require.NoError(t, err)
	installer, err := Open(ctx, dsn, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = installer.Close() })
	built := make(chan error, 1)
	go func() { built <- BuildToolSearchIndexes(ctx, installer, schema, true) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='tool-index-busy-builder' AND wait_event_type='Lock' AND query LIKE 'CREATE INDEX%')`).Scan(&waiting)
		return err == nil && waiting
	}, 20*time.Second, 10*time.Millisecond)
	local := testDB(t)
	started := "2026-05-01T10:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "busy-push", Project: "project", Machine: "local", Agent: "claude", StartedAt: &started, MessageCount: 1}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: "busy-push", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ToolUseID: "call", InputJSON: "needle", ResultContent: "result"}}}}))
	publisher, err := New(ctx, pgURL, schema, local, "publisher", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = publisher.Close() })
	pushCtx, stopPush := context.WithTimeout(ctx, 5*time.Second)
	defer stopPush()
	result, err := publisher.Push(pushCtx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SessionsPushed)
	var input, output string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT input_json, result_content FROM tool_calls WHERE session_id='busy-push'`).Scan(&input, &output))
	require.Equal(t, "needle", input)
	require.Equal(t, "result", output)
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-built)
	_, err = publisher.Push(ctx, false, nil)
	require.NoError(t, err)
	for _, index := range toolSearchIndexesPG {
		require.True(t, pgIndexValid(ctx, pg, schema, index.name), index.name)
	}
}

func TestPGToolSearchOwnerInstallsMissingExtension(t *testing.T) {
	const schema = "agentsview_tool_index_extension"
	_, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	_, err := pg.ExecContext(t.Context(), `DROP EXTENSION pg_trgm CASCADE`)
	require.NoError(t, err)
	_, err = pg.ExecContext(t.Context(), `INSERT INTO sessions(id,machine,project,agent) VALUES('extension-test','machine','project','claude'); INSERT INTO tool_calls(session_id,message_ordinal,call_index,tool_name,category,input_json) VALUES('extension-test',0,0,'Read','Read','needle')`)
	require.NoError(t, err)
	role := fmt.Sprintf("tool_search_extension_%x", rand.Uint64())
	_, err = pg.ExecContext(t.Context(), `CREATE ROLE `+role+`; GRANT USAGE ON SCHEMA `+schema+` TO `+role+`; GRANT SELECT ON `+schema+`.tool_calls TO `+role)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pg.ExecContext(context.WithoutCancel(t.Context()), `RESET ROLE; DROP OWNED BY `+role+`; DROP ROLE `+role)
		require.NoError(t, err)
	})
	pg.SetMaxOpenConns(1)
	_, err = pg.ExecContext(t.Context(), `SET ROLE `+role)
	require.NoError(t, err)
	_, err = createMissingToolSearchIndexesPG(t.Context(), pg, schema, true)
	require.Error(t, err)
	var matches int
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM tool_calls WHERE input_json ILIKE '%needle%'`).Scan(&matches))
	require.Equal(t, 1, matches)
	_, err = pg.ExecContext(t.Context(), `RESET ROLE`)
	require.NoError(t, err)
	pg.SetMaxOpenConns(0)
	require.True(t, pushSchemaCurrent(t.Context(), pg))
	require.NoError(t, (&Sync{pg: pg, schema: schema}).EnsureSchema(t.Context()))
	require.NoError(t, BuildToolSearchIndexes(t.Context(), pg, schema, true))
	for _, index := range toolSearchIndexesPG {
		require.True(t, pgIndexValid(t.Context(), pg, schema, index.name), index.name)
	}
}

func TestPGToolSearchIndexTimeoutDoesNotStopPush(t *testing.T) {
	const schema = "agentsview_tool_index_timeout_push"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := pg.ExecContext(ctx, `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	blocker, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	local := testDB(t)
	started := "2026-05-01T10:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "timeout-push", Project: "project", Machine: "local", Agent: "claude", StartedAt: &started, MessageCount: 1}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: "timeout-push", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ToolUseID: "call", InputJSON: "needle"}}}}))
	dsn, err := appendConnParams(pgURL, map[string]string{"statement_timeout": "500ms"})
	require.NoError(t, err)
	publisher, err := New(ctx, dsn, schema, local, "publisher", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = publisher.Close() })
	result, err := publisher.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SessionsPushed)
	var input string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT input_json FROM tool_calls WHERE session_id='timeout-push'`).Scan(&input))
	require.Equal(t, "needle", input)
	require.NoError(t, blocker.Commit())
	require.NoError(t, BuildToolSearchIndexes(ctx, pg, schema, true))
	for _, index := range toolSearchIndexesPG {
		require.True(t, pgIndexValid(ctx, pg, schema, index.name), index.name)
	}
}

func TestPGToolSearchIndexDeadlineDoesNotStopPush(t *testing.T) {
	const schema = "agentsview_tool_index_deadline_push"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	ctx := t.Context()
	_, err := pg.ExecContext(ctx, `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	blocker, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	local := testDB(t)
	started := "2026-05-01T10:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "deadline-push", Project: "project", Machine: "local", Agent: "claude", StartedAt: &started, MessageCount: 1}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: "deadline-push", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ToolUseID: "call", InputJSON: "needle"}}}}))
	publisher, err := New(ctx, pgURL, schema, local, "publisher", true, storage.PusherOptions{})
	require.NoError(t, err)
	defer publisher.Close()
	pushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := publisher.Push(pushCtx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SessionsPushed)
	require.NoError(t, blocker.Commit())
	require.NoError(t, BuildToolSearchIndexes(ctx, pg, schema, true))
	for _, index := range toolSearchIndexesPG {
		require.True(t, pgIndexValid(ctx, pg, schema, index.name), index.name)
	}
}

type toolIndexGate struct{ ready, proceed chan struct{} }

func (g *toolIndexGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "CREATE INDEX") && strings.Contains(data.SQL, "idx_tool_calls_input_trgm") {
		close(g.ready)
		select {
		case <-g.proceed:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*toolIndexGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPGToolSearchIndexMigrationKeepsToolWritesOpen(t *testing.T) {
	const schema = "agentsview_tool_index_migration"
	pgURL, store := prepareToolSearchSchema(t, schema)
	pg := store.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := pg.ExecContext(ctx, `INSERT INTO sessions(id,machine,project,agent) VALUES('existing','machine','project','claude'); INSERT INTO messages(session_id,ordinal,role,content) VALUES('existing',0,'assistant','hello'); DROP INDEX idx_cursor_usage_events_dedup; DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	require.False(t, pushSchemaCurrent(ctx, pg))
	cfg, err := pgx.ParseConfig(pgURL)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	cfg.RuntimeParams["application_name"] = "tool-index-migration"
	gate := &toolIndexGate{ready: make(chan struct{}), proceed: make(chan struct{})}
	cfg.Tracer = gate
	installer := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = installer.Close() })
	require.NoError(t, (&Sync{pg: installer, schema: schema}).EnsureSchema(ctx))
	result := make(chan error, 1)
	go func() { result <- BuildToolSearchIndexes(ctx, installer, schema, true) }()
	select {
	case <-gate.ready:
	case <-ctx.Done():
		t.Fatal("migration did not reach the tool index")
	}
	blocker, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `LOCK TABLE tool_calls IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	close(gate.proceed)
	require.Eventually(t, func() bool {
		var waiting bool
		err := pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='tool-index-migration' AND wait_event_type='Lock' AND query LIKE 'CREATE INDEX%tool_calls%')`).Scan(&waiting)
		return err == nil && waiting
	}, 20*time.Second, 10*time.Millisecond)
	insertCtx, insertCancel := context.WithTimeout(ctx, 2*time.Second)
	defer insertCancel()
	_, err = pg.ExecContext(insertCtx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('existing',0,'Read','Read','needle')`)
	require.NoError(t, err)
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-result)
	require.True(t, pgIndexValid(ctx, pg, schema, "idx_tool_calls_input_trgm"))
}
