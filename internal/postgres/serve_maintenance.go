package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"go.kenn.io/agentsview/internal/db"
)

type serveBaseSchemaResult struct {
	tokenCoverageColumnsAdded bool
	usageCountersPending      bool
}

type serveMaintenanceState struct {
	mu                   sync.Mutex
	needed               bool
	watchUsageOnly       bool
	schema               string
	base                 serveBaseSchemaResult
	started              bool
	closed               bool
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	usageCountersPending atomic.Bool
	retryBase            time.Duration
}

type namedIndexPG struct {
	name string
	ddl  string
}

var (
	serveCoreBaseDDL, serveCoreIndexes                  = splitServeDDL(coreDDL)
	serveFrictionBaseDDL, serveFrictionIndexes          = splitServeDDL(frictionDDL)
	serveFrictionReviewBaseDDL, serveFrictionReviewIdxs = splitServeDDL(frictionReviewDDL)
)

// splitServeDDL separates CREATE TABLE / CREATE UNIQUE INDEX statements from
// non-unique secondary CREATE INDEX IF NOT EXISTS statements so pg serve can
// establish base tables before listening and build secondary indexes
// concurrently in background maintenance.
func splitServeDDL(ddl string) (string, []namedIndexPG) {
	var baseStmts []string
	var indexes []namedIndexPG
	for _, raw := range splitSQLStatementsPG(ddl) {
		stmt := strings.TrimSpace(raw)
		if stmt == "" {
			continue
		}
		header := stripLeadingSQLComments(stmt)
		if header == "" {
			continue
		}
		if name, ok := extractNonUniqueCreateIndexName(header); ok {
			indexes = append(indexes, namedIndexPG{name: name, ddl: stmt})
			continue
		}
		baseStmts = append(baseStmts, stmt+";")
	}
	return strings.Join(baseStmts, "\n\n"), indexes
}

// splitSQLStatementsPG splits a PostgreSQL DDL script on top-level semicolons,
// ignoring semicolons inside single-line comments, nested block comments,
// single-quoted literals, double-quoted identifiers, and dollar-quoted strings.
func splitSQLStatementsPG(ddl string) []string {
	var stmts []string
	start := 0
	for i := 0; i < len(ddl); {
		switch {
		case ddl[i] == '-' && i+1 < len(ddl) && ddl[i+1] == '-':
			i += 2
			for i < len(ddl) && ddl[i] != '\n' {
				i++
			}
		case ddl[i] == '/' && i+1 < len(ddl) && ddl[i+1] == '*':
			i = skipPGBlockComment(ddl, i)
		case ddl[i] == '\'' || ddl[i] == '"':
			i = skipPGQuoted(ddl, i, ddl[i])
		case ddl[i] == '$':
			if tag, ok := parsePGDollarTag(ddl, i); ok {
				i += len(tag)
				if end := strings.Index(ddl[i:], tag); end >= 0 {
					i += end + len(tag)
				} else {
					i = len(ddl)
				}
				continue
			}
			i++
		case ddl[i] == ';':
			stmts = append(stmts, ddl[start:i])
			i++
			start = i
		default:
			i++
		}
	}
	if start < len(ddl) {
		stmts = append(stmts, ddl[start:])
	}
	return stmts
}

func skipPGQuoted(s string, start int, quote byte) int {
	i := start + 1
	for i < len(s) {
		if s[i] == quote {
			i++
			if i < len(s) && s[i] == quote {
				i++
				continue
			}
			break
		}
		i++
	}
	return i
}

func skipPGBlockComment(s string, start int) int {
	depth := 1
	i := start + 2
	for i < len(s) && depth > 0 {
		if s[i] == '/' && i+1 < len(s) && s[i+1] == '*' {
			depth++
			i += 2
			continue
		}
		if s[i] == '*' && i+1 < len(s) && s[i+1] == '/' {
			depth--
			i += 2
			continue
		}
		i++
	}
	return i
}

func parsePGDollarTag(s string, start int) (string, bool) {
	if start >= len(s) || s[start] != '$' {
		return "", false
	}
	j := start + 1
	if j < len(s) && s[j] == '$' {
		return "$$", true
	}
	if j >= len(s) || !isPGIdentStart(s[j]) {
		return "", false
	}
	j++
	for j < len(s) && isPGIdentPart(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[start : j+1], true
	}
	return "", false
}

func isPGIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isPGIdentPart(b byte) bool {
	return isPGIdentStart(b) || (b >= '0' && b <= '9')
}

func stripLeadingSQLComments(stmt string) string {
	for {
		stmt = strings.TrimSpace(stmt)
		switch {
		case strings.HasPrefix(stmt, "--"):
			if idx := strings.IndexByte(stmt, '\n'); idx >= 0 {
				stmt = stmt[idx+1:]
			} else {
				return ""
			}
		case strings.HasPrefix(stmt, "/*"):
			stmt = stmt[skipPGBlockComment(stmt, 0):]
		default:
			return stmt
		}
	}
}

func extractNonUniqueCreateIndexName(header string) (string, bool) {
	const prefix = "CREATE INDEX IF NOT EXISTS "
	upper := strings.ToUpper(header)
	if !strings.HasPrefix(upper, prefix) {
		return "", false
	}
	rest := strings.TrimSpace(header[len(prefix):])
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", false
	}
	return fields[0], true
}

var partialIndexesPG = []namedIndexPG{
	{"idx_messages_direct_skills", `CREATE INDEX IF NOT EXISTS idx_messages_direct_skills ON messages(session_id) WHERE direct_skills <> ''`},
	{"idx_sessions_termination_status", `CREATE INDEX IF NOT EXISTS idx_sessions_termination_status ON sessions(termination_status)`},
	{"idx_sessions_raw_group", `CREATE INDEX IF NOT EXISTS idx_sessions_raw_group ON sessions(raw_group_id) WHERE raw_group_id <> ''`},
	// Match SQLite's bounded Activity terminal-event lookup, including
	// completions that outlive a session's ended_at metadata.
	{"idx_tool_result_events_terminal", `CREATE INDEX IF NOT EXISTS idx_tool_result_events_terminal
		 ON tool_result_events(session_id, timestamp)
		 WHERE source = 'tool_execution'
		   AND status IN ('completed', 'errored')
		   AND timestamp IS NOT NULL`},
	{"idx_sessions_cwd", `CREATE INDEX IF NOT EXISTS idx_sessions_cwd
		 ON sessions(cwd) WHERE cwd != ''`},
	{"idx_sessions_project_git_branch", `CREATE INDEX IF NOT EXISTS idx_sessions_project_git_branch
		 ON sessions(project, git_branch) WHERE git_branch != ''`},
	{"idx_messages_compact_boundary", `CREATE INDEX IF NOT EXISTS idx_messages_compact_boundary
		 ON messages(session_id, ordinal) WHERE is_compact_boundary = TRUE`},
	{"idx_messages_sidechain", `CREATE INDEX IF NOT EXISTS idx_messages_sidechain
		 ON messages(session_id) WHERE is_sidechain = TRUE`},
	{"idx_messages_source_uuid", `CREATE INDEX IF NOT EXISTS idx_messages_source_uuid
		 ON messages(source_uuid) WHERE source_uuid != ''`},
	{"idx_messages_usage_covering", `CREATE INDEX IF NOT EXISTS idx_messages_usage_covering
		 ON messages(timestamp, session_id, ordinal, model,
		             claude_message_id, claude_request_id)
		 WHERE token_usage != ''
		   AND model != ''
		   AND model != '<synthetic>'`},
	// idx_messages_usage_counters_missing finds the rows
	// backfillMessageUsageCountersPG fills. Push writes the counters,
	// so the index stays empty unless an older binary pushes.
	{"idx_messages_usage_counters_missing", `CREATE INDEX IF NOT EXISTS idx_messages_usage_counters_missing
		 ON messages(session_id, ordinal)
		 WHERE usage_output_tokens IS NULL`},
	{"idx_messages_activity_timestamp", `CREATE INDEX IF NOT EXISTS idx_messages_activity_timestamp
		 ON messages(timestamp, session_id, ordinal)
		 WHERE timestamp IS NOT NULL`},
	{"idx_sessions_has_secret", `CREATE INDEX IF NOT EXISTS idx_sessions_has_secret
		 ON sessions(secret_leak_count) WHERE secret_leak_count > 0`},
	// idx_sessions_labels backs the label filter's array containment,
	// SQLite probes the session_labels primary key (session_id, label).
	{"idx_sessions_labels", `CREATE INDEX IF NOT EXISTS idx_sessions_labels
		 ON sessions USING GIN (labels)`},
	// idx_tool_calls_file_path backs the cross-session Recent Edits feed.
	// Created here, after the file_path column migration, mirroring the
	// SQLite partial index so legacy schemas migrate cleanly.
	{"idx_tool_calls_file_path", `CREATE INDEX IF NOT EXISTS idx_tool_calls_file_path
		 ON tool_calls(file_path) WHERE file_path IS NOT NULL`},
	// idx_messages_session_role backs the dense-flow unit-range boundary
	// fetch (user ordinals by session), mirroring the SQLite index.
	{"idx_messages_session_role", `CREATE INDEX IF NOT EXISTS idx_messages_session_role
		 ON messages(session_id, role)`},
}

