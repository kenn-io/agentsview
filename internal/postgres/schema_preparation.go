package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

var preparationIndexesPG = []struct{ name, ddl string }{
	{"idx_sessions_data_version", `CREATE INDEX IF NOT EXISTS idx_sessions_data_version ON sessions(data_version)`},
	{"idx_sessions_parentless_workers", `CREATE INDEX IF NOT EXISTS idx_sessions_parentless_workers ON sessions(id) WHERE ` + db.ParentlessWorkerSQL},
	{"idx_sessions_source_missing", `CREATE INDEX IF NOT EXISTS idx_sessions_source_missing ON sessions(id) WHERE deletion_cause = 'source_missing'`},
	{"idx_sessions_id_tail", `CREATE INDEX IF NOT EXISTS idx_sessions_id_tail ON sessions((` + pgSessionIDTailExpr + `))`},
}

// ensureSchemaPG adapts the public schema bootstrap to Sync's executor. Sync
// owns a pool, while read views may hold a transaction and cannot run DDL.
func ensureSchemaPG(ctx context.Context, pg storeExecutor, schema string) (bool, error) {
	pool, ok := pg.(*sql.DB)
	if !ok {
		return false, db.ErrReadOnly
	}
	return true, EnsureSchema(ctx, pool, schema)
}

// createMissingPreparationIndexesPG serializes publishers upgrading the same
// archive, since concurrent IF NOT EXISTS creation can still collide.
func createMissingPreparationIndexesPG(ctx context.Context, pg storeExecutor) error {
	pool, ok := pg.(*sql.DB)
	if !ok {
		return db.ErrReadOnly
	}
	missing := false
	for _, index := range preparationIndexesPG {
		missing = missing || !pgHasIndex(ctx, pool, index.name)
	}
	if !missing {
		return nil
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning PG preparation index installation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSyncMetadataRow(ctx, tx, "preparation_indexes_lock"); err != nil {
		return err
	}
	for _, index := range preparationIndexesPG {
		if _, err := tx.ExecContext(ctx, index.ddl); err != nil {
			return fmt.Errorf("creating PG preparation index %s: %w", index.name, err)
		}
	}
	return tx.Commit()
}
