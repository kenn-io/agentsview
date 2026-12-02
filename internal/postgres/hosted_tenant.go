package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"go.kenn.io/agentsview/internal/rawsync"
)

func validateHostedBinding(schema, tenant string) error {
	if len(schema) > 63 {
		return errors.New("hosted schema identifier exceeds PostgreSQL limit")
	}
	if _, err := quoteIdentifier(schema); err != nil {
		return err
	}
	identity, err := rawsync.NewAuthIdentity(tenant, "hosted-validation")
	if err != nil || identity.TenantID != tenant {
		return errors.New("hosted tenant must be nonblank and canonical")
	}
	return nil
}

// EnsureHostedTenant explicitly adopts a schema for exactly one tenant using a
// separate owner credential. Ordinary Open/EnsureSchema never opt into this.
// Provisioning must run before granting runtime access. Existing raw rows must
// already belong to the configured tenant; legacy derived rows are retained.
func EnsureHostedTenant(ctx context.Context, database *sql.DB, schema, tenant string) error {
	if database == nil {
		return errors.New("hosted provisioning requires a database")
	}
	if err := validateHostedBinding(schema, tenant); err != nil {
		return err
	}

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Transaction-scoped locking uses one pool connection, including concurrent
	// provisioners and pools bounded to a single connection.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "agentsview-hosted:"+schema); err != nil {
		return err
	}
	quoted, _ := quoteIdentifier(schema)
	if _, err = tx.ExecContext(ctx, `SELECT set_config('search_path',$1,true),set_config('agentsview.tenant_id',$2,true),set_config('standard_conforming_strings','on',true)`, quoted, tenant); err != nil {
		return err
	}
	// Hosted migrations may write sync_metadata before InstallHostedTables has
	// repaired a tenant column inherited from a partially adopted schema.
	// Restore its setting-backed default first so those writes satisfy the
	// hosted NOT NULL constraint.
	var hasTenant bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass(format('%I.sync_metadata',$1::text)) AND attname='tenant_id' AND NOT attisdropped)`, schema).Scan(&hasTenant); err != nil {
		return err
	}
	if hasTenant {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE sync_metadata ALTER COLUMN tenant_id SET DEFAULT current_setting('agentsview.tenant_id',true)`); err != nil {
			return err
		}
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT to_regclass(format('%I.hosted_tenant_binding',$1::text)) IS NOT NULL`, schema).Scan(&exists); err != nil {
		return err
	}
	if exists {
		if err = checkHostedBinding(ctx, tx, schema, tenant); err != nil {
			return err
		}
		if err = checkDataVersionCompat(ctx, tx); err != nil {
			return err
		}
		if err = installAutomationAuditSchemaPG(ctx, tx); err != nil {
			return err
		}
		if err = installHostedCoreUpgrade(ctx, tx, schema, tenant); err != nil {
			return err
		}
		if err = migratePricingLayoutPG(ctx, tx); err != nil {
			return err
		}
		if err = installRawProjectionUpgrade(ctx, tx, schema, tenant); err != nil {
			return err
		}
		if err = migrateAccountUsageCountersPG(ctx, tx); err != nil {
			return err
		}
		if err = installHostedFrictionUpgrade(ctx, tx, schema, tenant); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, hostedLegacyRevisionDDL); err != nil {
			return err
		}
		if err = checkHostedCatalog(ctx, tx, schema, tenant); err != nil {
			return err
		}
		if err = createHostedContentSearchIndexes(ctx, tx); err != nil {
			return err
		}
		if err = backfillHostedAutomationPG(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, dropUsageChangeJournalSQL); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+quoted+`.session_frustration_counts`); err != nil {
		return err
	}
	if err = preflightHostedAdoption(ctx, tx, schema, tenant); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS `+quoted); err != nil {
		return err
	}
	for _, ddl := range []string{coreDDL, frictionDDL, frictionReviewDDL, rawIngestDDL, rawIngestAppendOnlyDDL, rawProjectionDDL, rawLinksDDL} {
		if _, err = tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("creating hosted application schema: %w", err)
		}
	}
	if err = ensureRawProjectionJobColumns(ctx, tx); err != nil {
		return err
	}
	migrations := schemaColumnMigrations()
	columns, err := loadExistingColumns(ctx, tx, migrations)
	if err != nil {
		return err
	}
	if _, err = ensureColumns(ctx, tx, columns, migrations); err != nil {
		return err
	}
	if err = migrateAccountUsageCountersPG(ctx, tx); err != nil {
		return err
	}
	if err = migratePricingLayoutPG(ctx, tx); err != nil {
		return err
	}
	if err = checkDataVersionCompat(ctx, tx); err != nil {
		return err
	}
	if err = installAutomationAuditSchemaPG(ctx, tx); err != nil {
		return err
	}
	if err = createHostedContentSearchIndexes(ctx, tx); err != nil {
		return err
	}
	if err = createPartialIndexesPG(ctx, tx); err != nil {
		return err
	}
	if _, err = backfillMessageUsageCountersPG(ctx, tx); err != nil {
		return err
	}

	if _, err = tx.ExecContext(ctx, vectorBaseDDL); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE hosted_tenant_binding(singleton SMALLINT PRIMARY KEY,tenant_id TEXT NOT NULL)`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO hosted_tenant_binding(singleton,tenant_id) VALUES (1,$1)`, tenant); err != nil {
		return err
	}
	if err = checkHostedInventory(ctx, tx, schema); err != nil {
		return err
	}
	if err = InstallHostedTables(ctx, tx, schema, tenant, hostedTables); err != nil {
		return fmt.Errorf("installing hosted tenant constraints: %w", err)
	}
	if _, err = tx.ExecContext(ctx, rawProjectionIndexesDDL); err != nil {
		return err
	}
	// Statement trigger also fences DELETE/TRUNCATE, which a literal CHECK cannot.
	if _, err = tx.ExecContext(ctx, `CREATE FUNCTION hosted_reject_binding_mutation() RETURNS trigger LANGUAGE plpgsql AS $binding$ BEGIN RAISE EXCEPTION 'hosted tenant binding is immutable' USING ERRCODE='55000'; END; $binding$;
 CREATE TRIGGER hosted_binding_immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON hosted_tenant_binding FOR EACH STATEMENT EXECUTE FUNCTION hosted_reject_binding_mutation()`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, hostedLegacyRevisionDDL); err != nil {
		return err
	}
	if err = checkHostedCatalog(ctx, tx, schema, tenant); err != nil {
		return err
	}
	if err = backfillHostedAutomationPG(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Keep optional search indexes from aborting tenant provisioning when pg_trgm
// is unavailable. The savepoint contains errors inside the owner transaction.
// The extension is database-wide, so it must live in public: in a tenant or
// mirror schema, dropping that schema would drop every tenant's indexes.
func createHostedContentSearchIndexes(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT content_search_indexes`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm SCHEMA public`)
	if err == nil {
		err = relocateTrigramToPublic(ctx, tx)
	}
	if err == nil {
		err = createContentSearchIndexesPG(ctx, tx)
	}
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT content_search_indexes`); rollbackErr != nil {
			return rollbackErr
		}
		log.Printf("pg schema: content search indexes unavailable, search will scan: %v", err)
	}
	_, err = tx.ExecContext(ctx, `RELEASE SAVEPOINT content_search_indexes`)
	return err
}

// A mirror's schema setup installs pg_trgm in the mirror schema. Existing
// indexes reference the operator class by OID, so moving it breaks none.
func relocateTrigramToPublic(ctx context.Context, tx *sql.Tx) error {
	var current string
	if err := tx.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_trgm'`).Scan(&current); err != nil {
		return err
	}
	if current == "public" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER EXTENSION pg_trgm SET SCHEMA public`); err != nil {
		return fmt.Errorf("pg_trgm is installed in schema %q; a role that owns it and can create in public must run ALTER EXTENSION pg_trgm SET SCHEMA public, then provision again: %w", current, err)
	}
	return nil
}

type hostedQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkHostedBinding(ctx context.Context, q hostedQuerier, schema, tenant string) error {
	qs, _ := quoteIdentifier(schema)
	var got string
	if err := q.QueryRowContext(ctx, `SELECT tenant_id FROM `+qs+`.hosted_tenant_binding WHERE singleton=1`).Scan(&got); err != nil {
		return fmt.Errorf("reading hosted tenant binding: %w", err)
	}
	if got != tenant {
		return errors.New("configured tenant does not match permanent schema binding")
	}
	return nil
}

func checkHostedInventory(ctx context.Context, q hostedQuerier, schema string) error {
	expected := make(map[string]bool, len(hostedTables))
	for _, t := range hostedTables {
		expected[t.Name] = true
	}
	chunks, err := hostedVectorTables(ctx, q, schema)
	if err != nil {
		return err
	}
	for _, table := range chunks {
		expected[table.Name] = true
	}
	rows, err := q.QueryContext(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind IN ('r','p','v','m','f')`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return err
		}
		if !expected[name] && strings.HasPrefix(name, "vector_") {
			return errors.New("hosted vector schema is unsupported")
		}
		if !expected[name] {
			return fmt.Errorf("hosted schema contains uninventoried relation %s", name)
		}
		delete(expected, name)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(expected) > 0 {
		return errors.New("hosted schema is missing required tables")
	}
	return nil
}

