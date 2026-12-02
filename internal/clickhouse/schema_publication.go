package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// publicationSpecs names each table whose versions coexist until publication.
var publicationSpecs = []struct{ table, id, ordinal string }{
	{"messages", "session_id", "ordinal"},
	{"tool_calls", "session_id", "message_ordinal"},
	{"tool_result_events", "session_id", "tool_call_message_ordinal"},
	{"image_text", "session_id", "message_ordinal"},
	{"usage_messages", "session_id", "ordinal"},
	{"usage_events", "session_id", ""},
	{"session_plan_usage", "session_id", ""},
	{"session_usage_totals", "session_id", ""},
	{usageSessionSnapshotTable, "id", ""},
}

func publicationTable(name string) bool {
	for _, spec := range publicationSpecs {
		if spec.table == name {
			return true
		}
	}
	return false
}

// publishedRowPredicate selects the rows named by a session's publication.
func publishedRowPredicate(alias, ordinal string) string {
	predicate := alias + ".push_version = s.rows_version"
	if ordinal != "" {
		column := alias + "." + ordinal
		predicate += " OR if(empty(s.kept_versions), " + alias + ".push_version BETWEEN s.content_version AND s.rows_version, arrayExists((v, n) -> v = " + alias + ".push_version AND " + column + " <= n, s.kept_versions, s.kept_ordinals))"
	}
	return predicate
}

// upgradePublicationTables adds a new sorting-key column in the same ALTER
// as the key change. ClickHouse can do this without copying the table.
func upgradePublicationTables(ctx context.Context, conn *sql.DB, existing map[string]map[string]string) error {
	for _, publication := range publicationSpecs {
		_, key := publicationKey(publication.table)
		spec := tableSpec{name: publication.table, orderBy: key[:len(key)-1]}
		if _, ok := existing[spec.name]; !ok {
			continue
		}
		var sortingKey string
		if err := conn.QueryRowContext(ctx, "SELECT sorting_key FROM system.tables WHERE database = currentDatabase() AND name = ?", spec.name).Scan(&sortingKey); err != nil {
			return fmt.Errorf("reading sorting key for %s: %w", spec.name, err)
		}
		if !strings.Contains(sortingKey, "publication") {
			if _, has := existing[spec.name]["publication"]; has {
				if _, err := conn.ExecContext(ctx, "ALTER TABLE "+spec.name+" DROP COLUMN publication"); err != nil {
					return fmt.Errorf("removing incomplete publication column from %s: %w", spec.name, err)
				}
			}
			order := append(append([]string(nil), spec.orderBy...), "publication")
			query := "ALTER TABLE " + spec.name + " ADD COLUMN publication UInt64, MODIFY ORDER BY (" + strings.Join(order, ", ") + ")"
			if _, err := conn.ExecContext(ctx, query); err != nil {
				return fmt.Errorf("adding publication key to %s: %w", spec.name, err)
			}
		}
		var defaultExpression string
		if err := conn.QueryRowContext(ctx, "SELECT default_expression FROM system.columns WHERE database = currentDatabase() AND table = ? AND name = 'publication'", spec.name).Scan(&defaultExpression); err != nil {
			return fmt.Errorf("reading publication default on %s: %w", spec.name, err)
		}
		if defaultExpression != "push_version" {
			if _, err := conn.ExecContext(ctx, "ALTER TABLE "+spec.name+" MODIFY COLUMN publication UInt64 DEFAULT push_version"); err != nil {
				return fmt.Errorf("setting publication default on %s: %w", spec.name, err)
			}
		}
	}
	return nil
}

func ensurePublishedViews(ctx context.Context, conn *sql.DB) error {
	for _, view := range publicationSpecs {
		predicate := publishedRowPredicate("d", view.ordinal)
		if view.table == usageSessionSnapshotTable {
			predicate = "d.push_version = s.push_version"
		}
		columns := "d.*"
		if view.table == usageSessionSnapshotTable {
			columns += ", d.usage_facts, d.usage_recorded_costs, d.prepares_usage"
		}
		query := "CREATE OR REPLACE VIEW published_" + view.table + " AS SELECT " + columns + " FROM " + view.table + " AS d INNER JOIN sessions AS s ON d." + view.id + " = s.id WHERE (" + predicate + ")"
		if _, err := conn.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("creating published view for %s: %w", view.table, err)
		}
	}
	return nil
}
