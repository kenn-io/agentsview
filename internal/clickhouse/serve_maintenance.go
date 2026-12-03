package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// serveBaseResult records which newly added snapshot materialized columns need
// asynchronous MATERIALIZE COLUMN mutations in RunServeMaintenanceOn.
type serveBaseResult struct {
	materializePreparesUsage bool
	materializeRecordedCosts bool
}

// EnsureServeBaseSchema prepares only the minimal database, table, column, and
// view DDL required before clickhouse serve opens NewStore and binds HTTP.
// Heavy mutations, LowCardinality conversions, skipping index materializations,
// snapshot table rebuilds (EXCHANGE TABLES), usage/terminal backfills,
// prepared-usage view waits, and dialogue deduplication run asynchronously in
// RunServeMaintenanceOn after HTTP readiness.
func EnsureServeBaseSchema(ctx context.Context, t Target) (serveBaseResult, error) {
	database, err := t.DatabaseName()
	if err != nil {
		return serveBaseResult{}, err
	}
	admin, err := OpenForAdmin(ctx, t)
	if err != nil {
		return serveBaseResult{}, err
	}
	_, err = admin.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+database)
	admin.Close()
	if err != nil {
		return serveBaseResult{}, fmt.Errorf("creating clickhouse database %s: %w", database, err)
	}
	conn, err := Open(ctx, t)
	if err != nil {
		return serveBaseResult{}, err
	}
	defer conn.Close()
	return EnsureServeBaseSchemaOn(ctx, conn)
}

// EnsureServeBaseSchemaOn runs fast base DDL on an open mirror connection so
// clickhouse serve can bind HTTP without running heavy mutations or full-table
// copies before readiness.
func EnsureServeBaseSchemaOn(ctx context.Context, conn *sql.DB) (serveBaseResult, error) {
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return serveBaseResult{}, err
	}
	for _, t := range mirrorTables {
		cols, ok := existing[t.name]
		if !ok {
			if _, err := conn.ExecContext(ctx, t.createSQL()); err != nil {
				return serveBaseResult{}, fmt.Errorf("creating clickhouse table %s: %w", t.name, err)
			}
			continue
		}
		for _, c := range t.columns {
			if _, has := cols[c.name]; has {
				continue
			}
			if _, err := conn.ExecContext(ctx, t.addColumnSQL(c)); err != nil {
				return serveBaseResult{}, fmt.Errorf("adding clickhouse column %s.%s: %w", t.name, c.name, err)
			}
		}
	}
	if err := ensureUsageMessagesBase(ctx, conn); err != nil {
		return serveBaseResult{}, err
	}
	if err := movePricingMeta(ctx, conn); err != nil {
		return serveBaseResult{}, err
	}
	if err := typePricingTimes(ctx, conn); err != nil {
		return serveBaseResult{}, err
	}
	if err := ensureTerminalEventSnapshotsBase(ctx, conn); err != nil {
		return serveBaseResult{}, err
	}
	return ensureUsageSessionSnapshotsBase(ctx, conn)
}

