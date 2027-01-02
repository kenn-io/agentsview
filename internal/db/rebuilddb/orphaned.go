package rebuilddb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// reconcileRebuiltGitBranchesTx preserves historical checkout_state/git_branch
// across live-remote-rename snapshot skips, keeps parser-supplied branches on
// rebuilt snapshots for branch-emitting providers, and aligns
// main.sessions.git_branch with restored snapshots for branchless providers.
func reconcileRebuiltGitBranchesTx(ctx context.Context, tx *sql.Tx) error {
	type branchFix struct {
		sessionID string
		state     export.CheckoutState
		branch    string
	}

	querySnapFixes := func() ([]branchFix, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT m.session_id, s.agent, s.git_branch,
			       m.checkout_state, m.git_branch,
			       o.checkout_state, o.git_branch
			FROM main.session_project_identity_snapshots m
			JOIN main.sessions s ON s.id = m.session_id
			JOIN old_db.session_project_identity_snapshots o
				ON o.session_id = COALESCE((SELECT source_id FROM _codex_page_metadata WHERE target_id = m.session_id LIMIT 1), m.session_id)
			WHERE (o.checkout_state NOT IN ('', 'unknown')
				   AND (m.checkout_state != o.checkout_state OR m.git_branch != o.git_branch))
			   OR (s.git_branch != ''
				   AND (m.checkout_state != 'branch' OR m.git_branch != s.git_branch))`)
		if err != nil {
			return nil, fmt.Errorf("querying rebuilt snapshot checkout branches: %w", err)
		}
		defer rows.Close()
		var fixes []branchFix
		for rows.Next() {
			var sessionID, agent, curBranch, mainBranch, oldBranch string
			var mainState, oldState export.CheckoutState
			if err := rows.Scan(&sessionID, &agent, &curBranch, &mainState, &mainBranch, &oldState, &oldBranch); err != nil {
				return nil, fmt.Errorf("scanning rebuilt snapshot checkout branches: %w", err)
			}
			var wantState export.CheckoutState
			var wantBranch string
			switch {
			case parser.ProviderSupportsGitBranch(parser.AgentType(agent)) && curBranch != "":
				wantState, wantBranch = export.CheckoutBranch, curBranch
			case oldState != "" && oldState != export.CheckoutUnknown:
				wantState, wantBranch = oldState, oldBranch
			default:
				continue
			}
			if mainState != wantState || mainBranch != wantBranch {
				fixes = append(fixes, branchFix{sessionID: sessionID, state: wantState, branch: wantBranch})
			}
		}
		return fixes, rows.Err()
	}

	snapFixes, err := querySnapFixes()
	if err != nil {
		return err
	}
	for _, fix := range snapFixes {
		if _, err := tx.ExecContext(ctx,
			`UPDATE main.session_project_identity_snapshots SET checkout_state = ?, git_branch = ? WHERE session_id = ?`,
			fix.state, fix.branch, fix.sessionID); err != nil {
			return fmt.Errorf("restoring historical snapshot checkout branch %s: %w", fix.sessionID, err)
		}
	}

	querySessFixes := func() ([]branchFix, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT s.id, s.agent, snap.git_branch
			FROM main.sessions s
			JOIN main.session_project_identity_snapshots snap ON snap.session_id = s.id
			WHERE s.git_branch != snap.git_branch
			  AND snap.checkout_state NOT IN ('', 'unknown')`)
		if err != nil {
			return nil, fmt.Errorf("querying rebuilt session git branches: %w", err)
		}
		defer rows.Close()
		var fixes []branchFix
		for rows.Next() {
			var sessionID, agent, targetBranch string
			if err := rows.Scan(&sessionID, &agent, &targetBranch); err != nil {
				return nil, fmt.Errorf("scanning rebuilt session git branches: %w", err)
			}
			if parser.ProviderSupportsGitBranch(parser.AgentType(agent)) {
				continue
			}
			fixes = append(fixes, branchFix{sessionID: sessionID, branch: targetBranch})
		}
		return fixes, rows.Err()
	}

	sessFixes, err := querySessFixes()
	if err != nil {
		return err
	}
	for _, fix := range sessFixes {
		if _, err := tx.ExecContext(ctx,
			`UPDATE main.sessions SET git_branch = ?, local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`,
			fix.branch, fix.sessionID); err != nil {
			return fmt.Errorf("syncing rebuilt session git_branch %s: %w", fix.sessionID, err)
		}
	}
	return nil
}

// CopyOrphanedDataFrom copies sessions (and their messages
// and tool_calls) that exist in the source database but not
// in this database. This preserves archived sessions whose
// source files no longer exist on disk.
//
// Orphaned sessions are identified by ID-diff: any session
// present in the source but absent from the target after a
// full file sync. This correctly captures sessions whose
// source files were deleted, moved, or otherwise lost —
// exactly the set that would be dropped by a naive DB swap.
//
// The source database must not have active connections (call
// CloseConnections on its DB handle first). Uses ATTACH
// DATABASE on a pinned connection for atomicity.
func (store *Rebuild) CopyOrphanedDataFrom(
	ctx context.Context, sourcePath string,
) (int, error) {
	ids, err := store.CopyOrphanedDataFromExcluding(ctx, sourcePath, nil)
	return len(ids), err
}

// CopyOrphanedDataFromExcluding copies orphaned sessions while
// treating extraExcludedIDs as absent by design. This is used by
// resync for parser-level exclusions: those IDs should not be
// restored as orphans, but they also should not become permanent
// user-deletion entries in excluded_sessions. It returns the copied session IDs.
func (store *Rebuild) CopyOrphanedDataFromExcluding(
	ctx context.Context,
	sourcePath string,
	extraExcludedIDs []string,
) ([]string, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf(
			"acquiring connection: %w", err,
		)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return nil, fmt.Errorf(
			"attaching source db: %w", err,
		)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx,
			conn,
			"DETACH DATABASE old_db",
		)
	}()

	sourceVersion, err := db.PrepareCodexSessionIDMap(ctx, conn, true)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = db.ExecWithoutCancel(ctx, conn, db.DropCodexSessionIDMapSQL) }()

	if _, err := conn.ExecContext(ctx, `
		CREATE TEMP TABLE _extra_excluded_orphan_ids (
			id TEXT PRIMARY KEY
		)`,
	); err != nil {
		return nil, fmt.Errorf(
			"creating extra orphan exclusions: %w", err,
		)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx,
			conn,
			"DROP TABLE IF EXISTS _extra_excluded_orphan_ids",
		)
	}()
	if len(extraExcludedIDs) > 0 {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf(
				"begin extra orphan exclusions: %w", err,
			)
		}
		stmt, err := tx.PrepareContext(ctx,
			"INSERT OR IGNORE INTO _extra_excluded_orphan_ids (id) VALUES (?)",
		)
		if err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf(
				"prepare extra orphan exclusions: %w", err,
			)
		}
		defer stmt.Close()
		for _, id := range extraExcludedIDs {
			if id == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, id); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return nil, fmt.Errorf(
					"insert extra orphan exclusion %s: %w",
					id, err,
				)
			}
		}
		if err := stmt.Close(); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf(
				"close extra orphan exclusions: %w", err,
			)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf(
				"commit extra orphan exclusions: %w", err,
			)
		}
	}

	// Noncanonical rollout names have no filename mapping. Keep the original
	// Codex-only path match so a reparsed fork is not restored as an orphan.
	// Copied trash is not evidence that the file was reparsed.
	if _, err := conn.ExecContext(ctx, `
		INSERT OR IGNORE INTO _extra_excluded_orphan_ids (id)
		SELECT mapped.source_id FROM _codex_session_ids mapped
		JOIN main.sessions live ON live.id = mapped.target_id
		WHERE NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = mapped.source_id)
		UNION ALL
		SELECT old_s.id FROM old_db.sessions old_s
		JOIN main.sessions new_s ON new_s.file_path = old_s.file_path
		WHERE old_s.agent = 'codex' AND new_s.agent = 'codex'
		  AND new_s.deleted_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM _codex_session_ids WHERE source_id = old_s.id
		  )`); err != nil {
		return nil, fmt.Errorf("excluding stale Codex rows: %w", err)
	}

	// Snapshot orphaned session IDs before any inserts
	// change main.sessions. Exclude permanently deleted sessions
	// so they are not resurrected as orphans.
	if _, err := conn.ExecContext(ctx, `
		CREATE TEMP TABLE _orphaned_ids AS
		SELECT id, id AS source_id FROM old_db.sessions
		WHERE id NOT IN (SELECT id FROM main.sessions)
		  AND id NOT IN (SELECT id FROM main.excluded_sessions)
		  AND id NOT IN (SELECT id FROM _extra_excluded_orphan_ids)`,
	); err != nil {
		return nil, fmt.Errorf(
			"identifying orphaned sessions: %w", err,
		)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx,
			conn,
			"DROP TABLE IF EXISTS _orphaned_ids",
		)
	}()

	if sourceVersion < db.CodexLegacyPageHeaderDataVersion {
		// A parsed head can occupy the old page's ID. Keep the mapping even
		// when the page was reparsed; export reconciliation needs it too.
		// Index the remaining orphan IDs before checking them once per page.
		if _, err := conn.ExecContext(ctx, `
			DELETE FROM _orphaned_ids WHERE id = source_id AND source_id IN
				(SELECT source_id FROM _codex_session_ids WHERE is_page = 1);
			CREATE INDEX _orphaned_target_ids ON _orphaned_ids(id);
			INSERT INTO _orphaned_ids (id, source_id)
			SELECT mapped.target_id, mapped.source_id FROM _codex_session_ids mapped
			WHERE mapped.is_page = 1
			  AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = mapped.target_id)
			  AND NOT EXISTS (SELECT 1 FROM _orphaned_ids WHERE id = mapped.target_id)
			  AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = mapped.source_id AND deleted_at IS NOT NULL)
			  AND NOT EXISTS (SELECT 1 FROM main.excluded_sessions WHERE id IN (mapped.target_id, mapped.source_id))
			  AND NOT EXISTS (SELECT 1 FROM _extra_excluded_orphan_ids WHERE id IN (mapped.target_id, mapped.source_id))`); err != nil {
			return nil, fmt.Errorf("preserving archived Codex pages: %w", err)
		}
	}

	if _, err := conn.ExecContext(ctx, `CREATE UNIQUE INDEX _orphaned_source_ids ON _orphaned_ids(source_id)`); err != nil {
		return nil, fmt.Errorf("indexing orphan source IDs: %w", err)
	}

	ids, err := copiedSessionIDs(ctx, conn, "_orphaned_ids")
	if err != nil {
		return nil, err
	}
	count := len(ids)
	t := time.Now()

	// Reconcile revisions and copy orphans in one transaction. Partial
	// orphan copies would leave dangling sessions without messages or
	// tool_calls, while a revision update without the matching archive copy
	// could make a failed resync look complete.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin orphan tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := reconcileTranscriptRevisionsTx(ctx, tx); err != nil {
		return nil, fmt.Errorf("reconciling transcript revisions: %w", err)
	}
	if err := conversationdb.ReconcileConversationResyncTx(ctx, tx, store.UsageOnlyStorage()); err != nil {
		return nil, fmt.Errorf("reconciling conversation identities: %w", err)
	}
	if count > 0 {
		if err := copySessionDataForIDs(ctx, tx, "_orphaned_ids"); err != nil {
			return nil, fmt.Errorf("copying orphaned data: %w", err)
		}
		if err := removeGeneratedIdentitySnapshotsWithoutSource(
			ctx, tx, "_orphaned_ids", sourceVersion,
		); err != nil {
			return nil, fmt.Errorf("repairing orphan identity snapshots: %w", err)
		}
		if err := sanitizeCopiedSessionContent(
			ctx, tx, "_orphaned_ids", sourceVersion,
		); err != nil {
			return nil, fmt.Errorf("sanitizing orphaned data: %w", err)
		}
		if err := db.RepairReadPathsTx(ctx, tx, "_orphaned_ids"); err != nil {
			return nil, fmt.Errorf("repairing orphaned read paths: %w", err)
		}
		if !db.OldDBHasColumn(ctx, tx, "sessions", "structured_pr_links") {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET structured_pr_links=pr_links WHERE id IN (SELECT id FROM _orphaned_ids)`); err != nil {
				return nil, err
			}
		}
		if err := db.ApplyArchiveContentToCopiedSessionsTx(
			ctx, tx, "_orphaned_ids", store.ArchiveContent(), sourceVersion,
		); err != nil {
			return nil, fmt.Errorf("projecting orphaned data: %w", err)
		}
		if !store.UsageOnlyStorage() {
			for _, id := range ids {
				if err := db.RefreshSessionPromptPRLinksTx(ctx, tx, id); err != nil {
					return nil, fmt.Errorf("refreshing orphaned prompt PR links: %w", err)
				}
			}
		}
		if err := repairCopiedSessionLinks(ctx, tx, "_orphaned_ids"); err != nil {
			return nil, err
		}
	}
	if err := copyResyncFrustrationMarkers(ctx, tx, store.UsageOnlyStorage()); err != nil {
		return nil, fmt.Errorf("copying frustration markers: %w", err)
	}
	if err := conversationdb.RetainConversationTombstonesTx(ctx, tx); err != nil {
		return nil, fmt.Errorf("retaining conversation tombstones: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf(
			"committing orphaned data: %w", err,
		)
	}

	if count > 0 {
		log.Printf(
			"resync: copied %d orphaned sessions in %s",
			count, time.Since(t).Round(time.Millisecond),
		)
	}

	return ids, nil
}

func copyResyncFrustrationMarkers(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	if usageOnly || !db.OldDBHasTable(ctx, tx, "session_frustration_markers") {
		return nil
	}
	// Reparsed sessions were reconciled above. For copied orphans, compare
	// prompts after sanitization and projection before reusing their counts.
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.session_frustration_markers
		(session_id, transcript_key, marker_version, count)
		SELECT current.id, current.transcript_revision || '|' || current.created_at,
			markers.marker_version, markers.count
		FROM main.sessions current
		LEFT JOIN _orphaned_ids orphan ON orphan.id = current.id
		JOIN old_db.sessions old ON old.id = COALESCE(orphan.source_id, current.id)
		JOIN old_db.session_frustration_markers markers ON markers.session_id = old.id
		WHERE current.transcript_revision = old.transcript_revision
			AND markers.transcript_key = old.transcript_revision || '|' || old.created_at
			AND current.deleted_at IS NULL
			AND (orphan.id IS NULL OR (
				NOT EXISTS (SELECT ordinal, content FROM old_db.messages
					WHERE session_id = old.id AND role = 'user' AND source_subtype <> 'tool_result' AND is_system = 0
					EXCEPT SELECT ordinal, content FROM main.messages
					WHERE session_id = current.id AND role = 'user' AND source_subtype <> 'tool_result' AND is_system = 0)
				AND NOT EXISTS (SELECT ordinal, content FROM main.messages
					WHERE session_id = current.id AND role = 'user' AND source_subtype <> 'tool_result' AND is_system = 0
					EXCEPT SELECT ordinal, content FROM old_db.messages
					WHERE session_id = old.id AND role = 'user' AND source_subtype <> 'tool_result' AND is_system = 0)
			))`)
	return err
}

// CopyTrashedDataFrom copies soft-deleted sessions and their
// messages from the source database. ResyncAll calls this before
// parsing into a fresh DB so UpsertSession can see trashed rows
// and reject source-file writes that would otherwise overwrite
// the user's trash. It returns the copied session IDs.
func (store *Rebuild) CopyTrashedDataFrom(ctx context.Context, sourcePath string) ([]string, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf(
			"acquiring connection: %w", err,
		)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return nil, fmt.Errorf(
			"attaching source db: %w", err,
		)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx, conn, "DETACH DATABASE old_db",
		)
	}()

	sourceVersion, err := db.PrepareCodexSessionIDMap(ctx, conn, false)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = db.ExecWithoutCancel(ctx, conn, db.DropCodexSessionIDMapSQL) }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin trashed copy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if !db.OldDBHasColumn(ctx, tx, "sessions", "deleted_at") {
		return nil, nil
	}

	trashFilter := "deleted_at IS NOT NULL"
	if db.OldDBHasColumn(ctx, tx, "sessions", "deletion_cause") {
		trashFilter += " AND (deletion_cause IS NULL" +
			" OR deletion_cause <> '" + db.LegacyDeletionCauseSourceMissing + "')"
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE _trashed_ids AS
		SELECT id, id AS source_id FROM old_db.sessions
		WHERE `+trashFilter+`
		  AND id NOT IN (SELECT id FROM main.excluded_sessions)`); err != nil {
		return nil, fmt.Errorf(
			"identifying trashed sessions: %w", err,
		)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx, tx,
			"DROP TABLE IF EXISTS _trashed_ids",
		)
	}()
	if _, err := tx.ExecContext(ctx, `
		UPDATE _trashed_ids SET id = mapped.target_id
		FROM _codex_session_ids mapped
		WHERE _trashed_ids.source_id = mapped.source_id AND mapped.is_page = 1`); err != nil {
		return nil, fmt.Errorf("mapping trashed Codex pages: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX _trashed_source_ids ON _trashed_ids(source_id)`); err != nil {
		return nil, fmt.Errorf("indexing trashed source IDs: %w", err)
	}

	ids, err := copiedSessionIDs(ctx, tx, "_trashed_ids")
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	if err := copySessionDataForIDs(ctx, tx, "_trashed_ids"); err != nil {
		return nil, fmt.Errorf("copying trashed data: %w", err)
	}
	if err := removeGeneratedIdentitySnapshotsWithoutSource(
		ctx, tx, "_trashed_ids", sourceVersion,
	); err != nil {
		return nil, fmt.Errorf("repairing trashed identity snapshots: %w", err)
	}
	if err := sanitizeCopiedSessionContent(
		ctx, tx, "_trashed_ids", sourceVersion,
	); err != nil {
		return nil, fmt.Errorf("sanitizing trashed data: %w", err)
	}
	if err := db.RepairReadPathsTx(ctx, tx, "_trashed_ids"); err != nil {
		return nil, fmt.Errorf("repairing trashed read paths: %w", err)
	}
	if !db.OldDBHasColumn(ctx, tx, "sessions", "structured_pr_links") {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET structured_pr_links=pr_links WHERE id IN (SELECT id FROM _trashed_ids)`); err != nil {
			return nil, err
		}
	}
	if err := db.ApplyArchiveContentToCopiedSessionsTx(
		ctx, tx, "_trashed_ids", store.ArchiveContent(), sourceVersion,
	); err != nil {
		return nil, fmt.Errorf("projecting trashed data: %w", err)
	}
	if !store.UsageOnlyStorage() {
		for _, id := range ids {
			if err := db.RefreshSessionPromptPRLinksTx(ctx, tx, id); err != nil {
				return nil, fmt.Errorf("refreshing trashed prompt PR links: %w", err)
			}
		}
	}
	// Keep the archived transcript under its page ID before the upgrade loses
	// the filename mapping. Retain an empty thread row for legacy trash scope;
	// restoring it must never let the original rollout replace the saved page.
	if db.OldDBHasTable(ctx, tx, "starred_sessions") {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.starred_sessions (session_id, created_at)
			SELECT copied.id, old_star.created_at
			FROM old_db.starred_sessions old_star
			JOIN _trashed_ids copied ON copied.source_id = old_star.session_id
			WHERE copied.id != copied.source_id`); err != nil {
			return nil, fmt.Errorf("copying trashed Codex page stars: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO main.sessions
			(id, project, machine, agent, started_at, ended_at, deleted_at, created_at)
		SELECT old_s.id, old_s.project, old_s.machine, old_s.agent,
			old_s.started_at, old_s.ended_at, old_s.deleted_at, old_s.created_at
		FROM old_db.sessions old_s
		JOIN _trashed_ids copied ON copied.source_id = old_s.id
		WHERE copied.id != copied.source_id
		  -- Only a pre-131 page keeps its thread's ID as the source. A page
		  -- whose source ID was retired has no thread row under that ID.
		  AND substr(copied.id, 1, length(old_s.id) + 1) = old_s.id || '_'`); err != nil {
		return nil, fmt.Errorf("retaining Codex trash thread rows: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing trashed copy: %w", err)
	}
	return ids, nil
}

func copiedSessionIDs(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, table string,
) ([]string, error) {
	rows, err := queryer.QueryContext(ctx, "SELECT id FROM "+table+" ORDER BY id")
	if err != nil {
		return nil, fmt.Errorf("reading copied session IDs: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning copied session ID: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// CopySyncStateFrom copies durable synchronization authority from the source
// database into the current database. Alongside selected pg_sync_state rows it
// preserves artifact publication work, publications, checkpoint heads, and
// floors across the temp-database resync swap. Transient bookkeeping such as
// last_sync_* timestamps is deliberately left behind so the rebuilt DB reports
// its own sync times.
// Immutable session push receipts survive independently of retained sessions.
func (store *Rebuild) CopySyncStateFrom(ctx context.Context, sourcePath string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE old_db")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning sync state copy: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if db.OldDBHasTable(ctx, tx, "pg_sync_state") {
		// An unfinished PostgreSQL full push record names the old database
		// generation, so it cannot resume here; it survives only so the
		// next --full push can report that it discarded the run.
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO main.pg_sync_state (key, value)
			SELECT key, value FROM old_db.pg_sync_state
			WHERE key = 'pg_push_marker_id'
			   OR key = 'pg_full_push_run_v1'
			   OR key LIKE 'pg\_full\_push\_run\_v1:%' ESCAPE '\'
			   OR key = 'pg_push_state_saved_v1'
			   OR key LIKE 'pg\_push\_state\_saved\_v1:%' ESCAPE '\'
			   OR key LIKE 'cursor\_attribution\_pending\_v1:%' ESCAPE '\'
			   OR key LIKE 'artifact\_%' ESCAPE '\'
			   OR key LIKE 'machine\_label:%' ESCAPE '\'
			   OR key LIKE 'machine\_alias:%' ESCAPE '\'
			   OR key LIKE 'machine\_origin:%' ESCAPE '\'
			   OR key = ?`, db.SubagentParentRepairQueueStateKey); err != nil {
			return fmt.Errorf("copying sync state: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "subagent_parent_repair_queue") {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.subagent_parent_repair_queue (session_id)
			SELECT session_id FROM old_db.subagent_parent_repair_queue`); err != nil {
			return fmt.Errorf("copying subagent parent repair queue: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "subagent_parent_cleanup_queue") {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.subagent_parent_cleanup_queue (session_id)
			SELECT session_id FROM old_db.subagent_parent_cleanup_queue`); err != nil {
			return fmt.Errorf("copying subagent parent cleanup queue: %w", err)
		}
	}

	for _, tableCopy := range []struct{ table, columns string }{
		{"raw_archive_roots", "id,device_id,machine,provider,original_path,configured_root_id"},
		{"raw_archive_files", "id,root_id,path,sha256,size,mod_time_ns,covered"},
		{"raw_archive_sources", db.RawSourceColumns},
		{"raw_archive_devices", "device_id,suppressions"},
		{"raw_archive_sessions", "device_id,provider,parser_id,session_id,root_id,source_key"},
		{"raw_archive_root_aliases", "root_id,alias"},
	} {
		if db.OldDBHasTable(ctx, tx, tableCopy.table) {
			query := "INSERT INTO main." + tableCopy.table + " (" + tableCopy.columns +
				") SELECT " + tableCopy.columns + " FROM old_db." + tableCopy.table
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return fmt.Errorf("copying %s: %w", tableCopy.table, err)
			}
		}
	}

	if err := copyAttachedArchiveStateTx(ctx, tx); err != nil {
		return err
	}
	if !store.ArchiveContent().OmitsToolContent() {
		if err := db.CopyCodexRetryStateTx(ctx, tx); err != nil {
			return err
		}
	}

	headRevisionExpr := "0"
	if db.OldDBHasColumn(ctx, tx, "artifact_checkpoint_heads", "publication_revision") {
		headRevisionExpr = "publication_revision"
	}
	headSizeExpr := "0"
	if db.OldDBHasColumn(ctx, tx, "artifact_checkpoint_heads", "checkpoint_size") {
		headSizeExpr = "checkpoint_size"
	}
	artifactCopies := []struct {
		table string
		sql   string
	}{
		{
			// A resync rebuilds the archive, so every copied session must be
			// re-verified by the exporter: copied rows are forced pending=1 on
			// both the fresh-insert and merge branches. Unchanged content is
			// cheap to skip because artifacts are content-addressed. Generation
			// still advances and never regresses so a stale source claim cannot
			// become valid in the rebuilt archive.
			"artifact_export_queue",
			`INSERT INTO main.artifact_export_queue(
				session_id, enqueued_at, generation, pending,
				rejected_generation, last_error, rejected_at)
			 SELECT session_id, enqueued_at, generation + 1, 1, NULL, '', NULL
			 FROM old_db.artifact_export_queue WHERE true
			 ON CONFLICT(session_id) DO UPDATE SET
				enqueued_at = CASE
					WHEN artifact_export_queue.pending = 1 AND excluded.pending = 1
						THEN min(artifact_export_queue.enqueued_at, excluded.enqueued_at)
					WHEN artifact_export_queue.pending = 1
						THEN artifact_export_queue.enqueued_at
					ELSE excluded.enqueued_at
				END,
				generation = max(artifact_export_queue.generation, excluded.generation) + 1,
				pending = 1,
				rejected_generation = NULL,
				last_error = '',
				rejected_at = NULL`,
		},
		{
			"artifact_publications",
			`INSERT OR REPLACE INTO main.artifact_publications(
				origin, session_id, manifest_hash, source_fingerprint)
			 SELECT origin, session_id, manifest_hash, source_fingerprint
			 FROM old_db.artifact_publications`,
		},
		{
			"artifact_publication_revisions",
			`INSERT INTO main.artifact_publication_revisions(origin, revision)
			 SELECT origin, revision FROM old_db.artifact_publication_revisions WHERE true
			 ON CONFLICT(origin) DO UPDATE SET
				revision = max(artifact_publication_revisions.revision, excluded.revision)`,
		},
		{
			"artifact_checkpoint_heads",
			`INSERT OR REPLACE INTO main.artifact_checkpoint_heads(
				origin, sequence, publication_revision, session_map_sha256,
				checkpoint_sha256, checkpoint_size)
			 SELECT origin, sequence, ` + headRevisionExpr + `, session_map_sha256,
				checkpoint_sha256, ` + headSizeExpr + `
			 FROM old_db.artifact_checkpoint_heads`,
		},
		{
			"artifact_checkpoint_floors",
			`INSERT INTO main.artifact_checkpoint_floors(origin, sequence)
			 SELECT origin, sequence FROM old_db.artifact_checkpoint_floors WHERE true
			 ON CONFLICT(origin) DO UPDATE SET
				sequence = max(artifact_checkpoint_floors.sequence, excluded.sequence)`,
		},
	}
	for _, copied := range artifactCopies {
		if !db.OldDBHasTable(ctx, tx, copied.table) {
			continue
		}
		if _, err := tx.ExecContext(ctx, copied.sql); err != nil {
			return fmt.Errorf("copying %s: %w", copied.table, err)
		}
	}
	if err := copyArtifactImportState(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO main.artifact_checkpoint_floors(origin, sequence)
		SELECT origin, sequence FROM main.artifact_checkpoint_heads WHERE true
		ON CONFLICT(origin) DO UPDATE SET
			sequence = max(
				artifact_checkpoint_floors.sequence,
				excluded.sequence
			)`); err != nil {
		return fmt.Errorf("advancing copied artifact checkpoint floors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO main.artifact_export_queue(session_id)
		SELECT id FROM main.sessions
		WHERE (
			machine = 'local' OR machine IN (
				SELECT value FROM main.pg_sync_state
				WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
			)
		  )
		  AND deleted_at IS NULL
		  AND EXISTS (
			SELECT 1 FROM main.pg_sync_state
			WHERE key = 'artifact_origin_id'
		  )`); err != nil {
		return fmt.Errorf("queueing rebuilt sessions for artifact export: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing sync state copy: %w", err)
	}
	return nil
}

