package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

const sourceFreshnessIndexSQL = `CREATE INDEX IF NOT EXISTS idx_sessions_source_freshness
	ON sessions(file_path, agent, project, data_version, file_mtime, file_size, deleted_at, source_missing_at)
	WHERE file_path IS NOT NULL`

// deferredPartialIndexSpecs holds non-required SQLite indexes created or
// repaired in the background after daemon HTTP readiness. Indexes referenced
// by INDEXED BY or required by OpenReadOnly stay synchronous during open.
var deferredPartialIndexSpecs = []struct {
	name string
	ddl  string
}{
	{"idx_sessions_source_freshness", sourceFreshnessIndexSQL},
	{
		"idx_messages_direct_skills",
		`CREATE INDEX IF NOT EXISTS idx_messages_direct_skills
 ON messages(session_id) WHERE direct_skills <> ''`,
	},
	{
		"idx_messages_reporting_hour",
		`CREATE INDEX IF NOT EXISTS idx_messages_reporting_hour
		 ON messages(` + ReportingUTCHour + `)`,
	},
	{
		"idx_tool_result_events_reporting_hour",
		`CREATE INDEX IF NOT EXISTS idx_tool_result_events_reporting_hour
		 ON tool_result_events(` + ReportingUTCHour + `)
		 WHERE source = 'tool_execution' AND status IN ('completed', 'errored')`,
	},
	{
		"idx_messages_model_session",
		`CREATE INDEX IF NOT EXISTS idx_messages_model_session
		 ON messages(model, session_id) WHERE model != ''`,
	},
	{
		"idx_tool_result_events_terminal",
		`CREATE INDEX IF NOT EXISTS idx_tool_result_events_terminal
		 ON tool_result_events(session_id, timestamp)
		 WHERE source = 'tool_execution'
		   AND status IN ('completed', 'errored')
		   AND timestamp IS NOT NULL`,
	},
	{
		"idx_sessions_cwd",
		`CREATE INDEX IF NOT EXISTS idx_sessions_cwd
		 ON sessions(cwd) WHERE cwd != ''`,
	},
	{
		"idx_sessions_recent_source_activity",
		`CREATE INDEX IF NOT EXISTS idx_sessions_recent_source_activity
		 ON sessions(agent, machine, julianday(ended_at) DESC, id)
		 WHERE file_path IS NOT NULL AND file_path != ''
		   AND file_path NOT LIKE 's3://%'
		   AND deleted_at IS NULL AND source_missing_at IS NULL`,
	},
	{
		"idx_messages_tool_result",
		`CREATE INDEX IF NOT EXISTS idx_messages_tool_result
		 ON messages(session_id, ordinal) WHERE source_subtype = 'tool_result'`,
	},
	{
		"idx_messages_compact_boundary",
		`CREATE INDEX IF NOT EXISTS idx_messages_compact_boundary
		 ON messages(session_id, ordinal) WHERE is_compact_boundary = 1`,
	},
	{
		"idx_messages_sidechain",
		`CREATE INDEX IF NOT EXISTS idx_messages_sidechain
		 ON messages(session_id) WHERE is_sidechain = 1`,
	},
	{
		"idx_messages_unparsed_timestamp",
		`CREATE INDEX IF NOT EXISTS idx_messages_unparsed_timestamp
		 ON messages(session_id, timestamp)
		 WHERE timestamp IS NULL OR timestamp = '' OR strftime('%Y', timestamp) IS NULL`,
	},
	{
		"idx_messages_source_uuid",
		`CREATE INDEX IF NOT EXISTS idx_messages_source_uuid
		 ON messages(source_uuid) WHERE source_uuid != ''`,
	},
	{
		"idx_messages_session_timestamp",
		`CREATE INDEX IF NOT EXISTS idx_messages_session_timestamp
		 ON messages(session_id, timestamp, ordinal) WHERE timestamp != ''`,
	},
	{
		"idx_messages_session_claude_msg",
		`CREATE INDEX IF NOT EXISTS idx_messages_session_claude_msg
		 ON messages(session_id, claude_message_id) WHERE claude_message_id != ''`,
	},
	{
		"idx_messages_claude_output",
		`CREATE INDEX IF NOT EXISTS idx_messages_claude_output
		 ON messages(session_id, claude_message_id, claude_request_id,
		             ordinal, output_tokens)
		 WHERE has_output_tokens != 0 AND claude_message_id != ''`,
	},
	{
		"idx_messages_claude_snapshot",
		`CREATE INDEX IF NOT EXISTS idx_messages_claude_snapshot
		 ON messages(claude_message_id, claude_request_id,
		             timestamp, session_id, ordinal)
		 WHERE token_usage != ''
		   AND model != ''
		   AND model != '<synthetic>'
		   AND claude_message_id != ''`,
	},
	{
		"idx_sessions_has_secret",
		`CREATE INDEX IF NOT EXISTS idx_sessions_has_secret
		 ON sessions(secret_leak_count) WHERE secret_leak_count > 0`,
	},
	{
		"idx_sessions_friction_rules_version",
		`CREATE INDEX IF NOT EXISTS idx_sessions_friction_rules_version
		 ON sessions(friction_rules_version)`,
	},
	{
		"idx_sessions_automation_audit",
		`CREATE INDEX IF NOT EXISTS idx_sessions_automation_audit
		 ON sessions(automation_audit) WHERE automation_audit = 1`,
	},
	{
		"idx_sessions_signals_pending",
		`CREATE INDEX IF NOT EXISTS idx_sessions_signals_pending
		 ON sessions(signals_pending_since) WHERE signals_pending_since IS NOT NULL`,
	},
	{
		"idx_sessions_parentless_workers",
		`CREATE INDEX IF NOT EXISTS idx_sessions_parentless_workers
		 ON sessions(id) WHERE ` + ParentlessWorkerSQL,
	},
	{
		"idx_sessions_friction_activity",
		`CREATE INDEX IF NOT EXISTS idx_sessions_friction_activity
		 ON sessions(COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, '')))
		 WHERE deleted_at IS NULL`,
	},
	{
		"idx_sessions_activity",
		`CREATE INDEX IF NOT EXISTS idx_sessions_activity
		 ON sessions(` + SQLiteQueryDialect().cursorActivityExpr + ` DESC, id DESC)`,
	},
	{
		"idx_sessions_without_end",
		`CREATE INDEX IF NOT EXISTS idx_sessions_without_end
		 ON sessions(id) WHERE ended_at IS NULL OR ended_at = ''`,
	},
	{
		"idx_sessions_id_tail",
		`CREATE INDEX IF NOT EXISTS idx_sessions_id_tail
		 ON sessions(` + sqliteSessionIDTailExpr + `)`,
	},
}

