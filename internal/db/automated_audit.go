package db

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/parser"
)

const automationAuditPrefixBytes = AutomationEvidencePrefixBytes

// ParentlessWorkerSQL is the stored-row equivalent of parser.PromoteParentlessWorker.
const ParentlessWorkerSQL = `session_kind = 'non-interactive'
 AND COALESCE(parent_session_id, '') = '' AND COALESCE(relationship_type, '') = ''`

const parentlessRelationshipSQL = `IIF(sessions.session_kind = 'non-interactive', 'subagent', '')`

// parserRelationshipSQL restores parser provenance, falling back to kind for legacy rows.
const parserRelationshipSQL = `COALESCE(sessions.parser_relationship_type, ` + parentlessRelationshipSQL + `)`

// legacyRelationshipInferredSQL backfills relationship_inferred for rows
// written before the column existed, mirroring relationshipInferred. Stored
// rows do not keep the parser's relationship from before parentless
// promotion, so a Grok child that its summary marked as a subagent cannot be
// told apart from a promoted headless run. Grok rows count as explicit
// children: re-deriving them would need a parser data version bump to reparse
// every Grok source, and a legacy Grok worker stays a subagent as it did
// before automated headless runs were cleared.
const legacyRelationshipInferredSQL = `COALESCE(parser_parent_session_id, '') = ''
 AND substr(id, instr(id, '~') + 1, 6) <> 'agent-'
 AND substr(COALESCE(source_session_id, ''), instr(COALESCE(source_session_id, ''), '~') + 1, 6) <> 'agent-'
 AND COALESCE(parser_relationship_type,
	IIF(COALESCE(relationship_type, '') = '' AND session_kind = 'non-interactive', 'subagent', relationship_type)) = 'subagent'
 AND (entrypoint = 'sdk-cli' OR (session_kind = 'non-interactive' AND agent <> 'grok'))`

// legacySpawnLinkedSQL backfills spawn_linked for rows that a spawn edge or an
// applied launcher link already gives a parent.
var legacySpawnLinkedSQL = spawnEdgeExistsSQL("sessions") + `
 OR (COALESCE(parser_parent_session_id, '') = ''
	AND EXISTS (SELECT 1 FROM session_external_parents ep
		WHERE ep.session_id = sessions.id AND ep.parent_session_id = sessions.parent_session_id))`

// clearableHeadlessWorkerSQL reports whether a parentless session counts as
// Automated instead of as a subagent: automated is an SQL boolean for the
// automation verdict, the parser marked it subagent only from its headless
// shape, and no spawn edge or launcher link has ever given it a parent.
func clearableHeadlessWorkerSQL(automated string) string {
	return `(` + automated + `)
	 AND sessions.relationship_inferred = 1
	 AND COALESCE(sessions.parent_session_id, '') = ''
	 AND sessions.spawn_linked = 0
	 AND NOT ` + spawnEdgeExistsSQL("sessions")
}

// unlinkedRelationshipSQL is the relationship a session takes when a launcher
// link stops applying to it and spawnLinked is its spawn record afterwards.
// Callers guarantee there is no spawn edge.
func unlinkedRelationshipSQL(spawnLinked string) string {
	return `IIF(sessions.is_automated = 1 AND sessions.relationship_inferred = 1 AND (` + spawnLinked + `) = 0, '', ` + parserRelationshipSQL + `)`
}

// effectiveParentlessRelationshipSQL is unlinkedRelationshipSQL for a session
// whose spawn record stays as stored.
var effectiveParentlessRelationshipSQL = unlinkedRelationshipSQL("sessions.spawn_linked")

// applyUsageOnlyMetadataAutomation applies positive metadata-based automation
// rules in usage-only archives where prompt text has been discarded. Existing
// prompt-derived verdicts are preserved when metadata does not match.
func applyUsageOnlyMetadataAutomation(ctx context.Context, w *WriteHandle, onlyAudited bool) error {
	auditFilter := ""
	if onlyAudited {
		auditFilter = " AND automation_audit = 1"
	}
	return applyMetadataRules(ctx, w, auditFilter)
}

func applyMetadataRules(ctx context.Context, w *WriteHandle, filter string, args ...any) error {
	args = append([]any{parser.SessionKindRoborev, parser.SessionKindMuseBackground, parser.SessionKindRoborev}, args...)
	if _, err := w.Exec(ctx, `UPDATE sessions
		SET is_automated = 1, local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE is_automated = 0
		  AND (session_kind IN (?, ?) OR entrypoint = ?)`+filter, args...,
	); err != nil {
		return fmt.Errorf("applying metadata automation in usage-only archive: %w", err)
	}
	return nil
}

func reconcileParentlessWorkers(ctx context.Context, w *WriteHandle, onlyAudited bool) error {
	if err := promoteParentlessWorkers(ctx, w); err != nil {
		return err
	}
	filter := ""
	if onlyAudited {
		filter = " AND automation_audit = 1"
	}
	return reconcileWorkerRelationships(ctx, w, filter)
}