func ensureUsageMessagesBase(ctx context.Context, conn *sql.DB) error {
	columns := []string{
		"session_id String", "ordinal Int64", "timestamp Nullable(DateTime64(6, 'UTC'))",
		"model " + tLowString, "provider_id " + tLowString, "claude_message_id String",
		"claude_request_id String", "source_uuid String", "push_version UInt64",
	}
	fields := []string{usageMessageFields}
	for _, column := range usageColumns {
		columns = append(columns, column.name+" "+column.typ)
		fields = append(fields, column.expression+" AS "+column.name)
	}
	columns = append(columns, usageRecordedCostColumn+" Nullable(Int64)")
	fields = append(fields, chRecordedCostSQL("token_usage")+" AS "+usageRecordedCostColumn)
	selection := strings.Join(fields, ", ")
	columns = append(columns, "revision UInt128")
	if _, err := conn.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS usage_messages ("+strings.Join(columns, ", ")+`)
		 ENGINE = ReplacingMergeTree(revision) ORDER BY (`+strings.Join(usageMessagesOrderBy, ", ")+`)
		 SETTINGS index_granularity = 64`); err != nil {
		return fmt.Errorf("creating stored usage messages: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE usage_messages ADD COLUMN IF NOT EXISTS "+
		usageRecordedCostColumn+" Nullable(Int64)"); err != nil {
		return fmt.Errorf("adding usage_messages.%s: %w", usageRecordedCostColumn, err)
	}
	if err := ensureView(ctx, conn, mirrorView{
		name:    "usage_messages_mv",
		clauses: "TO usage_messages",
		query:   "SELECT " + selection + ", toUInt128(push_version) * 2 + 1 AS revision FROM messages",
	}); err != nil {
		return err
	}
	const marker = "usage_messages_backfill"
	metadata, err := readMetadata(ctx, conn, marker)
	if err != nil {
		return err
	}
	if metadata[marker] == "1" {
		return nil
	}
	// Mark empty fresh mirrors complete immediately without a full-table scan.
	// Populated legacy mirrors missing this marker finish the backfill in
	// RunServeMaintenanceOn after HTTP readiness (while read-only serve roles
	// still reject incomplete mirrors in CheckSchemaCompat).
	var hasMessages uint8
	if err := conn.QueryRowContext(ctx, "SELECT count() > 0 FROM (SELECT 1 FROM messages LIMIT 1)").Scan(&hasMessages); err != nil {
		return fmt.Errorf("checking clickhouse messages for usage backfill: %w", err)
	}
	if hasMessages == 0 {
		return writeMetadata(ctx, conn, map[string]string{marker: "1"})
	}
	return nil
}

func ensureTerminalEventSnapshotsBase(ctx context.Context, conn *sql.DB) error {
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS terminal_event_snapshots (
   session_id String, push_version UInt64,
   last_terminal_at Nullable(DateTime64(6, 'UTC')), revision UInt128)
   ENGINE = ReplacingMergeTree(revision) ORDER BY session_id
   SETTINGS index_granularity = 64`); err != nil {
		return fmt.Errorf("creating terminal event snapshots: %w", err)
	}
	if err := ensureView(ctx, conn, terminalEventSnapshotView); err != nil {
		return err
	}
	const marker = "terminal_event_snapshots_backfill"
	metadata, err := readMetadata(ctx, conn, marker)
	if err != nil {
		return err
	}
	if metadata[marker] == "1" {
		return nil
	}
	var hasSessions uint8
	if err := conn.QueryRowContext(ctx, "SELECT count() > 0 FROM (SELECT 1 FROM sessions LIMIT 1)").Scan(&hasSessions); err != nil {
		return fmt.Errorf("checking clickhouse sessions for terminal event backfill: %w", err)
	}
	if hasSessions == 0 {
		return writeMetadata(ctx, conn, map[string]string{marker: "1"})
	}
	return nil
}

func ensureUsageSessionSnapshotsBase(ctx context.Context, conn *sql.DB) (serveBaseResult, error) {
	var result serveBaseResult
	spec, err := usageSessionSnapshotSpec()
	if err != nil {
		return result, err
	}
	var columns []string
	for _, column := range spec.columns {
		columns = append(columns, column.ddl())
	}
	columns = append(columns,
		"push_version UInt64",
		"revision UInt128 DEFAULT toUInt128(push_version) * 2 + 1",
	)
	factTypes := []string{"ordinal Int64", "timestamp Nullable(DateTime64(6, 'UTC'))", "model String", "provider_id String", "claude_message_id String", "claude_request_id String", "source_uuid String"}
	var factValues []string
	for _, field := range []string{"ordinal", "timestamp", "model", "provider_id", "claude_message_id", "claude_request_id", "source_uuid"} {
		factValues = append(factValues, "tupleElement(m,'"+field+"')")
	}
	for _, column := range usageColumns {
		typ := column.typ
		expression := strings.ReplaceAll(column.expression, "token_usage", "tupleElement(m,'token_usage')")
		if column.name != "usage_present" && column.name != "usage_web" {
			typ = "UInt32"
			expression = fmt.Sprintf("least(greatest(%s,0),%d)", expression, db.MaxPlausibleTokens)
		}
		factTypes = append(factTypes, column.name+" "+typ)
		factValues = append(factValues, expression)
	}
	columns = append(columns, "usage_facts Array(Tuple("+strings.Join(factTypes, ",")+
		")) MATERIALIZED arrayMap(m -> tuple("+strings.Join(factValues, ",")+"),usage_messages)",
		chSnapshotPreparesUsageColumn)
	_, err = conn.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+spec.name+" ("+
		strings.Join(columns, ",")+") ENGINE=ReplacingMergeTree(revision) ORDER BY id")
	if err != nil {
		return result, fmt.Errorf("creating complete usage snapshots: %w", err)
	}
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return result, err
	}
	for _, c := range spec.columns {
		if _, has := existing[spec.name][c.name]; has {
			continue
		}
		if _, err := conn.ExecContext(ctx, spec.addColumnSQL(c)); err != nil {
			return result, fmt.Errorf("adding clickhouse column %s.%s: %w", spec.name, c.name, err)
		}
	}
	// Add materialized columns without blocking on MATERIALIZE COLUMN;
	// RunServeMaintenanceOn schedules MATERIALIZE COLUMN after HTTP readiness.
	if _, has := existing[spec.name][chSnapshotPreparesUsage]; !has {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE "+usageSessionSnapshotTable+" ADD COLUMN IF NOT EXISTS "+chSnapshotPreparesUsageColumn); err != nil {
			return result, fmt.Errorf("adding %s.%s: %w", usageSessionSnapshotTable, chSnapshotPreparesUsage, err)
		}
		result.materializePreparesUsage = true
	}
	if _, has := existing[spec.name][usageRecordedCostsColumn]; !has {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE "+usageSessionSnapshotTable+" ADD COLUMN IF NOT EXISTS "+chSnapshotRecordedCostsColumn); err != nil {
			return result, fmt.Errorf("adding %s.%s: %w", usageSessionSnapshotTable, usageRecordedCostsColumn, err)
		}
		result.materializeRecordedCosts = true
	}
	return result, nil
}

