package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

type toolSearchIndexPG struct{ name, table, expression string }

var toolSearchIndexesPG = []toolSearchIndexPG{
	{"idx_tool_calls_input_trgm", "tool_calls", "input_json"},
	{"idx_tool_calls_result_trgm", "tool_calls", "result_content"},
	{"idx_tool_result_events_content_trgm", "tool_result_events", "content"},
}

func pgTrgmSchema(ctx context.Context, pg hostedQuerier) (string, error) {
	var schema string
	err := pg.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_trgm'`).Scan(&schema)
	if err != nil {
		return "", err
	}
	return quoteIdentifier(schema)
}

// BuildToolSearchIndexes installs or repairs the optional tool-text indexes.
// Without extension installation, pg_trgm must already be in public.
func BuildToolSearchIndexes(ctx context.Context, pg *sql.DB, schema string, installExtension bool) error {
	complete, err := createMissingToolSearchIndexesPG(ctx, pg, schema, installExtension)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("tool search indexes are unavailable or another build is running")
	}
	return nil
}

func createMissingToolSearchIndexesPG(ctx context.Context, pg *sql.DB, schema string, installExtension bool) (complete bool, err error) {
	quotedSchema, err := quoteIdentifier(schema)
	if err != nil {
		return false, err
	}
	ext, err := pgTrgmSchema(ctx, pg)
	if errors.Is(err, sql.ErrNoRows) {
		if !installExtension {
			return false, nil
		}
		version, versionErr := sessionVersionColumnPG(ctx, pg)
		if versionErr != nil {
			return false, versionErr
		}
		if version == "crdb_internal_mvcc_timestamp" {
			return false, nil
		}
		if _, err := pg.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
			return false, err
		}
		ext, err = pgTrgmSchema(ctx, pg)
	}
	if err != nil {
		return false, err
	}
	if !installExtension && ext != `"public"` {
		return false, nil
	}
	if ready, err := toolSearchIndexesReady(ctx, pg, schema); err != nil || ready {
		return ready, err
	}
	conn, err := pg.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	const lockSQL = `hashtextextended('agentsview-tool-indexes:' || $1, 0)`
	var locked bool
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(`+lockSQL+`)`, schema).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, nil
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var unlocked bool
		unlockErr := conn.QueryRowContext(cleanupCtx, `SELECT pg_advisory_unlock(`+lockSQL+`)`, schema).Scan(&unlocked)
		if unlockErr != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			if err == nil {
				err = fmt.Errorf("unlock tool search indexes: %w", errors.Join(unlockErr, errors.New("advisory unlock failed")))
				complete = false
			}
		}
	}()
	for _, index := range toolSearchIndexesPG {
		ready, err := toolSearchIndexReady(ctx, conn, schema, index)
		if err != nil {
			return false, err
		}
		if ready {
			continue
		}
		if _, err = conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+quotedSchema+`.`+index.name); err != nil {
			return false, err
		}
		if _, err = conn.ExecContext(ctx, fmt.Sprintf(`CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s.%s USING gin (%s %s.gin_trgm_ops) WITH (fastupdate = off)`, index.name, quotedSchema, index.table, index.expression, ext)); err != nil {
			return false, err
		}
	}
	return toolSearchIndexesReady(ctx, conn, schema)
}

func toolSearchIndexesReady(ctx context.Context, db hostedQuerier, schema string) (bool, error) {
	ready := true
	for _, index := range toolSearchIndexesPG {
		valid, err := toolSearchIndexReady(ctx, db, schema, index)
		if err != nil {
			return false, err
		}
		ready = ready && valid
	}
	return ready, nil
}

func toolSearchIndexReady(ctx context.Context, db hostedQuerier, schema string, index toolSearchIndexPG) (bool, error) {
	var valid, matches bool
	err := db.QueryRowContext(ctx, `SELECT i.indisvalid,
		COALESCE(am.amname = 'gin' AND tbl.relname = $3 AND a.attname = $4
		AND i.indnkeyatts = 1 AND i.indnatts = 1 AND i.indpred IS NULL
		AND i.indexprs IS NULL AND opc.opcname = 'gin_trgm_ops', FALSE)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		JOIN pg_class tbl ON tbl.oid = i.indrelid
		JOIN pg_am am ON am.oid = c.relam
		LEFT JOIN pg_attribute a ON a.attrelid = tbl.oid AND a.attnum = i.indkey[0]
		LEFT JOIN pg_opclass opc ON opc.oid = i.indclass[0]
		WHERE n.nspname = $1 AND c.relname = $2`, schema, index.name, index.table, index.expression).Scan(&valid, &matches)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !matches {
		return false, fmt.Errorf("index %s has a different definition", index.name)
	}
	return valid, nil
}
