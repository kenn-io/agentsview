package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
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
		"idx_sessions_project_git_branch",
		`CREATE INDEX IF NOT EXISTS idx_sessions_project_git_branch
		 ON sessions(project, git_branch) WHERE git_branch != ''`,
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
		"idx_sessions_recent_utc",
		`CREATE INDEX IF NOT EXISTS idx_sessions_recent_utc
		 ON sessions(` + SQLiteInstant(ActivityCoalesceSQLite) + ` DESC, id DESC)`,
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

// widenedArchiveIndexSpecs holds indexes widened after column migrations. Both
// createPartialIndexesLocked and RunDeferredMaintenance iterate this slice.
var widenedArchiveIndexSpecs = []struct {
	name    string
	columns []string
	ddl     string
}{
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
		"idx_sessions_message_count",
		sessionMessageCountIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_sessions_message_count
		 ON sessions(message_count, is_automated, deleted_at, relationship_type, parent_session_id, user_message_count,
		             project, agent, machine, started_at, created_at)`,
	},
	{
		"idx_sessions_parent",
		[]string{"parent_session_id", "is_automated"},
		`CREATE INDEX IF NOT EXISTS idx_sessions_parent
		 ON sessions(parent_session_id, is_automated)
		 WHERE parent_session_id IS NOT NULL`,
	},
}

// sessionMessageCountIndexColumns covers root counts, stats, projects, and agents.
var sessionMessageCountIndexColumns = []string{
	"message_count", "is_automated", "deleted_at", "relationship_type", "parent_session_id", "user_message_count",
	"project", "agent", "machine", "started_at", "created_at",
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

func (db *DB) runDeferredWriterStep(ctx context.Context, fn func(w *WriteHandle) error) error {
	_, err := RetryAcrossHandoff(ctx, db, func() (struct{}, error) {
		if err := db.LockWriterCtx(ctx); err != nil {
			return struct{}{}, err
		}
		defer db.Mu.Unlock()
		if db.WriterClosed() {
			return struct{}{}, ErrWriterClosed
		}
		return struct{}{}, fn(db.Writer())
	})
	return err
}

func (db *DB) runDeferredCopies(ctx context.Context) error {
	if err := db.runDeferredBatches(ctx, backfillToolCallFilesBatchLocked); err != nil {
		return err
	}
	return db.runDeferredBatches(ctx, backfillClaudeOutputBatchLocked)
}

// runDeferredBatches takes the writer once per batch.
func (db *DB) runDeferredBatches(ctx context.Context, batch func(context.Context, *WriteHandle) (bool, error)) error {
	for done := false; !done; {
		if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) (err error) {
			done, err = batch(ctx, w)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) runDeferredAutomationAudit(ctx context.Context) error {
	audit, err := db.startDeferredAutomationAudit(ctx)
	if err != nil {
		return err
	}
	return db.finishDeferredAutomationAudit(ctx, audit)
}

func (db *DB) startDeferredAutomationAudit(ctx context.Context) (*deferredAutomationAudit, error) {
	audit, err := db.prepareDeferredAutomationAudit(ctx)
	if err != nil || audit == nil {
		return nil, err
	}
	if err := db.readDeferredAutomationAudit(ctx, audit); err != nil {
		return nil, err
	}
	return audit, db.applyDeferredAutomationAudit(ctx, audit)
}

type deferredAutomationAudit struct {
	writer           *sql.DB
	hash             string
	patterns         automationPatternSnapshot
	setIDs, clearIDs []string
}

// A replacement archive can also lack a hash if its own backfill failed.
// Both swaps and worker handoffs replace the writer pool.
func (audit *deferredAutomationAudit) current(ctx context.Context, w *WriteHandle) (bool, error) {
	if audit == nil || audit.writer != w.owner.RawWriter() {
		return false, nil
	}
	var exists bool
	err := w.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM stats WHERE key = ?)", ClassifierHashKey).Scan(&exists)
	return !exists, err
}

func (db *DB) prepareDeferredAutomationAudit(ctx context.Context) (*deferredAutomationAudit, error) {
	if db.UsageOnlyStorage() {
		return nil, nil
	}
	patterns := snapshotAutomationPatterns()
	hash := classifierHash(patterns.userPrefixes, patterns.userSubstrings, patterns.userExactMatches)
	var audit *deferredAutomationAudit
	err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		matches, err := classifierHashMatches(w.QueryRow(ctx, classifierHashSQL, ClassifierHashKey), hash)
		if err != nil || matches {
			return err
		}
		// A partial pass must force a full audit even if the old rules return.
		audit = &deferredAutomationAudit{writer: db.RawWriter(), hash: hash, patterns: patterns}
		return clearClassifierHash(ctx, w)
	})
	if err != nil || audit == nil {
		return nil, err
	}

	// The full read covers existing flags. Only later changes need a second read.
	for {
		var cleared int64
		err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
			ok, err := audit.current(ctx, w)
			if err != nil || !ok {
				audit = nil
				return err
			}
			result, err := w.Exec(ctx, `UPDATE sessions SET automation_audit = 0 WHERE rowid IN (
				SELECT rowid FROM sessions WHERE automation_audit = 1 LIMIT ?
			)`, automatedBatchSize)
			if err != nil {
				return err
			}
			cleared, err = result.RowsAffected()
			return err
		})
		if err != nil || cleared < automatedBatchSize {
			return audit, err
		}
	}
}

func (db *DB) readDeferredAutomationAudit(ctx context.Context, audit *deferredAutomationAudit) error {
	release, err := db.AcquireBulkRead(ctx)
	if err != nil {
		return err
	}
	defer release()
	audit.setIDs, audit.clearIDs, err = auditAutomatedFull(ctx, db.Reader(), audit.patterns)
	return err
}

func (db *DB) applyDeferredAutomationAudit(ctx context.Context, audit *deferredAutomationAudit) error {
	for val, ids := range [][]string{audit.clearIDs, audit.setIDs} {
		err := QueryChunkedSize(ids, automatedBatchSize, func(batch []string) error {
			return db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
				if ok, err := audit.current(ctx, w); err != nil || !ok {
					return err
				}
				return applyDeferredAutomationBatch(ctx, w, batch, val)
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func applyDeferredAutomationBatch(ctx context.Context, w *WriteHandle, batch []string, val int) error {
	// Leave changes from sync flagged for a fresh read in the final step.
	ph, args := InPlaceholders(batch)
	rows, err := w.Query(ctx, "SELECT id FROM sessions WHERE automation_audit = 0 AND id IN "+ph, args...)
	if err != nil {
		return err
	}
	ids, err := ScanStrings(rows)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := batchUpdateAutomated(ctx, w, ids, val); err != nil {
		return err
	}
	// Only our own writes could have flagged these rows under the writer lock.
	ph, args = InPlaceholders(ids)
	_, err = w.Exec(ctx, clearAutomationAuditSQL+" AND id IN "+ph, args...)
	return err
}

func (db *DB) finishDeferredAutomationAudit(ctx context.Context, audit *deferredAutomationAudit) error {
	for {
		restart, err := db.completeAutomationPass(ctx, audit)
		if err != nil || !restart {
			return err
		}
		audit, err = db.startDeferredAutomationAudit(ctx)
		if err != nil {
			return err
		}
	}
}

// A handoff can invalidate the read at any step. Restart on the current
// archive rather than running a full synchronous backfill under the lock.
func (db *DB) completeAutomationPass(ctx context.Context, audit *deferredAutomationAudit) (bool, error) {
	patterns := snapshotAutomationPatterns()
	hash := classifierHash(patterns.userPrefixes, patterns.userSubstrings, patterns.userExactMatches)
	for {
		var done, restart bool
		err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) (err error) {
			if audit != nil {
				if err := audit.publish(ctx, w); err != nil {
					return err
				}
				audit = nil
			}
			matches, err := classifierHashMatches(w.QueryRow(ctx, classifierHashSQL, ClassifierHashKey), hash)
			if err == nil && !matches && db.UsageOnlyStorage() {
				done = true
				return db.BackfillIsAutomatedLocked(ctx, w)
			}
			if err != nil || !matches {
				restart = true
				return err
			}
			done, err = auditFlaggedBatch(ctx, w, patterns)
			return err
		})
		if err != nil || done || restart {
			return restart, err
		}
	}
}

func (audit *deferredAutomationAudit) publish(ctx context.Context, w *WriteHandle) error {
	if ok, err := audit.current(ctx, w); err != nil || !ok {
		return err
	}
	if err := reconcileParentlessWorkers(ctx, w, false); err != nil {
		return err
	}
	return storeClassifierHash(ctx, w, audit.hash)
}

// RunDeferredStartupRepairs runs repairs needed independently of the full pass.
func (db *DB) RunDeferredStartupRepairs(ctx context.Context) error {
	if err := db.runDeferredAutomationAudit(ctx); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return requeueInvalidArtifactPublicationsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredRepositoryProjectRepair(ctx); err != nil {
		return err
	}
	return db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return ensureAnalyticsIndexLocked(ctx, w)
	})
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

	// 1. Drop legacy Claude snapshot index and build missing secondary indexes
	// one index per writer hold so no single step monopolizes the writer.
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return dropLegacyClaudeSnapshotIndexLocked(ctx, w)
	}); err != nil {
		return err
	}
	for _, spec := range deferredPartialIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
			if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
				return fmt.Errorf("creating index %s: %w", spec.name, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, spec := range deferredMigrationIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
			if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
				return fmt.Errorf("creating index %s: %w", spec.name, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		if _, err := w.Exec(ctx, cursorCacheSourceIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor usage cache source: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		if _, err := w.Exec(ctx, cursorAccountEventIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor account usage: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// 2. Transactional index widenings and predicate repairs.
	for _, spec := range widenedArchiveIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
			return ensureIndexColumnsLocked(ctx, w, spec.name, spec.columns, spec.ddl)
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return ensureActiveSessionSourceAndInsightIndexesLocked(ctx, w)
	}); err != nil {
		return err
	}

	// 3. O(N) backfills and metadata repairs.
	if err := db.runDeferredAutomationAudit(ctx); err != nil {
		return err
	}
	for _, batch := range []func(context.Context, *WriteHandle, *int64) (bool, error){
		db.backfillToolCallFieldsBatchLocked, backfillToolCallReadFilePathsBatchLocked,
	} {
		var cursor int64
		if err := db.runDeferredBatches(ctx, func(ctx context.Context, w *WriteHandle) (bool, error) {
			return batch(ctx, w, &cursor)
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredCopies(ctx); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return db.backfillCommitLinksLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return runDeferredConversationBackfillsLocked(ctx, w, db.UsageOnlyStorage())
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return db.scrubProjectIdentityGitRemoteCredentialsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return requeueInvalidArtifactPublicationsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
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
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return db.backfillSessionGitBranchFromSnapshotsLocked(ctx, w)
	}); err != nil {
		return err
	}

	// 4. Batched dialogue deduplication.
	for done := false; !done; {
		if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) (err error) {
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
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return ensureAnalyticsIndexLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, func(w *WriteHandle) error {
		return db.markDeferredMaintenanceDoneLocked(ctx, w)
	}); err != nil {
		return err
	}

	db.deferredMaintenancePending.Store(false)
	log.Print("deferred SQLite archive maintenance complete")
	return nil
}

func ensureActiveSessionSourceAndInsightIndexesLocked(ctx context.Context, w *WriteHandle) error {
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
	if _, err := w.Exec(ctx,
		`DROP INDEX IF EXISTS idx_artifact_checkpoint_stage_pending`,
	); err != nil {
		return fmt.Errorf("dropping superseded artifact stage index: %w", err)
	}
	if _, err := w.Exec(ctx,
		`DROP INDEX IF EXISTS idx_recall_extract_progress_state`,
	); err != nil {
		return fmt.Errorf("dropping legacy extract progress index: %w", err)
	}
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
