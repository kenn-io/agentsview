package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Before data version 131, a thread row could hold a revert page's messages.
// Publish that page and move its remote pins before replacing the thread row.
// If the original rollout is absent, retire the duplicate thread transcript
// after preserving its curation. The transaction also covers later batches and
// leaves the old row intact if publication fails. Before data version 134, a
// page whose header named its own rollout was stored under that rollout id; it
// retires into its canonical page the same way.
func (s *Sync) migrateCodexPages(
	ctx context.Context, tx *sql.Tx, batch []db.Session,
	markerID string, legacyMarkerMachines []string,
) error {
	threads := make(map[string]db.Session)
	for _, sess := range batch {
		if parser.IsCodexFormatAgent(parser.AgentType(sess.Agent)) {
			prefixEnd := strings.LastIndex(sess.ID, ":") + 1
			if prefixEnd > 0 {
				id := sess.ID[:prefixEnd] + parser.CodexThreadIDFromSessionKey(sess.ID[prefixEnd:])
				// A rebuilt trash anchor has no file and may still have an old
				// data version, even after restore. Migrate before publishing its
				// empty transcript when the retained page is in a later batch.
				if sess.ID == id && sess.DataVersion < 131 && sess.FilePath != nil {
					continue
				}
				threads[id] = sess
				// Also key by the id a legacy page held before data version 134
				// (the filename without its thread). The old data version is
				// only known after the query below, so this stays unrestricted;
				// the query and the per-page checks filter it.
				if thread := parser.CodexThreadIDFromSessionKey(sess.ID[prefixEnd:]); thread != sess.ID[prefixEnd:] {
					threads[sess.ID[:prefixEnd]+sess.ID[prefixEnd+len(thread)+1:]] = sess
				}
			}
		}
	}
	if len(threads) == 0 {
		return nil
	}
	// Purge inventories pages under the thread lock. Keep that same lock
	// through publication, including after the thread's migration or retirement.
	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(file_path, ''), agent, machine, owner_marker, source_archive_id, data_version,
		EXISTS (SELECT 1 FROM image_text it WHERE it.session_id = sessions.id)
		FROM sessions
		WHERE id = ANY($1) AND provenance_kind = 'legacy'
		ORDER BY id FOR UPDATE`, mapKeys(threads))
	if err != nil {
		return fmt.Errorf("finding legacy Codex pages: %w", err)
	}
	defer rows.Close()
	type legacyPage struct {
		id, path, agent, machine, owner, archive string
		dataVersion                              int
		imageText                                bool
	}
	var pages []legacyPage
	for rows.Next() {
		var page legacyPage
		if err := rows.Scan(&page.id, &page.path, &page.agent, &page.machine, &page.owner, &page.archive, &page.dataVersion, &page.imageText); err != nil {
			return fmt.Errorf("reading legacy Codex pages: %w", err)
		}
		pages = append(pages, page)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading legacy Codex pages: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, old := range pages {
		syncScope := s.isFiltered() && !slices.ContainsFunc(batch, func(sess db.Session) bool { return sess.ID == old.id })
		prefixEnd := strings.LastIndex(old.id, ":") + 1
		key := parser.CodexSessionUUIDFromPath(old.path)
		oldKey := old.id[prefixEnd:]
		keyThread := parser.CodexThreadIDFromSessionKey(key)
		version := old.dataVersion
		// A row raised for its image text hides its parser version.
		stamped := old.imageText && version == db.ImageTextDataVersion
		if stamped {
			version = 0
		}
		threadShape := version < 131 && keyThread == oldKey
		rolloutShape := version < 134 && keyThread != key && key == keyThread+"_"+oldKey
		migratePage := old.path != "" && key != "" && key != oldKey && (threadShape || rolloutShape)
		if migratePage && (stamped || rolloutShape && !threadShape) {
			// The filename alone cannot tell a legacy page from one the parser
			// rejected (header session_id differs from the filename thread). The
			// local archive agrees with the fresh parse: only a legacy page has
			// a canonical row here. Otherwise the remote row is a plain session.
			canonical, err := s.local.GetArtifactExportSession(ctx, old.id[:prefixEnd]+key)
			if err != nil {
				return fmt.Errorf("reading retained Codex page: %w", err)
			}
			migratePage = canonical != nil && canonical.Agent == old.agent
		}
		if !syncScope && !migratePage {
			continue
		}
		if !sameSessionOwner(
			old.owner, old.machine, markerID,
			db.MirroredSessionMachine(threads[old.id], s.machine), legacyMarkerMachines,
		) {
			continue
		}
		head, err := s.local.GetArtifactExportSession(ctx, old.id)
		if err != nil {
			return fmt.Errorf("reading original Codex rollout: %w", err)
		}
		if syncScope && head != nil && head.Agent == old.agent && threads[old.id].Agent == old.agent &&
			(old.archive == "" || old.archive == s.archiveID) && projectFailsFilter(head.Project, s.projects, s.excludeProjects) {
			// A filtered page restore still ends its source's thread scope.
			// Publish that dependency without the excluded project's content.
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET
				trash_includes_codex_pages = CASE
					WHEN deleted_at IS DISTINCT FROM source_deleted_at
						OR trash_includes_codex_pages IS DISTINCT FROM source_trash_includes_codex_pages
					THEN trash_includes_codex_pages ELSE $2 END,
				source_trash_includes_codex_pages = $2, updated_at = NOW()
				WHERE id = $1 AND source_trash_includes_codex_pages IS DISTINCT FROM $2`, old.id, head.TrashIncludesCodexPages); err != nil {
				return fmt.Errorf("publishing Codex source trash scope: %w", err)
			}
		}
		if !migratePage {
			continue
		}
		pins, err := snapshotPinnedMessages(ctx, tx, old.id, 0)
		if err != nil {
			return err
		}
		// An unpinned thread with a real original rollout is replaced normally,
		// even if the old page has since been removed or filtered out locally.
		hasHead := head != nil && head.FilePath != nil
		if hasHead && len(pins) == 0 {
			continue
		}
		if old.archive != "" && old.archive != s.archiveID {
			return errors.New("cannot migrate Codex pages from another source archive")
		}
		pageID := old.id[:prefixEnd] + key
		// Keep parser-owned names separate from user renames when publishing.
		page, err := s.local.GetArtifactExportSession(ctx, pageID)
		if err != nil {
			return fmt.Errorf("reading retained Codex page: %w", err)
		}
		if page == nil || page.Agent != old.agent {
			return fmt.Errorf("cannot replace legacy Codex thread: retained page %s is unavailable", pageID)
		}
		storedPage, err := s.local.GetSessionFull(ctx, pageID)
		if err != nil {
			return fmt.Errorf("reading retained Codex page links: %w", err)
		}
		if storedPage == nil {
			return fmt.Errorf("cannot replace legacy Codex thread: retained page %s is unavailable", pageID)
		}
		page.PRLinks = storedPage.PRLinks
		if projectFailsFilter(page.Project, s.projects, s.excludeProjects) {
			return fmt.Errorf(
				"push stopped: Codex thread %s has pins or other edits that must move to its page in project %q, "+
					"which this push excludes, so the thread was kept; add that project to --projects or the projects setting, "+
					"or remove it from --exclude-projects or the exclude_projects setting",
				old.id, page.Project)
		}
		var pageExists, pageWasTrashed bool
		var priorDeletedAt sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT deleted_at FROM sessions WHERE id = $1`, pageID).Scan(&priorDeletedAt)
		switch {
		case err == nil:
			pageExists = true
			pageWasTrashed = priorDeletedAt.Valid
		case errors.Is(err, sql.ErrNoRows):
		default:
			return fmt.Errorf("checking retained Codex page: %w", err)
		}
		// Apply a selected empty anchor's current trash scope before the page
		// can inherit it. Its messages remain available for pin matching.
		if head != nil && !hasHead && slices.ContainsFunc(batch, func(sess db.Session) bool { return sess.ID == old.id }) {
			if err := s.pushSessionWithImageText(ctx, tx, *head, markerID, legacyMarkerMachines); err != nil {
				return fmt.Errorf("publishing Codex trash anchor metadata: %w", err)
			}
		}
		if err := s.pushSessionWithImageText(ctx, tx, *page, markerID, legacyMarkerMachines); err != nil {
			return fmt.Errorf("publishing retained Codex page: %w", err)
		}
		if _, _, err := s.pushMessages(ctx, tx, pageID, true, nil, nil); err != nil {
			return err
		}
		if _, err := s.pushSecretFindings(ctx, tx, pageID); err != nil {
			return err
		}
		// The page row now carries current friction metadata, so the batch
		// loop would treat its findings as already pushed.
		if _, err := s.pushFrictionFindings(ctx, tx, pageID); err != nil {
			return err
		}
		if err := restorePinnedMessages(ctx, tx, pageID, pins); err != nil {
			return err
		}
		// SQLite may keep a thread row without a file as a trash-scope anchor.
		// It does not represent a surviving original rollout.
		if !hasHead {
			if err := retireCodexPageThread(ctx, tx, old.id, pageID, pageExists); err != nil {
				return err
			}
		}
		var nowDeletedAt sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM sessions WHERE id = $1`, pageID).Scan(&nowDeletedAt); err != nil {
			return fmt.Errorf("checking migrated Codex page trash state: %w", err)
		}
		pageNowTrashed := nowDeletedAt.Valid
		if (pageExists && pageWasTrashed != pageNowTrashed) || (!pageExists && pageNowTrashed) {
			if err := reconcilePGFrictionForSessionsTx(ctx, tx, []string{pageID}, false); err != nil {
				return fmt.Errorf("reconciling friction state for migrated Codex page %s: %w", pageID, err)
			}
		}
	}
	return nil
}