// The fresh archive can finish its one-time link repairs before orphans arrive.
func repairCopiedSessionLinks(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	for _, repair := range []string{db.ClearSelfParentedSessionsSQL, db.RepairOpenCodeSubagentsSQL} {
		if _, err := tx.ExecContext(ctx, repair+" AND id IN (SELECT id FROM "+tempIDsTable+")"); err != nil {
			return fmt.Errorf("repairing copied session links: %w", err)
		}
	}
	return nil
}

func copyArtifactImportState(ctx context.Context, tx *sql.Tx) error {
	if db.OldDBHasTable(ctx, tx, "artifact_import_queue") {
		quarantinePending := "0"
		if db.OldDBHasColumn(
			ctx, tx, "artifact_import_queue", "quarantine_pending",
		) {
			quarantinePending = "quarantine_pending"
		}
		var conflicts int
		err := tx.QueryRowContext(ctx, `
			SELECT count(*)
			FROM old_db.artifact_import_queue old
			JOIN main.artifact_import_queue current
			  ON current.origin = old.origin
			 AND current.kind = old.kind
			 AND current.name = old.name
			WHERE current.sha256 <> old.sha256 OR current.size <> old.size`,
		).Scan(&conflicts)
		if err != nil {
			return fmt.Errorf("checking artifact import queue conflicts: %w", err)
		}
		if conflicts > 0 {
			return fmt.Errorf(
				"%w: copied artifact import queue identity changed",
				artifactdb.ErrArtifactImportConflict,
			)
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO main.artifact_import_queue (
				origin, kind, name, sha256, size,
				required_checkpoint_version,
				required_manifest_version,
				required_segment_version,
				attempt_generation, quarantine_pending, enqueued_at
			)
			SELECT
				origin, kind, name, sha256, size,
				required_checkpoint_version,
				required_manifest_version,
				required_segment_version,
				attempt_generation, `+quarantinePending+`, enqueued_at
			FROM old_db.artifact_import_queue WHERE true
			ON CONFLICT(origin, kind, name) DO UPDATE SET
				attempt_generation = max(
					artifact_import_queue.attempt_generation,
					excluded.attempt_generation
				),
				quarantine_pending = max(
					artifact_import_queue.quarantine_pending,
					excluded.quarantine_pending
				),
				enqueued_at = min(
					artifact_import_queue.enqueued_at,
					excluded.enqueued_at
				)`)
		if err != nil {
			return fmt.Errorf("copying artifact import queue: %w", err)
		}
		_, err = tx.ExecContext(ctx, `
			DELETE FROM main.artifact_import_queue
			WHERE kind = 'checkpoints'
			  AND EXISTS (
				SELECT 1
				FROM main.artifact_import_queue newer
				WHERE newer.origin = artifact_import_queue.origin
				  AND newer.kind = artifact_import_queue.kind
				  AND newer.name > artifact_import_queue.name
			  )`)
		if err != nil {
			return fmt.Errorf("pruning copied artifact import queue: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "artifact_import_attempt_generations") {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO main.artifact_import_attempt_generations (
				singleton, generation
			)
			SELECT singleton, generation
			FROM old_db.artifact_import_attempt_generations WHERE true
			ON CONFLICT(singleton) DO UPDATE SET
				generation = max(
					artifact_import_attempt_generations.generation,
					excluded.generation
				)`)
		if err != nil {
			return fmt.Errorf("copying artifact import generations: %w", err)
		}
	}
	if err := copyArtifactPeerHeads(ctx, tx); err != nil {
		return err
	}
	if err := copyArtifactCheckpointStages(ctx, tx); err != nil {
		return err
	}
	if err := copyArtifactCheckpointLandings(ctx, tx); err != nil {
		return err
	}
	if db.OldDBHasTable(ctx, tx, "artifact_imported_sessions") {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO main.artifact_imported_sessions (
				origin, gid, manifest_hash, imported_session_id, imported_at
			)
			SELECT
				origin, gid, manifest_hash, imported_session_id, imported_at
			FROM old_db.artifact_imported_sessions WHERE true
			ON CONFLICT(origin, gid) DO UPDATE SET
				manifest_hash = excluded.manifest_hash,
				imported_session_id = excluded.imported_session_id,
				imported_at = excluded.imported_at
			WHERE excluded.imported_at >= artifact_imported_sessions.imported_at`)
		if err != nil {
			return fmt.Errorf("copying artifact imported-session provenance: %w", err)
		}
	}
	return nil
}

func copyArtifactCheckpointStages(ctx context.Context, tx *sql.Tx) error {
	if !db.OldDBHasTable(ctx, tx, "artifact_checkpoint_stages") {
		return nil
	}
	var conflicts int
	err := tx.QueryRowContext(ctx, `
		SELECT count(*)
		FROM old_db.artifact_checkpoint_stages old
		JOIN main.artifact_checkpoint_stages current
		  ON current.origin = old.origin
		 AND current.sequence = old.sequence
		WHERE current.checkpoint_sha256 <> old.checkpoint_sha256
		   OR current.checkpoint_size <> old.checkpoint_size
		   OR current.decoder_version <> old.decoder_version
		   OR (
				current.complete = 1 AND old.complete = 1
				AND current.session_count <> old.session_count
		   )`,
	).Scan(&conflicts)
	if err != nil {
		return fmt.Errorf("checking copied artifact checkpoint stages: %w", err)
	}
	if conflicts > 0 {
		return fmt.Errorf(
			"%w: copied artifact checkpoint stage changed",
			artifactdb.ErrArtifactImportConflict,
		)
	}
	oldHasStageSessions := db.OldDBHasTable(
		ctx, tx, "artifact_checkpoint_stage_sessions",
	)
	if !oldHasStageSessions {
		var stages int
		err = tx.QueryRowContext(ctx, `
			SELECT count(*) FROM old_db.artifact_checkpoint_stages`,
		).Scan(&stages)
		if err != nil {
			return fmt.Errorf(
				"checking copied artifact checkpoint stage maps: %w", err,
			)
		}
		if stages > 0 {
			return fmt.Errorf(
				"%w: copied artifact checkpoint stage map is unavailable",
				artifactdb.ErrArtifactImportConflict,
			)
		}
	}
	if oldHasStageSessions {
		err = validateArtifactCheckpointStageMerges(ctx, tx)
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO main.artifact_checkpoint_stages (
			origin, sequence, checkpoint_sha256, checkpoint_size,
			complete, session_count, pending_count,
			decoded_count, decode_offset, decoder_version
		)
		SELECT
			origin, sequence, checkpoint_sha256, checkpoint_size,
			complete, session_count, pending_count,
			decoded_count, decode_offset, decoder_version
		FROM old_db.artifact_checkpoint_stages WHERE true
		ON CONFLICT(origin, sequence) DO UPDATE SET
			complete = max(artifact_checkpoint_stages.complete, excluded.complete),
			session_count = max(
				artifact_checkpoint_stages.session_count,
				excluded.session_count
			),
			decoded_count = max(
				artifact_checkpoint_stages.decoded_count,
				excluded.decoded_count
			),
			decode_offset = max(
				artifact_checkpoint_stages.decode_offset,
				excluded.decode_offset
			)`)
	if err != nil {
		return fmt.Errorf("copying artifact checkpoint stages: %w", err)
	}
	if !oldHasStageSessions {
		return nil
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO main.artifact_checkpoint_stage_sessions (
			origin, sequence, gid, manifest_hash, attempt_generation, satisfied
		)
		SELECT
			origin, sequence, gid, manifest_hash, attempt_generation, satisfied
		FROM old_db.artifact_checkpoint_stage_sessions WHERE true
		ON CONFLICT(origin, sequence, gid) DO UPDATE SET
			attempt_generation = max(
				artifact_checkpoint_stage_sessions.attempt_generation,
				excluded.attempt_generation
			),
			satisfied = max(
				artifact_checkpoint_stage_sessions.satisfied,
				excluded.satisfied
			)`)
	if err != nil {
		return fmt.Errorf("copying artifact checkpoint stage sessions: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE main.artifact_checkpoint_stages AS stage
		SET pending_count = (
			SELECT count(*)
			FROM main.artifact_checkpoint_stage_sessions sessions
			WHERE sessions.origin = stage.origin
			  AND sessions.sequence = stage.sequence
			  AND sessions.satisfied = 0
		)
		WHERE EXISTS (
			SELECT 1
			FROM old_db.artifact_checkpoint_stages old
			WHERE old.origin = stage.origin
			  AND old.sequence = stage.sequence
		)`)
	if err != nil {
		return fmt.Errorf("recounting copied artifact checkpoint stages: %w", err)
	}
	return nil
}

func validateArtifactCheckpointStageMerges(
	ctx context.Context,
	tx *sql.Tx,
) error {
	var conflicts int
	err := tx.QueryRowContext(ctx, `
		WITH overlapping AS (
			SELECT
				old_stage.complete AS old_complete,
				current_stage.complete AS current_complete,
				old_stage.session_count AS old_session_count,
				current_stage.session_count AS current_session_count,
				old_stage.decoded_count AS old_decoded_count,
				current_stage.decoded_count AS current_decoded_count,
				old_stage.decode_offset AS old_decode_offset,
				current_stage.decode_offset AS current_decode_offset,
				EXISTS (
					SELECT gid, manifest_hash
					FROM old_db.artifact_checkpoint_stage_sessions
					WHERE origin = old_stage.origin
					  AND sequence = old_stage.sequence
					EXCEPT
					SELECT gid, manifest_hash
					FROM main.artifact_checkpoint_stage_sessions
					WHERE origin = old_stage.origin
					  AND sequence = old_stage.sequence
				) AS old_only,
				EXISTS (
					SELECT gid, manifest_hash
					FROM main.artifact_checkpoint_stage_sessions
					WHERE origin = old_stage.origin
					  AND sequence = old_stage.sequence
					EXCEPT
					SELECT gid, manifest_hash
					FROM old_db.artifact_checkpoint_stage_sessions
					WHERE origin = old_stage.origin
					  AND sequence = old_stage.sequence
				) AS current_only
			FROM old_db.artifact_checkpoint_stages old_stage
			JOIN main.artifact_checkpoint_stages current_stage
			  ON current_stage.origin = old_stage.origin
			 AND current_stage.sequence = old_stage.sequence
			 AND current_stage.checkpoint_sha256 = old_stage.checkpoint_sha256
			 AND current_stage.checkpoint_size = old_stage.checkpoint_size
		)
		SELECT count(*) FROM overlapping
		WHERE (
			old_complete = 1 AND current_complete = 1
			AND (old_only OR current_only)
		)
		OR (
			old_complete = 0 AND current_complete = 0
			AND (
				(
					old_decoded_count < current_decoded_count
					AND old_decode_offset > current_decode_offset
				)
				OR (
					old_decoded_count > current_decoded_count
					AND old_decode_offset < current_decode_offset
				)
				OR (
					old_decoded_count <= current_decoded_count
					AND old_only
				)
				OR (
					current_decoded_count <= old_decoded_count
					AND current_only
				)
			)
		)
		OR (
			old_complete = 1 AND current_complete = 0
			AND (
				current_decoded_count > old_session_count
				OR current_only
			)
		)
		OR (
			old_complete = 0 AND current_complete = 1
			AND (
				old_decoded_count > current_session_count
				OR old_only
			)
		)`,
	).Scan(&conflicts)
	if err != nil {
		return fmt.Errorf(
			"checking copied artifact checkpoint stage maps: %w", err,
		)
	}
	if conflicts > 0 {
		return fmt.Errorf(
			"%w: copied artifact checkpoint stage map changed",
			artifactdb.ErrArtifactImportConflict,
		)
	}
	return nil
}

func copyArtifactPeerHeads(ctx context.Context, tx *sql.Tx) error {
	if !db.OldDBHasTable(ctx, tx, "artifact_peer_checkpoint_heads") {
		return nil
	}
	var conflicts int
	err := tx.QueryRowContext(ctx, `
		SELECT count(*)
		FROM old_db.artifact_peer_checkpoint_heads old
		JOIN main.artifact_peer_checkpoint_heads current
		  ON current.origin = old.origin
		 AND current.sequence = old.sequence
		WHERE current.checkpoint_sha256 <> old.checkpoint_sha256
		   OR current.checkpoint_size <> old.checkpoint_size`,
	).Scan(&conflicts)
	if err != nil {
		return fmt.Errorf("checking copied artifact peer heads: %w", err)
	}
	if conflicts > 0 {
		return fmt.Errorf(
			"%w: copied artifact peer head identity changed",
			artifactdb.ErrArtifactImportConflict,
		)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO main.artifact_peer_checkpoint_heads (
			origin, sequence, checkpoint_sha256, checkpoint_size
		)
		SELECT origin, sequence, checkpoint_sha256, checkpoint_size
		FROM old_db.artifact_peer_checkpoint_heads WHERE true
		ON CONFLICT(origin) DO UPDATE SET
			sequence = excluded.sequence,
			checkpoint_sha256 = excluded.checkpoint_sha256,
			checkpoint_size = excluded.checkpoint_size
		WHERE excluded.sequence > artifact_peer_checkpoint_heads.sequence`)
	if err != nil {
		return fmt.Errorf("copying artifact peer heads: %w", err)
	}
	return nil
}

func copyArtifactCheckpointLandings(ctx context.Context, tx *sql.Tx) error {
	if !db.OldDBHasTable(ctx, tx, "artifact_checkpoint_landings") {
		return nil
	}
	var conflicts int
	err := tx.QueryRowContext(ctx, `
		SELECT count(*)
		FROM old_db.artifact_checkpoint_landings old
		JOIN main.artifact_checkpoint_landings current
		  ON current.origin = old.origin
		 AND current.sequence = old.sequence
		WHERE current.checkpoint_sha256 <> old.checkpoint_sha256
		   OR current.checkpoint_size <> old.checkpoint_size`,
	).Scan(&conflicts)
	if err != nil {
		return fmt.Errorf("checking copied artifact checkpoint landings: %w", err)
	}
	if conflicts > 0 {
		return fmt.Errorf(
			"%w: copied artifact checkpoint landing identity changed",
			artifactdb.ErrArtifactImportConflict,
		)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO main.artifact_checkpoint_landings (
			origin, sequence, checkpoint_sha256, checkpoint_size
		)
		SELECT origin, sequence, checkpoint_sha256, checkpoint_size
		FROM old_db.artifact_checkpoint_landings WHERE true
		ON CONFLICT(origin) DO UPDATE SET
			sequence = excluded.sequence,
			checkpoint_sha256 = excluded.checkpoint_sha256,
			checkpoint_size = excluded.checkpoint_size
		WHERE excluded.sequence > artifact_checkpoint_landings.sequence`)
	if err != nil {
		return fmt.Errorf("copying artifact checkpoint landings: %w", err)
	}
	return nil
}

