package postgres

import "context"

// Scope and candidate are SQL aliases for a thread decision and a page. Old
// permanent exclusions have no owner; retain their original global meaning.
// Marker-less sessions also recognize machine names retained across renames.
const pgCodexScopeOwnerMatchSQL = `(
 scope.owner_marker IS NULL
 OR (scope.owner_marker <> '' AND scope.owner_marker = candidate.owner_marker)
 OR (scope.owner_marker = '' AND (
   scope.machine IN (candidate.machine, '', 'local')
   OR EXISTS (
     SELECT 1 FROM sync_metadata m
     WHERE (m.key = 'push_marker:' || candidate.owner_marker
       OR strpos(m.key, 'push_marker:' || candidate.owner_marker || ':scope:') = 1)
       AND m.value = scope.machine)
   OR EXISTS (
     SELECT 1 FROM sync_metadata m
     WHERE CASE WHEN m.key = 'push_marker_machine_aliases:' || candidate.owner_marker
       OR strpos(m.key, 'push_marker_machine_aliases:' || candidate.owner_marker || ':scope:') = 1
       THEN m.value::jsonb ? scope.machine ELSE FALSE END)
 )))`

// A scope match must not become a global exact-ID tombstone or delete a row
// owned by another archive when its excluded source next attempts a push.
// It returns the session IDs that were actually deleted.
func deletePGScopedExcludedSessionRows(ctx context.Context, pg pgSessionQueryExecer, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := pg.QueryContext(ctx, `DELETE FROM sessions candidate USING excluded_sessions scope
		WHERE candidate.id = ANY($1) AND candidate.provenance_kind = 'legacy'
			AND scope.include_codex_pages AND left(right(candidate.id, 37), 1) = '_'
			AND scope.id = left(candidate.id, -37)
			AND (scope.agent IS NULL OR scope.agent = candidate.agent)
			AND `+pgCodexScopeOwnerMatchSQL+` RETURNING candidate.id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deleted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(deleted) > 0 {
		if _, err := pg.ExecContext(ctx,
			`DELETE FROM commit_links WHERE NOT retained AND session_id = ANY($1)`,
			deleted,
		); err != nil {
			return nil, err
		}
	}
	return deleted, nil
}
