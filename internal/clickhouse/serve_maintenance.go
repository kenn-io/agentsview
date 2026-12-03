package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strconv"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// serveBaseResult records which newly added snapshot materialized columns and
// derived-table backfills need asynchronous completion in RunServeMaintenanceOn.
type serveBaseResult struct {
	materializePreparesUsage bool
	materializeRecordedCosts bool
	usageBackfillPending     bool
	terminalBackfillPending  bool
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
	usagePending, err := ensureUsageMessagesBase(ctx, conn)
	if err != nil {
		return serveBaseResult{}, err
	}
	if err := movePricingMeta(ctx, conn); err != nil {
		return serveBaseResult{}, err
	}
	if err := typePricingTimes(ctx, conn); err != nil {
		return serveBaseResult{}, err
	}
	terminalPending, err := ensureTerminalEventSnapshotsBase(ctx, conn)
	if err != nil {
		return serveBaseResult{}, err
	}
	result, err := ensureUsageSessionSnapshotsBase(ctx, conn)
	if err != nil {
		return serveBaseResult{}, err
	}
	result.usageBackfillPending = usagePending
	result.terminalBackfillPending = terminalPending
	return result, nil
}

func ensureUsageMessagesBase(ctx context.Context, conn *sql.DB) (bool, error) {
	createSQL, selection, _ := usageMessagesSchema()
	if _, err := conn.ExecContext(ctx, createSQL); err != nil {
		return false, fmt.Errorf("creating stored usage messages: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE usage_messages ADD COLUMN IF NOT EXISTS "+
		usageRecordedCostColumn+" Nullable(Int64)"); err != nil {
		return false, fmt.Errorf("adding usage_messages.%s: %w", usageRecordedCostColumn, err)
	}
	if err := ensureView(ctx, conn, mirrorView{
		name:    "usage_messages_mv",
		clauses: "TO usage_messages",
		query:   "SELECT " + selection + ", toUInt128(push_version) * 2 + 1 AS revision FROM messages",
	}); err != nil {
		return false, err
	}
	const marker = "usage_messages_backfill"
	metadata, err := readMetadata(ctx, conn, marker)
	if err != nil {
		return false, err
	}
	if metadata[marker] == "1" {
		return false, nil
	}
	// Mark empty fresh mirrors complete immediately without a full-table scan.
	// Populated legacy mirrors missing this marker finish the backfill in
	// RunServeMaintenanceOn after HTTP readiness (while read-only serve roles
	// still reject incomplete mirrors in CheckSchemaCompat).
	var hasMessages uint8
	if err := conn.QueryRowContext(ctx, "SELECT count() > 0 FROM (SELECT 1 FROM messages LIMIT 1)").Scan(&hasMessages); err != nil {
		return false, fmt.Errorf("checking clickhouse messages for usage backfill: %w", err)
	}
	if hasMessages == 0 {
		if err := writeMetadata(ctx, conn, map[string]string{marker: "1"}); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

func ensureTerminalEventSnapshotsBase(ctx context.Context, conn *sql.DB) (bool, error) {
	if _, err := conn.ExecContext(ctx, terminalEventSnapshotsCreateSQL); err != nil {
		return false, fmt.Errorf("creating terminal event snapshots: %w", err)
	}
	if err := ensureView(ctx, conn, terminalEventSnapshotView); err != nil {
		return false, err
	}
	const marker = "terminal_event_snapshots_backfill"
	metadata, err := readMetadata(ctx, conn, marker)
	if err != nil {
		return false, err
	}
	if metadata[marker] == "1" {
		return false, nil
	}
	var hasSessions uint8
	if err := conn.QueryRowContext(ctx, "SELECT count() > 0 FROM (SELECT 1 FROM sessions LIMIT 1)").Scan(&hasSessions); err != nil {
		return false, fmt.Errorf("checking clickhouse sessions for terminal event backfill: %w", err)
	}
	if hasSessions == 0 {
		if err := writeMetadata(ctx, conn, map[string]string{marker: "1"}); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

func ensureUsageSessionSnapshotsBase(ctx context.Context, conn *sql.DB) (serveBaseResult, error) {
	var result serveBaseResult
	spec, err := usageSessionSnapshotSpec()
	if err != nil {
		return result, err
	}
	if _, err := conn.ExecContext(ctx, usageSessionSnapshotsCreateSQL(spec)); err != nil {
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
// (repartitioning, pending usage/terminal backfills, LowCardinality
// conversions, skipping indexes, snapshot column materialization and table
// rebuilds, prepared-usage refresh/projections, rollup checks, and dialogue
// deduplication) asynchronously after clickhouse serve is ready.
func RunServeMaintenanceOn(ctx context.Context, conn *sql.DB, base serveBaseResult) error {
	return runServeMaintenanceOnWithHooks(ctx, conn, base, nil, nil)
}

func runServeMaintenanceOnWithHooks(
	ctx context.Context, conn *sql.DB, base serveBaseResult,
	onUsageReady, onTerminalReady func(),
) error {
	start := time.Now()
	log.Print("clickhouse serve: background schema maintenance started")
	if err := repartitionCacheTables(ctx, conn); err != nil {
		return err
	}
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return err
	}
	// repartitionCacheTables drops cache tables whose partition key changed;
	// recreate them immediately so queries and subsequent DDL find them.
	recreated := false
	for _, t := range mirrorTables {
		if _, ok := existing[t.name]; ok {
			continue
		}
		if _, err := conn.ExecContext(ctx, t.createSQL()); err != nil {
			return fmt.Errorf("recreating clickhouse table %s: %w", t.name, err)
		}
		recreated = true
	}
	if recreated {
		existing, err = readColumns(ctx, conn)
		if err != nil {
			return err
		}
	}
	// Run derived-table backfills before slow LowCardinality/skipping-index
	// mutations so usage and Activity views unblock promptly.
	if err := ensureUsageMessages(ctx, conn, existing["usage_messages"]); err != nil {
		return err
	}
	if onUsageReady != nil {
		onUsageReady()
	}
	if err := ensureTerminalEventSnapshots(ctx, conn); err != nil {
		return err
	}
	if onTerminalReady != nil {
		onTerminalReady()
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