// CopyCommitTrailersFrom preserves Git evidence before rebuild reconciliation.
func (store *Rebuild) CopyCommitTrailersFrom(ctx context.Context, sourcePath string) error {
	if store.ArchiveContent().UsageOnly() {
		return nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS old_db", sourcePath); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() { _, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE old_db") }()
	var hasTrailers bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM old_db.sqlite_master WHERE type='table' AND name='commit_trailers')`).Scan(&hasTrailers); err != nil {
		return err
	}
	if hasTrailers {
		colRows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_info('commit_trailers', 'old_db')`)
		if err != nil {
			return fmt.Errorf("inspecting commit trailers columns: %w", err)
		}
		defer colRows.Close()
		hasOrigin := false
		for colRows.Next() {
			var name string
			if err := colRows.Scan(&name); err != nil {
				return fmt.Errorf("scanning commit trailers column: %w", err)
			}
			switch name {
			case "session_id", "sha", "branch", "subject", "repository", "committed_at", "project":
			case "origin":
				hasOrigin = true
			default:
				return fmt.Errorf("copying commit trailers: unsupported column %q", name)
			}
		}
		if err := colRows.Err(); err != nil {
			return fmt.Errorf("reading commit trailers columns: %w", err)
		}
		colRows.Close()
		originExpr := "''"
		if hasOrigin {
			originExpr = "origin"
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO commit_trailers (session_id,sha,branch,subject,repository,origin,committed_at,project) SELECT session_id,sha,branch,subject,repository,`+originExpr+`,committed_at,project FROM old_db.commit_trailers WHERE length(sha) IN (40,64) AND sha NOT GLOB '*[^0-9a-f]*'`); err != nil {
			return fmt.Errorf("copying commit trailers: %w", err)
		}
	}
	return nil
}

// CopyExcludedSessionsFrom copies the excluded_sessions table
// from the source DB so permanently deleted sessions survive
// full DB rebuilds. The source must not have active connections.
func (store *Rebuild) CopyExcludedSessionsFrom(
	ctx context.Context,
	sourcePath string,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx, conn, "DETACH DATABASE old_db",
		)
	}()

	// Only copy if the source has the table (older DBs won't).
	var tableExists int
	err = conn.QueryRowContext(ctx,
		"SELECT 1 FROM old_db.sqlite_master WHERE type='table' AND name='excluded_sessions'",
	).Scan(&tableExists)
	if err != nil {
		// sql.ErrNoRows means the table doesn't exist.
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("probing excluded_sessions table: %w", err)
	}

	filePath := "NULL"
	var hasFilePath bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM pragma_table_info('excluded_sessions', 'old_db') WHERE name = 'file_path')",
	).Scan(&hasFilePath); err != nil {
		return fmt.Errorf("probing excluded_sessions columns: %w", err)
	}
	if hasFilePath {
		filePath = "file_path"
	}
	var sourceVersion int
	if err := conn.QueryRowContext(ctx, "PRAGMA old_db.user_version").Scan(&sourceVersion); err != nil {
		return fmt.Errorf("reading exclusion source version: %w", err)
	}
	sourceVersion, _ = db.DecodeUserVersion(sourceVersion)
	var hasPageScope int
	if err := conn.QueryRowContext(ctx, `SELECT count(*)
		FROM pragma_table_info('excluded_sessions', 'old_db')
		WHERE name = 'include_codex_pages'`).Scan(&hasPageScope); err != nil {
		return fmt.Errorf("reading exclusion source columns: %w", err)
	}
	scope := "0"
	if hasPageScope != 0 {
		scope = "include_codex_pages"
	}
	if sourceVersion < db.CodexRevertPageDataVersion {
		// Deleted rows no longer retain file names, so unknown page IDs cannot
		// be enumerated. Preserve the old whole-thread deletion instead.
		scope = `CASE WHEN ` + db.CodexFormatIDGlobSQL + `
			THEN 1 ELSE ` + scope + ` END`
	}
	_, err = conn.ExecContext(ctx, `
		INSERT INTO excluded_sessions (id, created_at, file_path, include_codex_pages)
		SELECT id, created_at, `+filePath+`, `+scope+` FROM old_db.excluded_sessions WHERE true
		ON CONFLICT(id) DO UPDATE SET include_codex_pages =
			MAX(excluded_sessions.include_codex_pages, excluded.include_codex_pages)`)
	if err != nil {
		return fmt.Errorf("copying excluded sessions: %w", err)
	}
	// Materialize exclusions for pages already parsed by the replacement so
	// its post-sync purge and excluded-session inventory include those IDs.
	_, err = conn.ExecContext(ctx, `
		INSERT OR IGNORE INTO excluded_sessions (id, created_at)
		SELECT page.id, thread.created_at
		FROM main.sessions page
		JOIN excluded_sessions thread
		  ON thread.id = substr(page.id, 1, length(page.id) - 37)
		WHERE thread.include_codex_pages = 1
		  AND page.agent IN (`+db.CodexFormatAgentsSQL+`)
		  AND substr(page.id, -37, 1) = '_'`)
	if err != nil {
		return fmt.Errorf("copying excluded Codex pages: %w", err)
	}
	if sourceVersion < db.CodexLegacyPageHeaderDataVersion {
		// A page deleted under its bare rollout id is now parsed under
		// <thread>_<rollout>. Exclude that page too.
		_, err = conn.ExecContext(ctx, `
			INSERT OR IGNORE INTO excluded_sessions (id, created_at)
			SELECT page.id, legacy.created_at
			FROM main.sessions page
			JOIN excluded_sessions legacy
			  ON legacy.id = substr(page.id, 1, length(page.id) - 73) || substr(page.id, -36)
			WHERE page.agent IN (`+db.CodexFormatAgentsSQL+`)
			  AND substr(page.id, -37, 1) = '_'`)
		if err != nil {
			return fmt.Errorf("copying excluded legacy Codex pages: %w", err)
		}
		if hasFilePath {
			// The page may be gone from disk, so read its new ID from the
			// file name retained with the deletion.
			if err := excludeLegacyCodexPagesByFileName(ctx, conn); err != nil {
				return err
			}
		}
	}
	return nil
}

const keepRebuiltLinkedWorktreeSQL = `NOT (
	session_project_identity_snapshots.path_exact = 1
	AND session_project_identity_snapshots.worktree_relationship = 'linked_worktree'
	AND session_project_identity_snapshots.machine = excluded.machine
	AND excluded.worktree_relationship = 'unknown'
	AND excluded.remote_resolution != 'ambiguous'
	AND excluded.normalized_remote IN ('', session_project_identity_snapshots.normalized_remote)
	AND (
		(session_project_identity_snapshots.root_path = excluded.root_path
			AND excluded.repository_path IN ('', excluded.root_path)
			AND excluded.worktree_root_path IN ('', excluded.root_path))
		OR (NOT excluded.path_exact
			AND excluded.normalized_remote = '' AND trim(excluded.git_remote) = '' AND trim(excluded.recorded_git_remote) = ''
			AND excluded.repository_path = '' AND excluded.worktree_root_path IN ('', excluded.root_path)
			AND agentsview_stored_root_within(excluded.root_path, session_project_identity_snapshots.root_path))
	)
)`

// CopySessionMetadataFrom merges user-managed data from the
// source DB into sessions that were re-synced into this DB.
// This preserves display_name, deleted_at, starred_sessions, pinned_messages,
// archive metadata, project identity observations, worktree project mappings,
// and explicit session project assignments across full DB rebuilds. Immutable
// project snapshots are restored only from source versions that recorded
// parser-source labels reliably.
func (store *Rebuild) CopySessionMetadataFrom(
	ctx context.Context,
	sourcePath string,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx, conn, "DETACH DATABASE old_db",
		)
	}()

	// All copied state must resolve old thread rows to the same page.
	sourceVersion, err := db.PrepareCodexSessionIDMap(ctx, conn, false)
	if err != nil {
		return err
	}
	defer func() { _, _ = db.ExecWithoutCancel(ctx, conn, db.DropCodexSessionIDMapSQL) }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin metadata tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Orphans may still need their archived fast-mode prices corrected.
	if db.OldDBHasTable(ctx, tx, "stats") {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.stats(key, value)
			SELECT key, value FROM old_db.stats WHERE key = ?`, db.ClaudeFastStatsKey); err != nil {
			return fmt.Errorf("copying Claude fast pricing state: %w", err)
		}
	}

	// Copy user-managed metadata from the quiesced old DB. User-owned
	// deleted_at is copied for all rows. Legacy source_missing deletion state
	// must not re-hide a row that the fresh sync revived after its source
	// reappeared. display_name is overlaid ONLY for
	// user-owned rows: the fresh DB already holds re-parsed session_name
	// values, so agent-owned and cleared rows must keep the fresh value.
	// Probe columns first so older source DBs don't abort.
	hasDisplayName := db.OldDBHasColumn(ctx, tx, "sessions", "display_name")
	hasDeletedAt := db.OldDBHasColumn(ctx, tx, "sessions", "deleted_at")
	hasDeletionCause := db.OldDBHasColumn(ctx, tx, "sessions", "deletion_cause")
	trashScopeCopy := ""
	if db.OldDBHasColumn(ctx, tx, "sessions", "trash_includes_codex_pages") {
		trashScopeCopy = ", trash_includes_codex_pages = old_s.trash_includes_codex_pages"
	}

	if hasDeletedAt && hasDeletionCause {
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions
			SET deleted_at = CASE
					WHEN old_s.deletion_cause = '`+db.LegacyDeletionCauseSourceMissing+`'
					THEN main.sessions.deleted_at
					ELSE old_s.deleted_at
				END,
				deletion_cause = CASE
					WHEN old_s.deletion_cause = '`+db.LegacyDeletionCauseSourceMissing+`'
					THEN main.sessions.deletion_cause
					ELSE old_s.deletion_cause
				END`+trashScopeCopy+`
			FROM old_db.sessions old_s
			WHERE main.sessions.id = old_s.id`); err != nil {
			return fmt.Errorf("copying deletion state: %w", err)
		}
	} else if hasDeletedAt {
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions
			SET deleted_at = old_s.deleted_at`+trashScopeCopy+`
			FROM old_db.sessions old_s
			WHERE main.sessions.id = old_s.id`); err != nil {
			return fmt.Errorf("copying deleted_at: %w", err)
		}
	}

	if hasDeletedAt && sourceVersion < db.CodexRevertPageDataVersion {
		// Deleting a thread before pages had separate IDs also hid its pages.
		// Later rebuilds must keep deletion scoped to the selected file.
		trashFilter := "old_s.deleted_at IS NOT NULL"
		if hasDeletionCause {
			trashFilter += " AND (old_s.deletion_cause IS NULL OR old_s.deletion_cause <> '" +
				db.LegacyDeletionCauseSourceMissing + "')"
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions AS page
			SET deleted_at = old_s.deleted_at
			FROM old_db.sessions old_s
			WHERE old_s.id = substr(page.id, 1, length(page.id) - 37)
			  AND page.agent IN (`+db.CodexFormatAgentsSQL+`)
			  AND substr(page.id, -37, 1) = '_'
			  AND `+trashFilter); err != nil {
			return fmt.Errorf("copying Codex revert page trash: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions SET trash_includes_codex_pages = 1
			FROM old_db.sessions old_s
			WHERE main.sessions.id = old_s.id
			  AND old_s.agent IN (`+db.CodexFormatAgentsSQL+`)
			  AND `+trashFilter); err != nil {
			return fmt.Errorf("retaining legacy Codex trash scope: %w", err)
		}
	}

	// Copy user-set display_name (renames via RenameSession) from the old DB.
	// In the two-field design display_name is always user-owned, so any
	// non-NULL value is a user rename worth preserving. Usage-only archives
	// store no titles at all, so the overlay is skipped there.
	// session_name is repopulated by re-parse and does not need copying.
	//
	// Note: the name_source discriminator column (which would have distinguished
	// user renames from parser-owned titles) was introduced and removed in the
	// same PR as the two-field split and was never present in any released build.
	// Any non-NULL display_name in an upgrading database therefore came from
	// RenameSession (user action) or a pre-feature import — the latter being
	// acceptable to treat as a user rename since there is no lossless heuristic
	// to separate them without name_source.
	if hasDisplayName && !store.UsageOnlyStorage() {
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions
			SET display_name = old_s.display_name
			FROM old_db.sessions old_s
			WHERE main.sessions.id = old_s.id
			  AND old_s.display_name IS NOT NULL`); err != nil {
			return fmt.Errorf("copying user display_name: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions
			SET display_name = old_s.display_name
			FROM old_db.sessions old_s
			JOIN _codex_page_metadata mapped ON mapped.source_id = old_s.id
			WHERE main.sessions.id = mapped.target_id
			  AND old_s.display_name IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = old_s.id)`); err != nil {
			return fmt.Errorf("copying Codex page display_name: %w", err)
		}
	}

	// Copy starred sessions (table may not exist in older DBs).
	if db.OldDBHasTable(ctx, tx, "starred_sessions") {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.starred_sessions
				(session_id, created_at)
			SELECT session_id, created_at
			FROM old_db.starred_sessions
			WHERE session_id IN (
				SELECT id FROM main.sessions
			)`); err != nil {
			return fmt.Errorf("copying starred sessions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.starred_sessions (session_id, created_at)
			SELECT mapped.target_id, old_star.created_at
			FROM old_db.starred_sessions old_star
			JOIN _codex_page_metadata mapped ON mapped.source_id = old_star.session_id
			WHERE NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = old_star.session_id)`); err != nil {
			return fmt.Errorf("copying Codex page stars: %w", err)
		}
	}

	// Labels and launcher-supplied parents are user-owned and may name a
	// session that has not synced yet, so every row is kept.
	if db.OldDBHasTable(ctx, tx, "session_labels") {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.session_labels
				(session_id, label, created_at)
			SELECT COALESCE(`+retiredCodexTargetSQL("session_id")+`, session_id), label, created_at
			FROM old_db.session_labels`); err != nil {
			return fmt.Errorf("copying session labels: %w", err)
		}
	}
	// CopySyncStateFrom copied the raw archive's parser bindings verbatim, so a
	// retired page still binds its bare rollout parser id. Rebind it to the
	// canonical page, or the next archive reparse would find the page under a
	// new parser id and reject it as a different source.
	if db.OldDBHasTable(ctx, tx, "raw_archive_sessions") {
		if _, err := tx.ExecContext(ctx, `
			UPDATE OR IGNORE main.raw_archive_sessions
			SET parser_id = substr(parser_id, 1, instr(parser_id, ':')) ||
					substr(`+retiredCodexTargetSQL("session_id")+`, -73),
				session_id = `+retiredCodexTargetSQL("session_id")+`
			WHERE `+retiredCodexTargetSQL("session_id")+` IS NOT NULL`); err != nil {
			return fmt.Errorf("rebinding raw archive Codex pages: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "session_external_parents") {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.session_external_parents (
				session_id, parent_session_id, created_at, updated_at
			)
			SELECT COALESCE(`+retiredCodexTargetSQL("ep.session_id")+`, ep.session_id),
				COALESCE(`+retiredCodexTargetSQL("ep.parent_session_id")+`, ep.parent_session_id),
				ep.created_at, ep.updated_at
			FROM old_db.session_external_parents ep
			WHERE true
			ON CONFLICT(session_id) DO UPDATE SET
				parent_session_id = excluded.parent_session_id,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at`); err != nil {
			return fmt.Errorf("copying session parents: %w", err)
		}
		if _, err := db.ApplySessionExternalParents(ctx, tx); err != nil {
			return err
		}
	}
	// A reparsed worker whose spawner is gone has no spawn edge left to link
	// it, so it keeps the spawn record and subagent role the old archive held.
	if db.OldDBHasColumn(ctx, tx, "sessions", "spawn_linked") {
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions
			SET spawn_linked = 1,
				relationship_type = IIF(COALESCE(relationship_type, '') = ''
					AND COALESCE(parent_session_id, '') = ''
					AND parser_relationship_type = 'subagent', 'subagent', relationship_type)
			WHERE spawn_linked = 0
			  AND id IN (SELECT id FROM old_db.sessions WHERE spawn_linked = 1)`); err != nil {
			return fmt.Errorf("copying session spawn records: %w", err)
		}
	}

	if err := mergeRebuiltReconciliationMetadataTx(ctx, tx); err != nil {
		return err
	}

	if err := store.copyRebuiltPinsTx(ctx, tx, sourcePath); err != nil {
		return err
	}

	if db.OldDBHasTable(ctx, tx, "cursor_usage_events") {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM main.cursor_usage_events`); err != nil {
			return fmt.Errorf("clearing cursor usage events: %w", err)
		}
		agentColumn := "'cursor'"
		if db.OldDBHasColumn(ctx, tx, "cursor_usage_events", "agent") {
			agentColumn = "agent"
		}
		accountID, polledAt := "''", "''"
		if db.OldDBHasColumn(ctx, tx, "cursor_usage_events", "account_user_id") {
			accountID, polledAt = "account_user_id", "account_polled_at"
		}
		conversationID := "''"
		if db.OldDBHasColumn(ctx, tx, "cursor_usage_events", "conversation_id") {
			conversationID = "conversation_id"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.cursor_usage_events (
				agent,
				occurred_at, model, kind,
				input_tokens, output_tokens,
				cache_write_tokens, cache_read_tokens,
				charged_microdollars, cursor_token_fee_microdollars,
				user_id, user_email, is_headless, dedup_key, account_user_id, account_polled_at, conversation_id
			)
			SELECT `+agentColumn+`,
				occurred_at, model, kind,
				input_tokens, output_tokens,
				cache_write_tokens, cache_read_tokens,
				charged_microdollars, cursor_token_fee_microdollars,
				user_id, user_email, is_headless, dedup_key, `+accountID+`, `+polledAt+`, `+conversationID+`
			FROM old_db.cursor_usage_events
			ORDER BY occurred_at, id`); err != nil {
			return fmt.Errorf("copying cursor usage events: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "cursor_account_polls") {
		if _, err := tx.ExecContext(ctx, `DELETE FROM main.cursor_account_polls; INSERT INTO main.cursor_account_polls SELECT account_user_id, hour_start, polled_at FROM old_db.cursor_account_polls`); err != nil {
			return fmt.Errorf("copying Cursor account polls: %w", err)
		}
	}

	// database_id identifies the new physical generation and is never
	// copied: every mirror push keys its incremental cursors to it, so the
	// first push after a resync (PostgreSQL and ClickHouse alike)
	// republishes everything and drops rows missing locally. That also
	// makes journal continuity across the swap worthless, which is why the
	// publication-revision counters are not copied either — the fresh
	// database's own trigger-maintained counters stand, and the fresh
	// journal rows they stamp are only ever consumed relative to them. Remote
	// import data versions also identify the physical database generation; a
	// remote contributor must establish them again in the replacement.
	if db.OldDBHasTable(ctx, tx, "archive_metadata") {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.archive_metadata (key, value, created_at, updated_at)
			SELECT key, value, created_at, updated_at
			FROM old_db.archive_metadata
			WHERE key NOT IN (
				'database_id',
				'project_identity_publication_revision',
				'session_deletion_publication_revision',
				'usage_change_revision',
				'analytics_change_revision',
				'usage_pricing_revision',
				'conversation_publication_revision',
				'conversation_pruned_revision',
				'conversation_prune_mark',
				'conversation_churn_scan',
				'conversation_usage_revision',
				'conversation_tool_revision',
				'worktree_mapping_publication_revision'
			)
			AND key NOT GLOB 'remote_import_data_version:*'
			AND key NOT GLOB 'usage_turn_aliases:*'
			AND key NOT GLOB 'usage_turn_digests:*'
			AND key NOT GLOB 'gptme_ts_evidence:*'
			AND key NOT GLOB 'live_estimate_prov:*'
			ON CONFLICT(key) DO UPDATE SET
				value = excluded.value,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at`); err != nil {
			return fmt.Errorf("copying archive metadata: %w", err)
		}
		version, _, err := db.ReadUserVersion(ctx, tx)
		if err != nil {
			return err
		}
		if err := db.WriteUserVersion(ctx, tx, version); err != nil {
			return fmt.Errorf("preserving archive-only version: %w", err)
		}
	}

	// The session_deletion_changes and usage_session_changes journals start
	// over with their own counters. Consumers rebuild after a resync changes
	// database_id, so they don't need journal continuity across the swap.

	if db.OldDBHasTable(ctx, tx, "project_identity_observations") {
		identityColumn := func(name, fallback string) string {
			if db.OldDBHasColumn(ctx, tx, "project_identity_observations", name) {
				return name
			}
			return fallback
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.project_identity_observations (
				source_archive_id, source_archive_salt,
				project, machine, root_path, git_remote, git_remote_name,
				repository_path, worktree_name, worktree_root_path,
				worktree_relationship, checkout_state, git_branch,
				remote_resolution, remote_candidate_count, observed_at,
				normalized_remote, key_source, key
			)
			SELECT `+identityColumn("source_archive_id", "''")+`,
				`+identityColumn("source_archive_salt", "''")+`,
				project, machine, root_path, git_remote, git_remote_name,
				`+identityColumn("repository_path", "''")+`,
				worktree_name, worktree_root_path,
				`+identityColumn("worktree_relationship", "'unknown'")+`,
				`+identityColumn("checkout_state", "'unknown'")+`,
				`+identityColumn("git_branch", "''")+`,
				`+identityColumn("remote_resolution", "'unknown'")+`,
				`+identityColumn("remote_candidate_count", "0")+`, observed_at,
				normalized_remote, key_source, key
			FROM old_db.project_identity_observations
			WHERE true
			ON CONFLICT(project, machine, root_path, git_remote) DO NOTHING`); err != nil {
			return fmt.Errorf("copying project identity observations: %w", err)
		}
		if err := db.ScrubProjectIdentityGitRemoteCredentialsTx(ctx, tx); err != nil {
			return err
		}
	}

	if sourceVersion >= projectIdentitySourceSnapshotDataVersion &&
		db.OldDBHasTable(ctx, tx, "session_project_identity_snapshots") {
		pathExact := "0"
		if db.OldDBHasColumn(ctx, tx, "session_project_identity_snapshots", "path_exact") {
			pathExact = "path_exact"
		}
		recordedRemote := "''"
		if db.OldDBHasColumn(ctx, tx, "session_project_identity_snapshots", "recorded_git_remote") {
			recordedRemote = "recorded_git_remote"
		}
		// An old thread row may contain a page's parser-source evidence.
		// Move that evidence with the page instead of replacing the head's.
		// Retain recovered source evidence when the old identity was unusable.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.session_project_identity_snapshots (
				session_id, project, machine, root_path, git_remote,
				git_remote_name, recorded_git_remote, repository_path, worktree_name,
				worktree_root_path, worktree_relationship, checkout_state,
				git_branch, remote_resolution, remote_candidate_count,
				observed_at, normalized_remote, key_source, key, path_exact
			)
			SELECT COALESCE(mapped.target_id, snapshot.session_id),
				project, machine, root_path, git_remote,
				git_remote_name, `+recordedRemote+`, repository_path, worktree_name,
				worktree_root_path, worktree_relationship, checkout_state,
				git_branch, remote_resolution, remote_candidate_count,
				observed_at, normalized_remote, key_source, key, `+pathExact+`
			FROM old_db.session_project_identity_snapshots snapshot
			LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = snapshot.session_id
			WHERE COALESCE(mapped.target_id, snapshot.session_id) IN (SELECT id FROM main.sessions)
			ON CONFLICT(session_id) DO UPDATE SET
				project = excluded.project,
				machine = excluded.machine,
				root_path = excluded.root_path,
				git_remote = excluded.git_remote,
				git_remote_name = excluded.git_remote_name,
				recorded_git_remote = COALESCE(NULLIF(excluded.recorded_git_remote, ''),
					session_project_identity_snapshots.recorded_git_remote),
				repository_path = excluded.repository_path,
				worktree_name = excluded.worktree_name,
				worktree_root_path = excluded.worktree_root_path,
				worktree_relationship = excluded.worktree_relationship,
				checkout_state = CASE
					WHEN excluded.checkout_state IN ('', 'unknown')
						AND session_project_identity_snapshots.checkout_state NOT IN ('', 'unknown')
					THEN session_project_identity_snapshots.checkout_state
					ELSE excluded.checkout_state END,
				git_branch = CASE
					WHEN excluded.checkout_state IN ('', 'unknown')
						AND session_project_identity_snapshots.checkout_state NOT IN ('', 'unknown')
					THEN session_project_identity_snapshots.git_branch
					ELSE excluded.git_branch END,
				remote_resolution = excluded.remote_resolution,
				remote_candidate_count = excluded.remote_candidate_count,
					observed_at = excluded.observed_at,
					normalized_remote = excluded.normalized_remote,
					key_source = excluded.key_source,
					key = excluded.key,
					-- A rebuilt row the source verified keeps that proof when the
					-- archived row holds the same root.
					path_exact = CASE
						WHEN session_project_identity_snapshots.path_exact = 1
							AND session_project_identity_snapshots.machine = excluded.machine
							AND session_project_identity_snapshots.root_path = excluded.root_path
							AND session_project_identity_snapshots.repository_path = excluded.repository_path
							AND excluded.worktree_root_path IN ('', session_project_identity_snapshots.worktree_root_path)
						THEN 1 ELSE excluded.path_exact END
			WHERE `+keepRebuiltLinkedWorktreeSQL+` AND NOT (
				-- Reparsing a synced session already took over its archived checkout.
				instr(session_project_identity_snapshots.session_id, '~') > 0
				AND session_project_identity_snapshots.worktree_relationship IN ('main_worktree', 'linked_worktree')
			) AND NOT (
				session_project_identity_snapshots.recorded_git_remote != ''
				AND (excluded.remote_resolution = 'ambiguous' OR trim(excluded.git_remote) = '')
			) AND NOT (
				-- A source URL supersedes checkout evidence when the old path is unverified or the new one is verified.
				(session_project_identity_snapshots.path_exact = 1 OR NOT excluded.path_exact)
				AND session_project_identity_snapshots.recorded_git_remote != ''
				AND (excluded.recorded_git_remote = '' OR excluded.recorded_git_remote = session_project_identity_snapshots.recorded_git_remote)
			) AND NOT (
				-- Preserve a freshly discovered live checkout remote on the
				-- same checkout when the repository was renamed or gained a
				-- remote since the old snapshot was written.
				trim(excluded.recorded_git_remote) = ''
				AND trim(session_project_identity_snapshots.git_remote_name) != ''
				AND session_project_identity_snapshots.remote_resolution = 'resolved'
				AND trim(session_project_identity_snapshots.git_remote) != ''
				AND excluded.remote_resolution = 'resolved'
				AND excluded.normalized_remote != session_project_identity_snapshots.normalized_remote
				AND NOT (session_project_identity_snapshots.path_exact = 1
					AND session_project_identity_snapshots.worktree_relationship = 'linked_worktree'
					AND excluded.worktree_relationship = 'unknown'
					AND excluded.root_path = session_project_identity_snapshots.root_path)
				AND excluded.machine = session_project_identity_snapshots.machine
				AND (
					(trim(excluded.root_path) != '' AND excluded.root_path = session_project_identity_snapshots.root_path)
					OR (trim(excluded.repository_path) != '' AND excluded.repository_path = session_project_identity_snapshots.repository_path)
					OR (
						trim(excluded.root_path) != '' AND trim(session_project_identity_snapshots.root_path) != ''
						AND substr(replace(rtrim(session_project_identity_snapshots.root_path, '/\'), '\', '/'), 1, length(replace(rtrim(excluded.root_path, '/\'), '\', '/')) + 1)
							= replace(rtrim(excluded.root_path, '/\'), '\', '/') || '/'
						AND EXISTS (
							SELECT 1 FROM main.sessions s
							WHERE s.id = session_project_identity_snapshots.session_id
							  AND (
								replace(rtrim(s.cwd, '/\'), '\', '/') = replace(rtrim(session_project_identity_snapshots.root_path, '/\'), '\', '/')
								OR substr(replace(rtrim(s.cwd, '/\'), '\', '/'), 1, length(replace(rtrim(session_project_identity_snapshots.root_path, '/\'), '\', '/')) + 1)
									= replace(rtrim(session_project_identity_snapshots.root_path, '/\'), '\', '/') || '/'
							  )
						)
					)
				)
			) AND NOT (`+sourceRootKeepsArchivedCwdSQL+`) AND NOT (
				-- An old placeholder with no identity key and no recorded root
				-- carries no historical evidence, so it never replaces a
				-- publishable identity the rebuild just recorded.
				trim(excluded.key_source) = '' AND trim(excluded.worktree_root_path) = ''
				AND trim(excluded.root_path) = ''
				AND (trim(session_project_identity_snapshots.key_source) != ''
					OR trim(session_project_identity_snapshots.worktree_root_path) != '')
			)`); err != nil {
			return fmt.Errorf("copying session project identity snapshots: %w", err)
		}
		if err := reconcileRebuiltGitBranchesTx(ctx, tx); err != nil {
			return err
		}
	}

	// Session assignments are user-owned metadata. Restore them only for
	// sessions that survived the rebuild, then reapply the effective project
	// selected by the user instead of the parser-derived label. A legacy page
	// inherits the assignment when no original rollout survives; an empty
	// trash-scope thread row does not count as an original rollout.
	type copiedProjectChange struct {
		sessionID       string
		previousProject string
		freshProject    string
		assignedProject sql.NullString
	}
	var projectChanges []copiedProjectChange
	if db.OldDBHasTable(ctx, tx, "session_project_assignments") {
		inheritedExpr := "0"
		if db.OldDBHasColumn(ctx, tx, "session_project_assignments", "inherited") {
			inheritedExpr = "assignment.inherited"
		}
		originalProjectExpr := "assignment.project"
		if db.OldDBHasColumn(ctx, tx, "session_project_assignments", "original_project") {
			originalProjectExpr = "assignment.original_project"
		} else if db.OldDBHasTable(ctx, tx, "session_project_identity_snapshots") {
			originalProjectExpr = `COALESCE(NULLIF((
				SELECT snapshot.project
				FROM old_db.session_project_identity_snapshots snapshot
				WHERE snapshot.session_id = assignment.session_id
			), ''), assignment.project)`
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.session_project_assignments
				(session_id, project, original_project, inherited, created_at, updated_at)
			SELECT COALESCE(mapped.target_id, assignment.session_id),
				assignment.project, `+originalProjectExpr+`, `+inheritedExpr+`, assignment.created_at, assignment.updated_at
			FROM old_db.session_project_assignments assignment
			LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = assignment.session_id
				AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = assignment.session_id AND file_path IS NOT NULL)
			WHERE COALESCE(mapped.target_id, assignment.session_id) IN (SELECT id FROM main.sessions)
			ON CONFLICT(session_id) DO UPDATE SET
				project = excluded.project,
				original_project = excluded.original_project,
				inherited = excluded.inherited,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at`); err != nil {
			return fmt.Errorf("copying session project assignments: %w", err)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT current.id, previous.project, current.project,
				assignment.project
			FROM old_db.sessions previous
			LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = previous.id
				AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id = previous.id AND file_path IS NOT NULL)
			JOIN main.sessions current ON current.id = COALESCE(mapped.target_id, previous.id)
			LEFT JOIN main.session_project_assignments assignment
				ON assignment.session_id = current.id
			WHERE previous.project != current.project
				OR assignment.project IS NOT NULL
			ORDER BY current.id`)
		if err != nil {
			return fmt.Errorf("listing reparsed session project changes: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var change copiedProjectChange
			if err := rows.Scan(
				&change.sessionID,
				&change.previousProject,
				&change.freshProject,
				&change.assignedProject,
			); err != nil {
				rows.Close()
				return fmt.Errorf("scanning reparsed session project change: %w", err)
			}
			projectChanges = append(projectChanges, change)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterating reparsed session project changes: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("closing reparsed session project changes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.sessions
			SET project = assignment.project
			FROM main.session_project_assignments assignment
			WHERE main.sessions.id = assignment.session_id`); err != nil {
			return fmt.Errorf("applying copied session project assignments: %w", err)
		}
	}

	if db.OldDBHasTable(ctx, tx, "sessions") && len(projectChanges) == 0 {
		rows, err := tx.QueryContext(ctx, `
			SELECT current.id, previous.project, current.project
			FROM main.sessions current
			JOIN old_db.sessions previous ON previous.id = current.id
			WHERE previous.project != current.project
			ORDER BY current.id`)
		if err != nil {
			return fmt.Errorf("listing reparsed session project changes: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var change copiedProjectChange
			if err := rows.Scan(
				&change.sessionID,
				&change.previousProject,
				&change.freshProject,
			); err != nil {
				rows.Close()
				return fmt.Errorf("scanning reparsed session project change: %w", err)
			}
			projectChanges = append(projectChanges, change)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterating reparsed session project changes: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("closing reparsed session project changes: %w", err)
		}
	}
	for _, change := range projectChanges {
		projects := []string{change.previousProject, change.freshProject}
		if change.assignedProject.Valid {
			projects = append(projects, change.assignedProject.String)
		}
		if err := db.ReconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, change.sessionID, projects,
		); err != nil {
			return fmt.Errorf(
				"reconciling reparsed session project change %s: %w",
				change.sessionID, err,
			)
		}
	}

	// Reconcile fallbacks after restoring snapshots and effective projects.
	// An unavailable session can still support an ambiguous observation.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM main.project_identity_observations
		WHERE git_remote = ''
		  AND EXISTS (
			SELECT 1 FROM main.project_identity_observations remote
			WHERE remote.project = main.project_identity_observations.project
			  AND remote.machine = main.project_identity_observations.machine
			  AND remote.root_path = main.project_identity_observations.root_path
			  AND remote.git_remote != ''
		  )
		  AND (remote_resolution != 'ambiguous' OR NOT EXISTS (
			SELECT 1 FROM main.session_project_identity_snapshots snap
			JOIN main.sessions s ON s.id = snap.session_id
			WHERE snap.machine = main.project_identity_observations.machine
			  AND snap.root_path = main.project_identity_observations.root_path
			  AND snap.git_remote = '' AND snap.remote_resolution = 'ambiguous'
			  AND s.project = main.project_identity_observations.project
		  ))`); err != nil {
		return fmt.Errorf("removing stale project identity root fallbacks: %w", err)
	}
	if sourceVersion >= projectIdentitySourceSnapshotDataVersion &&
		db.OldDBHasTable(ctx, tx, "session_project_identity_snapshots") {
		// A removed checkout can change the discovered root to a nested cwd.
		// Match recovered evidence by session, then rebuild the old key from
		// surviving snapshots under their current project assignments.
		oldRecordedRemote := "''"
		if db.OldDBHasColumn(ctx, tx, "session_project_identity_snapshots", "recorded_git_remote") {
			oldRecordedRemote = "old.recorded_git_remote"
		}
		oldPathExact := "0"
		if db.OldDBHasColumn(ctx, tx, "session_project_identity_snapshots", "path_exact") {
			oldPathExact = "old.path_exact"
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT project, machine, root_path, git_remote
			FROM main.project_identity_observations
			WHERE EXISTS (
				SELECT 1 FROM old_db.session_project_identity_snapshots old
				JOIN old_db.sessions previous ON previous.id = old.session_id
				LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = old.session_id
				JOIN main.session_project_identity_snapshots fresh
				  ON fresh.session_id = COALESCE(mapped.target_id, old.session_id)
				WHERE old.machine = main.project_identity_observations.machine
				  AND old.root_path = main.project_identity_observations.root_path
				  AND old.git_remote = main.project_identity_observations.git_remote
				  AND main.project_identity_observations.project IN (old.project, previous.project)
				  AND fresh.recorded_git_remote != '' AND fresh.remote_resolution = 'resolved'
				  AND fresh.git_remote != ''
				  AND (old.git_remote = '' OR ((fresh.path_exact = 1 OR NOT `+oldPathExact+`) AND fresh.git_remote != old.git_remote
					AND (`+oldRecordedRemote+` = '' OR `+oldRecordedRemote+` = fresh.recorded_git_remote)))
			  )`)
		if err != nil {
			return fmt.Errorf("listing recovered project identity roots: %w", err)
		}
		defer rows.Close()
		type oldIdentity struct{ project, machine, root, remote string }
		var roots []oldIdentity
		for rows.Next() {
			var root oldIdentity
			if err := rows.Scan(&root.project, &root.machine, &root.root, &root.remote); err != nil {
				rows.Close()
				return fmt.Errorf("scanning recovered project identity root: %w", err)
			}
			roots = append(roots, root)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterating recovered project identity roots: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("closing recovered project identity roots: %w", err)
		}
		for _, root := range roots {
			if err := db.ReconcileProjectIdentityAggregateKeyExec(
				ctx, tx, root.machine, root.root, root.remote, []string{root.project},
			); err != nil {
				return fmt.Errorf("reconciling recovered project identity root: %w", err)
			}
		}
	}

	// Old naming decisions win over provisional choices made while reparsing.
	// Discard new provisional choices too: the complete source snapshots can
	// now supply established checkout aliases regardless of parse order.
	if _, err := tx.ExecContext(ctx, `DELETE FROM main.repository_project_names`); err != nil {
		return fmt.Errorf("resetting provisional repository project names: %w", err)
	}
	if db.OldDBHasTable(ctx, tx, "repository_project_names") {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.repository_project_names (normalized_remote, project, reason)
			SELECT normalized_remote, project, reason FROM old_db.repository_project_names`); err != nil {
			return fmt.Errorf("copying repository project names: %w", err)
		}
	}

	// Copy persistent worktree project mappings. Omit id so
	// primary-key values from old_db cannot shadow existing
	// destination rows. ResyncAll may pre-copy mappings into
	// the temp DB before parsing, so the final metadata copy
	// reconciles the table to the quiesced source state.
	if db.OldDBHasTable(ctx, tx, "worktree_project_mappings") {
		layoutSelect := "'" + db.WorktreeMappingLayoutExplicit + "'"
		if db.OldDBHasColumn(ctx, tx, "worktree_project_mappings", "layout") {
			layoutSelect = "layout"
		}
		patternSelect := "''"
		if db.OldDBHasColumn(ctx, tx, "worktree_project_mappings", "pattern") {
			patternSelect = "pattern"
		}
		originalProjectSelect := "''"
		if db.OldDBHasColumn(ctx, tx, "worktree_project_mappings", "original_project") {
			originalProjectSelect = "original_project"
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM main.worktree_project_mappings
			WHERE NOT EXISTS (
				SELECT 1
				FROM old_db.worktree_project_mappings old_m
				WHERE old_m.machine = main.worktree_project_mappings.machine
				  AND replace(old_m.path_prefix, char(92), '/') =
					main.worktree_project_mappings.path_prefix
			)`); err != nil {
			return fmt.Errorf("reconciling worktree project mappings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.worktree_project_mappings
				(machine, path_prefix, layout, project, pattern, original_project,
				 enabled, created_at, updated_at)
			SELECT machine, replace(path_prefix, char(92), '/'),
				`+layoutSelect+`, project, `+patternSelect+`,
				`+originalProjectSelect+`, enabled, created_at, updated_at
			FROM old_db.worktree_project_mappings
			WHERE true
			ON CONFLICT(machine, path_prefix) DO UPDATE SET
				layout = excluded.layout,
				project = excluded.project,
				pattern = excluded.pattern,
				original_project = CASE
					WHEN worktree_project_mappings.original_project = ''
						THEN excluded.original_project
					ELSE worktree_project_mappings.original_project
				END,
				enabled = excluded.enabled,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at`); err != nil {
			return fmt.Errorf("copying worktree project mappings: %w", err)
		}
	}

	if store.UsageOnlyStorage() {
		// Pin notes are free text, which a usage archive does not store.
		if _, err := tx.ExecContext(ctx,
			"UPDATE main.pinned_messages SET note = NULL",
		); err != nil {
			return fmt.Errorf("clearing copied pin notes: %w", err)
		}
	}
	if err := db.RestoreBranchPushLinksTx(ctx, tx); err != nil {
		return err
	}
	if err := projectdb.CopyRepositoryTouchEvidence(ctx, tx, store.UsageOnlyStorage()); err != nil {
		return fmt.Errorf("copying repository touches: %w", err)
	}
	if sourceVersion >= projectIdentitySourceSnapshotDataVersion &&
		db.OldDBHasTable(ctx, tx, "session_project_identity_snapshots") {
		if err := reconcileRebuiltCheckoutRemotesTx(ctx, tx); err != nil {
			return err
		}
	}
	if err := db.RemapReplacedCopyProvenanceTx(ctx, tx); err != nil {
		return err
	}
	if _, err := store.ReconcileAllActiveReplacedFamiliesTx(ctx, tx); err != nil {
		return err
	}
	if err := db.PruneAllOrphanedReconciliationMetadataTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// reconcileRebuiltCheckoutRemotesTx aligns restored non-source-recorded
// snapshots, touches, and aggregates with freshly discovered live checkout
// remotes when a repository was renamed between archives.
func reconcileRebuiltCheckoutRemotesTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT fresh.session_id, fresh.project, fresh.machine, fresh.root_path, fresh.repository_path,
			fresh.git_remote, fresh.git_remote_name, fresh.normalized_remote,
			fresh.key_source, fresh.key, fresh.observed_at,
			old.project, s.project, old.root_path, old.repository_path, old.git_remote, old.normalized_remote
		FROM old_db.session_project_identity_snapshots old
		LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = old.session_id
		JOIN main.session_project_identity_snapshots fresh
		  ON fresh.session_id = COALESCE(mapped.target_id, old.session_id)
		JOIN main.sessions s ON s.id = fresh.session_id
		WHERE old.remote_resolution = 'resolved' AND fresh.git_remote != ''
		  AND fresh.git_remote_name != '' AND fresh.recorded_git_remote = ''
		  AND fresh.normalized_remote != '' AND fresh.normalized_remote != old.normalized_remote`)
	if err != nil {
		return fmt.Errorf("listing rebuilt checkout remote updates: %w", err)
	}
	defer rows.Close()

	type rebuiltUpdate struct {
		obs                                                                     export.ProjectIdentityObservation
		oldProject, sessionProject, oldRoot, oldRepoPath, oldRemote, oldNormRem string
	}
	var updates []rebuiltUpdate
	for rows.Next() {
		var u rebuiltUpdate
		var obsAt string
		if err := rows.Scan(
			&u.obs.SessionID, &u.obs.Project, &u.obs.Machine, &u.obs.RootPath, &u.obs.RepositoryPath,
			&u.obs.GitRemote, &u.obs.GitRemoteName, &u.obs.NormalizedRemote,
			&u.obs.KeySource, &u.obs.Key, &obsAt,
			&u.oldProject, &u.sessionProject, &u.oldRoot, &u.oldRepoPath, &u.oldRemote, &u.oldNormRem,
		); err != nil {
			return fmt.Errorf("scanning rebuilt checkout remote update: %w", err)
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, obsAt); parseErr == nil {
			u.obs.ObservedAt = t
		}
		u.obs.RemoteResolution = export.ProjectResolutionResolved
		updates = append(updates, u)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating rebuilt checkout remote updates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing rebuilt checkout remote updates: %w", err)
	}
	type rebuiltSiblingKey struct {
		machine, root, repo, oldRemote string
	}
	reconciledSiblings := make(map[rebuiltSiblingKey]bool)
	for _, u := range updates {
		exactCheckout := (u.oldRoot != "" && u.oldRoot == u.obs.RootPath) ||
			(u.oldRepoPath != "" && u.oldRepoPath == u.obs.RepositoryPath)
		if exactCheckout {
			key := rebuiltSiblingKey{u.obs.Machine, u.obs.RootPath, u.obs.RepositoryPath, u.oldNormRem}
			if !reconciledSiblings[key] {
				reconciledSiblings[key] = true
				if err := db.ReconcileSiblingCheckoutSnapshotsTx(
					ctx, tx, u.obs, u.obs.Machine, u.obs.RootPath, u.obs.RepositoryPath, u.oldNormRem,
				); err != nil {
					return fmt.Errorf("reconciling rebuilt sibling checkout snapshots: %w", err)
				}
			}
		}
		if err := db.ReconcileProjectIdentityAggregateKeyExec(
			ctx, tx, u.obs.Machine, u.oldRoot, u.oldRemote, []string{u.oldProject, u.sessionProject},
		); err != nil {
			return fmt.Errorf("reconciling superseded project identity remote: %w", err)
		}
	}
	return nil
}

// orphanSessionCols returns the comma-separated column list for
// copying sessions from old_db, including display_name and
// deletion state only when the source schema has it.
func orphanSessionCols(ctx context.Context, tx *sql.Tx) string {
	cols := []string{
		"id", "project", "machine", "agent", "first_message",
	}
	if db.OldDBHasColumn(ctx, tx, "sessions", "display_name") {
		cols = append(cols, "display_name")
	}
	if db.OldDBHasColumn(ctx, tx, "sessions", "session_name") {
		cols = append(cols, "session_name")
	}
	// name_source was removed from the schema; do not copy it.
	cols = append(cols,
		"started_at", "ended_at", "message_count",
		"user_message_count", "file_path", "file_size",
		"file_mtime", "file_hash", "parent_session_id",
		"relationship_type",
	)
	if db.OldDBHasColumn(ctx, tx, "sessions", "parser_parent_session_id") {
		cols = append(cols, "parser_parent_session_id")
	}
	for _, c := range []string{"parser_relationship_type", "relationship_inferred", "spawn_linked"} {
		if db.OldDBHasColumn(ctx, tx, "sessions", c) {
			cols = append(cols, c)
		}
	}
	for _, c := range []string{"agent_label", "entrypoint", "session_kind"} {
		if db.OldDBHasColumn(ctx, tx, "sessions", c) {
			cols = append(cols, c)
		}
	}
	if db.OldDBHasColumn(ctx, tx, "sessions", "deleted_at") {
		cols = append(cols, "deleted_at")
	}
	if db.OldDBHasColumn(ctx, tx, "sessions", "trash_includes_codex_pages") {
		cols = append(cols, "trash_includes_codex_pages")
	}

	if db.OldDBHasColumn(ctx, tx, "sessions", "deletion_cause") {
		cols = append(cols, "deletion_cause")
	}
	if db.OldDBHasColumn(ctx, tx, "sessions", "source_missing_at") {
		cols = append(cols, "source_missing_at")
	}
	cols = append(cols, "created_at")
	for _, c := range []string{
		"total_output_tokens", "peak_context_tokens",
		"has_total_output_tokens", "has_peak_context_tokens",
		"is_automated",
		"tool_failure_signal_count", "tool_retry_count",
		"edit_churn_count", "consecutive_failure_max",
		"outcome", "outcome_confidence",
		"ended_with_role", "final_failure_streak",
		"signals_pending_since", "compaction_count",
		"mid_task_compaction_count",
		"context_pressure_max", "health_score",
		"health_grade", "has_tool_calls",
		"has_context_data", "data_version",
		"quality_signal_version", "short_prompt_count",
		"unstructured_start",
		"missing_success_criteria_count",
		"missing_verification_count",
		"duplicate_prompt_count", "no_code_context_count",
		"runaway_tool_loop_count",
		"cwd", "start_cwd", "git_branch", "pr_links", "structured_pr_links", "source_session_id",
		"forked_from_session_id",
		"source_version", "group_key", "transcript_fidelity", "parser_malformed_lines",
		"is_truncated", "last_write_incremental", "grok_legacy_turns",
		"termination_status", "transcript_revision",
		"secret_leak_count", "secrets_rules_version",
		"friction_count", "friction_rules_version", "friction_hash",
	} {
		if db.OldDBHasColumn(ctx, tx, "sessions", c) {
			cols = append(cols, c)
		}
	}
	return strings.Join(cols, ", ")
}

// reconcileTranscriptRevisionsTx preserves read-progress identity across a
// full resync. Reparsed sessions start with fresh local counters, so matching
// transcript rows inherit the old counter and changed rows advance it once.
// The comparison covers the same persisted transcript identity used by the
// incremental message-diff path, including usage and provider dedup identities.
// Session metadata and parser-only source bookkeeping remain excluded.
func reconcileTranscriptRevisionsTx(
	ctx context.Context, tx *sql.Tx,
) error {
	if !db.OldDBHasColumn(ctx, tx, "sessions", "transcript_revision") {
		return nil
	}
	for table, columns := range map[string][]string{
		"messages": {
			"thinking_text", "is_system", "model",
			"token_usage", "claude_message_id", "claude_request_id",
			"source_uuid",
			"context_tokens", "output_tokens",
			"has_context_tokens", "has_output_tokens",
			"source_subtype", "prompt_source", "is_compact_boundary",
		},
		"tool_calls": {
			"call_index", "result_content", "file_path",
		},
		"tool_result_events": {
			"call_index", "event_index",
		},
	} {
		if !db.OldDBHasTable(ctx, tx, table) {
			return nil
		}
		for _, column := range columns {
			if !db.OldDBHasColumn(ctx, tx, table, column) {
				return nil
			}
		}
	}
	oldSkills := "direct_skills"
	if !db.OldDBHasColumn(ctx, tx, "messages", "direct_skills") {
		oldSkills = "''"
	}
	oldReasoningEffort := "reasoning_effort"
	if !db.OldDBHasColumn(ctx, tx, "messages", "reasoning_effort") {
		oldReasoningEffort = "''"
	}

	_, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE main.sessions AS current
		SET transcript_revision = (
			SELECT CASE WHEN
				NOT EXISTS (
					SELECT ordinal, role, content, thinking_text, timestamp,
						 has_thinking, has_tool_use, is_system, model, reasoning_effort, token_usage,
						claude_message_id, claude_request_id, source_uuid,
						context_tokens, output_tokens, has_context_tokens,
						has_output_tokens, source_subtype, prompt_source,
						is_compact_boundary, direct_skills
					FROM main.messages WHERE session_id = current.id
					EXCEPT
					SELECT ordinal, role, content, thinking_text, timestamp,
						 has_thinking, has_tool_use, is_system, model, %s, token_usage,
						claude_message_id, claude_request_id, source_uuid,
						context_tokens, output_tokens, has_context_tokens,
						has_output_tokens, source_subtype, prompt_source,
						is_compact_boundary, %s
					FROM old_db.messages WHERE session_id = current.id
				)
				AND NOT EXISTS (
					SELECT ordinal, role, content, thinking_text, timestamp,
						 has_thinking, has_tool_use, is_system, model, %s, token_usage,
						claude_message_id, claude_request_id, source_uuid,
						context_tokens, output_tokens, has_context_tokens,
						has_output_tokens, source_subtype, prompt_source,
						is_compact_boundary, %s
					FROM old_db.messages WHERE session_id = current.id
					EXCEPT
					SELECT ordinal, role, content, thinking_text, timestamp,
						 has_thinking, has_tool_use, is_system, model, reasoning_effort, token_usage,
						claude_message_id, claude_request_id, source_uuid,
						context_tokens, output_tokens, has_context_tokens,
						has_output_tokens, source_subtype, prompt_source,
						is_compact_boundary, direct_skills
					FROM main.messages WHERE session_id = current.id
				)
				AND NOT EXISTS (
					SELECT m.ordinal, tc.call_index, tc.tool_name, tc.category,
						tc.tool_use_id, tc.input_json, tc.skill_name,
						tc.result_content, tc.subagent_session_id, tc.file_path
					FROM main.tool_calls tc
					JOIN main.messages m ON m.id = tc.message_id
					WHERE tc.session_id = current.id
					EXCEPT
					SELECT m.ordinal, tc.call_index, tc.tool_name, tc.category,
						tc.tool_use_id, tc.input_json, tc.skill_name,
						tc.result_content, tc.subagent_session_id, tc.file_path
					FROM old_db.tool_calls tc
					JOIN old_db.messages m ON m.id = tc.message_id
					WHERE tc.session_id = current.id
				)
				AND NOT EXISTS (
					SELECT m.ordinal, tc.call_index, tc.tool_name, tc.category,
						tc.tool_use_id, tc.input_json, tc.skill_name,
						tc.result_content, tc.subagent_session_id, tc.file_path
					FROM old_db.tool_calls tc
					JOIN old_db.messages m ON m.id = tc.message_id
					WHERE tc.session_id = current.id
					EXCEPT
					SELECT m.ordinal, tc.call_index, tc.tool_name, tc.category,
						tc.tool_use_id, tc.input_json, tc.skill_name,
						tc.result_content, tc.subagent_session_id, tc.file_path
					FROM main.tool_calls tc
					JOIN main.messages m ON m.id = tc.message_id
					WHERE tc.session_id = current.id
				)
				AND NOT EXISTS (
					SELECT tool_call_message_ordinal, call_index, tool_use_id,
						agent_id, subagent_session_id, source, status, content,
						timestamp, event_index
					FROM main.tool_result_events WHERE session_id = current.id
					EXCEPT
					SELECT tool_call_message_ordinal, call_index, tool_use_id,
						agent_id, subagent_session_id, source, status, content,
						timestamp, event_index
					FROM old_db.tool_result_events WHERE session_id = current.id
				)
				AND NOT EXISTS (
					SELECT tool_call_message_ordinal, call_index, tool_use_id,
						agent_id, subagent_session_id, source, status, content,
						timestamp, event_index
					FROM old_db.tool_result_events WHERE session_id = current.id
					EXCEPT
					SELECT tool_call_message_ordinal, call_index, tool_use_id,
						agent_id, subagent_session_id, source, status, content,
						timestamp, event_index
					FROM main.tool_result_events WHERE session_id = current.id
				)
			THEN old.transcript_revision
			ELSE CAST(old.transcript_revision AS INTEGER) + 1
			END
			FROM old_db.sessions AS old
			WHERE old.id = current.id
		)
		WHERE EXISTS (
			SELECT 1 FROM old_db.sessions AS old WHERE old.id = current.id
		)`, oldReasoningEffort, oldSkills, oldReasoningEffort, oldSkills))
	return err
}

