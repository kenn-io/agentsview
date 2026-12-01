package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// publicationTable names the tables whose versions must coexist until a
// session row publishes one of them.
func publicationTable(name string) bool {
	switch name {
	case "messages", "tool_calls", "tool_result_events", "image_text", "usage_events", "usage_messages", "session_plan_usage", "session_usage_totals", usageSessionSnapshotTable:
		return true
	default:
		return false
	}
}

// upgradePublicationTables adds a new sorting-key column in the same ALTER
// as the key change. ClickHouse can do this without copying the table.
func upgradePublicationTables(ctx context.Context, conn *sql.DB, existing map[string]map[string]string) error {
	var specs []tableSpec
	for _, spec := range mirrorTables {
		if publicationTable(spec.name) {
			specs = append(specs, spec)
		}
	}
	specs = append(specs, tableSpec{name: "usage_messages", orderBy: usageMessagesOrderBy}, tableSpec{name: usageSessionSnapshotTable, orderBy: []string{"id"}})
	for _, spec := range specs {
		if _, ok := existing[spec.name]; !ok {
			continue
		}
		var sortingKey string
		if err := conn.QueryRowContext(ctx, "SELECT sorting_key FROM system.tables WHERE database = currentDatabase() AND name = ?", spec.name).Scan(&sortingKey); err != nil {
			return fmt.Errorf("reading sorting key for %s: %w", spec.name, err)
		}
		if strings.Contains(sortingKey, "publication") {
			continue
		}
		order := append(append([]string(nil), spec.orderBy...), "publication")
		query := "ALTER TABLE " + spec.name + " ADD COLUMN publication UInt64, MODIFY ORDER BY (" + strings.Join(order, ", ") + ")"
		if _, err := conn.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("adding publication key to %s: %w", spec.name, err)
		}
	}
	return nil
}

func ensurePublishedViews(ctx context.Context, conn *sql.DB) error {
	for _, view := range []struct{ table, id, rule string }{
		{"messages", "session_id", "d.ordinal"},
		{"tool_calls", "session_id", "d.message_ordinal"},
		{"tool_result_events", "session_id", "d.tool_call_message_ordinal"},
		{"image_text", "session_id", "d.message_ordinal"},
		{"usage_messages", "session_id", "d.ordinal"},
		{"usage_events", "session_id", ""},
		{"session_plan_usage", "session_id", ""},
		{"session_usage_totals", "session_id", ""},
		{usageSessionSnapshotTable, "id", "snapshot"},
	} {
		predicate := "d.push_version = s.rows_version"
		if view.rule == "snapshot" {
			predicate = "d.push_version = s.push_version"
		} else if view.rule != "" {
			predicate += " OR (" + view.rule + " <= s.kept_through_ordinal AND if(empty(s.kept_versions), d.push_version BETWEEN s.content_version AND s.rows_version, arrayExists((v, n) -> v = d.push_version AND " + view.rule + " <= n, s.kept_versions, s.kept_ordinals)))"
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