// assistantModelIndexSQL stays synchronous because activity queries use
// INDEXED BY idx_messages_assistant_model.
const assistantModelIndexSQL = `CREATE INDEX IF NOT EXISTS idx_messages_assistant_model
	ON messages(session_id, ordinal) WHERE role = 'assistant' AND model != ''`

// deferredMigrationIndexSpecs holds post-column-migration secondary indexes
// created synchronously on non-daemon opens and deferred to
// RunDeferredMaintenance on daemon startup.
var deferredMigrationIndexSpecs = []struct {
	name string
	ddl  string
}{
	{
		"idx_tool_calls_file_path",
		`CREATE INDEX IF NOT EXISTS idx_tool_calls_file_path
		 ON tool_calls(file_path)
		 WHERE file_path IS NOT NULL`,
	},
	{
		"idx_sessions_file_activity",
		`CREATE INDEX IF NOT EXISTS idx_sessions_file_activity ON sessions(id, project, cwd, deleted_at)`,
	},
	{
		"idx_tool_calls_category_file_path",
		`CREATE INDEX IF NOT EXISTS idx_tool_calls_category_file_path
		 ON tool_calls(category, file_path, session_id, message_id, call_index, tool_name, tool_use_id)
		 WHERE file_path IS NOT NULL AND file_path <> ''`,
	},
	{
		"idx_tool_calls_session_tool_use",
		`CREATE INDEX IF NOT EXISTS idx_tool_calls_session_tool_use
		 ON tool_calls(session_id, tool_use_id)
		 WHERE tool_use_id IS NOT NULL`,
	},
	{
		"idx_sessions_termination_status",
		`CREATE INDEX IF NOT EXISTS idx_sessions_termination_status
		 ON sessions(termination_status)`,
	},
	{
		"idx_sessions_local_modified",
		`CREATE INDEX IF NOT EXISTS idx_sessions_local_modified
		 ON sessions(local_modified_at)`,
	},
	{
		"idx_insights_cache",
		`CREATE INDEX IF NOT EXISTS idx_insights_cache
		 ON insights(cache_key, created_at DESC)
		 WHERE cache_key != ''`,
	},
}