func copySessionDataForIDs(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	// Copy session rows. Build column list dynamically so
	// older source DBs missing display_name/deleted_at don't
	// abort the migration.
	orphanCols := orphanSessionCols(ctx, tx)

	if _, err := tx.ExecContext(ctx,
		"INSERT OR IGNORE INTO sessions ("+orphanCols+") "+
			"SELECT copied.id, "+strings.TrimPrefix(orphanCols, "id, ")+" FROM old_db.sessions old_s "+
			"JOIN "+tempIDsTable+" copied ON copied.source_id = old_s.id",
	); err != nil {
		return fmt.Errorf("copying sessions: %w", err)
	}
	if db.OldDBHasTable(ctx, tx, "branch_pushes") {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO branch_pushes(session_id,repo,branch,call_at,pr_links,attempted_at)
SELECT copied.id,p.repo,p.branch,p.call_at,p.pr_links,p.attempted_at
FROM old_db.branch_pushes p JOIN `+tempIDsTable+` copied ON copied.source_id=p.session_id`); err != nil {
			return fmt.Errorf("copying branch pushes: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "archive_session_provenance") {
		if err := copyAttachedArchiveStateTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.archive_session_provenance
   (session_id,archive_id,device_id,root_id,source_key,manifest_id,native_session_id)
   SELECT copied.id,p.archive_id,p.device_id,p.root_id,p.source_key,p.manifest_id,p.native_session_id
   FROM old_db.archive_session_provenance p JOIN `+tempIDsTable+` copied ON copied.source_id=p.session_id`); err != nil {
			return err
		}
	}
	if db.OldDBHasTable(ctx, tx, "session_external_parents") {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.session_external_parents (
				session_id, parent_session_id, created_at, updated_at
			)
			SELECT copied.id, COALESCE(`+retiredCodexTargetSQL("ep.parent_session_id")+`, ep.parent_session_id),
				ep.created_at, ep.updated_at
			FROM old_db.session_external_parents ep
			JOIN `+tempIDsTable+` copied ON copied.source_id = ep.session_id`); err != nil {
			return fmt.Errorf("copying retained session parents: %w", err)
		}
	}

	if db.OldDBHasTable(ctx, tx, "codex_fork_state") {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO codex_fork_state (session_id, state_json)
 SELECT copied.id, state.state_json FROM old_db.codex_fork_state state
 JOIN `+tempIDsTable+` copied ON copied.source_id = state.session_id`); err != nil {
			return fmt.Errorf("copying Codex fork provenance: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "codex_cloud_accounts") {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO codex_cloud_accounts (session_id, account_key)
 SELECT copied.id, account.account_key FROM old_db.codex_cloud_accounts account
 JOIN `+tempIDsTable+` copied ON copied.source_id = account.session_id`); err != nil {
			return fmt.Errorf("copying Codex cloud accounts: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "claude_subagent_sources") {
		if _, err := tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO claude_subagent_sources (session_id, file_path) "+
				"SELECT session_id, file_path FROM old_db.claude_subagent_sources "+
				"WHERE session_id IN (SELECT id FROM "+tempIDsTable+")",
		); err != nil {
			return fmt.Errorf("copying Claude subagent sources: %w", err)
		}
	}

	// A retained page has no file to supply its base link. Its filename still
	// identifies the thread. User renames stay on a surviving original head.
	// A page that retired its source ID has no head under that ID; it is
	// linked below.
	if _, err := tx.ExecContext(ctx, `UPDATE main.sessions
		SET parent_session_id = copied.source_id,
			parser_parent_session_id = copied.source_id,
			relationship_type = 'continuation',
			display_name = CASE WHEN EXISTS (
				SELECT 1 FROM main.sessions head WHERE head.id = copied.source_id
			) THEN NULL ELSE display_name END
		FROM `+tempIDsTable+` copied
		WHERE sessions.id = copied.id AND copied.id != copied.source_id
		  AND NOT EXISTS (
			SELECT 1 FROM _codex_session_ids r
			WHERE r.retired = 1 AND r.source_id = copied.source_id
		  )`); err != nil {
		return fmt.Errorf("linking archived Codex pages: %w", err)
	}
	// Copied rows keep the parents they had. Any that named a retired source
	// ID now name its canonical page.
	if _, err := tx.ExecContext(ctx, `UPDATE main.sessions
		SET parent_session_id = COALESCE(`+retiredCodexTargetSQL("sessions.parent_session_id")+`, parent_session_id),
			parser_parent_session_id = COALESCE(`+retiredCodexTargetSQL("sessions.parser_parent_session_id")+`, parser_parent_session_id)
		WHERE id IN (SELECT id FROM `+tempIDsTable+`)
		  AND (`+retiredCodexTargetSQL("sessions.parent_session_id")+` IS NOT NULL
		    OR `+retiredCodexTargetSQL("sessions.parser_parent_session_id")+` IS NOT NULL)`); err != nil {
		return fmt.Errorf("remapping retired Codex parents: %w", err)
	}
	// A retired page continues its thread, whatever parent the old parser
	// derived from its header (a reverted subagent thread named its launcher).
	// A parent with no parser parent behind it is a launcher override and
	// stays. The thread ID is the page ID without its trailing _<rollout>. The link does
	// not wait for the thread row: trashed pages copy before the parse, and a
	// page whose source file is gone is never parsed again to set it.
	if _, err := tx.ExecContext(ctx, `UPDATE main.sessions
		SET parent_session_id = substr(sessions.id, 1, length(sessions.id) - 37),
			parser_parent_session_id = substr(sessions.id, 1, length(sessions.id) - 37),
			relationship_type = 'continuation'
		FROM `+tempIDsTable+` copied
		JOIN _codex_session_ids r ON r.retired = 1 AND r.source_id = copied.source_id
		WHERE sessions.id = copied.id AND copied.id != copied.source_id
		  AND (COALESCE(sessions.parser_parent_session_id, '') != ''
		    OR COALESCE(sessions.parent_session_id, '') = '')`); err != nil {
		return fmt.Errorf("linking retired Codex pages: %w", err)
	}
	// Friction titles name the session and depend on its parent, so every
	// session restored under a new ID starts stale. Backfill reviews it under
	// that identity; its old findings were not copied.
	if _, err := tx.ExecContext(ctx, `UPDATE main.sessions
		SET friction_count = 0, friction_rules_version = '', friction_hash = ''
		WHERE id IN (SELECT id FROM `+tempIDsTable+` WHERE id != source_id)`); err != nil {
		return fmt.Errorf("marking remapped Codex friction stale: %w", err)
	}

	// Copy messages. Omit id to let auto-increment assign
	// new IDs (old IDs may collide with freshly synced
	// messages). Probe is_system so older source DBs that
	// lack the column don't abort the migration.
	var msgCols strings.Builder
	msgCols.WriteString("session_id, ordinal, role, content, " +
		"timestamp, has_thinking, has_tool_use, " +
		"content_length")
	if db.OldDBHasColumn(ctx, tx, "messages", "is_system") {
		msgCols.WriteString(", is_system")
	}
	for _, c := range []string{
		"model", "reasoning_effort", "token_usage", "context_tokens",
		"output_tokens", "provider_id", "has_context_tokens",
		"has_output_tokens",
		"claude_message_id", "claude_request_id",
		"source_type", "source_subtype", "prompt_source", "direct_skills",
		"source_uuid", "source_parent_uuid",
		"is_sidechain", "is_compact_boundary",
		"thinking_text", "dialogue_text", "dialogue_is_content",
	} {
		if db.OldDBHasColumn(ctx, tx, "messages", c) {
			msgCols.WriteString(", " + c)
		}
	}
	insertCols := msgCols.String()
	selectCols := strings.TrimPrefix(insertCols, "session_id, ")
	// Compute the stored usage counters from the copied JSON, so a source
	// archive from before those columns copies the same values a write stores.
	if db.OldDBHasColumn(ctx, tx, "messages", "token_usage") {
		insertCols += ", usage_output_tokens, usage_web_search_requests"
		selectCols += ", agentsview_usage_output_tokens(token_usage)" +
			", agentsview_usage_web_search_requests(token_usage)"
	}
	// Restrict the source scan as well as mapping IDs. The join alone scans
	// the whole archive even when only one session is missing.
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO messages ("+insertCols+") "+
			"SELECT copied.id, "+selectCols+" FROM old_db.messages old_m "+
			"JOIN "+tempIDsTable+" copied ON copied.source_id = old_m.session_id "+
			"WHERE old_m.session_id IN (SELECT source_id FROM "+tempIDsTable+")",
	); err != nil {
		return fmt.Errorf("copying messages: %w", err)
	}
	sessionID := "(SELECT id FROM " + tempIDsTable + " WHERE source_id = session_id)"
	if err := conversationdb.CopyConversationRowsTx(ctx, tx, "session_id IN (SELECT source_id FROM "+tempIDsTable+")", sessionID); err != nil {
		return fmt.Errorf("copying conversation messages: %w", err)
	}

	if db.OldDBHasTable(ctx, tx, "usage_events") {
		usageEventCols := "session_id, message_ordinal, source, model"
		usageEventSelect := sessionID + ", message_ordinal, source, model"
		if db.OldDBHasColumn(ctx, tx, "usage_events", "provider_id") {
			usageEventCols += ", provider_id"
			usageEventSelect += ", provider_id"
		}
		usageEventCols += `,
				input_tokens, output_tokens,
				cache_creation_input_tokens, cache_read_input_tokens,
				reasoning_tokens, cost_microdollars, cost_status, cost_source,
				occurred_at, dedup_key, occurred_at_us`
		// Derive occurred_at_us from the text rather than copy it, so rows
		// from an archive that predates the column get one too.
		usageEventSelect += `,
				input_tokens, output_tokens,
				cache_creation_input_tokens, cache_read_input_tokens,
				reasoning_tokens, cost_microdollars, cost_status, cost_source,
				occurred_at, dedup_key,
				CASE WHEN typeof(occurred_at) = 'text'
					THEN agentsview_timestamp_unix_micro(occurred_at) END`
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_events (`+usageEventCols+`)
			SELECT `+usageEventSelect+`
			FROM old_db.usage_events
			WHERE session_id IN (
				SELECT source_id FROM `+tempIDsTable+`
			)`,
		); err != nil {
			return fmt.Errorf("copying usage_events: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "session_plan_usage") {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_plan_usage (session_id, `+db.SessionPlanUsageColumns+`)
			SELECT session_id, `+db.SessionPlanUsageColumns+`
			FROM old_db.session_plan_usage
			WHERE session_id IN (
				SELECT id FROM `+tempIDsTable+`
			)`,
		); err != nil {
			return fmt.Errorf("copying session_plan_usage: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "session_usage_totals") {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_usage_totals (session_id, `+db.SessionUsageTotalColumns+`)
			SELECT session_id, `+db.SessionUsageTotalColumns+`
			FROM old_db.session_usage_totals
			WHERE session_id IN (
				SELECT id FROM `+tempIDsTable+`
			)`,
		); err != nil {
			return fmt.Errorf("copying session_usage_totals: %w", err)
		}
	}

	// Copy tool_calls. Map old message_id to new
	// message_id via the (session_id, ordinal) natural key.
	toolCallCols := []string{
		"message_id", "session_id", "tool_name", "category",
		"tool_use_id", "input_json", "skill_name",
		"result_content_length",
	}
	toolCallSelect := []string{
		"new_m.id", "new_m.session_id", "otc.tool_name",
		"otc.category", "otc.tool_use_id", "otc.input_json",
		"otc.skill_name", "otc.result_content_length",
	}
	if db.OldDBHasColumn(ctx, tx, "tool_calls", "result_content") {
		toolCallCols = append(toolCallCols, "result_content")
		toolCallSelect = append(toolCallSelect, "otc.result_content")
	}
	toolCallCols = append(toolCallCols, "subagent_session_id")
	toolCallSelect = append(toolCallSelect, "otc.subagent_session_id")
	if db.OldDBHasColumn(ctx, tx, "tool_calls", "file_path") {
		toolCallCols = append(toolCallCols, "file_path")
		toolCallSelect = append(toolCallSelect, "otc.file_path")
	} else {
		toolCallCols = append(toolCallCols, "file_path")
		toolCallSelect = append(toolCallSelect, "NULL")
	}
	// A rebuild can run before the old archive's call_index backfill.
	// Match its zero-based insertion order within each message.
	callIndex := `(SELECT COUNT(*) FROM old_db.tool_calls earlier
		WHERE earlier.message_id = otc.message_id AND earlier.id < otc.id)`
	if db.OldDBHasColumn(ctx, tx, "tool_calls", "call_index") {
		callIndex = "COALESCE(otc.call_index, " + callIndex + ")"
	}
	toolCallCols = append(toolCallCols, "call_index")
	toolCallSelect = append(toolCallSelect, callIndex)
	for _, column := range []string{"observed_outcome", "observed_repeat", "sequence_ending", "repository_touches", "payload_stripped"} {
		toolCallCols = append(toolCallCols, column)
		if db.OldDBHasColumn(ctx, tx, "tool_calls", column) {
			toolCallSelect = append(toolCallSelect, "otc."+column)
		} else {
			toolCallSelect = append(toolCallSelect, "NULL")
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tool_calls
			(`+strings.Join(toolCallCols, ", ")+`)
		SELECT
			`+strings.Join(toolCallSelect, ", ")+`
		FROM old_db.tool_calls otc
		JOIN old_db.messages old_m
			ON old_m.id = otc.message_id
		JOIN `+tempIDsTable+` copied ON copied.source_id = old_m.session_id
		JOIN main.messages new_m
			ON new_m.session_id = copied.id
			AND new_m.ordinal = old_m.ordinal
		WHERE otc.session_id IN (
			SELECT source_id FROM `+tempIDsTable+`
		)
		ORDER BY otc.id`,
	); err != nil {
		return fmt.Errorf("copying tool_calls: %w", err)
	}

	if db.OldDBHasTable(ctx, tx, "tool_result_events") {
		var metadataColumns []string
		for _, column := range []string{"raw_content_digest", "summary_participates"} {
			if db.OldDBHasColumn(ctx, tx, "tool_result_events", column) {
				metadataColumns = append(metadataColumns, column)
			}
		}
		metadata := ""
		if len(metadataColumns) > 0 {
			metadata = ", " + strings.Join(metadataColumns, ", ")
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tool_result_events
				(session_id, tool_call_message_ordinal,
				 call_index, tool_use_id, agent_id,
				 subagent_session_id, source, status,
				 content, content_length, timestamp,
				 event_index`+metadata+`)
			SELECT
				`+sessionID+`, tool_call_message_ordinal,
				call_index, tool_use_id, agent_id,
				subagent_session_id, source, status,
				content, content_length, timestamp,
				event_index`+metadata+`
			FROM old_db.tool_result_events
			WHERE session_id IN (
				SELECT source_id FROM `+tempIDsTable+`
			)`,
		); err != nil {
			return fmt.Errorf(
				"copying tool_result_events: %w", err,
			)
		}
	}

	if db.OldDBHasTable(ctx, tx, "secret_findings") {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO secret_findings
				(session_id, rule_name, confidence, location_kind,
				 message_ordinal, call_index, event_index,
				 match_start, match_end, match_index,
				 redacted_match, rules_version, created_at)
			SELECT
				`+sessionID+`, rule_name, confidence, location_kind,
				message_ordinal, call_index, event_index,
				match_start, match_end, match_index,
				redacted_match, rules_version, created_at
			FROM old_db.secret_findings
			WHERE session_id IN (
				SELECT source_id FROM `+tempIDsTable+`
			)`,
		); err != nil {
			return fmt.Errorf("copying secret_findings: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "friction_findings") {
		groupKey := "NULL"
		if db.OldDBHasColumn(ctx, tx, "friction_findings", "error_group_key") {
			groupKey = "error_group_key"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO friction_findings
				(session_id, kind, detector, message_ordinal, call_index,
				 tool_name, label, text, evidence, title, fingerprint,
				 occurred_at, seq, rules_version, created_at, error_group_key)
			SELECT
				session_id, kind, detector, message_ordinal, call_index,
				tool_name, label, text, evidence, title, fingerprint,
				occurred_at, seq, rules_version, created_at, `+groupKey+`
			FROM old_db.friction_findings
			WHERE session_id IN (
				SELECT source_id FROM `+tempIDsTable+` WHERE id = source_id
			)`,
		); err != nil {
			return fmt.Errorf("copying friction_findings: %w", err)
		}
	}

	if err := copyPinnedMessagesForIDs(ctx, tx, tempIDsTable); err != nil {
		return err
	}
	return deriveCopiedPushLinks(ctx, tx, tempIDsTable)
}