// EnsureServeBaseSchema runs only the minimal schema/table/column bootstrap
// needed before pg serve binds HTTP and verifies schema compatibility. Heavy
// index builds (including secondary B-tree and GIN trigram indexes), O(N)
// backfills, and table-lock trigger upgrades run asynchronously in
// RunServeMaintenance after HTTP readiness.
func EnsureServeBaseSchema(
	ctx context.Context, pg *sql.DB, schema string,
) (serveBaseSchemaResult, error) {
	start := time.Now()
	var result serveBaseSchemaResult
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return result, fmt.Errorf("invalid schema name: %w", err)
	}
	if err := CheckDataVersionCompat(ctx, pg); err != nil {
		return result, err
	}
	if _, err := pg.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+quoted); err != nil {
		return result, fmt.Errorf("creating pg schema: %w", err)
	}
	if _, err := pg.ExecContext(ctx, serveCoreBaseDDL); err != nil {
		return result, fmt.Errorf("creating pg tables: %w", err)
	}
	_ = ensureFrustrationCountsPG(ctx, pg)
	if _, err := pg.ExecContext(ctx, serveFrictionBaseDDL); err != nil {
		return result, fmt.Errorf("creating pg friction tables: %w", err)
	}
	if _, err := pg.ExecContext(ctx, serveFrictionReviewBaseDDL); err != nil {
		return result, fmt.Errorf("creating pg friction review tables: %w", err)
	}
	if err := backfillFrictionDigestSkippedPG(ctx, pg); err != nil {
		return result, err
	}
	if err := ensureRawIngestSchemaPG(ctx, pg); err != nil {
		return result, err
	}

	alters := schemaColumnMigrations()
	existingColumns, err := loadExistingColumns(
		ctx, pg, alters,
		"usage_events", "cursor_usage_events", "model_pricing",
		"model_pricing_bands",
	)
	if err != nil {
		return result, err
	}
	if err := migrateMoneyColumnsPG(ctx, pg, existingColumns); err != nil {
		return result, err
	}
	if err := migratePricingLayoutPG(ctx, pg); err != nil {
		return result, err
	}
	addedColumns, err := ensureColumns(ctx, pg, existingColumns, alters)
	if err != nil {
		return result, err
	}
	if err := widenTokenColumnsPG(ctx, pg); err != nil {
		return result, err
	}
	usageColumnsAdded := slices.Contains(addedColumns, "usage_output_tokens") ||
		slices.Contains(addedColumns, "usage_web_search_requests")
	for _, column := range addedColumns {
		switch column {
		case "has_total_output_tokens", "has_peak_context_tokens",
			"has_context_tokens", "has_output_tokens":
			result.tokenCoverageColumnsAdded = true
		}
	}
	usagePending, err := pgUsageCountersBackfillPending(ctx, pg, schema, usageColumnsAdded)
	if err != nil {
		return result, err
	}
	result.usageCountersPending = usagePending
	if _, err := ensureVectorBaseSchemaPG(ctx, pg); err != nil {
		log.Printf("pg schema: vector schema setup failed: %v", err)
	}
	log.Printf(
		"pg schema: base serve bootstrap completed in %s (%d column(s) added)",
		time.Since(start).Round(time.Millisecond), len(addedColumns),
	)
	return result, nil
}

