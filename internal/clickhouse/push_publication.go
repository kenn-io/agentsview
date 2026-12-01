package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

const publicationCleanupKeyBase = "agentsview_publication_cleanup"

var publicationTables = []string{
	"messages", "tool_calls", "tool_result_events", "image_text", "usage_messages",
	"usage_events", "session_plan_usage", "session_usage_totals", usageSessionSnapshotTable,
}

func publicationKey(table string) (string, []string) {
	if table == "usage_messages" {
		return "session_id", append(slices.Clone(usageMessagesOrderBy), "publication")
	}
	if table == usageSessionSnapshotTable {
		return "id", []string{"id", "publication"}
	}
	spec, _ := tableByName(table)
	return "session_id", append(slices.Clone(spec.orderBy), "publication")
}

// cleanupPublication keeps exactly the rows named by the current session row.
// The version bound prevents this push from deleting a later push's rows.
func (s *Sync) cleanupPublication(ctx context.Context, ids []string, version uint64) error {
	if s.hooks != nil && s.hooks.beforePublicationCleanup != nil {
		if err := s.hooks.beforePublicationCleanup(); err != nil {
			return err
		}
	}
	for batch := range idBatches(uniqueIDs(ids)) {
		placeholders, idArgs := inArgs(batch)
		for _, table := range publicationTables {
			id, key := publicationKey(table)
			keys := strings.Join(key, ", ")
			query := "DELETE FROM " + table + " WHERE " + id + " IN (" + placeholders + ") AND push_version <= ? AND (" + keys + ") NOT IN (SELECT " + keys + " FROM published_" + table + " WHERE " + id + " IN (" + placeholders + ") SETTINGS final = 1) SETTINGS lightweight_deletes_sync = 2"
			args := slices.Concat(idArgs, []any{version}, idArgs)
			if _, err := s.conn.ExecContext(ctx, query, args...); err != nil {
				return fmt.Errorf("cleaning publication rows in %s: %w", table, err)
			}
		}
	}
	return nil
}

func (s *Sync) resumePublicationCleanup(ctx context.Context, from, through uint64) error {
	var parts []string
	for _, table := range publicationTables {
		id, _ := publicationKey(table)
		parts = append(parts, fmt.Sprintf("SELECT %s AS id FROM %s WHERE push_version >= %d AND push_version <= %d", id, table, from, through))
	}
	ids, err := func() ([]string, error) {
		rows, err := s.conn.QueryContext(ctx, "SELECT DISTINCT id FROM ("+strings.Join(parts, " UNION ALL ")+")")
		if err != nil {
			return nil, fmt.Errorf("finding pending publication rows: %w", err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}()
	if err != nil {
		return err
	}
	return s.cleanupPublication(ctx, ids, through)
}