// RunServeMaintenanceOn executes deferred ClickHouse schema maintenance
// (repartitioning, LowCardinality conversions, skipping indexes, pending
// usage/terminal backfills, snapshot column materialization and table
// rebuilds, prepared-usage refresh/projections, rollup checks, and dialogue
// deduplication) asynchronously after clickhouse serve is ready.
func RunServeMaintenanceOn(ctx context.Context, conn *sql.DB, base serveBaseResult) error {
	start := time.Now()
	log.Print("clickhouse serve: background schema maintenance started")
	if err := repartitionCacheTables(ctx, conn); err != nil {
		return err
	}
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return err
	}
	existingIndexes, err := readSkipIndexes(ctx, conn)
	if err != nil {
		return err
	}
	for _, t := range mirrorTables {
		cols, ok := existing[t.name]
		if !ok {
			continue
		}
		if err := convertToLowCardinality(ctx, conn, t.name, cols, t.columns); err != nil {
			return err
		}
		for _, i := range t.indexes {
			if _, has := existingIndexes[t.name][i.name]; has {
				continue
			}
			if err := addSkipIndex(ctx, conn, t.name, i); err != nil {
				return err
			}
		}
	}
	if err := ensureUsageMessages(ctx, conn, existing["usage_messages"]); err != nil {
		return err
	}
	if err := ensureTerminalEventSnapshots(ctx, conn); err != nil {
		return err
	}
	for _, i := range retiredSkipIndexes {
		if _, has := existingIndexes[i.table][i.name]; !has {
			continue
		}
		if err := dropSkipIndex(ctx, conn, i.table, i.name); err != nil {
			return err
		}
	}
	if spec, err := usageSessionSnapshotSpec(); err != nil {
		return err
	} else if err := convertToLowCardinality(ctx, conn, spec.name, existing[spec.name], spec.columns); err != nil {
		return err
	}
	if base.materializePreparesUsage {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE "+usageSessionSnapshotTable+" MATERIALIZE COLUMN "+chSnapshotPreparesUsage); err != nil {
			return fmt.Errorf("materializing %s.%s: %w", usageSessionSnapshotTable, chSnapshotPreparesUsage, err)
		}
	}
	if base.materializeRecordedCosts {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE "+usageSessionSnapshotTable+" MATERIALIZE COLUMN "+usageRecordedCostsColumn); err != nil {
			return fmt.Errorf("materializing %s.%s: %w", usageSessionSnapshotTable, usageRecordedCostsColumn, err)
		}
	}
	if err := rebuildUsageSnapshots(ctx, conn, usageSnapshotRebuildStale); err != nil {
		return err
	}
	if err := ensurePreparedUsage(ctx, conn); err != nil {
		return err
	}
	if err := ensureUsageRollup(ctx, conn); err != nil {
		return err
	}
	if err := dedupeStoredDialogue(ctx, conn); err != nil {
		return err
	}
	if err := writeMetadata(ctx, conn, map[string]string{
		schemaVersionKey:     strconv.Itoa(SchemaVersion),
		sourceDataVersionKey: strconv.Itoa(db.CurrentDataVersion()),
	}); err != nil {
		return err
	}
	log.Printf("clickhouse serve: background schema maintenance completed in %s", time.Since(start).Round(time.Millisecond))
	return nil
}