func checkHostedCatalog(ctx context.Context, q hostedQuerier, schema, tenant string) error {
	if err := checkHostedInventory(ctx, q, schema); err != nil {
		return err
	}
	chunks, err := hostedVectorTables(ctx, q, schema)
	if err != nil {
		return err
	}
	for _, table := range append(append([]HostedTable(nil), hostedTables...), chunks...) {
		var good bool
		err := q.QueryRowContext(ctx, `SELECT c.relkind='r' AND c.relrowsecurity AND c.relforcerowsecurity
   AND EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=c.oid AND a.attname='tenant_id' AND a.attnotnull AND a.atttypid='text'::regtype)
   AND EXISTS(SELECT 1 FROM pg_constraint k WHERE k.conrelid=c.oid AND k.contype='p' AND array_to_string(ARRAY(SELECT a.attname FROM unnest(k.conkey) WITH ORDINALITY x(n,i) JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=x.n ORDER BY x.i),',')=$3)
   AND EXISTS(SELECT 1 FROM pg_constraint k WHERE k.conrelid=c.oid AND k.contype='c' AND k.convalidated AND k.conname='hosted_tenant_check' AND pg_get_expr(k.conbin,k.conrelid)=format('(tenant_id = %L::text)',$4::text))
   AND (SELECT count(*) FROM pg_policy p WHERE p.polrelid=c.oid)=1
   AND EXISTS(SELECT 1 FROM pg_policy p WHERE p.polrelid=c.oid AND p.polname='hosted_tenant_policy' AND p.polcmd='*' AND p.polroles=ARRAY[0::oid] AND pg_get_expr(p.polqual,p.polrelid)=$5 AND pg_get_expr(p.polwithcheck,p.polrelid)=$5)
   FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2`, schema, table.Name, "tenant_id,"+strings.Join(table.Key, ","), tenant, `(tenant_id = current_setting('agentsview.tenant_id'::text, true))`).Scan(&good)
		if err != nil {
			return err
		}
		if !good {
			return fmt.Errorf("hosted protections missing or altered on %s", table.Name)
		}
		var count int
		if err = q.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid=to_regclass(format('%I.%I',$1::text,$2::text)) AND contype='f'`, schema, table.Name).Scan(&count); err != nil {
			return err
		}
		if count != len(table.ForeignKeys) {
			return fmt.Errorf("hosted foreign key inventory mismatch on %s", table.Name)
		}
		for _, fk := range table.ForeignKeys {
			del, _ := hostedAction(fk.Delete)
			upd, _ := hostedAction(fk.Update)
			err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_constraint c WHERE c.conrelid=to_regclass(format('%I.%I',$1::text,$2::text)) AND c.confrelid=to_regclass(format('%I.%I',$1::text,$3::text)) AND c.contype='f' AND c.convalidated AND c.confdeltype::text=$4 AND c.confupdtype::text=$5 AND array_to_string(ARRAY(SELECT a.attname FROM unnest(c.conkey) WITH ORDINALITY k(n,i) JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.n ORDER BY k.i),',')=$6 AND array_to_string(ARRAY(SELECT a.attname FROM unnest(c.confkey) WITH ORDINALITY k(n,i) JOIN pg_attribute a ON a.attrelid=c.confrelid AND a.attnum=k.n ORDER BY k.i),',')=$7)`, schema, table.Name, fk.Table, hostedActionCode(del), hostedActionCode(upd), "tenant_id,"+strings.Join(fk.Columns, ","), "tenant_id,"+strings.Join(fk.References, ",")).Scan(&good)
			if err != nil {
				return err
			}
			if !good {
				return fmt.Errorf("hosted foreign key protection missing on %s", table.Name)
			}
		}
	}
	var immutable bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid=to_regclass(format('%I.hosted_tenant_binding',$1::text)) AND tgname='hosted_binding_immutable' AND tgenabled='O')`, schema).Scan(&immutable); err != nil {
		return err
	}
	if !immutable {
		return errors.New("hosted binding immutability trigger missing")
	}
	return nil
}

// CheckHostedTenant is a read-only startup gate for a permanently bound pool.
// Runtime ownership, role switching, schema creation and sibling access are
// rejected; PostgreSQL RLS support is mandatory in hosted mode.
func CheckHostedTenant(ctx context.Context, database *sql.DB, schema, tenant string) error {
	if database == nil {
		return errors.New("hosted check requires a database")
	}
	if err := validateHostedBinding(schema, tenant); err != nil {
		return err
	}
	conn, err := database.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var currentSchema, currentTenant, searchPath string
	if err = conn.QueryRowContext(ctx, `SELECT COALESCE(current_schema(),''),COALESCE(current_setting('agentsview.tenant_id',true),''),current_setting('search_path')`).Scan(&currentSchema, &currentTenant, &searchPath); err != nil {
		return err
	}
	quoted, _ := quoteIdentifier(schema)
	if currentSchema != schema || currentTenant != tenant || searchPath != quoted+", pg_temp" {
		return errors.New("hosted connection schema or tenant context mismatch")
	}
	var unsafe bool
	if err = conn.QueryRowContext(ctx, `SELECT r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication OR current_user<>session_user
  OR EXISTS(SELECT 1 FROM pg_auth_members WHERE member=r.oid)
  OR has_database_privilege(current_database(),'CREATE')
  OR EXISTS(SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE p.prosecdef AND n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND has_function_privilege(p.oid,'EXECUTE'))
  OR EXISTS(SELECT 1 FROM pg_namespace n WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND (n.nspowner=r.oid OR has_schema_privilege(n.oid,'CREATE') OR (n.nspname<>$1 AND n.nspname<>'public' AND has_schema_privilege(n.oid,'USAGE'))))
  OR EXISTS(SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind IN ('r','p') AND (has_table_privilege(c.oid,'TRUNCATE,TRIGGER,REFERENCES') OR has_any_column_privilege(c.oid,'REFERENCES')))
  OR EXISTS(SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND c.relkind IN ('r','p','v','m','f','S') AND (c.relowner=r.oid OR (n.nspname<>$1 AND CASE WHEN c.relkind='S' THEN has_sequence_privilege(c.oid,'USAGE,SELECT,UPDATE') ELSE (has_table_privilege(c.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER') OR has_any_column_privilege(c.oid,'SELECT,INSERT,UPDATE,REFERENCES')) END)))
  FROM pg_roles r WHERE r.rolname=current_user`, schema).Scan(&unsafe); err != nil {
		return err
	}
	if unsafe {
		return errors.New("hosted runtime requires a restricted non-owner role without sibling access or DDL privileges")
	}
	if err = checkHostedBinding(ctx, conn, schema, tenant); err != nil {
		return err
	}
	return checkHostedCatalog(ctx, conn, schema, tenant)
}

func preflightHostedAdoption(ctx context.Context, q hostedQuerier, schema, tenant string) error {
	known := make(map[string]bool)
	for _, table := range hostedTables {
		known[table.Name] = true
	}
	rows, err := q.QueryContext(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind IN ('r','p','v','m','f')`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	qs, _ := quoteIdentifier(schema)
	for _, name := range names {
		if strings.HasPrefix(name, "vector_") && !known[name] {
			return errors.New("hosted vector schema is unsupported")
		}
		if !known[name] {
			return fmt.Errorf("hosted schema contains uninventoried relation %s", name)
		}
		if strings.HasPrefix(name, "raw_") {
			qt, _ := quoteIdentifier(name)
			var mismatch bool
			if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+qs+`.`+qt+` WHERE tenant_id IS DISTINCT FROM $1)`, tenant).Scan(&mismatch); err != nil {
				return err
			}
			if mismatch {
				return errors.New("existing raw rows do not match configured hosted tenant")
			}
		}
	}
	return nil
}