func deriveCopiedPushLinks(ctx context.Context, tx *sql.Tx, tempIDsTable string) error {
	ids, err := db.SessionIDsTx(ctx, tx, `id IN (SELECT id FROM `+tempIDsTable+`) AND id IN (SELECT session_id FROM tool_calls WHERE category='Bash' AND input_json LIKE '%git%' AND input_json LIKE '%push%')`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := db.RefreshSessionCommitLinksTx(db.ContextTransaction{Ctx: ctx, Tx: tx}, id); err != nil {
			return fmt.Errorf("deriving copied push links: %w", err)
		}
	}
	return nil
}

// removeGeneratedIdentitySnapshotsWithoutSource removes placeholder snapshots
// created by the session-insert trigger for the current copy batch. Sources
// predating parser-source snapshots cannot provide trustworthy replacements,
// so every generated snapshot in that batch is removed. Newer sources retain
// placeholders only when CopySessionMetadataFrom will overlay real evidence.
// The temporary ID table and both snapshot primary keys keep the work
// proportional to copied rows rather than total archive size.
func removeGeneratedIdentitySnapshotsWithoutSource(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
	sourceVersion int,
) error {
	missingSourceSnapshot := "true"
	if sourceVersion >= projectIdentitySourceSnapshotDataVersion &&
		db.OldDBHasTable(ctx, tx, "session_project_identity_snapshots") {
		missingSourceSnapshot = `NOT EXISTS (
			SELECT 1 FROM old_db.session_project_identity_snapshots old_snapshot
			WHERE old_snapshot.session_id =
				session_project_identity_snapshots.session_id
		)`
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM main.session_project_identity_snapshots
		WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)
		  AND `+missingSourceSnapshot); err != nil {
		return fmt.Errorf("removing generated identity snapshots: %w", err)
	}
	// Mapped orphans have no same-ID snapshot in the source. Preserve their
	// archived evidence after removing the insert trigger's placeholder.
	if sourceVersion >= projectIdentitySourceSnapshotDataVersion &&
		db.OldDBHasTable(ctx, tx, "session_project_identity_snapshots") {
		pathExact := "0"
		if db.OldDBHasColumn(ctx, tx, "session_project_identity_snapshots", "path_exact") {
			pathExact = "old_snapshot.path_exact"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.session_project_identity_snapshots (
				session_id, project, machine, root_path, git_remote,
				git_remote_name, repository_path, worktree_name,
				worktree_root_path, worktree_relationship, checkout_state,
				git_branch, remote_resolution, remote_candidate_count,
				observed_at, normalized_remote, key_source, key, path_exact
			)
			SELECT copied.id, project, machine, root_path, git_remote,
				git_remote_name, repository_path, worktree_name,
				worktree_root_path, worktree_relationship, checkout_state,
				git_branch, remote_resolution, remote_candidate_count,
				observed_at, normalized_remote, key_source, key, `+pathExact+`
			FROM old_db.session_project_identity_snapshots old_snapshot
			JOIN `+tempIDsTable+` copied ON copied.source_id = old_snapshot.session_id
			WHERE copied.id != copied.source_id`); err != nil {
			return fmt.Errorf("preserving mapped orphan project snapshots: %w", err)
		}
	}

	return nil
}