func retireCodexPageThread(ctx context.Context, tx *sql.Tx, threadID, pageID string, pageExists bool) error {
	// Existing page curation is newer than the old thread projection. For a
	// newly published page, transfer remote overrides while keeping the page's
	// source baselines, so the next push does not undo those choices.
	if !pageExists {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions page SET
				display_name = CASE WHEN NOT page.prompt_evidence_discarded
					AND old.display_name IS DISTINCT FROM old.source_display_name
					THEN old.display_name ELSE page.display_name END,
				deleted_at = CASE WHEN old.deleted_at IS DISTINCT FROM old.source_deleted_at
					THEN old.deleted_at ELSE page.deleted_at END,
				deletion_cause = CASE WHEN old.deleted_at IS DISTINCT FROM old.source_deleted_at
					THEN old.deletion_cause ELSE page.deletion_cause END
			FROM sessions old WHERE page.id = $1 AND old.id = $2`, pageID, threadID); err != nil {
			return fmt.Errorf("moving Codex page curation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO starred_sessions (session_id, created_at)
			SELECT $1, created_at FROM starred_sessions WHERE session_id = $2
			ON CONFLICT (session_id) DO NOTHING`, pageID, threadID); err != nil {
			return fmt.Errorf("moving Codex page star: %w", err)
		}
	}
	if err := clearSessionVectorsTx(ctx, tx, threadID); err != nil {
		return err
	}
	// Cascades discard all duplicate content and derived usage. A trashed
	// thread-wide scope still needs an empty anchor for returning pages and
	// restore/purge; retain its ownership and source/remote trash baselines.
	// Run the commit_links cleanup, session delete, and anchor re-insert as
	// separate statements in tx so CockroachDB does not reject either a
	// columnless DML CTE or multiple mutations of sessions in one statement.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM commit_links
		WHERE NOT retained AND session_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM sessions
			WHERE id = $1 AND trash_includes_codex_pages AND deleted_at IS NOT NULL
		  )`, threadID); err != nil {
		return fmt.Errorf("clearing retired Codex thread commit links: %w", err)
	}
	var (
		retiredID                     string
		machine                       string
		ownerMarker                   string
		project                       string
		agent                         string
		createdAt                     sql.NullTime
		deletedAt                     sql.NullTime
		sourceDeletedAt               sql.NullTime
		deletionCause                 sql.NullString
		trashIncludesCodexPages       bool
		sourceTrashIncludesCodexPages bool
		sourceArchiveID               string
		sourceDatabaseGeneration      string
	)
	err := tx.QueryRowContext(ctx, `
		DELETE FROM sessions WHERE id = $1
		RETURNING id, machine, owner_marker, project, agent, created_at,
			deleted_at, source_deleted_at, deletion_cause,
			trash_includes_codex_pages, source_trash_includes_codex_pages,
			source_archive_id, source_database_generation`, threadID).Scan(
		&retiredID, &machine, &ownerMarker, &project, &agent, &createdAt,
		&deletedAt, &sourceDeletedAt, &deletionCause,
		&trashIncludesCodexPages, &sourceTrashIncludesCodexPages,
		&sourceArchiveID, &sourceDatabaseGeneration,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("retiring duplicate Codex thread: %w", err)
	}
	if err == nil && trashIncludesCodexPages && deletedAt.Valid {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (
				id, machine, owner_marker, project, agent, created_at,
				deleted_at, source_deleted_at, deletion_cause,
				trash_includes_codex_pages, source_trash_includes_codex_pages,
				source_archive_id, source_database_generation, data_version)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 131)`,
			retiredID, machine, ownerMarker, project, agent, createdAt,
			deletedAt, sourceDeletedAt, deletionCause,
			trashIncludesCodexPages, sourceTrashIncludesCodexPages,
			sourceArchiveID, sourceDatabaseGeneration,
		); err != nil {
			return fmt.Errorf("retaining retired Codex thread anchor: %w", err)
		}
	}
	if err := reconcilePGFrictionForSessionsTx(ctx, tx, []string{threadID}, true); err != nil {
		return fmt.Errorf("reconciling friction state for retired Codex thread %s: %w", threadID, err)
	}
	return nil
}