func pgUsageCountersBackfillPending(
	ctx context.Context, pg *sql.DB, schema string, usageColumnsAdded bool,
) (bool, error) {
	if usageColumnsAdded {
		return pgTableHasRows(ctx, pg, "messages")
	}
	exists, valid, err := pgServeIndexState(ctx, pg, schema, "idx_messages_usage_counters_missing")
	if err != nil {
		return false, fmt.Errorf("probing PG usage counter index state: %w", err)
	}
	if !exists || !valid {
		return pgTableHasRows(ctx, pg, "messages")
	}
	return pgUsageCountersUnfilledDirect(ctx, pg)
}

func pgTableHasRows(ctx context.Context, pg hostedQuerier, table string) (bool, error) {
	var hasRows bool
	if err := pg.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+`)`).Scan(&hasRows); err != nil {
		return false, fmt.Errorf("probing PG %s rows: %w", table, err)
	}
	return hasRows, nil
}

// RunServeMaintenance builds non-blocking indexes (CONCURRENTLY on PostgreSQL,
// online CREATE INDEX on CockroachDB) and executes O(N) data repairs and
// backfills off the pg serve startup critical path. Preparation, core
// secondary, and partial B-tree indexes run first, followed immediately by
// message usage counter backfill (so usage and Activity views unblock quickly),
// remaining data repairs, and finally the slow GIN trigram search indexes.
func RunServeMaintenance(
	ctx context.Context, pg *sql.DB, schema string, base serveBaseSchemaResult,
) error {
	return runServeMaintenanceWithHooks(ctx, pg, schema, base, nil)
}

func runServeMaintenanceWithHooks(
	ctx context.Context, pg *sql.DB, schema string, base serveBaseSchemaResult,
	onUsageCountersReady func(),
) error {
	start := time.Now()
	log.Printf("pg serve: background schema maintenance started for schema %q", schema)
	if err := createServeBTreeIndexesPG(ctx, pg, schema); err != nil {
		return err
	}
	if _, err := backfillMessageUsageCountersPG(ctx, pg); err != nil {
		return err
	}
	if onUsageCountersReady != nil {
		onUsageCountersReady()
	}
	if err := repairLegacySourceMissingDeletionIfNeededPG(ctx, pg); err != nil {
		return err
	}
	if _, err := scrubProjectIdentityGitRemoteCredentialsPG(ctx, pg); err != nil {
		return err
	}
	if err := dedupeStoredDialoguePG(ctx, pg); err != nil {
		return err
	}
	if err := backfillIsAutomatedPG(ctx, pg); err != nil {
		return err
	}
	runRepair, err := shouldRunTokenCoverageRepair(ctx, pg, base.tokenCoverageColumnsAdded)
	if err != nil {
		return err
	}
	if runRepair {
		if err := backfillTokenCoverageFlags(ctx, pg); err != nil {
			return err
		}
		if err := markTokenCoverageRepairDone(ctx, pg); err != nil {
			return err
		}
	}
	_ = ensureUsageChangeJournalPG(ctx, pg)
	if err := createServeTrigramIndexesPG(ctx, pg, schema); err != nil {
		return err
	}
	log.Printf("pg serve: background schema maintenance completed in %s", time.Since(start).Round(time.Millisecond))
	return nil
}

func concurrentCreateIndexSQL(ddl string) string {
	return strings.Replace(ddl, "CREATE INDEX IF NOT EXISTS ", "CREATE INDEX CONCURRENTLY IF NOT EXISTS ", 1)
}

// pgServeIndexState reports whether name exists and is valid in schema.
func pgServeIndexState(ctx context.Context, q hostedQuerier, schema, name string) (exists, valid bool, err error) {
	err = q.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, valid, nil
}

var errServeIndexLockBusy = errors.New("serve index advisory lock busy")