// SanitizedSourceDataVersion is the first data version at which write
// paths into an archive sanitize message content, tool result content,
// and tool result events: DataVersion 58 forced a full resync that
// re-ingested live sessions through SanitizeUTF8 and ran the copy-time
// sanitize pass over preserved orphans, and later writers sanitize at
// ingest. Copying from a source at or above this version skips those
// row-by-row passes, which otherwise dominate resync time on large
// archives.
//
// sanitizedInputSourceDataVersion is the same watermark for
// tool_calls.input_json, which ingest did not sanitize until
// DataVersion 59. Sources between the two versions only pay the
// single-column input pass.
//
// Bump the relevant constant to the then-current DataVersion if
// SanitizeUTF8 ever gains rules that must apply to already-stored
// rows.
const (
	sanitizedInputSourceDataVersion = 59
)

// projectIdentitySourceSnapshotDataVersion is the first archive version whose
// full reparse rebuilt immutable snapshots with the parser-source project
// rather than a worktree mapping target. Older snapshots must not cross a
// full-resync copy.
const projectIdentitySourceSnapshotDataVersion = 77

func sanitizeCopiedSessionContent(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
	sourceVersion int,
) error {
	// Each pass runs only when the source predates the version at
	// which ingest started sanitizing that field, so a v58 source
	// upgrading to v59 pays only the single-column input pass.
	if sourceVersion < sanitizedInputSourceDataVersion {
		if err := sanitizeCopiedToolCallInputs(ctx, tx, tempIDsTable); err != nil {
			return err
		}
	}
	if sourceVersion >= db.SanitizedSourceDataVersion {
		return nil
	}
	if err := sanitizeCopiedMessageContent(ctx, tx, tempIDsTable); err != nil {
		return err
	}
	if err := sanitizeCopiedToolCallResults(ctx, tx, tempIDsTable); err != nil {
		return err
	}
	return sanitizeCopiedToolResultEvents(ctx, tx, tempIDsTable)
}

type copiedTextUpdate struct {
	id      int64
	content string
	length  int
}

func sanitizeCopiedMessageContent(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, content, content_length
		 FROM main.messages
		 WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)`,
	)
	if err != nil {
		return fmt.Errorf("querying copied messages: %w", err)
	}
	defer rows.Close()

	var updates []copiedTextUpdate
	for rows.Next() {
		var row copiedTextUpdate
		var storedLength int
		if err := rows.Scan(&row.id, &row.content, &storedLength); err != nil {
			return fmt.Errorf("scanning copied message: %w", err)
		}
		sanitized := db.SanitizeUTF8(row.content)
		if sanitized == row.content {
			continue
		}
		row.length = sanitizedCopiedTextLength(
			row.content, sanitized, storedLength,
		)
		row.content = sanitized
		updates = append(updates, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating copied messages: %w", err)
	}
	for _, row := range updates {
		if _, err := tx.ExecContext(ctx,
			`UPDATE main.messages
			 SET content = ?, content_length = ?
			 WHERE id = ?`,
			row.content, row.length, row.id,
		); err != nil {
			return fmt.Errorf("updating copied message %d: %w", row.id, err)
		}
	}
	return nil
}

type copiedNullableTextUpdate struct {
	id      int64
	content any
	length  any
}

func sanitizeCopiedToolCallInputs(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, input_json
		 FROM main.tool_calls
		 WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)
		   AND input_json IS NOT NULL`,
	)
	if err != nil {
		return fmt.Errorf("querying copied tool call inputs: %w", err)
	}
	defer rows.Close()

	var updates []copiedNullableTextUpdate
	for rows.Next() {
		var row copiedNullableTextUpdate
		var content sql.NullString
		if err := rows.Scan(&row.id, &content); err != nil {
			return fmt.Errorf("scanning copied tool call input: %w", err)
		}
		if !content.Valid {
			continue
		}
		sanitized := db.SanitizeUTF8(content.String)
		if sanitized == content.String {
			continue
		}
		if sanitized == "" {
			row.content = nil
		} else {
			row.content = sanitized
		}
		updates = append(updates, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating copied tool call inputs: %w", err)
	}
	for _, row := range updates {
		if _, err := tx.ExecContext(ctx,
			`UPDATE main.tool_calls
			 SET input_json = ?
			 WHERE id = ?`,
			row.content, row.id,
		); err != nil {
			return fmt.Errorf("updating copied tool call input %d: %w", row.id, err)
		}
	}
	return nil
}

func sanitizeCopiedToolCallResults(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, result_content, result_content_length
		 FROM main.tool_calls
		 WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)
		   AND result_content IS NOT NULL`,
	)
	if err != nil {
		return fmt.Errorf("querying copied tool calls: %w", err)
	}
	defer rows.Close()

	var updates []copiedNullableTextUpdate
	for rows.Next() {
		var id int64
		var content sql.NullString
		var storedLength sql.NullInt64
		if err := rows.Scan(&id, &content, &storedLength); err != nil {
			return fmt.Errorf("scanning copied tool call: %w", err)
		}
		if !content.Valid {
			continue
		}
		sanitized := db.SanitizeUTF8(content.String)
		if sanitized == content.String {
			continue
		}
		update := copiedNullableTextUpdate{id: id}
		if sanitized == "" {
			update.content = nil
		} else {
			update.content = sanitized
		}
		update.length = sanitizedCopiedNullableTextLength(
			content.String, sanitized, storedLength,
		)
		updates = append(updates, update)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating copied tool calls: %w", err)
	}
	for _, row := range updates {
		if _, err := tx.ExecContext(ctx,
			`UPDATE main.tool_calls
			 SET result_content = ?, result_content_length = ?
			 WHERE id = ?`,
			row.content, row.length, row.id,
		); err != nil {
			return fmt.Errorf("updating copied tool call %d: %w", row.id, err)
		}
	}
	return nil
}

func sanitizeCopiedToolResultEvents(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, content, content_length
		 FROM main.tool_result_events
		 WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)`,
	)
	if err != nil {
		return fmt.Errorf("querying copied tool result events: %w", err)
	}
	defer rows.Close()

	var updates []copiedTextUpdate
	for rows.Next() {
		var row copiedTextUpdate
		var storedLength int
		if err := rows.Scan(&row.id, &row.content, &storedLength); err != nil {
			return fmt.Errorf("scanning copied tool result event: %w", err)
		}
		sanitized := db.SanitizeUTF8(row.content)
		if sanitized == row.content {
			continue
		}
		row.length = sanitizedCopiedTextLength(
			row.content, sanitized, storedLength,
		)
		row.content = sanitized
		updates = append(updates, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating copied tool result events: %w", err)
	}
	for _, row := range updates {
		if _, err := tx.ExecContext(ctx,
			`UPDATE main.tool_result_events
			 SET content = ?, content_length = ?
			 WHERE id = ?`,
			row.content, row.length, row.id,
		); err != nil {
			return fmt.Errorf(
				"updating copied tool result event %d: %w",
				row.id, err,
			)
		}
	}
	return nil
}

func sanitizedCopiedTextLength(
	original, sanitized string,
	storedLength int,
) int {
	removed := len(original) - len(sanitized)
	if removed > 0 {
		db.SubtractRemovedBytes(&storedLength, removed)
	}
	return storedLength
}

func sanitizedCopiedNullableTextLength(
	original, sanitized string,
	storedLength sql.NullInt64,
) any {
	if !storedLength.Valid {
		return nil
	}
	length := int(storedLength.Int64)
	removed := len(original) - len(sanitized)
	if removed > 0 {
		db.SubtractRemovedBytes(&length, removed)
	}
	return int64(length)
}

