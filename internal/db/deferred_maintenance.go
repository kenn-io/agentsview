package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
)

// deferredPartialIndexSpecs holds non-required SQLite indexes created or
// repaired in the background after daemon HTTP readiness. Indexes referenced
// by INDEXED BY or required by OpenReadOnly stay synchronous during open.
var deferredPartialIndexSpecs = []struct {
	name string
	ddl  string
}{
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
		"idx_sessions_id_tail",
		`CREATE INDEX IF NOT EXISTS idx_sessions_id_tail
		 ON sessions(` + sqliteSessionIDTailExpr + `)`,
	},
	{
		"idx_tool_calls_file_path",
		`CREATE INDEX IF NOT EXISTS idx_tool_calls_file_path
		 ON tool_calls(file_path)
		 WHERE file_path IS NOT NULL`,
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

func hasArchiveRowsLocked(ctx context.Context, w *writerHandle) (bool, error) {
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

// DeferredMaintenanceDetail describes the currently active background
// maintenance step, or empty when idle.
func (db *DB) DeferredMaintenanceDetail() string {
	if p := db.deferredMaintenanceDetail.Load(); p != nil {
		return *p
	}
	return ""
}

func (db *DB) setDeferredMaintenanceDetail(detail string) {
	if detail == "" {
		db.deferredMaintenanceDetail.Store(nil)
		return
	}
	db.deferredMaintenanceDetail.Store(&detail)
}

func (db *DB) runDeferredWriterStep(ctx context.Context, detail string, fn func(w *writerHandle) error) error {
	db.setDeferredMaintenanceDetail(detail)
	_, err := RetryAcrossHandoff(ctx, db, func() (struct{}, error) {
		if err := db.lockWriterCtx(ctx); err != nil {
			return struct{}{}, err
		}
		defer db.mu.Unlock()
		if db.writerClosed.Load() {
			return struct{}{}, ErrWriterClosed
		}
		return struct{}{}, fn(db.getWriter())
	})
	return err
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
	defer db.setDeferredMaintenanceDetail("")

	// 1. Drop legacy Claude snapshot index and build missing secondary indexes
	// one index per writer hold so no single step monopolizes the writer.
	if err := db.runDeferredWriterStep(ctx, "checking secondary archive indexes", func(w *writerHandle) error {
		return dropLegacyClaudeSnapshotIndexLocked(ctx, w)
	}); err != nil {
		return err
	}
	for _, spec := range deferredPartialIndexSpecs {
		if err := db.runDeferredWriterStep(ctx, "building index "+spec.name, func(w *writerHandle) error {
			if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
				return fmt.Errorf("creating index %s: %w", spec.name, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := db.runDeferredWriterStep(ctx, "building cursor account index", func(w *writerHandle) error {
		if _, err := w.Exec(ctx, cursorAccountEventIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor account usage: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// 2. Transactional index widenings and predicate repairs.
	if err := db.runDeferredWriterStep(ctx, "updating session role index", func(w *writerHandle) error {
		return ensureIndexColumnsLocked(ctx,
			w, "idx_messages_session_role", messageSessionRoleIndexColumns,
			`CREATE INDEX IF NOT EXISTS idx_messages_session_role
			 ON messages(session_id, role, is_system, has_thinking, has_tool_use, source_subtype)`,
		)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "updating velocity index", func(w *writerHandle) error {
		return ensureIndexColumnsLocked(ctx,
			w, "idx_messages_velocity", messageVelocityIndexColumns,
			`CREATE INDEX IF NOT EXISTS idx_messages_velocity
			 ON messages(session_id, ordinal, role, timestamp, content_length,
			             model, is_system, source_subtype)`,
		)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "updating session parent index", func(w *writerHandle) error {
		return ensureIndexColumnsLocked(ctx,
			w, "idx_sessions_parent", []string{"parent_session_id", "is_automated"},
			`CREATE INDEX IF NOT EXISTS idx_sessions_parent
			 ON sessions(parent_session_id, is_automated)
			 WHERE parent_session_id IS NOT NULL`,
		)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "updating active session source index", func(w *writerHandle) error {
		return ensureActiveSessionSourceAndInsightIndexesLocked(ctx, w)
	}); err != nil {
		return err
	}

	// 3. O(N) backfills and metadata repairs.
	if err := db.runDeferredWriterStep(ctx, "auditing automated sessions", func(w *writerHandle) error {
		return db.backfillIsAutomatedLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "backfilling tool call metadata", func(w *writerHandle) error {
		return db.backfillToolCallFieldsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "backfilling commit links", func(w *writerHandle) error {
		return db.backfillCommitLinksLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "scoping legacy Devin message IDs", func(w *writerHandle) error {
		return scopeLegacyDevinSourceUUIDsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "backfilling conversation export journals", func(w *writerHandle) error {
		return runDeferredConversationBackfillsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "scrubbing project identity credentials", func(w *writerHandle) error {
		return db.scrubProjectIdentityGitRemoteCredentialsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "checking artifact publication queue", func(w *writerHandle) error {
		return requeueInvalidArtifactPublicationsLocked(ctx, w)
	}); err != nil {
		return err
	}
	if err := db.runDeferredWriterStep(ctx, "backfilling token coverage flags", func(w *writerHandle) error {
		runRepair, err := db.shouldRunTokenCoverageRepairLocked(ctx, w)
		if err != nil || !runRepair {
			return err
		}
		if err := db.backfillTokenCoverageFlagsLocked(ctx, w); err != nil {
			return err
		}
		return db.markTokenCoverageRepairDoneLocked(ctx, w)
	}); err != nil {
		return err
	}

	// 4. Batched dialogue deduplication.
	for {
		db.setDeferredMaintenanceDetail("deduplicating dialogue text")
		done, err := RetryAcrossHandoff(ctx, db, func() (bool, error) {
			if err := db.lockWriterCtx(ctx); err != nil {
				return false, err
			}
			defer db.mu.Unlock()
			if db.writerClosed.Load() {
				return false, ErrWriterClosed
			}
			return dedupeDialogueBatchLocked(ctx, db.getWriter())
		})
		if err != nil {
			return err
		}
		if done {
			break
		}
	}

	// 5. Deferred repository project repair (when worktree rules are bound).
	if db.deferredRepositoryProjects.Load() {
		db.setDeferredMaintenanceDetail("repairing repository project names")
		_, err := RetryAcrossHandoff(ctx, db, func() (struct{}, error) {
			return struct{}{}, db.migrateRepositoryProjects(ctx, nil)
		})
		if err != nil {
			return err
		}
		db.deferredRepositoryProjects.Store(false)
	}

	// 6. Analytics metadata index and query planner statistics after all
	// deferred indexes exist so competing indexes are analyzed together.
	if err := db.runDeferredWriterStep(ctx, "optimizing archive query statistics", func(w *writerHandle) error {
		return ensureAnalyticsIndexLocked(ctx, w)
	}); err != nil {
		return err
	}

	db.deferredMaintenancePending.Store(false)
	log.Print("deferred SQLite archive maintenance complete")
	return nil
}

func ensureActiveSessionSourceAndInsightIndexesLocked(ctx context.Context, w *writerHandle) error {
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

func ensureRecallFTSLocked(ctx context.Context, w *writerHandle, deferRepair bool) (deferred bool, err error) {
	var recallFTSCount int
	if err := w.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master"+
			" WHERE type='table' AND name='recall_entries_fts'",
	).Scan(&recallFTSCount); err != nil {
		return false, fmt.Errorf("checking recall entries fts table: %w", err)
	}
	hadRecallFTS := recallFTSCount > 0
	if !hadRecallFTS && deferRepair {
		populated, err := tableHasRowsLocked(ctx, w, "recall_entries")
		if err != nil {
			return false, fmt.Errorf("checking recall_entries rows: %w", err)
		}
		if populated {
			if _, err := w.ExecContext(ctx, `
				DROP TRIGGER IF EXISTS recall_entries_ai;
				DROP TRIGGER IF EXISTS recall_entries_ad;
				DROP TRIGGER IF EXISTS recall_entries_au;
			`); err != nil {
				return false, fmt.Errorf("dropping orphaned recall entries FTS triggers: %w", err)
			}
			deferred = true
		} else {
			if _, err := w.ExecContext(ctx, recallEntriesFTS); err != nil {
				return false, fmt.Errorf("initializing recall entries FTS5 (build with -tags fts5): %w", err)
			}
		}
	} else {
		if _, err := w.ExecContext(ctx, recallEntriesFTS); err != nil {
			return false, fmt.Errorf("initializing recall entries FTS5 (build with -tags fts5): %w", err)
		}
		if !hadRecallFTS {
			if _, err := w.ExecContext(ctx,
				"INSERT INTO recall_entries_fts(recall_entries_fts)"+
					" VALUES('rebuild')",
			); err != nil {
				return false, fmt.Errorf("backfilling recall entries FTS: %w", err)
			}
		}
	}

	var recallEvidenceFTSCount int
	if err := w.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master"+
			" WHERE type='table' AND name='recall_evidence_fts'",
	).Scan(&recallEvidenceFTSCount); err != nil {
		return false, fmt.Errorf("checking recall evidence fts table: %w", err)
	}
	hadRecallEvidenceFTS := recallEvidenceFTSCount > 0
	if !hadRecallEvidenceFTS && deferRepair {
		populated, err := tableHasRowsLocked(ctx, w, "recall_evidence")
		if err != nil {
			return false, fmt.Errorf("checking recall_evidence rows: %w", err)
		}
		if populated {
			if _, err := w.ExecContext(ctx, `
				DROP TRIGGER IF EXISTS recall_evidence_ai;
				DROP TRIGGER IF EXISTS recall_evidence_ad;
				DROP TRIGGER IF EXISTS recall_evidence_au;
			`); err != nil {
				return false, fmt.Errorf("dropping orphaned recall evidence FTS triggers: %w", err)
			}
			deferred = true
		} else {
			if _, err := w.ExecContext(ctx, recallEvidenceFTS); err != nil {
				return false, fmt.Errorf("initializing recall evidence FTS5 (build with -tags fts5): %w", err)
			}
		}
	} else {
		if _, err := w.ExecContext(ctx, recallEvidenceFTS); err != nil {
			return false, fmt.Errorf("initializing recall evidence FTS5 (build with -tags fts5): %w", err)
		}
		if !hadRecallEvidenceFTS {
			if _, err := w.ExecContext(ctx,
				"INSERT INTO recall_evidence_fts(recall_evidence_fts)"+
					" VALUES('rebuild')",
			); err != nil {
				return false, fmt.Errorf("backfilling recall evidence FTS: %w", err)
			}
		}
	}
	return deferred, nil
}