func withServeIndexAdvisoryLockPG(
	ctx context.Context, pg *sql.DB, schema string,
	fn func(conn *sql.Conn, quotedSchema string) error,
) error {
	quotedSchema, err := quoteIdentifier(schema)
	if err != nil {
		return fmt.Errorf("invalid schema name: %w", err)
	}
	conn, err := pg.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection for concurrent PG index build: %w", err)
	}
	defer conn.Close()
	cleanupDone := pgConnCleanupDone(conn)

	const lockSQL = `hashtextextended('agentsview-serve-indexes:' || $1, 0)`
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(`+lockSQL+`)`, schema).Scan(&locked); err != nil {
		return fmt.Errorf("acquiring serve index advisory lock: %w", err)
	}
	if !locked {
		log.Printf("pg serve: another process is building indexes for schema %q; deferring maintenance retry", schema)
		return errServeIndexLockBusy
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var unlocked bool
		unlockErr := conn.QueryRowContext(cleanupCtx, `SELECT pg_advisory_unlock(`+lockSQL+`)`, schema).Scan(&unlocked)
		if unlockErr != nil || !unlocked {
			discardPGConn(cleanupCtx, conn, cleanupDone)
		}
	}()
	return fn(conn, quotedSchema)
}

func collectServeBTreeIndexes(includeAutomationAudit bool) []namedIndexPG {
	seen := make(map[string]bool)
	var all []namedIndexPG
	add := func(list []namedIndexPG) {
		for _, idx := range list {
			if seen[idx.name] {
				continue
			}
			seen[idx.name] = true
			all = append(all, idx)
		}
	}
	add(serveCoreIndexes)
	add(serveFrictionIndexes)
	add(serveFrictionReviewIdxs)
	if includeAutomationAudit {
		add([]namedIndexPG{{name: "idx_sessions_automation_audit", ddl: automationAuditIndexDDL}})
	}
	for _, idx := range preparationIndexesPG {
		add([]namedIndexPG{{name: idx.name, ddl: idx.ddl}})
	}
	add(partialIndexesPG)
	return all
}

func createServeBTreeIndexesPG(ctx context.Context, pg *sql.DB, schema string) error {
	version, err := sessionVersionColumnPG(ctx, pg)
	if err != nil {
		return err
	}
	isCockroach := version == "crdb_internal_mvcc_timestamp"
	allIndexes := collectServeBTreeIndexes(!isCockroach)

	if isCockroach {
		for _, idx := range allIndexes {
			if _, err := pg.ExecContext(ctx, idx.ddl); err != nil {
				return fmt.Errorf("creating CockroachDB index %s: %w", idx.name, err)
			}
		}
		if _, err := pg.ExecContext(ctx, `DROP INDEX IF EXISTS idx_messages_usage_timestamp`); err != nil {
			return fmt.Errorf("dropping legacy PG usage index: %w", err)
		}
		return nil
	}

	return withServeIndexAdvisoryLockPG(ctx, pg, schema, func(conn *sql.Conn, quotedSchema string) error {
		if err := ensureAutomationAuditColumnPG(ctx, conn); err != nil {
			return fmt.Errorf("ensuring PG automation_audit_hash column: %w", err)
		}
		for _, idx := range allIndexes {
			if err := ensureConcurrentIndexPG(ctx, conn, schema, quotedSchema, idx.name, concurrentCreateIndexSQL(idx.ddl)); err != nil {
				return fmt.Errorf("creating PG index %s concurrently: %w", idx.name, err)
			}
		}
		if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+quotedSchema+`.idx_messages_usage_timestamp`); err != nil {
			return fmt.Errorf("dropping legacy PG usage index concurrently: %w", err)
		}
		return nil
	})
}

func createServeTrigramIndexesPG(ctx context.Context, pg *sql.DB, schema string) error {
	version, err := sessionVersionColumnPG(ctx, pg)
	if err != nil {
		return err
	}
	if version == "crdb_internal_mvcc_timestamp" {
		return nil
	}
	err = withServeIndexAdvisoryLockPG(ctx, pg, schema, func(conn *sql.Conn, quotedSchema string) error {
		if err := createContentSearchIndexesConcurrentPG(ctx, conn, schema, quotedSchema); err != nil {
			log.Printf("pg serve: concurrent content search indexes unavailable, search will scan: %v", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Tool indexing is opt-in. Any remaining index identifies an existing
	// installation, even if a previous concurrent rebuild was interrupted.
	for _, index := range toolSearchIndexesPG {
		exists, _, err := pgServeIndexState(ctx, pg, schema, index.name)
		if err != nil {
			return err
		}
		if exists {
			if err := BuildToolSearchIndexes(ctx, pg, schema, true); err != nil {
				log.Printf("pg serve: concurrent tool search indexes unavailable, search will scan: %v", err)
			}
			break
		}
	}
	return nil
}

func ensureConcurrentIndexPG(ctx context.Context, conn *sql.Conn, schema, quotedSchema, name, createSQL string) error {
	exists, valid, err := pgServeIndexState(ctx, conn, schema, name)
	if err != nil {
		return err
	}
	if exists && valid {
		return nil
	}
	if exists && !valid {
		if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+quotedSchema+`.`+name); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, createSQL)
	return err
}

var errPGTrgmUnavailable = errors.New("pg_trgm extension unavailable")

func createContentSearchIndexesConcurrentPG(ctx context.Context, conn *sql.Conn, schema, quotedSchema string) error {
	if err := createKeywordIndexes(ctx, conn, schema, quotedSchema); err != nil {
		log.Printf("pg schema: concurrent keyword index setup failed: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && (pgErr.Code == "58P01" || pgErr.Code == "0A000") {
			return errors.Join(errPGTrgmUnavailable, err)
		}
		return err
	}
	quotedExt, err := pgTrgmSchema(ctx, conn)
	if err != nil {
		return err
	}
	if err := ensureTrigramIndexesPG(ctx, conn, schema, quotedSchema, quotedExt, contentSearchIndexesPG); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `ALTER INDEX `+quotedSchema+`.idx_messages_content_trgm SET (fastupdate = off)`)
	return err
}

// repairLegacySourceMissingDeletionIfNeededPG probes via the partial
// idx_sessions_source_missing index before issuing an UPDATE so steady-state
// restarts avoid writing or scanning when no legacy rows remain.
func repairLegacySourceMissingDeletionIfNeededPG(ctx context.Context, pg *sql.DB) error {
	var hasLegacy bool
	if err := pg.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sessions WHERE deletion_cause = 'source_missing')`,
	).Scan(&hasLegacy); err != nil {
		return fmt.Errorf("probing legacy PG source-missing deletions: %w", err)
	}
	if !hasLegacy {
		return nil
	}
	return repairLegacySourceMissingDeletionPG(ctx, pg)
}