func promoteParentlessWorkers(ctx context.Context, w *WriteHandle) error {
	clearable := clearableHeadlessWorkerSQL("sessions.is_automated = 1")
	if _, err := w.Exec(ctx, `UPDATE sessions
		SET relationship_type = 'subagent', local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE `+ParentlessWorkerSQL+` AND NOT (`+clearable+`)`); err != nil {
		return fmt.Errorf("promoting parentless workers: %w", err)
	}
	return nil
}

func reconcileWorkerRelationships(ctx context.Context, w *WriteHandle, auditFilter string, args ...any) error {
	clearable := clearableHeadlessWorkerSQL("sessions.is_automated = 1")
	if _, err := w.Exec(ctx, `UPDATE sessions
		SET relationship_type = '',
			parser_relationship_type = COALESCE(parser_relationship_type, 'subagent'),
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE relationship_type = 'subagent'
		  AND `+clearable+auditFilter, args...); err != nil {
		return fmt.Errorf("clearing automated parentless workers: %w", err)
	}
	if _, err := w.Exec(ctx, `UPDATE sessions
		SET relationship_type = 'subagent', local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE COALESCE(relationship_type, '') = ''
		  AND COALESCE(parent_session_id, '') = ''
		  AND parser_relationship_type = 'subagent'
		  AND NOT (`+clearable+`)`+auditFilter, args...); err != nil {
		return fmt.Errorf("restoring parentless workers: %w", err)
	}
	return nil
}

type boundedAutomationText struct {
	prefix         sql.RawBytes
	fullByteLength sql.NullInt64
}

func (text boundedAutomationText) evidence() AutomationTextEvidence {
	return AutomationTextEvidence{
		Prefix:         text.prefix,
		FullByteLength: text.fullByteLength.Int64,
		Valid:          text.fullByteLength.Valid,
	}
}

func auditAutomatedFull(ctx context.Context,
	q MessageRowsQuerier,
	patterns automationPatternSnapshot,
) (setIDs, clearIDs []string, err error) {
	rows, err := q.QueryContext(ctx, "SELECT id FROM sessions")
	if err != nil {
		return nil, nil, fmt.Errorf("listing automated backfill candidates: %w", err)
	}
	ids, err := ScanStrings(rows)
	if err != nil {
		return nil, nil, err
	}
	return auditAutomatedIDs(ctx, q, patterns, ids)
}

const auditAutomatedMatchingHashSQL = `SELECT
			s.id,
			s.session_kind,
			s.entrypoint,
			s.user_message_count,
			s.is_automated,
			substr(CAST(first_user.content AS BLOB), 1, ?)
				AS first_user_prefix,
			octet_length(first_user.content) AS first_user_length,
			first_user.source_subtype AS first_user_subtype,
			CASE
				WHEN s.user_message_count <= 1
				 AND s.first_message IS NOT NULL
				THEN substr(CAST(s.first_message AS BLOB), 1, ?)
			END AS first_message_prefix,
			CASE
				WHEN s.user_message_count <= 1
				 AND s.first_message IS NOT NULL
				THEN octet_length(s.first_message)
			END AS first_message_length
		 FROM sessions s
		 LEFT JOIN messages first_user ON first_user.id =
			CASE WHEN s.user_message_count <= 1 THEN (
				SELECT m.id
				FROM messages m
				WHERE m.session_id = s.id
				  AND m.role = 'user'
				  AND m.source_subtype <> 'tool_result'
				  AND m.is_system = 0
				  AND TRIM(m.content) <> ''
				ORDER BY m.ordinal
				LIMIT 1
			) END
		 WHERE s.automation_audit = 1`

func auditFlaggedBatch(ctx context.Context, w *WriteHandle, patterns automationPatternSnapshot) (bool, error) {
	rows, err := w.Query(ctx, "SELECT id FROM sessions WHERE automation_audit = 1 LIMIT ?", automatedBatchSize)
	if err != nil {
		return false, err
	}
	ids, err := ScanStrings(rows)
	if err != nil {
		return false, err
	}
	if len(ids) == 0 {
		return true, promoteParentlessWorkers(ctx, w)
	}
	ph, args := InPlaceholders(ids)
	filter := " AND id IN " + ph
	if w.owner.UsageOnlyStorage() {
		err = applyMetadataRules(ctx, w, filter, args...)
	} else {
		var setIDs, clearIDs []string
		setIDs, clearIDs, err = auditFlaggedSessions(ctx, w, patterns, " AND s.id IN "+ph, args...)
		if err == nil {
			err = applyAutomationChanges(ctx, w, setIDs, clearIDs)
		}
	}
	if err != nil {
		return false, err
	}
	if err := reconcileWorkerRelationships(ctx, w, filter, args...); err != nil {
		return false, err
	}
	_, err = w.Exec(ctx, clearAutomationAuditSQL+filter, args...)
	return false, err
}