var toolCategoryIndexColumns = []string{"session_id", "category", "tool_name", "message_id", "observed_outcome", "observed_repeat", "sequence_ending", "tool_use_id"}

type archiveIndexSpec struct {
	name    string
	columns []string
	ddl     string
}

func sidebarRootIndex(name string, leading ...string) archiveIndexSpec {
	columns := slices.Clone(leading)
	for _, col := range sessionMessageCountIndexColumns {
		if !slices.Contains(leading, col) {
			columns = append(columns, col)
		}
	}
	return archiveIndexSpec{name, columns, "CREATE INDEX IF NOT EXISTS " + name + " ON sessions(" + strings.Join(columns, ", ") + ")"}
}

// widenedArchiveIndexSpecs holds indexes widened after column migrations. Both
// createPartialIndexesLocked and RunDeferredMaintenance iterate this slice.
var widenedArchiveIndexSpecs = []archiveIndexSpec{
	{
		"idx_tool_calls_session_category",
		toolCategoryIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_tool_calls_session_category
		 ON tool_calls(session_id, category, tool_name, message_id, observed_outcome, observed_repeat, sequence_ending, tool_use_id)`,
	},
	{
		"idx_messages_session_role",
		MessageSessionRoleIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_messages_session_role
		 ON messages(session_id, role, is_system, has_thinking, has_tool_use, source_subtype)`,
	},
	{
		"idx_messages_velocity",
		MessageVelocityIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_messages_velocity
		 ON messages(session_id, ordinal, role, timestamp, content_length,
	             model, is_system, source_subtype, source_type, has_thinking, ` + VelocityCharsSQL + `)`,
	},
	{
		"idx_sessions_search_recency",
		searchRecencyIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_sessions_search_recency
		 ON sessions(julianday(COALESCE(ended_at, started_at)) DESC, id ASC,
		             project, agent, machine, git_branch, message_count,
		             user_message_count, is_automated, relationship_type,
		             parent_session_id, deleted_at, started_at, ended_at, created_at)`,
	},
	{
		"idx_sessions_recent_utc",
		sessionRecentIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_sessions_recent_utc
		 ON sessions(` + SQLiteInstant(ActivityCoalesceSQLite) + ` DESC, id DESC, deleted_at, message_count)`,
	},
	sidebarRootIndex("idx_sessions_message_count"),
	sidebarRootIndex("idx_sessions_project_git_branch", "project", "git_branch"),
	sidebarRootIndex("idx_sessions_agent", "agent"),
	sidebarRootIndex("idx_sessions_machine", "machine"),
	{
		"idx_sessions_parent",
		sessionParentIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_sessions_parent
		 ON sessions(parent_session_id, is_automated, id, relationship_type, project, machine, agent, agent_label,
		             entrypoint, session_kind, display_name, session_name, started_at, ended_at, created_at,
		             termination_status, message_count, user_message_count, transcript_revision, deleted_at,
		             parser_parent_session_id, ` + SidebarTeammateSQL + `)
		 WHERE parent_session_id IS NOT NULL`,
	},
}

// SidebarTeammateSQL must match the indexed expression in sidebar reads.
const SidebarTeammateSQL = "INSTR(COALESCE(first_message, ''), '<teammate-message') > 0"