// copyRebuiltPinsTx carries saved pins from old_db onto the rebuilt messages.
//
// Copy pinned messages (table may not exist in older DBs).
// Auto-increment message IDs differ between DBs, so old
// message_id must be re-resolved against the fresh rows.
// Prefer the source_uuid natural key: a re-parse can insert or
// drop rows (e.g. the v88 IDE-envelope split), shifting ordinals
// so that the old (session_id, ordinal) key lands on an unrelated
// row. The uuid must be unique on BOTH sides: a duplicate in the
// old DB means the uuid does not identify which message the pin
// was on, so transferring it to a lone same-uuid survivor could
// misattach a pin whose real target was removed by the re-parse.
// Duplicated uuids fall back to the pin's occurrence rank inside
// its (uuid, role, content) group, requiring the group to keep its
// size on both sides: rank follows the pinned occurrence across
// ordinal shifts, while a changed group size means the rank no
// longer identifies an occurrence. Legacy pins whose source row
// has no source_uuid fall back the same way over the visible
// (role, content) group. A nonempty uuid with no safe
// match means the pinned message is gone: the pin is dropped rather
// than silently attached to whatever now occupies its ordinal.
func (store *Rebuild) copyRebuiltPinsTx(ctx context.Context, tx *sql.Tx, sourcePath string) error {
	if !db.OldDBHasTable(ctx, tx, "pinned_messages") {
		return nil
	}
	hasSourceUUID := db.OldDBHasColumn(
		ctx, tx, "messages", "source_uuid",
	)
	if hasSourceUUID {
		usageTurnGlob := db.UsageTurnIdentityPrefix + "%"
		// Visit saved pins before their source messages. With populated
		// archive statistics, SQLite can otherwise check UUID uniqueness
		// for every unpinned message, even when there are no pins.
		// Exclude generated usage-turn identities so usage-only -> full
		// rebuilds always enforce non-empty content checks in
		// copyUnmatchedPolicyAndUnchangedPinsTx.
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.pinned_messages
				(session_id, message_id, ordinal, note, created_at)
			SELECT
				new_m.session_id, new_m.id, new_m.ordinal,
				op.note, op.created_at
			FROM old_db.pinned_messages op
			CROSS JOIN old_db.messages old_m
				ON old_m.id = op.message_id
			LEFT JOIN _codex_page_metadata mapped
				ON mapped.source_id = old_m.session_id
			JOIN main.messages new_m
				ON new_m.session_id = COALESCE(mapped.target_id, old_m.session_id)
				AND new_m.source_uuid = old_m.source_uuid
			WHERE old_m.source_uuid != ''
			AND old_m.source_uuid NOT LIKE ?
			AND (
				SELECT COUNT(*) FROM main.messages x
				WHERE x.session_id = new_m.session_id
				AND x.source_uuid = old_m.source_uuid
			) = 1
			AND (
				SELECT COUNT(*) FROM old_db.messages y
				WHERE y.session_id = old_m.session_id
				AND y.source_uuid = old_m.source_uuid
			) = 1`, usageTurnGlob); err != nil {
			return fmt.Errorf(
				"copying pinned messages by source uuid: %w", err,
			)
		}
	}
	// Rank fallback for duplicated uuids: identical (uuid, role,
	// content) rows are distinguishable only by position, so a pin
	// transfers to the row holding the same occurrence rank inside
	// its identity group, provided the group kept its size on both
	// sides. Rank, unlike the old ordinal, follows the pinned
	// occurrence across shifts caused by rows inserted before the
	// group; a changed group size means the rank no longer
	// identifies an occurrence and the pin is dropped. When the
	// uuid was unique the source_uuid pass already restored the
	// same row and INSERT OR IGNORE dedupes.
	if hasSourceUUID {
		usageTurnGlob := db.UsageTurnIdentityPrefix + "%"
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.pinned_messages
				(session_id, message_id, ordinal, note, created_at)
			SELECT
				new_m.session_id, new_m.id, new_m.ordinal,
				op.note, op.created_at
			FROM old_db.pinned_messages op
			JOIN old_db.messages old_m
				ON old_m.id = op.message_id
			LEFT JOIN _codex_page_metadata mapped
				ON mapped.source_id = old_m.session_id
			JOIN main.messages new_m
				ON new_m.session_id = COALESCE(mapped.target_id, old_m.session_id)
				AND new_m.source_uuid = old_m.source_uuid
				AND new_m.role = old_m.role
				AND new_m.content = old_m.content
			WHERE old_m.source_uuid != ''
			AND old_m.source_uuid NOT LIKE ?
			AND (
				SELECT COUNT(*) FROM old_db.messages y
				WHERE y.session_id = old_m.session_id
				AND y.source_uuid = old_m.source_uuid
				AND y.role = old_m.role
				AND y.content = old_m.content
			) = (
				SELECT COUNT(*) FROM main.messages x
				WHERE x.session_id = new_m.session_id
				AND x.source_uuid = old_m.source_uuid
				AND x.role = old_m.role
				AND x.content = old_m.content
			)
			AND (
				SELECT COUNT(*) FROM old_db.messages y2
				WHERE y2.session_id = old_m.session_id
				AND y2.source_uuid = old_m.source_uuid
				AND y2.role = old_m.role
				AND y2.content = old_m.content
				AND y2.ordinal <= old_m.ordinal
			) = (
				SELECT COUNT(*) FROM main.messages x2
				WHERE x2.session_id = new_m.session_id
				AND x2.source_uuid = old_m.source_uuid
				AND x2.role = old_m.role
				AND x2.content = old_m.content
				AND x2.ordinal <= new_m.ordinal
			)`, usageTurnGlob); err != nil {
			return fmt.Errorf(
				"copying duplicated-uuid pinned messages: %w", err,
			)
		}
	}
	// Rank fallback for legacy pins without a uuid, mirroring
	// RestoreLegacyPinByRankTx: the pin transfers to the
	// row holding its role, content, and occurrence rank within
	// its group (withdrawn rows count as ordinary), provided it kept
	// its size on both sides. Rank follows the pinned occurrence
	// across shifts from rows the re-parse inserted (e.g. hidden
	// IDE-envelope rows); a changed group size means the rank no
	// longer identifies an occurrence and the pin is dropped. A
	// legacy row may gain a provider uuid in the fresh DB while
	// retaining this fallback identity. Old archives may predate
	// the is_system column; without it every old row counts as
	// visible.
	legacyOnly := ""
	if hasSourceUUID {
		legacyOnly = `
		AND (old_m.source_uuid IS NULL
			OR old_m.source_uuid = '')`
	}
	hasIsSystem := db.OldDBHasColumn(ctx, tx, "messages", "is_system")
	hasSubtype := hasIsSystem && db.OldDBHasColumn(ctx, tx, "messages", "source_subtype")
	oldOrdinary := func(alias string) string {
		if hasSubtype {
			return "(" + alias + ".is_system = 0 OR " + alias + ".source_subtype = 'withdrawn')"
		}
		if hasIsSystem {
			return "(" + alias + ".is_system = 0)"
		}
		return "1"
	}
	pinnedOrdinary := oldOrdinary("old_m")
	if hasSourceUUID && hasIsSystem {
		if err := copyLegacyVSCodePinsTx(ctx, tx); err != nil {
			return err
		}
		// These pins use the same conversion and fallback as local replacement.
		legacyOnly += ` AND NOT EXISTS (
                SELECT 1 FROM old_db.sessions old_s JOIN main.sessions new_s ON new_s.id = old_s.id
                WHERE old_s.id = old_m.session_id AND old_s.agent IN ('vscode-copilot', 'positron')
                  AND new_s.agent = old_s.agent)`
		if err := copyLegacyAttachmentPinsTx(ctx, tx); err != nil {
			return err
		}
		legacyOnly += ` AND NOT (old_m.role = 'user' AND ` + rebuiltSessionHasAttachments + `)`
	}
	hasFileHash := db.OldDBHasColumn(ctx, tx, "sessions", "file_hash")
	hasDataVersion := db.OldDBHasColumn(ctx, tx, "sessions", "data_version")
	hasMessageCount := db.OldDBHasColumn(ctx, tx, "sessions", "message_count")
	hasCompactBoundary := db.OldDBHasColumn(ctx, tx, "messages", "is_compact_boundary")
	excludeGptmeTZ := ""
	if hasDataVersion {
		excludeGptmeTZ = `
		AND NOT (
			old_s.agent = 'gptme'
			AND old_s.data_version > 0 AND old_s.data_version < 262
			AND new_s.data_version >= 262
		)`
	}
	// Pass 1: exact timestamp matching for dated legacy pins (excluding all
	// dated gptme v261->262 timezone upgrades, which are handled with verified
	// local->UTC conversion below so shifted earlier replies never collide with
	// old timestamps of later identical replies even when the source changed).
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO main.pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT
			new_m.session_id, new_m.id, new_m.ordinal,
			op.note, op.created_at
		FROM old_db.pinned_messages op
		JOIN old_db.messages old_m
			ON old_m.id = op.message_id
		JOIN old_db.sessions old_s
			ON old_s.id = old_m.session_id
		LEFT JOIN _codex_page_metadata mapped
			ON mapped.source_id = old_m.session_id
		JOIN main.sessions new_s
			ON new_s.id = COALESCE(mapped.target_id, old_m.session_id)
		JOIN main.messages new_m
			ON new_m.session_id = new_s.id
			AND new_m.role = old_m.role
			AND new_m.content = old_m.content
			AND COALESCE(new_m.timestamp, '') = old_m.timestamp
			AND (new_m.is_system = 0 OR new_m.source_subtype = 'withdrawn') = `+pinnedOrdinary+`
		WHERE COALESCE(old_m.timestamp, '') != ''`+legacyOnly+excludeGptmeTZ+`
		AND (
			SELECT COUNT(*) FROM old_db.messages y
			WHERE y.session_id = old_m.session_id
			AND y.role = old_m.role
			AND y.content = old_m.content
			AND COALESCE(y.timestamp, '') = old_m.timestamp
			AND `+oldOrdinary("y")+` = `+pinnedOrdinary+`
		) = (
			SELECT COUNT(*) FROM main.messages x
			WHERE x.session_id = new_m.session_id
			AND x.role = old_m.role
			AND x.content = old_m.content
			AND COALESCE(x.timestamp, '') = old_m.timestamp
			AND (x.is_system = 0 OR x.source_subtype = 'withdrawn') = `+pinnedOrdinary+`
		)
		AND (
			SELECT COUNT(*) FROM old_db.messages y2
			WHERE y2.session_id = old_m.session_id
			AND y2.role = old_m.role
			AND y2.content = old_m.content
			AND COALESCE(y2.timestamp, '') = old_m.timestamp
			AND y2.ordinal <= old_m.ordinal
			AND `+oldOrdinary("y2")+` = `+pinnedOrdinary+`
		) = (
			SELECT COUNT(*) FROM main.messages x2
			WHERE x2.session_id = new_m.session_id
			AND x2.role = old_m.role
			AND x2.content = old_m.content
			AND COALESCE(x2.timestamp, '') = old_m.timestamp
			AND (x2.is_system = 0 OR x2.source_subtype = 'withdrawn') = `+pinnedOrdinary+`
			AND x2.ordinal <= new_m.ordinal
		)`); err != nil {
		return fmt.Errorf("copying dated legacy pinned messages: %w", err)
	}
	// Pass 2: linear-time O(N) prefix-digest matching for undated legacy pins,
	// processed one session pair at a time so transcripts are released
	// immediately and no quadratic SQL prefixes are built.
	if err := copyUndatedLegacyRebuiltPinsTx(
		ctx, tx, legacyOnly, hasIsSystem, hasSubtype,
	); err != nil {
		return err
	}
	if err := copyUnmatchedPolicyAndUnchangedPinsTx(
		ctx, tx, store.DB, hasSourceUUID, hasFileHash, hasDataVersion, hasMessageCount, hasIsSystem, hasSubtype, hasCompactBoundary,
	); err != nil {
		return err
	}
	return store.TrashLostPinsOnResyncTx(ctx, tx, sourcePath)
}

func copyUndatedLegacyRebuiltPinsTx(
	ctx context.Context,
	tx *sql.Tx,
	legacyOnly string,
	hasIsSystem, hasSubtype bool,
) error {
	oldOrdinaryExpr := "1"
	if hasSubtype {
		oldOrdinaryExpr = "(old_m.is_system = 0 OR old_m.source_subtype = 'withdrawn')"
	} else if hasIsSystem {
		oldOrdinaryExpr = "(old_m.is_system = 0)"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT
			old_m.session_id, new_s.id,
			old_m.ordinal, old_m.role, old_m.content, `+oldOrdinaryExpr+`,
			op.note, op.created_at
		FROM old_db.pinned_messages op
		JOIN old_db.messages old_m
			ON old_m.id = op.message_id
		LEFT JOIN _codex_page_metadata mapped
			ON mapped.source_id = old_m.session_id
		JOIN main.sessions new_s
			ON new_s.id = COALESCE(mapped.target_id, old_m.session_id)
		WHERE COALESCE(old_m.timestamp, '') = '' AND old_m.content != ''`+legacyOnly+`
		ORDER BY old_m.session_id, new_s.id, old_m.ordinal`)
	if err != nil {
		return fmt.Errorf("finding undated legacy rebuilt pins: %w", err)
	}
	defer rows.Close()
	type undatedPin struct {
		oldSessionID string
		newSessionID string
		ordinal      int
		role         string
		content      string
		ordinary     bool
		note         sql.NullString
		createdAt    string
	}
	var pins []undatedPin
	for rows.Next() {
		var (
			u      undatedPin
			ordInt int
		)
		if err := rows.Scan(
			&u.oldSessionID, &u.newSessionID,
			&u.ordinal, &u.role, &u.content, &ordInt,
			&u.note, &u.createdAt,
		); err != nil {
			return fmt.Errorf("scanning undated legacy rebuilt pin: %w", err)
		}
		u.ordinary = ordInt != 0
		pins = append(pins, u)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(pins) == 0 {
		return err
	}

	oldIsSysExpr := "0"
	if hasIsSystem {
		oldIsSysExpr = "is_system"
	}
	oldSubtypeExpr := "''"
	if hasSubtype {
		oldSubtypeExpr = "COALESCE(source_subtype, '')"
	}

	type msgRow struct {
		id         int64
		ordinal    int
		role       string
		content    string
		sourceUUID string
		ordinary   bool
		prevDigest string
		bypass     bool
	}
	loadOld := func(sessionID string) ([]msgRow, error) {
		mRows, err := tx.QueryContext(ctx, `
			SELECT ordinal, role, content, `+oldIsSysExpr+`, `+oldSubtypeExpr+`
			FROM old_db.messages
			WHERE session_id = ?
			ORDER BY ordinal ASC`, sessionID)
		if err != nil {
			return nil, err
		}
		defer mRows.Close()
		var out []msgRow
		prefix := db.NewOrdinaryPrefixHasher()
		for mRows.Next() {
			var (
				m        msgRow
				isSystem int
				subtype  string
			)
			if err := mRows.Scan(&m.ordinal, &m.role, &m.content, &isSystem, &subtype); err != nil {
				return nil, err
			}
			m.ordinary = isSystem == 0 || subtype == parser.SourceSubtypeWithdrawn
			m.prevDigest = prefix.DigestHex()
			if m.ordinary && (m.role == "user" || m.role == "assistant") {
				prefix.Append(m.role, m.content)
			}
			out = append(out, m)
		}
		return out, errors.Join(mRows.Err(), mRows.Close())
	}
	loadNew := func(sessionID string) ([]msgRow, error) {
		mRows, err := tx.QueryContext(ctx, `
			SELECT id, ordinal, role, content, COALESCE(source_uuid, ''), is_system, COALESCE(source_subtype, '')
			FROM main.messages
			WHERE session_id = ?
			ORDER BY ordinal ASC`, sessionID)
		if err != nil {
			return nil, err
		}
		defer mRows.Close()
		var out []msgRow
		prefix := db.NewOrdinaryPrefixHasher()
		seenIDEEnvelope := false
		for mRows.Next() {
			var (
				m        msgRow
				isSystem int
				subtype  string
			)
			if err := mRows.Scan(&m.id, &m.ordinal, &m.role, &m.content, &m.sourceUUID, &isSystem, &subtype); err != nil {
				return nil, err
			}
			m.ordinary = isSystem == 0 || subtype == parser.SourceSubtypeWithdrawn
			m.prevDigest = prefix.DigestHex()
			m.bypass = (m.sourceUUID != "" && !db.IsUsageTurnIdentity(m.sourceUUID)) || seenIDEEnvelope
			if m.ordinary && (m.role == "user" || m.role == "assistant") {
				prefix.Append(m.role, m.content)
			}
			if isSystem != 0 && (subtype == "ide_opened_file" || subtype == "ide_selection") {
				seenIDEEnvelope = true
			}
			out = append(out, m)
		}
		return out, errors.Join(mRows.Err(), mRows.Close())
	}

	// Process one (oldSessionID, newSessionID) group at a time so transcripts
	// are released as soon as each session finishes.
	for i := 0; i < len(pins); {
		oldSID, newSID := pins[i].oldSessionID, pins[i].newSessionID
		j := i + 1
		for j < len(pins) && pins[j].oldSessionID == oldSID && pins[j].newSessionID == newSID {
			j++
		}
		group := pins[i:j]
		i = j

		oldMsgs, err := loadOld(oldSID)
		if err != nil {
			return fmt.Errorf("loading old messages for undated pins %s: %w", oldSID, err)
		}
		newMsgs, err := loadNew(newSID)
		if err != nil {
			return fmt.Errorf("loading rebuilt messages for undated pins %s: %w", newSID, err)
		}
		type strictKey struct {
			ordinary   bool
			role       string
			content    string
			prevDigest string
		}
		type bypassKey struct {
			ordinary bool
			role     string
			content  string
		}
		type oldCountRank struct {
			count int
			rank  int
		}
		oldStrictCounts := make(map[strictKey]int, len(oldMsgs))
		for _, m := range oldMsgs {
			oldStrictCounts[strictKey{m.ordinary, m.role, m.content, m.prevDigest}]++
		}
		oldStrictSeen := make(map[strictKey]int, len(oldStrictCounts))
		oldInfoByOrd := make(map[int]oldCountRank, len(oldMsgs))
		oldPrevByOrd := make(map[int]string, len(oldMsgs))
		for _, m := range oldMsgs {
			k := strictKey{m.ordinary, m.role, m.content, m.prevDigest}
			oldStrictSeen[k]++
			oldInfoByOrd[m.ordinal] = oldCountRank{count: oldStrictCounts[k], rank: oldStrictSeen[k]}
			oldPrevByOrd[m.ordinal] = m.prevDigest
		}
		newStrict := make(map[strictKey][]msgRow, len(newMsgs))
		newBypass := make(map[bypassKey][]msgRow)
		for _, m := range newMsgs {
			k := strictKey{m.ordinary, m.role, m.content, m.prevDigest}
			newStrict[k] = append(newStrict[k], m)
			if m.bypass {
				bk := bypassKey{m.ordinary, m.role, m.content}
				newBypass[bk] = append(newBypass[bk], m)
			}
		}

		for _, u := range group {
			info, ok := oldInfoByOrd[u.ordinal]
			if !ok || info.count == 0 || info.rank == 0 {
				continue
			}
			prevDigest := oldPrevByOrd[u.ordinal]
			var target *msgRow
			strictMatches := newStrict[strictKey{u.ordinary, u.role, u.content, prevDigest}]
			if len(strictMatches) == info.count && info.rank <= len(strictMatches) {
				target = &strictMatches[info.rank-1]
			} else {
				bypassMatches := newBypass[bypassKey{u.ordinary, u.role, u.content}]
				if len(bypassMatches) == info.count && info.rank <= len(bypassMatches) {
					target = &bypassMatches[info.rank-1]
				}
			}
			if target == nil {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO main.pinned_messages
					(session_id, message_id, ordinal, note, created_at)
				VALUES (?, ?, ?, ?, ?)`,
				newSID, target.id, target.ordinal, u.note, u.createdAt,
			); err != nil {
				return fmt.Errorf("copying undated legacy pin for %s: %w", newSID, err)
			}
		}
	}
	return nil
}

func copyUnmatchedPolicyAndUnchangedPinsTx(
	ctx context.Context,
	tx *sql.Tx,
	store *db.DB,
	hasSourceUUID, hasFileHash, hasDataVersion, hasMessageCount, hasIsSystem, hasSubtype, hasCompactBoundary bool,
) error {
	oldSourceUUIDExpr := "''"
	if hasSourceUUID {
		oldSourceUUIDExpr = "COALESCE(old_m.source_uuid, '')"
	}
	oldFileHashExpr := "''"
	if hasFileHash {
		oldFileHashExpr = "COALESCE(old_s.file_hash, '')"
	}
	oldDataVersionExpr := "0"
	if hasDataVersion {
		oldDataVersionExpr = "COALESCE(old_s.data_version, 0)"
	}
	oldMessageCountExpr := "0"
	if hasMessageCount {
		oldMessageCountExpr = "COALESCE(old_s.message_count, 0)"
	}
	oldOrdinaryExpr := "1"
	if hasSubtype {
		oldOrdinaryExpr = "(old_m.is_system = 0 OR old_m.source_subtype = 'withdrawn')"
	} else if hasIsSystem {
		oldOrdinaryExpr = "(old_m.is_system = 0)"
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT
			old_s.id, new_s.id, old_s.agent,
			`+oldFileHashExpr+`, COALESCE(new_s.file_hash, ''),
			`+oldDataVersionExpr+`, new_s.data_version,
			`+oldMessageCountExpr+`, new_s.message_count,
			old_m.ordinal, old_m.role, old_m.content,
			COALESCE(old_m.timestamp, ''), `+oldSourceUUIDExpr+`,
			`+oldOrdinaryExpr+`,
			op.note, op.created_at
		FROM old_db.pinned_messages op
		JOIN old_db.messages old_m
			ON old_m.id = op.message_id
		JOIN old_db.sessions old_s
			ON old_s.id = old_m.session_id
		LEFT JOIN _codex_page_metadata mapped
			ON mapped.source_id = old_m.session_id
		JOIN main.sessions new_s
			ON new_s.id = COALESCE(mapped.target_id, old_m.session_id)
		WHERE (
			SELECT COUNT(*) FROM main.pinned_messages existing
			WHERE existing.session_id = new_s.id
				AND existing.note IS op.note
				AND existing.created_at = op.created_at
		) < (
			SELECT COUNT(*) FROM old_db.pinned_messages prior_p
			JOIN old_db.messages prior_m ON prior_m.id = prior_p.message_id
			WHERE prior_p.session_id = old_m.session_id
				AND prior_p.note IS op.note
				AND prior_p.created_at = op.created_at
		)
		ORDER BY old_s.id, new_s.id, old_m.ordinal`)
	if err != nil {
		return fmt.Errorf("finding unmatched rebuilt pins: %w", err)
	}
	defer rows.Close()
	type unmatchedPin struct {
		oldSessionID    string
		newSessionID    string
		oldAgent        string
		oldFileHash     string
		newFileHash     string
		oldDataVersion  int
		newDataVersion  int
		oldMessageCount int
		newMessageCount int
		ordinal         int
		role            string
		content         string
		timestamp       string
		sourceUUID      string
		ordinary        int
		note            sql.NullString
		createdAt       string
	}
	var salt string
	if err := tx.QueryRowContext(
		ctx, `SELECT value FROM archive_metadata WHERE key = ?`, db.ArchiveMetadataArchiveSaltKey,
	).Scan(&salt); err != nil || salt == "" {
		salt = store.CachedArchiveSalt()
	}
	targetUsageOnly := store.UsageOnlyStorage()

	isEligible := func(u unmatchedPin) bool {
		if db.IsUsageTurnIdentity(u.sourceUUID) {
			return targetUsageOnly || salt != ""
		}
		if u.sourceUUID == "" && salt != "" && targetUsageOnly {
			return true
		}
		if u.sourceUUID == "" && u.timestamp != "" &&
			((targetUsageOnly && u.content != "") || (!targetUsageOnly && u.content == "")) {
			return true
		}
		if u.oldAgent == string(parser.AgentGptme) &&
			u.oldDataVersion > 0 && u.oldDataVersion < 262 &&
			u.newDataVersion >= 262 && u.timestamp != "" {
			return true
		}
		if u.oldFileHash != "" && u.oldFileHash == u.newFileHash &&
			(!hasMessageCount || u.oldMessageCount == u.newMessageCount) {
			return true
		}
		return false
	}

	var unmatched []unmatchedPin
	for rows.Next() {
		var u unmatchedPin
		if err := rows.Scan(
			&u.oldSessionID, &u.newSessionID, &u.oldAgent,
			&u.oldFileHash, &u.newFileHash,
			&u.oldDataVersion, &u.newDataVersion,
			&u.oldMessageCount, &u.newMessageCount,
			&u.ordinal, &u.role, &u.content,
			&u.timestamp, &u.sourceUUID,
			&u.ordinary,
			&u.note, &u.createdAt,
		); err != nil {
			return fmt.Errorf("scanning unmatched rebuilt pin: %w", err)
		}
		if isEligible(u) {
			unmatched = append(unmatched, u)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(unmatched) == 0 {
		return err
	}

	loadNewMsgs := func(sessionID string) ([]db.Message, error) {
		mRows, err := tx.QueryContext(ctx, `
			SELECT id, ordinal, role, content, COALESCE(timestamp, ''), COALESCE(source_uuid, ''), is_system, COALESCE(source_subtype, ''), is_compact_boundary
			FROM main.messages
			WHERE session_id = ?
			ORDER BY ordinal`, sessionID)
		if err != nil {
			return nil, err
		}
		defer mRows.Close()
		var msgs []db.Message
		for mRows.Next() {
			var (
				m         db.Message
				isSystem  int
				isCompact int
			)
			m.SessionID = sessionID
			if err := mRows.Scan(&m.ID, &m.Ordinal, &m.Role, &m.Content, &m.Timestamp, &m.SourceUUID, &isSystem, &m.SourceSubtype, &isCompact); err != nil {
				return nil, err
			}
			m.IsSystem = isSystem != 0
			m.IsCompactBoundary = isCompact != 0
			msgs = append(msgs, m)
		}
		if err := errors.Join(mRows.Err(), mRows.Close()); err != nil {
			return nil, err
		}
		if strings.HasPrefix(sessionID, "forge:") {
			if err := db.AttachMessageToolCallIDsTx(ctx, tx, "main", sessionID, msgs); err != nil {
				return nil, err
			}
		}
		return msgs, nil
	}

	hasOldToolCalls := db.OldDBHasTable(ctx, tx, "tool_calls")
	loadOldMsgs := func(oldSessionID, targetSessionID string) ([]db.Message, error) {
		oldIsSysExpr := "0"
		if hasIsSystem {
			oldIsSysExpr = "is_system"
		}
		oldSubtypeExpr := "''"
		if hasSubtype {
			oldSubtypeExpr = "COALESCE(source_subtype, '')"
		}
		oldUUIDExpr := "''"
		if hasSourceUUID {
			oldUUIDExpr = "COALESCE(source_uuid, '')"
		}
		oldCompactExpr := "0"
		if hasCompactBoundary {
			oldCompactExpr = "is_compact_boundary"
		}
		mRows, err := tx.QueryContext(ctx, `
			SELECT id, ordinal, role, content, COALESCE(timestamp, ''), `+oldUUIDExpr+`, `+oldIsSysExpr+`, `+oldSubtypeExpr+`, `+oldCompactExpr+`
			FROM old_db.messages
			WHERE session_id = ?
			ORDER BY ordinal`, oldSessionID)
		if err != nil {
			return nil, err
		}
		defer mRows.Close()
		var msgs []db.Message
		for mRows.Next() {
			var (
				m         db.Message
				isSystem  int
				isCompact int
			)
			m.SessionID = targetSessionID
			if err := mRows.Scan(&m.ID, &m.Ordinal, &m.Role, &m.Content, &m.Timestamp, &m.SourceUUID, &isSystem, &m.SourceSubtype, &isCompact); err != nil {
				return nil, err
			}
			m.IsSystem = isSystem != 0
			m.IsCompactBoundary = isCompact != 0
			msgs = append(msgs, m)
		}
		if err := errors.Join(mRows.Err(), mRows.Close()); err != nil {
			return nil, err
		}
		if hasOldToolCalls && strings.HasPrefix(targetSessionID, "forge:") {
			if err := db.AttachMessageToolCallIDsTx(ctx, tx, "old_db", oldSessionID, msgs); err != nil {
				return nil, err
			}
		}
		return msgs, nil
	}

	insertPin := func(sessionID string, msgID int64, ordinal int, note sql.NullString, createdAt string) error {
		_, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO main.pinned_messages
				(session_id, message_id, ordinal, note, created_at)
			VALUES (?, ?, ?, ?, ?)`,
			sessionID, msgID, ordinal, note, createdAt,
		)
		return err
	}

	// Process one (oldSessionID, newSessionID) group at a time so each
	// session's transcripts and derived identities are released immediately.
	for i := 0; i < len(unmatched); {
		oldSID, newSID := unmatched[i].oldSessionID, unmatched[i].newSessionID
		j := i + 1
		for j < len(unmatched) && unmatched[j].oldSessionID == oldSID && unmatched[j].newSessionID == newSID {
			j++
		}
		group := unmatched[i:j]
		i = j

		newMsgs, err := loadNewMsgs(newSID)
		if err != nil {
			return fmt.Errorf("loading rebuilt messages for %s: %w", newSID, err)
		}
		type derivedKey struct {
			uuid     string
			role     string
			ordinary int
		}
		type oldDerivedEntry struct {
			uuid  string
			count int
			rank  int
		}
		msgOrdinary := func(m db.Message) int {
			if !m.IsSystem || m.SourceSubtype == parser.SourceSubtypeWithdrawn {
				return 1
			}
			return 0
		}

		newByOrd := make(map[int]*db.Message, len(newMsgs))
		newUsageTurnByKey := make(map[derivedKey][]db.Message)
		newHasUsageTurn := false
		for k := range newMsgs {
			m := &newMsgs[k]
			newByOrd[m.Ordinal] = m
			if db.IsUsageTurnIdentity(m.SourceUUID) {
				newHasUsageTurn = true
				dk := derivedKey{m.SourceUUID, m.Role, msgOrdinary(*m)}
				newUsageTurnByKey[dk] = append(newUsageTurnByKey[dk], *m)
			}
		}

		var (
			newDerivedByKey      map[derivedKey][]db.Message
			newDerivedByKeyReady bool
			oldMsgs              []db.Message
			oldMsgsReady         bool
			oldUsageTurnByOrd    map[int]oldDerivedEntry
			oldUsageTurnReady    bool
			oldDerivedByOrd      map[int]oldDerivedEntry
			oldDerivedByOrdReady bool
		)
		getNewDerivedByKey := func() map[derivedKey][]db.Message {
			if !newDerivedByKeyReady {
				newDerivedByKeyReady = true
				if targetUsageOnly {
					newDerivedByKey = newUsageTurnByKey
				} else if salt != "" {
					derived := db.PrepareUsageTurnIdentities(newMsgs, newSID, salt)
					newDerivedByKey = make(map[derivedKey][]db.Message)
					for k, dm := range derived {
						if dm.SourceUUID == "" || newMsgs[k].Content == "" {
							continue
						}
						dk := derivedKey{dm.SourceUUID, dm.Role, msgOrdinary(dm)}
						newDerivedByKey[dk] = append(newDerivedByKey[dk], newMsgs[k])
					}
				}
			}
			return newDerivedByKey
		}
		getOldMsgs := func() ([]db.Message, error) {
			if !oldMsgsReady {
				var lerr error
				oldMsgs, lerr = loadOldMsgs(oldSID, newSID)
				if lerr != nil {
					return nil, lerr
				}
				oldMsgsReady = true
			}
			return oldMsgs, nil
		}
		getOldUsageTurnByOrd := func() (map[int]oldDerivedEntry, error) {
			if !oldUsageTurnReady {
				om, lerr := getOldMsgs()
				if lerr != nil {
					return nil, lerr
				}
				counts := make(map[derivedKey]int)
				for _, m := range om {
					if !db.IsUsageTurnIdentity(m.SourceUUID) {
						continue
					}
					counts[derivedKey{m.SourceUUID, m.Role, msgOrdinary(m)}]++
				}
				seen := make(map[derivedKey]int, len(counts))
				oldUsageTurnByOrd = make(map[int]oldDerivedEntry, len(om))
				for _, m := range om {
					if !db.IsUsageTurnIdentity(m.SourceUUID) {
						continue
					}
					dk := derivedKey{m.SourceUUID, m.Role, msgOrdinary(m)}
					seen[dk]++
					oldUsageTurnByOrd[m.Ordinal] = oldDerivedEntry{
						uuid:  m.SourceUUID,
						count: counts[dk],
						rank:  seen[dk],
					}
				}
				oldUsageTurnReady = true
			}
			return oldUsageTurnByOrd, nil
		}
		getOldDerivedByOrd := func() (map[int]oldDerivedEntry, error) {
			if !oldDerivedByOrdReady {
				om, lerr := getOldMsgs()
				if lerr != nil {
					return nil, lerr
				}
				if salt != "" {
					od := db.PrepareUsageTurnIdentities(om, newSID, salt)
					counts := make(map[derivedKey]int)
					for _, m := range od {
						if !db.IsUsageTurnIdentity(m.SourceUUID) {
							continue
						}
						counts[derivedKey{m.SourceUUID, m.Role, msgOrdinary(m)}]++
					}
					seen := make(map[derivedKey]int, len(counts))
					oldDerivedByOrd = make(map[int]oldDerivedEntry, len(od))
					for _, m := range od {
						if !db.IsUsageTurnIdentity(m.SourceUUID) {
							continue
						}
						dk := derivedKey{m.SourceUUID, m.Role, msgOrdinary(m)}
						seen[dk]++
						oldDerivedByOrd[m.Ordinal] = oldDerivedEntry{
							uuid:  m.SourceUUID,
							count: counts[dk],
							rank:  seen[dk],
						}
					}
				}
				oldDerivedByOrdReady = true
			}
			return oldDerivedByOrd, nil
		}

		usageTurnAliases, err := db.LoadUsageTurnAliasesTx(ctx, tx, newSID)
		if err != nil {
			return fmt.Errorf("loading usage-turn aliases for %s: %w", newSID, err)
		}

		for _, u := range group {
			isGptmeTZ := u.oldAgent == string(parser.AgentGptme) &&
				u.oldDataVersion > 0 && u.oldDataVersion < 262 &&
				u.newDataVersion >= 262 && u.timestamp != ""
			unchanged := u.oldFileHash != "" && u.oldFileHash == u.newFileHash &&
				(!hasMessageCount || u.oldMessageCount == u.newMessageCount)

			// Branch 1a: usage-only -> full policy switch or usage-only ->
			// usage-only rebuild where the prior pin carried a derived
			// usage-turn identity. Never fall through to blind ordinal matching
			// or blank historical stubs in full-text mode.
			if db.IsUsageTurnIdentity(u.sourceUUID) {
				if !targetUsageOnly && salt == "" {
					continue
				}
				derivedByKey := getNewDerivedByKey()
				var matches []db.Message
				for _, candUUID := range usageTurnAliases.Equivalents(u.sourceUUID) {
					if m := derivedByKey[derivedKey{candUUID, u.role, u.ordinary}]; len(m) > 0 {
						matches = m
						break
					}
				}
				if len(matches) > 0 {
					oldIdx, err := getOldUsageTurnByOrd()
					if err != nil {
						return fmt.Errorf("counting prior usage-turn identity for %s: %w", u.oldSessionID, err)
					}
					entry, ok := oldIdx[u.ordinal]
					if ok && ((entry.count == 1 && len(matches) == 1) ||
						(len(matches) == entry.count && entry.rank >= 1 && entry.rank <= len(matches))) {
						target := matches[entry.rank-1]
						if err := insertPin(newSID, target.ID, target.Ordinal, u.note, u.createdAt); err != nil {
							return fmt.Errorf("copying usage-turn pin for %s: %w", newSID, err)
						}
					}
				}
				continue
			}

			// Branch 1b: full -> usage-only policy switch for undated turns
			// (independent of source-hash or message-count equality so appended
			// turns and surviving post-compaction replies keep their live pins).
			if u.sourceUUID == "" && newHasUsageTurn && salt != "" {
				odIdx, err := getOldDerivedByOrd()
				if err != nil {
					return fmt.Errorf("deriving prior usage-turn identity for %s: %w", oldSID, err)
				}
				if entry, ok := odIdx[u.ordinal]; ok && db.IsUsageTurnIdentity(entry.uuid) {
					var matches []db.Message
					for _, candUUID := range usageTurnAliases.Equivalents(entry.uuid) {
						if m := newUsageTurnByKey[derivedKey{candUUID, u.role, u.ordinary}]; len(m) > 0 {
							matches = m
							break
						}
					}
					if len(matches) > 0 && ((entry.count == 1 && len(matches) == 1) || (len(matches) == entry.count && entry.rank >= 1 && entry.rank <= len(matches))) {
						target := matches[entry.rank-1]
						if err := insertPin(newSID, target.ID, target.Ordinal, u.note, u.createdAt); err != nil {
							return fmt.Errorf("copying full-to-usage-only pin for %s: %w", newSID, err)
						}
						continue
					}
				}
			}

			// Branch 1c: gptme v261->262 timezone upgrade (both unchanged and
			// changed sources, including simultaneous policy switches). Never
			// fall through to blind ordinal matching if the source changed.
			if isGptmeTZ {
				if unchanged {
					if m, ok := newByOrd[u.ordinal]; ok && m.Role == u.role && msgOrdinary(*m) == u.ordinary &&
						(m.Content == u.content || m.Content == "" || u.content == "") &&
						(targetUsageOnly || m.Content != "") {
						if err := insertPin(newSID, m.ID, m.Ordinal, u.note, u.createdAt); err != nil {
							return fmt.Errorf("copying unchanged gptme timezone pin for %s: %w", newSID, err)
						}
						continue
					}
				}
				om, err := getOldMsgs()
				if err != nil {
					return fmt.Errorf("loading old gptme messages for %s: %w", oldSID, err)
				}
				gptmeEvidence, err := db.LoadPersistedGptmeTimestampEvidenceTx(ctx, tx, newSID)
				if err != nil {
					return fmt.Errorf("loading gptme timestamp evidence for %s: %w", newSID, err)
				}
				if target, ok := db.MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
					om, newMsgs, u.ordinal, u.role, u.content, u.timestamp, u.ordinary != 0, targetUsageOnly, gptmeEvidence, salt,
				); ok {
					if err := insertPin(newSID, target.ID, target.Ordinal, u.note, u.createdAt); err != nil {
						return fmt.Errorf("copying changed gptme timezone pin for %s: %w", newSID, err)
					}
				}
				continue
			}

			// Branch 1d: dated UUID-less policy switch (full <-> usage-only)
			// when the source changed (e.g., turns appended).
			if u.sourceUUID == "" && u.timestamp != "" &&
				((targetUsageOnly && u.content != "") || (!targetUsageOnly && u.content == "")) {
				om, err := getOldMsgs()
				if err != nil {
					return fmt.Errorf("loading old dated messages for %s: %w", oldSID, err)
				}
				if target, ok := db.MatchDatedPolicySwitchPin(
					om, newMsgs, u.ordinal, u.role, u.content, u.timestamp, u.ordinary != 0, targetUsageOnly,
				); ok {
					if err := insertPin(newSID, target.ID, target.Ordinal, u.note, u.createdAt); err != nil {
						return fmt.Errorf("copying dated policy-switch pin for %s: %w", newSID, err)
					}
					continue
				}
			}

			// Branch 2: unchanged source file hash with preserved message count
			// (for non-usage-turn pins whose representation changed across a
			// policy switch).
			if !unchanged {
				continue
			}
			target, ok := newByOrd[u.ordinal]
			if !ok || target.Role != u.role || msgOrdinary(*target) != u.ordinary {
				continue
			}
			if target.Content == "" && (!targetUsageOnly || (u.content != "" && db.IsUsageTurnIdentity(target.SourceUUID))) {
				continue
			}
			if target.Content != u.content && target.Content != "" && u.content != "" {
				continue
			}
			if u.timestamp != "" && target.Timestamp != u.timestamp {
				continue
			}
			if err := insertPin(newSID, target.ID, target.Ordinal, u.note, u.createdAt); err != nil {
				return fmt.Errorf("copying unchanged-source pin for %s: %w", newSID, err)
			}
		}
	}
	return nil
}

func copyPinnedMessagesForIDs(
	ctx context.Context,
	tx *sql.Tx,
	tempIDsTable string,
) error {
	if !db.OldDBHasTable(ctx, tx, "pinned_messages") {
		return nil
	}

	// Re-map old message IDs to the newly inserted message rows. These
	// orphaned messages were copied verbatim above, so their ordinals
	// cannot shift. source_uuid is not a safe key here because providers
	// can duplicate it across messages; joining on it would turn one pin
	// into one pin for every matching row.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO main.pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT
			new_m.session_id, new_m.id, new_m.ordinal,
			op.note, op.created_at
		FROM old_db.pinned_messages op
		JOIN old_db.messages old_m
			ON old_m.id = op.message_id
		JOIN `+tempIDsTable+` copied ON copied.source_id = old_m.session_id
		JOIN main.messages new_m
			ON new_m.session_id = copied.id
			AND new_m.ordinal = old_m.ordinal
		WHERE op.session_id IN (
			SELECT source_id FROM `+tempIDsTable+`
		)`,
	); err != nil {
		return fmt.Errorf("copying pinned messages: %w", err)
	}
	return nil
}

// retiredCodexTargetSQL yields the canonical page ID that replaced the Codex
// session ID in column, or NULL when the ID was not retired.
func retiredCodexTargetSQL(column string) string {
	return "(SELECT r.target_id FROM _codex_session_ids r WHERE r.retired = 1 AND r.source_id = " + column + ")"
}

// excludeLegacyCodexPagesByFileName excludes the <thread>_<rollout> ID of each
// deleted Codex page that was stored under its bare rollout ID, using the
// source file name kept in the exclusion.
func excludeLegacyCodexPagesByFileName(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `
		SELECT id, file_path, created_at FROM old_db.excluded_sessions
		WHERE file_path IS NOT NULL
		  AND (`+db.CodexFormatIDGlobSQL+`)`)
	if err != nil {
		return fmt.Errorf("reading excluded Codex file names: %w", err)
	}
	defer rows.Close()
	type page struct{ id, createdAt string }
	var pages []page
	for rows.Next() {
		var id, path string
		var createdAt sql.NullString
		if err := rows.Scan(&id, &path, &createdAt); err != nil {
			return fmt.Errorf("scanning excluded Codex file name: %w", err)
		}
		key := parser.CodexSessionUUIDFromPath(path)
		prefixEnd := strings.LastIndex(id, ":") + 1
		if key == "" || prefixEnd == 0 || id[prefixEnd:] == key ||
			parser.CodexThreadIDFromSessionKey(key) == key ||
			!strings.HasSuffix(key, "_"+id[prefixEnd:]) {
			continue
		}
		pages = append(pages, page{id[:prefixEnd] + key, createdAt.String})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading excluded Codex file names: %w", err)
	}
	for _, p := range pages {
		if _, err := conn.ExecContext(ctx,
			`INSERT OR IGNORE INTO excluded_sessions (id, created_at)
			 VALUES (?, COALESCE(NULLIF(?, ''), strftime('%Y-%m-%dT%H:%M:%fZ','now')))`,
			p.id, p.createdAt,
		); err != nil {
			return fmt.Errorf("excluding legacy Codex page %s: %w", p.id, err)
		}
	}
	return nil
}

const rebuiltSessionHasAttachments = `EXISTS (
	SELECT 1 FROM main.messages prompt
	WHERE prompt.session_id = COALESCE(mapped.target_id, old_m.session_id)
		AND ((prompt.role = 'user' AND (prompt.is_system = 0 OR prompt.source_subtype = 'withdrawn') AND agentsview_has_prompt_images(prompt.content))
			OR (prompt.role = 'tool' AND prompt.source_subtype = 'tool_result'
				AND EXISTS (SELECT 1 FROM main.sessions s WHERE s.id = prompt.session_id AND s.agent IN ('gemini', 'qwen', 'codex'))))
)`

// Use the same exact-content and attachment-aware rank checks as a scoped
// reparse when a rebuilt transcript contains prompt images or files.
func copyLegacyAttachmentPinsTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT old_m.session_id, COALESCE(mapped.target_id, old_m.session_id)
		FROM old_db.pinned_messages p
		JOIN old_db.messages old_m ON old_m.id = p.message_id
		LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = old_m.session_id
		WHERE COALESCE(old_m.source_uuid, '') = '' AND old_m.role = 'user'
			AND `+rebuiltSessionHasAttachments)
	if err != nil {
		return fmt.Errorf("listing legacy attachment pin sessions: %w", err)
	}
	defer rows.Close()
	var sessions [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return fmt.Errorf("scanning legacy attachment pin sessions: %w", err)
		}
		sessions = append(sessions, pair)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating legacy attachment pin sessions: %w", err)
	}
	for _, pair := range sessions {
		pins, err := db.SavePinsFromSchemaTx(tx, "old_db", pair[0], math.MinInt)
		if err != nil {
			return err
		}
		for _, pin := range pins {
			if pin.SourceUUID == "" && pin.Role == "user" && pin.LegacyIdentityRank > 0 {
				if err := db.RestoreLegacyPinByRankTx(tx, pair[1], pin); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// copyLegacyVSCodePinsTx restores UUID-less pins through the shared request
// matcher before applying the ordinary legacy-content fallback.
func copyLegacyVSCodePinsTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT p.session_id
  FROM old_db.pinned_messages p
  JOIN old_db.messages m ON m.id = p.message_id
  JOIN old_db.sessions old_s ON old_s.id = p.session_id
  JOIN main.sessions new_s ON new_s.id = old_s.id AND new_s.agent = old_s.agent
  WHERE old_s.agent IN ('vscode-copilot', 'positron') AND COALESCE(m.source_uuid, '') = ''`)
	if err != nil {
		return fmt.Errorf("listing legacy reply pin sessions: %w", err)
	}
	sessions, err := db.ScanStrings(rows)
	if err != nil {
		return fmt.Errorf("scanning legacy reply pin sessions: %w", err)
	}
	for _, id := range sessions {
		pins, err := db.SavePinsFromSchemaTx(tx, "old_db", id, math.MinInt)
		if err != nil {
			return err
		}
		legacy := pins[:0]
		for _, pin := range pins {
			if pin.SourceUUID == "" {
				legacy = append(legacy, pin)
			}
		}
		old, err := db.LoadLegacyVSCodeReplyAnchorsTx(tx, "old_db", id)
		if err != nil {
			return err
		}
		incoming, err := db.LoadLegacyVSCodeReplyAnchorsTx(tx, "main", id)
		if err != nil {
			return err
		}
		db.IdentifyLegacyVSCodePins(legacy, db.MatchLegacyVSCodeReplyAnchors(old, incoming))
		if err := db.RestorePinsTx(tx, id, legacy); err != nil {
			return err
		}
	}
	return nil
}

// mergeRebuiltReconciliationMetadataTx merges usage-turn aliases, usage-turn
// content digests, and gptme timestamp evidence from old_db into main before
// pin restoration and replaced-copy reconciliation run, so rebuilt compactions
// and timestamp observations combine monotonically with historical metadata.
func mergeRebuiltReconciliationMetadataTx(ctx context.Context, tx *sql.Tx) error {
	if !db.OldDBHasTable(ctx, tx, "archive_metadata") {
		return nil
	}
	type metaRow struct {
		key       string
		value     string
		createdAt string
		updatedAt string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT key, value, created_at, updated_at
		FROM old_db.archive_metadata
		WHERE key GLOB 'usage_turn_aliases:*'
		   OR key GLOB 'usage_turn_digests:*'
		   OR key GLOB 'gptme_ts_evidence:*'`)
	if err != nil {
		return fmt.Errorf("reading old reconciliation metadata: %w", err)
	}
	defer rows.Close()
	var oldRows []metaRow
	for rows.Next() {
		var r metaRow
		if err := rows.Scan(&r.key, &r.value, &r.createdAt, &r.updatedAt); err != nil {
			return fmt.Errorf("scanning old reconciliation metadata: %w", err)
		}
		oldRows = append(oldRows, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating old reconciliation metadata: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing old reconciliation metadata: %w", err)
	}
	for _, r := range oldRows {
		liveID := ""
		switch {
		case strings.HasPrefix(r.key, db.UsageTurnAliasesMetadataPrefix):
			liveID = strings.TrimPrefix(r.key, db.UsageTurnAliasesMetadataPrefix)
		case strings.HasPrefix(r.key, db.UsageTurnDigestsMetadataPrefix):
			liveID = strings.TrimPrefix(r.key, db.UsageTurnDigestsMetadataPrefix)
		case strings.HasPrefix(r.key, db.GptmeTimestampEvidenceMetadataPrefix):
			liveID = strings.TrimPrefix(r.key, db.GptmeTimestampEvidenceMetadataPrefix)
		}
		if liveID != "" {
			hasFamily, err := db.HasSessionFamilyTx(ctx, tx, liveID)
			if err != nil {
				return err
			}
			if !hasFamily {
				continue
			}
		}
		var curVal string
		err := tx.QueryRowContext(ctx, `SELECT value FROM main.archive_metadata WHERE key = ?`, r.key).Scan(&curVal)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO main.archive_metadata (key, value, created_at, updated_at)
				VALUES (?, ?, ?, ?)`,
				r.key, r.value, r.createdAt, r.updatedAt,
			); err != nil {
				return fmt.Errorf("copying reconciliation metadata %s: %w", r.key, err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("reading current reconciliation metadata %s: %w", r.key, err)
		}
		var merged string
		switch {
		case strings.HasPrefix(r.key, db.UsageTurnAliasesMetadataPrefix):
			merged, err = db.MergeUsageTurnAliasesJSON(r.value, curVal)
		case strings.HasPrefix(r.key, db.UsageTurnDigestsMetadataPrefix):
			merged, err = db.MergeUsageTurnDigestsJSON(r.value, curVal)
		case strings.HasPrefix(r.key, db.GptmeTimestampEvidenceMetadataPrefix):
			// Fresh parse-time evidence from the current rebuild replaces
			// historical live observations so overwritten naive revisions do
			// not taint later explicit revisions.
			continue
		default:
			merged = curVal
		}
		if err != nil {
			return fmt.Errorf("merging reconciliation metadata %s: %w", r.key, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE main.archive_metadata
			SET value = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE key = ?`,
			merged, r.key,
		); err != nil {
			return fmt.Errorf("updating merged reconciliation metadata %s: %w", r.key, err)
		}
	}
	return nil
}

// sourceRootKeepsArchivedCwdSQL keeps a rebuilt git root the source proved
// over an archived unverified row that only recorded a cwd at or inside that
// root and had no remote evidence.
const sourceRootKeepsArchivedCwdSQL = `
	session_project_identity_snapshots.path_exact = 1
	AND session_project_identity_snapshots.repository_path = session_project_identity_snapshots.root_path
	AND session_project_identity_snapshots.machine = excluded.machine
	AND excluded.remote_resolution = 'unknown'
	AND trim(excluded.git_remote) = ''
	AND trim(excluded.recorded_git_remote) = ''
	AND excluded.repository_path = ''
	AND excluded.worktree_root_path IN ('', excluded.root_path)
	AND NOT excluded.path_exact
	AND trim(session_project_identity_snapshots.root_path) != ''
	AND agentsview_stored_root_within(excluded.root_path, session_project_identity_snapshots.root_path)`