func auditFlaggedSessions(ctx context.Context, w *WriteHandle, patterns automationPatternSnapshot, filter string, args ...any) (setIDs, clearIDs []string, err error) {
	args = append([]any{automationAuditPrefixBytes, automationAuditPrefixBytes}, args...)
	rows, err := w.Query(ctx, auditAutomatedMatchingHashSQL+filter, args...)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"querying bounded automated audit candidates: %w", err,
		)
	}
	defer rows.Close()

	var unresolved []string
	for rows.Next() {
		var (
			id               string
			sessionKind      string
			entrypoint       string
			userMessageCount int
			rowAutomated     bool
			firstUser        boundedAutomationText
			firstMessage     boundedAutomationText
			firstUserSubtype sql.NullString
		)
		if err := rows.Scan(
			&id,
			&sessionKind,
			&entrypoint,
			&userMessageCount,
			&rowAutomated,
			&firstUser.prefix,
			&firstUser.fullByteLength,
			&firstUserSubtype,
			&firstMessage.prefix,
			&firstMessage.fullByteLength,
		); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf(
				"scanning bounded automated audit candidate: %w", err,
			)
		}
		if IsAutomatedSessionMetadata(sessionKind, entrypoint) {
			setIDs, clearIDs = AppendAutomationFlagChange(
				setIDs, clearIDs, id, rowAutomated, true,
			)
			continue
		}

		want, conclusive := patterns.verdictFromEvidence(
			userMessageCount, firstUser.evidence(), firstMessage.evidence(),
			firstUserSubtype.String == parser.SourceSubtypeAcceptedPlan,
		)
		if !conclusive {
			unresolved = append(unresolved, id)
			continue
		}
		setIDs, clearIDs = AppendAutomationFlagChange(
			setIDs, clearIDs, id, rowAutomated, want,
		)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}

	moreSet, moreClear, err := auditAutomatedIDs(ctx, w, patterns, unresolved)
	return append(setIDs, moreSet...), append(clearIDs, moreClear...), err
}

func auditAutomatedIDs(ctx context.Context, q MessageRowsQuerier, patterns automationPatternSnapshot, ids []string) (setIDs, clearIDs []string, err error) {
	err = QueryChunked(ids, func(ids []string) error {
		placeholders, args := InPlaceholders(ids)
		fullRows, err := q.QueryContext(ctx,
			`SELECT
				s.id,
				s.session_kind,
				s.entrypoint,
				s.first_message,
				s.user_message_count,
				s.is_automated,
				first_user.content AS first_user_message,
				first_user.source_subtype AS first_user_subtype
			 FROM sessions s
			 LEFT JOIN messages first_user ON first_user.id = (
				SELECT m.id
				FROM messages m
				WHERE m.session_id = s.id
				  AND m.role = 'user'
				  AND m.source_subtype <> 'tool_result'
				  AND m.is_system = 0
				  AND TRIM(m.content) <> ''
				ORDER BY m.ordinal
				LIMIT 1
			)
			 WHERE s.id IN `+placeholders,
			args...,
		)
		if err != nil {
			return fmt.Errorf(
				"querying automated audit candidates: %w", err,
			)
		}
		defer fullRows.Close()
		batchSet, batchClear, scanErr := scanFullAutomationCandidates(
			fullRows, patterns,
		)
		if closeErr := fullRows.Close(); scanErr == nil && closeErr != nil {
			scanErr = closeErr
		}
		if scanErr != nil {
			return scanErr
		}
		setIDs = append(setIDs, batchSet...)
		clearIDs = append(clearIDs, batchClear...)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return setIDs, clearIDs, nil
}

func scanFullAutomationCandidates(
	rows *sql.Rows,
	patterns automationPatternSnapshot,
) (setIDs, clearIDs []string, err error) {
	for rows.Next() {
		var (
			id           string
			sessionKind  string
			entrypoint   string
			firstMessage sql.NullString
			firstUser    sql.NullString
			userCount    int
			rowAutomated bool
			subtype      sql.NullString
		)
		if err := rows.Scan(
			&id, &sessionKind, &entrypoint,
			&firstMessage, &userCount, &rowAutomated, &firstUser, &subtype,
		); err != nil {
			return nil, nil, fmt.Errorf(
				"scanning automated audit candidate: %w", err,
			)
		}
		want := IsAutomatedSessionMetadata(sessionKind, entrypoint) ||
			patterns.matchesTextCandidates(
				userCount, firstUser, firstMessage,
				subtype.String == parser.SourceSubtypeAcceptedPlan,
			)
		setIDs, clearIDs = AppendAutomationFlagChange(
			setIDs, clearIDs, id, rowAutomated, want,
		)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return setIDs, clearIDs, nil
}

// AppendAutomationFlagChange adds id to setIDs or clearIDs when the stored
// automated flag differs from want.
func AppendAutomationFlagChange(
	setIDs, clearIDs []string,
	id string,
	rowAutomated, want bool,
) ([]string, []string) {
	if want && !rowAutomated {
		setIDs = append(setIDs, id)
	} else if !want && rowAutomated {
		clearIDs = append(clearIDs, id)
	}
	return setIDs, clearIDs
}