var sessionRecentIndexColumns = []string{"id", "deleted_at", "message_count"}

var sessionParentIndexColumns = []string{
	"parent_session_id", "is_automated", "id", "relationship_type", "project", "machine", "agent", "agent_label",
	"entrypoint", "session_kind", "display_name", "session_name", "started_at", "ended_at", "created_at",
	"termination_status", "message_count", "user_message_count", "transcript_revision", "deleted_at", "parser_parent_session_id",
}

// sessionMessageCountIndexColumns covers sidebar ranking, root counts, stats, projects, and agents.
var sessionMessageCountIndexColumns = []string{
	"message_count", "is_automated", "deleted_at", "relationship_type", "parent_session_id", "user_message_count",
	"project", "agent", "machine", "started_at", "created_at", "ended_at", "id", "termination_status", "git_branch",
}

// searchRecencyIndexColumns lists the named columns of the wide
// idx_sessions_search_recency, after its unnamed recency expression. They
// cover every column content search's session scope reads.
var searchRecencyIndexColumns = []string{
	"id", "project", "agent", "machine", "git_branch", "message_count",
	"user_message_count", "is_automated", "relationship_type",
	"parent_session_id", "deleted_at", "started_at", "ended_at", "created_at",
}

// indexColumnsSQL selects the named columns of index ?, in order, joined by
// commas. Expression columns have no name and are skipped.
const indexColumnsSQL = `(SELECT group_concat(name, ',')
	FROM (SELECT name FROM pragma_index_info(?) ORDER BY seqno))`

// IndexHasColumns reports whether index name exists and its named columns, in
// order, equal want.
func IndexHasColumns(ctx context.Context, q MessageRowsQuerier, name string, want []string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+indexColumnsSQL, name)
	if err != nil {
		return false, fmt.Errorf("probing index %s: %w", name, err)
	}
	defer rows.Close()
	var columns sql.NullString
	if rows.Next() {
		if err := rows.Scan(&columns); err != nil {
			return false, fmt.Errorf("probing index %s: %w", name, err)
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("probing index %s: %w", name, err)
	}
	return columns.String == strings.Join(want, ","), nil
}

func hasArchiveRowsLocked(ctx context.Context, w *WriteHandle) (bool, error) {
	hasSessions, err := tableHasRowsLocked(ctx, w, "sessions")
	if err != nil || hasSessions {
		return hasSessions, err
	}
	return tableHasRowsLocked(ctx, w, "messages")
}

// DeferredMaintenancePending reports whether background archive maintenance
// queued at daemon startup has not finished yet.
func (db *DB) DeferredMaintenancePending() bool {
	return db.deferredMaintenancePending.Load()
}

func (db *DB) runDeferredWriterStep(ctx context.Context, name string, fn func(w *WriteHandle) error) error {
	_, err := RetryAcrossHandoff(ctx, db, func() (struct{}, error) {
		if err := db.LockWriterCtx(ctx); err != nil {
			return struct{}{}, err
		}
		defer db.Mu.Unlock()
		db.Mu.nameHold(name)
		if db.WriterClosed() {
			return struct{}{}, ErrWriterClosed
		}
		return struct{}{}, fn(db.Writer())
	})
	return err
}

// runDeferredWriterTurns releases the writer between attempts so saves can
// proceed. Allow ten seconds per statistics step, then grow the
// deadline to cover rereading pages cached by earlier attempts.
func (db *DB) runDeferredWriterTurns(ctx context.Context, fn func(context.Context, *WriteHandle) error) error {
	for turn := 10 * time.Second; ; turn += turn / 10 {
		err := db.runDeferredWriterStep(ctx, "refresh_statistics", func(w *WriteHandle) error {
			turnCtx, cancel := context.WithTimeout(ctx, turn)
			defer cancel()
			return fn(turnCtx, w)
		})
		// Let waiting saves acquire the writer before the next scan or retry.
		time.Sleep(10 * time.Millisecond)
		if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		log.Printf("SQLite statistics refresh timed out after %s; released writer before retrying", turn)
	}
}