func (s *Store) checkUsageCountersReady() error {
	if s.runtimeState().serveMaintenance.usageCountersPending.Load() {
		return fmt.Errorf("%w: PostgreSQL usage data is still being prepared; retry shortly", db.ErrDataPreparing)
	}
	return nil
}

func (s *Store) scheduleServeMaintenance(schema string, base serveBaseSchemaResult) {
	state := &s.runtimeState().serveMaintenance
	state.mu.Lock()
	state.needed = true
	state.watchUsageOnly = false
	state.schema = schema
	state.base = base
	state.usageCountersPending.Store(base.usageCountersPending)
	state.mu.Unlock()
}

// scheduleReadOnlyUsageCounterWatch guards Usage and Activity reads on a
// read-only pg serve role when a writer has added the usage-counter columns
// but has not yet finished filling existing rows, and polls until ready.
func (s *Store) scheduleReadOnlyUsageCounterWatch(schema string) {
	state := &s.runtimeState().serveMaintenance
	state.mu.Lock()
	state.needed = true
	state.watchUsageOnly = true
	state.schema = schema
	state.usageCountersPending.Store(true)
	state.mu.Unlock()
}

func pgUsageCountersUnfilledDirect(ctx context.Context, pg hostedQuerier) (bool, error) {
	var pending bool
	if err := pg.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM messages WHERE usage_output_tokens IS NULL)`,
	).Scan(&pending); err != nil {
		return false, fmt.Errorf("probing PG unfilled usage counters: %w", err)
	}
	return pending, nil
}

func watchReadOnlyUsageCountersPG(
	ctx context.Context, pool *sql.DB,
	state *serveMaintenanceState, retryBase time.Duration,
) {
	backoff := retryBase
	const maxBackoff = time.Minute
	for {
		// Probe rows directly off the startup path so a mirror whose rows are
		// already filled unlocks even if idx_messages_usage_counters_missing
		// was never built.
		pending, err := pgUsageCountersUnfilledDirect(ctx, pool)
		if err == nil && !pending {
			state.usageCountersPending.Store(false)
			fmt.Fprintln(os.Stderr, "PostgreSQL usage counters are now ready.")
			return
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("pg serve: checking usage counter readiness failed (retrying in %s): %v", backoff, err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// StartBackground runs deferred PostgreSQL schema maintenance (concurrent index
// builds and O(N) backfills) asynchronously after the HTTP server is ready,
// retrying transient failures with bounded exponential backoff. On read-only
// mirrors with unfilled usage counters, it polls until a writer finishes the
// backfill and unlocks usage and Activity views.
func (s *Store) StartBackground(ctx context.Context) {
	pool := s.DB()
	if pool == nil {
		return
	}
	state := &s.runtimeState().serveMaintenance
	state.mu.Lock()
	if state.closed || !state.needed || state.started {
		state.mu.Unlock()
		return
	}
	state.started = true
	schema, base, watchOnly := state.schema, state.base, state.watchUsageOnly
	retryBase := state.retryBase
	if retryBase <= 0 {
		retryBase = 5 * time.Second
	}
	bgCtx, cancel := context.WithCancel(ctx)
	state.cancel = cancel
	state.wg.Add(1)
	state.mu.Unlock()

	go func() {
		defer state.wg.Done()
		defer cancel()
		if watchOnly {
			fmt.Fprintln(os.Stderr, "PostgreSQL usage counters are not ready, so Usage and Activity are unavailable. If no writable server is running, run `agentsview pg push` with a writable role. Reload the page once counters are ready.")
			watchReadOnlyUsageCountersPG(bgCtx, pool, state, retryBase)
			return
		}
		noticed := false
		if base.usageCountersPending {
			noticed = true
			fmt.Fprintln(os.Stderr, "PostgreSQL background maintenance started; usage and Activity views will unlock once usage counters finish preparing.")
		}
		warned := false
		backoff := retryBase
		const maxBackoff = 5 * time.Minute
		for {
			err := runServeMaintenanceWithHooks(bgCtx, pool, schema, base, func() {
				state.usageCountersPending.Store(false)
			})
			if err == nil {
				if warned || noticed {
					fmt.Fprintln(os.Stderr, "PostgreSQL background maintenance completed.")
				}
				return
			}
			if bgCtx.Err() != nil {
				return
			}
			if IsReadOnlyError(err) {
				if state.usageCountersPending.Load() {
					fmt.Fprintf(os.Stderr, "warning: PostgreSQL background maintenance stopped (%v). Run `agentsview pg push` with a writable role, then restart agentsview. Usage and Activity stay unavailable until usage counters are filled.\n", err)
					watchReadOnlyUsageCountersPG(bgCtx, pool, state, retryBase)
				} else {
					fmt.Fprintf(os.Stderr, "warning: PostgreSQL background maintenance stopped (%v). Run `agentsview pg push` with a writable role, then restart agentsview to finish schema maintenance.\n", err)
				}
				return
			}
			if errors.Is(err, errServeIndexLockBusy) {
				if state.usageCountersPending.Load() {
					if pending, probeErr := pgUsageCountersBackfillPending(bgCtx, pool, schema, false); probeErr == nil && !pending {
						state.usageCountersPending.Store(false)
					}
				}
				log.Printf("pg serve: background schema maintenance waiting for index lock (retrying in %s)", backoff)
			} else {
				log.Printf("pg serve: background schema maintenance failed (retrying in %s): %v", backoff, err)
				if !warned {
					warned = true
					fmt.Fprintf(os.Stderr, "warning: PostgreSQL background maintenance failed (%v); retrying in background\n", err)
				}
			}
			timer := time.NewTimer(backoff)
			select {
			case <-bgCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}()
}

func (s *Store) stopServeMaintenance() {
	state := &s.runtimeState().serveMaintenance
	state.mu.Lock()
	state.closed = true
	cancel := state.cancel
	state.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	state.wg.Wait()
}