// runDeferredBatches takes the writer once per batch.
func (db *DB) runDeferredBatches(ctx context.Context, name string, batch func(context.Context, *WriteHandle) (bool, error)) error {
	for done := false; !done; {
		if err := db.runDeferredWriterStep(ctx, name, func(w *WriteHandle) (err error) {
			done, err = batch(ctx, w)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// RunDeferredStartupRepairs runs repairs needed independently of the full pass.
func (db *DB) RunDeferredStartupRepairs(ctx context.Context) error {
	if err := db.runDeferredBatches(ctx, "backfill_is_automated", db.auditAutomatedBatchLocked); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "requeue_invalid_artifact_publications", func(w *WriteHandle) error {
		return requeueInvalidArtifactPublicationsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredRepositoryProjectRepair(ctx); err != nil {
		return err
	}
	return db.refreshStatistics(ctx)
}

func (db *DB) runDeferredRepositoryProjectRepair(ctx context.Context) error {
	if !db.deferredRepositoryProjects.Load() {
		return nil
	}
	_, err := RetryAcrossHandoff(ctx, db, func() (struct{}, error) {
		return struct{}{}, db.migrateRepositoryProjects(ctx, nil)
	})
	if err != nil {
		return err
	}
	db.deferredRepositoryProjects.Store(false)
	return nil
}

// RunDeferredMaintenance drains secondary index builds, index widenings,
// statistics optimization, and O(N) backfills that OpenDaemonWithProgress
// deferred so daemon HTTP startup never blocks on archive-scale work.
// Each step acquires the writer lock for its own work and releases it between
// steps so other writers can interleave between passes.
func (db *DB) RunDeferredMaintenance(ctx context.Context) error {
	if !db.deferredMaintenancePending.Load() {
		return nil
	}

	if err := db.RestoreClaudeFastPricing(ctx); err != nil {
		return err
	}

	// 1. Drop legacy Claude snapshot index and build missing secondary indexes
	// one index per writer hold so no single step monopolizes the writer.
	if err := db.runDeferredWriterStep(ctx, "drop_legacy_claude_snapshot_index", func(w *WriteHandle) error {
		return dropLegacyClaudeSnapshotIndexLocked(ctx, w)
	}); err != nil {
		return err
	}
	for _, spec := range deferredPartialIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, spec.name, func(w *WriteHandle) error {
			if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
				return fmt.Errorf("creating index %s: %w", spec.name, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, spec := range deferredMigrationIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, spec.name, func(w *WriteHandle) error {
			if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
				return fmt.Errorf("creating index %s: %w", spec.name, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredWriterStep(ctx, "idx_cursor_usage_events_cache_source", func(w *WriteHandle) error {
		if _, err := w.Exec(ctx, cursorCacheSourceIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor usage cache source: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "idx_cursor_usage_events_account_time", func(w *WriteHandle) error {
		if _, err := w.Exec(ctx, cursorAccountEventIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor account usage: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// 2. Transactional index widenings and predicate repairs.
	for _, spec := range widenedArchiveIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, spec.name, func(w *WriteHandle) error {
			return ensureIndexColumnsLocked(ctx, w, spec.name, spec.columns, spec.ddl)
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredWriterStep(ctx, "session_source_and_insight_indexes", func(w *WriteHandle) error {
		return ensureActiveSessionSourceAndInsightIndexesLocked(ctx, w)
	}); err != nil {
		return err
	}

	// 3. O(N) backfills and metadata repairs.
	if err := db.runDeferredBatches(ctx, "backfill_is_automated", db.auditAutomatedBatchLocked); err != nil {
		return err
	}
	for _, step := range []struct {
		name  string
		batch func(context.Context, *WriteHandle, *int64) (bool, error)
	}{
		{"backfill_tool_call_fields", db.backfillToolCallFieldsBatchLocked},
		{"backfill_tool_call_read_file_paths", backfillToolCallReadFilePathsBatchLocked},
	} {
		var cursor int64
		if err := db.runDeferredBatches(ctx, step.name, func(ctx context.Context, w *WriteHandle) (bool, error) {
			return step.batch(ctx, w, &cursor)
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredBatches(ctx, "backfill_tool_call_files", backfillToolCallFilesBatchLocked); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "backfill_commit_links", func(w *WriteHandle) error {
		return db.backfillCommitLinksLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "conversation_backfills", func(w *WriteHandle) error {
		return runDeferredConversationBackfillsLocked(ctx, w, db.UsageOnlyStorage())
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "scrub_project_identity_git_remote_credentials", func(w *WriteHandle) error {
		return db.scrubProjectIdentityGitRemoteCredentialsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "requeue_invalid_artifact_publications", func(w *WriteHandle) error {
		return requeueInvalidArtifactPublicationsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "repair_token_coverage", func(w *WriteHandle) error {
		runRepair, err := db.shouldRunTokenCoverageRepairLocked(ctx, w)
		if err != nil || !runRepair {
			return err
		}
		if err := db.BackfillTokenCoverageFlagsLocked(ctx, w); err != nil {
			return err
		}
		return db.MarkTokenCoverageRepairDoneLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "backfill_session_git_branch", func(w *WriteHandle) error {
		return db.backfillSessionGitBranchFromSnapshotsLocked(ctx, w)
	}); err != nil {
		return err
	}

	// 4. Batched dialogue deduplication.
	for done := false; !done; {
		if err := db.runDeferredWriterStep(ctx, "dedupe_dialogue", func(w *WriteHandle) (err error) {
			done, err = dedupeDialogueBatchLocked(ctx, w)
			return err
		}); err != nil {
			return err
		}
	}

	// 5. Deferred repository project repair (when worktree rules are bound).
	if err := db.runDeferredRepositoryProjectRepair(ctx); err != nil {
		return err
	}

	// 6. Analytics metadata index and query planner statistics after all
	// deferred indexes exist so competing indexes are analyzed together.
	if err := db.refreshStatistics(ctx); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "mark_deferred_maintenance_done", func(w *WriteHandle) error {
		return db.markDeferredMaintenanceDoneLocked(ctx, w)
	}); err != nil {
		return err
	}

	db.deferredMaintenancePending.Store(false)
	log.Print("deferred SQLite archive maintenance complete")
	return nil
}

func ensureActiveSessionSourceAndInsightIndexesLocked(ctx context.Context, w *WriteHandle) error {
	w.owner.Mu.setStep("idx_sessions_agent_file_path_active")
	defer w.owner.Mu.setStep("")
	var sourceIndexColumns sql.NullString
	if err := w.QueryRow(ctx, `
		SELECT group_concat(name, ',')
		FROM (
			SELECT name
			FROM pragma_index_info('idx_sessions_agent_file_path_active')
			ORDER BY seqno
		)`).Scan(&sourceIndexColumns); err != nil {
		return fmt.Errorf("probing active session source index: %w", err)
	}
	var sourceIndexSQL sql.NullString
	if err := w.QueryRow(ctx, `
		SELECT sql FROM sqlite_master
		WHERE type = 'index' AND name = 'idx_sessions_agent_file_path_active'
	`).Scan(&sourceIndexSQL); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading active session source index: %w", err)
	}
	normalizedSourceIndexSQL := strings.ToLower(
		strings.Join(strings.Fields(sourceIndexSQL.String), " "),
	)
	if sourceIndexColumns.String != "agent,file_path,id" ||
		!strings.Contains(normalizedSourceIndexSQL,
			"where file_path is not null and deleted_at is null") {
		tx, err := w.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("starting active session source index rebuild: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_sessions_agent_file_path_active`); err != nil {
			return fmt.Errorf("dropping legacy active session source index: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_sessions_agent_file_path_active
			ON sessions(agent, file_path, id)
			WHERE file_path IS NOT NULL AND deleted_at IS NULL`); err != nil {
			return fmt.Errorf("creating active session source index: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing active session source index rebuild: %w", err)
		}
	}
	w.owner.Mu.setStep("drop_idx_artifact_checkpoint_stage_pending")
	if _, err := w.Exec(ctx,
		`DROP INDEX IF EXISTS idx_artifact_checkpoint_stage_pending`,
	); err != nil {
		return fmt.Errorf("dropping superseded artifact stage index: %w", err)
	}
	w.owner.Mu.setStep("drop_idx_recall_extract_progress_state")
	if _, err := w.Exec(ctx,
		`DROP INDEX IF EXISTS idx_recall_extract_progress_state`,
	); err != nil {
		return fmt.Errorf("dropping legacy extract progress index: %w", err)
	}
	w.owner.Mu.setStep("idx_insights_lookup")
	if err := ensureIndexColumnsLocked(ctx, w,
		"idx_insights_lookup", []string{"type", "date_from", "date_to", "project"},
		`CREATE INDEX IF NOT EXISTS idx_insights_lookup
		 ON insights(type, date_from, date_to, project)`,
	); err != nil {
		return fmt.Errorf("recreating idx_insights_lookup: %w", err)
	}
	return nil
}

type recallFTSSpec struct {
	label    string
	table    string
	ftsTable string
	ddl      string
}

func EnsureRecallFTSLocked(ctx context.Context, w *WriteHandle, deferRepair bool) (deferred bool, err error) {
	specs := []recallFTSSpec{
		{"recall entries", "recall_entries", "recall_entries_fts", RecallEntriesFTS},
		{"recall evidence", "recall_evidence", "recall_evidence_fts", RecallEvidenceFTS},
	}
	for _, spec := range specs {
		specDeferred, err := ensureRecallFTSSpecLocked(ctx, w, spec, deferRepair)
		if err != nil {
			return false, err
		}
		deferred = deferred || specDeferred
	}
	return deferred, nil
}

func ensureRecallFTSSpecLocked(
	ctx context.Context, w *WriteHandle, spec recallFTSSpec, deferRepair bool,
) (deferred bool, err error) {
	populated := false
	if deferRepair {
		if populated, err = tableHasRowsLocked(ctx, w, spec.table); err != nil {
			return false, fmt.Errorf("checking %s rows: %w", spec.table, err)
		}
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("starting %s FTS maintenance: %w", spec.label, err)
	}
	defer func() { _ = tx.Rollback() }()
	var ftsCount int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?",
		spec.ftsTable,
	).Scan(&ftsCount); err != nil {
		return false, fmt.Errorf("checking %s fts table: %w", spec.label, err)
	}
	hadFTS := ftsCount > 0
	if hadFTS {
		var complete bool
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT (SELECT count(*) FROM %s_docsize) = (SELECT count(*) FROM %s)",
			spec.ftsTable, spec.table,
		)).Scan(&complete); err != nil {
			return false, fmt.Errorf("checking %s FTS coverage: %w", spec.label, err)
		}
		if !complete {
			if _, err := tx.ExecContext(ctx, "DROP TABLE "+spec.ftsTable); err != nil {
				return false, fmt.Errorf("dropping incomplete %s FTS table: %w", spec.label, err)
			}
			hadFTS = false
		}
	}
	if !hadFTS && deferRepair && populated {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(
			"DROP TRIGGER IF EXISTS %s_ai; DROP TRIGGER IF EXISTS %s_ad; DROP TRIGGER IF EXISTS %s_au;",
			spec.table, spec.table, spec.table,
		)); err != nil {
			return false, fmt.Errorf("dropping orphaned %s FTS triggers: %w", spec.label, err)
		}
		deferred = true
	} else {
		if _, err := tx.ExecContext(ctx, spec.ddl); err != nil {
			return false, fmt.Errorf("initializing %s FTS5 (build with -tags fts5): %w", spec.label, err)
		}
		if !hadFTS && !deferRepair {
			if _, err := tx.ExecContext(ctx,
				fmt.Sprintf("INSERT INTO %s(%s) VALUES('rebuild')", spec.ftsTable, spec.ftsTable),
			); err != nil {
				return false, fmt.Errorf("backfilling %s FTS: %w", spec.label, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing %s FTS maintenance: %w", spec.label, err)
	}
	return deferred, nil
}
