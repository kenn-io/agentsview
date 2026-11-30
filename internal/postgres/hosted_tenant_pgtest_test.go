//go:build pgtest

package postgres

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/rawsync"
)

type hostedFixture struct {
	admin, runtime            *sql.DB
	schema, role, tenant, dsn string
}

type hostedCommitCancelTracer struct{ cancel context.CancelFunc }

func (tracer *hostedCommitCancelTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(data.SQL, "commit") {
		return context.WithValue(ctx, tracer, true)
	}
	return ctx
}

func (tracer *hostedCommitCancelTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(tracer) == true {
		tracer.cancel()
	}
}

func TestHostedProvisionSucceedsWhenContextEndsAfterCommit(t *testing.T) {
	f := newHostedFixture(t, "tenant-cancel-after-commit")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg, err := pgx.ParseConfig(testPGURL(t))
	require.NoError(t, err)
	cfg.Tracer = &hostedCommitCancelTracer{cancel: cancel}
	owner := stdlib.OpenDB(*cfg)
	defer owner.Close()
	require.NoError(t, EnsureHostedTenant(ctx, owner, f.schema, f.tenant))
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
}

func newHostedFixture(t *testing.T, tenant string) hostedFixture {
	t.Helper()
	// The first fixture in a test's database uses the copy of the tenant's
	// template; later ones, such as one per subtest, get a new schema.
	schema := "hosted_test_" + strings.ReplaceAll(tenant, "-", "_")
	pgURL := testPGHostedURL(t, schema, tenant)
	fresh := takeFreshSchemaCopy(t, pgURL, schema)
	if !fresh {
		schema = fmt.Sprintf("hosted_test_%x", rand.Uint64())
	}
	// Roles are server-wide, so each fixture's role has its own name.
	role := fmt.Sprintf("hosted_test_%x_runtime", rand.Uint64())
	admin, err := Open(t.Context(), pgURL, schema, false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, admin.Close()) })
	if !fresh {
		require.NoError(t, EnsureHostedTenant(t.Context(), admin, schema, tenant))
	}
	_, err = admin.ExecContext(t.Context(), `CREATE ROLE "`+role+`" LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT`)
	require.NoError(t, err)
	// Roles are server-wide, so the role is dropped here; the schema goes
	// with the test's database.
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.WithoutCancel(t.Context()), `DROP OWNED BY "`+role+`"`)
		assert.NoError(t, err)
		_, err = admin.ExecContext(context.WithoutCancel(t.Context()), `DROP ROLE "`+role+`"`)
		assert.NoError(t, err)
	})
	_, err = admin.ExecContext(t.Context(), `GRANT USAGE ON SCHEMA "`+schema+`" TO "`+role+`";
 GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "`+schema+`" TO "`+role+`";
 GRANT USAGE ON ALL SEQUENCES IN SCHEMA "`+schema+`" TO "`+role+`"`)
	require.NoError(t, err)
	password := setHostedFixturePassword(t, admin, role)
	dsn, err := appendConnParams(pgURL, map[string]string{"password": password, "user": role, "search_path": "public", "agentsview.tenant_id": "wrong"})
	require.NoError(t, err)
	runtime, err := OpenHosted(t.Context(), dsn, schema, tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, runtime.Close()) })
	return hostedFixture{admin, runtime, schema, role, tenant, dsn}
}

func TestHostedTenantIsolation(t *testing.T) {
	t.Parallel()
	a := newHostedFixture(t, "tenant-a")
	b := newHostedFixture(t, "tenant-b")
	for _, f := range []hostedFixture{a, b} {
		_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES ('same-id',$1,'device','claude')`, f.tenant)
		require.NoError(t, err)
		var got string
		require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT project FROM sessions WHERE id='same-id'`).Scan(&got))
		assert.Equal(t, f.tenant, got)
		require.NoError(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, f.tenant))
		assert.Error(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, "different"))
	}
	_, err := a.runtime.ExecContext(t.Context(), `SELECT * FROM "`+b.schema+`".sessions`)
	assert.Error(t, err)
	_, err = a.runtime.ExecContext(t.Context(), `INSERT INTO sessions(tenant_id,id,project,machine,agent) VALUES ('tenant-b','bad','p','m','claude')`)
	assert.Error(t, err)
	// A caller changing the setting cannot escape either the RLS or literal CHECK.
	conn, err := a.runtime.Conn(t.Context())
	require.NoError(t, err)
	for _, value := range []string{"", "tenant-b"} {
		_, err = conn.ExecContext(t.Context(), `SELECT set_config('agentsview.tenant_id',$1,false)`, value)
		require.NoError(t, err)
		var count int
		require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions`).Scan(&count))
		assert.Zero(t, count)
		_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES ('bad','p','m','claude')`)
		assert.Error(t, err)
	}
	require.NoError(t, conn.Close())
	require.NoError(t, CheckHostedTenant(t.Context(), a.runtime, a.schema, a.tenant))
	// Upgrade a journal installed before the checkpoint function's grant was revoked.
	_, syncer, _ := newUsageJournalFixture(t)
	_, err = syncer.pg.ExecContext(t.Context(), `GRANT EXECUTE ON FUNCTION checkpoint_usage_history() TO PUBLIC`)
	require.NoError(t, err)
	assert.Error(t, CheckHostedTenant(t.Context(), a.runtime, a.schema, a.tenant))
	ensureUsageChangeJournalPG(t.Context(), syncer.pg)
	require.NoError(t, CheckHostedTenant(t.Context(), a.runtime, a.schema, a.tenant))
	assert.Error(t, CheckHostedTenant(t.Context(), a.admin, a.schema, a.tenant))
	assert.Error(t, CheckHostedTenant(t.Context(), a.runtime, b.schema, a.tenant))
	// Binding metadata must not be mutable even with table DML grants.
	_, err = a.runtime.ExecContext(t.Context(), `UPDATE hosted_tenant_binding SET tenant_id='tenant-b'`)
	assert.Error(t, err)
	_, err = a.runtime.ExecContext(t.Context(), `DELETE FROM hosted_tenant_binding`)
	assert.Error(t, err)
}

func TestHostedTenantPoolAndCatalog(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	assert.Equal(t, 5, f.runtime.Stats().MaxOpenConnections)
	for round := 0; round < 2; round++ {
		var connections []*sql.Conn
		for range 5 {
			c, err := f.runtime.Conn(t.Context())
			require.NoError(t, err)
			connections = append(connections, c)
			var schema, tenant string
			require.NoError(t, c.QueryRowContext(t.Context(), `SELECT current_schema(),current_setting('agentsview.tenant_id')`).Scan(&schema, &tenant))
			assert.Equal(t, f.schema, schema)
			assert.Equal(t, f.tenant, tenant)
		}
		for _, c := range connections {
			require.NoError(t, c.Close())
		}
		f.runtime.SetConnMaxLifetime(time.Nanosecond)
	}
	var unsafe int
	require.NoError(t, f.admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind='r' AND (NOT c.relrowsecurity OR NOT c.relforcerowsecurity OR NOT EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid=c.oid AND a.attname='tenant_id' AND a.attnotnull) OR NOT EXISTS (SELECT 1 FROM pg_constraint k JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=k.conkey[1] WHERE k.conrelid=c.oid AND k.contype='p' AND a.attname='tenant_id'))`, f.schema).Scan(&unsafe))
	assert.Zero(t, unsafe)
	require.NoError(t, f.admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_constraint k JOIN pg_class c ON c.oid=k.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND k.contype='f' AND ((SELECT attname FROM pg_attribute WHERE attrelid=k.conrelid AND attnum=k.conkey[1]) <> 'tenant_id' OR (SELECT attname FROM pg_attribute WHERE attrelid=k.confrelid AND attnum=k.confkey[1]) <> 'tenant_id')`, f.schema).Scan(&unsafe))
	assert.Zero(t, unsafe)
	_, err := f.admin.ExecContext(t.Context(), `ALTER TABLE sessions NO FORCE ROW LEVEL SECURITY`)
	require.NoError(t, err)
	assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
}

func TestHostedTenantRejectsForeignRawRowsAndUnknownTables(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
	_, err := pg.ExecContext(t.Context(), `INSERT INTO raw_objects(tenant_id,sha256,size_bytes) VALUES ('tenant-b',repeat('a',64),1)`)
	require.NoError(t, err)
	assert.Error(t, EnsureHostedTenant(t.Context(), pg, schema, "tenant-a"))
	var tenant string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT tenant_id FROM raw_objects`).Scan(&tenant))
	assert.Equal(t, "tenant-b", tenant)
	f := newHostedFixture(t, "tenant-a")
	_, err = f.admin.ExecContext(t.Context(), `CREATE TABLE untracked_data(id integer)`)
	require.NoError(t, err)
	assert.Error(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, f.tenant))
	assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
}

func TestHostedDowngradeRefusesDialogueRelation(t *testing.T) {
	f := newHostedFixture(t, "tenant-a")
	inventory := hostedTables
	t.Cleanup(func() { hostedTables = inventory })
	hostedTables = slices.DeleteFunc(slices.Clone(inventory), func(table HostedTable) bool {
		return table.Name == "raw_message_dialogue"
	})
	assert.ErrorContains(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant), "uninventoried relation raw_message_dialogue")
	_, err := NewRawProjectionStore(t.Context(), f.runtime, RawProjectionOptions{Tenant: f.tenant})
	assert.ErrorContains(t, err, "uninventoried relation raw_message_dialogue")
	store, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	if store != nil {
		t.Cleanup(func() { assert.NoError(t, store.Close()) })
	}
	assert.ErrorContains(t, err, "uninventoried relation raw_message_dialogue")

	hostedTables = inventory
	_, err = f.admin.ExecContext(t.Context(), `DROP TABLE raw_message_dialogue`)
	require.NoError(t, err)
	assert.ErrorContains(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant), "missing required tables")
	require.NoError(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, f.tenant))
	require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
}

// Dropping a tenant or mirror schema must not take pg_trgm, and every other
// tenant's trigram indexes, with it.
func TestHostedProvisioningKeepsTrigramInPublic(t *testing.T) {
	t.Parallel()
	for _, mirror := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirror installed first %t", mirror), func(t *testing.T) {
			owner, err := Open(t.Context(), isolatedPGDatabase(t), "public", false)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, owner.Close()) })
			if mirror {
				_, err = owner.ExecContext(t.Context(), `CREATE SCHEMA mirror; CREATE EXTENSION pg_trgm SCHEMA mirror;
 CREATE TABLE mirror.messages(content text); CREATE INDEX mirror_content ON mirror.messages USING gin (content mirror.gin_trgm_ops)`)
				require.NoError(t, err)
			}
			require.NoError(t, EnsureHostedTenant(t.Context(), owner, "tenant_a", "tenant-a"))
			require.NoError(t, EnsureHostedTenant(t.Context(), owner, "tenant_b", "tenant-b"))

			assert.Equal(t, "public", trigramSchema(t, owner))
			if mirror {
				_, err = owner.ExecContext(t.Context(), `INSERT INTO mirror.messages VALUES ('relocated')`)
				require.NoError(t, err, "the mirror's existing index survives relocation")
				_, err = owner.ExecContext(t.Context(), `DROP SCHEMA mirror CASCADE`)
				require.NoError(t, err)
			}
			_, err = owner.ExecContext(t.Context(), `DROP SCHEMA tenant_a CASCADE`)
			require.NoError(t, err)
			var indexed bool
			require.NoError(t, owner.QueryRowContext(t.Context(), `SELECT to_regclass('tenant_b.idx_messages_dialogue_trgm') IS NOT NULL`).Scan(&indexed))
			assert.True(t, indexed, "tenant B keeps its dialogue index")
		})
	}
}

// A provisioner that cannot move another owner's extension leaves search
// unindexed rather than tying tenant indexes to a droppable schema.
func TestHostedProvisioningSkipsTrigramIndexesItCannotRelocate(t *testing.T) {
	t.Parallel()
	dsn := isolatedPGDatabase(t)
	admin, err := Open(t.Context(), dsn, "public", false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, admin.Close()) })
	role := fmt.Sprintf("hosted_trgm_owner_%x", rand.Uint64())
	_, err = admin.ExecContext(t.Context(), `CREATE SCHEMA mirror; CREATE EXTENSION pg_trgm SCHEMA mirror;
 CREATE ROLE "`+role+`" LOGIN NOSUPERUSER; GRANT USAGE ON SCHEMA mirror TO "`+role+`"; GRANT CREATE ON DATABASE "`+strings.TrimPrefix(mustParseURL(t, dsn).Path, "/")+`" TO "`+role+`"`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.WithoutCancel(t.Context()), `DROP OWNED BY "`+role+`" CASCADE; DROP ROLE IF EXISTS "`+role+`"`)
		assert.NoError(t, err)
	})
	ownerDSN, err := appendConnParams(dsn, map[string]string{"user": role, "password": setHostedFixturePassword(t, admin, role)})
	require.NoError(t, err)
	owner, err := Open(t.Context(), ownerDSN, "tenant_a", false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })

	require.NoError(t, EnsureHostedTenant(t.Context(), owner, "tenant_a", "tenant-a"))
	assert.Equal(t, "mirror", trigramSchema(t, owner))
	require.Error(t, BuildToolSearchIndexes(t.Context(), owner, "tenant_a", false))
	var indexed bool
	require.NoError(t, owner.QueryRowContext(t.Context(), `SELECT to_regclass('tenant_a.idx_messages_dialogue_trgm') IS NOT NULL`).Scan(&indexed))
	assert.False(t, indexed)
	for _, index := range toolSearchIndexesPG {
		assert.False(t, pgIndexValid(t.Context(), owner, "tenant_a", index.name), index.name)
	}
}

// isolatedPGDatabase returns a DSN for a new database dropped at cleanup, so a
// test controls whether and where database-wide extensions are installed.
func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	return parsed
}

func trigramSchema(t *testing.T, pg *sql.DB) string {
	t.Helper()
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_trgm'`).Scan(&schema))
	return schema
}

func TestHostedTenantBoundCustodyRejectsMismatch(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	s, err := NewTenantRawIngestStore(pg, "tenant-a")
	require.NoError(t, err)
	identity := rawIngestIdentity(t, "tenant-b")
	assert.ErrorIs(t, s.RecordVerifiedObjects(t.Context(), identity, nil), rawsync.ErrUnauthorized)
	_, err = NewTenantRawIngestStore(pg, "")
	assert.Error(t, err)
}

func TestHostedTenantAuthAndJobFences(t *testing.T) {
	t.Parallel()
	// Deliberately use an unrestricted legacy pool: explicit library fences must
	// work independently of the hosted role's redundant RLS enforcement.
	pg := newHostedLegacyFixture(t)
	legacy, err := NewRawIngestStore(pg)
	require.NoError(t, err)
	auth, err := NewRawDeviceAuthStore(pg)
	require.NoError(t, err)
	service, err := rawsync.NewDeviceAuthService(auth, time.Hour)
	require.NoError(t, err)
	first, err := service.EnrollDevice(t.Context(), "tenant-a", "first")
	require.NoError(t, err)
	second, err := service.EnrollDevice(t.Context(), "tenant-b", "second")
	require.NoError(t, err)
	boundAuth, err := NewTenantRawDeviceAuthStore(pg, "tenant-a")
	require.NoError(t, err)
	boundService, err := rawsync.NewDeviceAuthService(boundAuth, time.Hour)
	require.NoError(t, err)
	_, err = boundService.AuthenticateCredential(t.Context(), first.Identity.DeviceID, first.Credential)
	require.NoError(t, err)
	_, err = boundService.AuthenticateCredential(t.Context(), second.Identity.DeviceID, second.Credential)
	assert.ErrorIs(t, err, rawsync.ErrUnauthorized)
	_, err = boundService.IssueToken(t.Context(), second.Identity.DeviceID, second.Credential, rawsync.ScopeAll)
	assert.ErrorIs(t, err, rawsync.ErrUnauthorized)
	foreignToken, err := service.IssueToken(t.Context(), second.Identity.DeviceID, second.Credential, rawsync.ScopeAll)
	require.NoError(t, err)
	_, err = boundService.AuthenticateToken(t.Context(), foreignToken.Token, rawsync.ScopeStatus)
	assert.ErrorIs(t, err, rawsync.ErrUnauthorized)
	_, err = boundService.EnrollDevice(t.Context(), "tenant-b", "foreign")
	assert.ErrorIs(t, err, rawsync.ErrUnauthorized)
	for _, identity := range []rawsync.AuthIdentity{first.Identity, second.Identity} {
		object := rawIngestObject(t, "a", 1)
		require.NoError(t, legacy.RecordVerifiedObject(t.Context(), identity, object))
		manifest := rawIngestManifest(t, identity, "capture-a", "", rawIngestCapturedAt(), object)
		_, err = legacy.CommitManifest(t.Context(), manifest, "v1")
		require.NoError(t, err)
	}
	bound, err := NewTenantRawIngestStore(pg, "tenant-a")
	require.NoError(t, err)
	status, err := bound.ReadRawSyncStatus(t.Context(), first.Identity)
	require.NoError(t, err)
	require.Len(t, status.Devices, 1)
	assert.Equal(t, first.Identity.DeviceID, status.Devices[0].DeviceID)
	status, err = bound.ReadRawSyncStatus(t.Context(), second.Identity)
	assert.ErrorIs(t, err, rawsync.ErrUnauthorized)
	assert.Equal(t, rawsync.Status{}, status)
	query := rawsync.JobHealthQuery{MaxAttempts: 5, StaleAfterSeconds: 3600}
	health, err := bound.RawJobHealth(t.Context(), first.Identity, query)
	require.NoError(t, err)
	assert.EqualValues(t, 5, health.MaxAttempts)
	health, err = bound.RawJobHealth(t.Context(), second.Identity, query)
	assert.ErrorIs(t, err, rawsync.ErrUnauthorized)
	assert.Equal(t, rawsync.JobHealthReport{}, health)
	leases, err := bound.ClaimRawParseJobs(t.Context(), "worker", 2, time.Minute)
	require.NoError(t, err)
	require.Len(t, leases, 1)
	assert.Equal(t, "tenant-a", leases[0].Identity.TenantID)
	other, err := NewTenantRawIngestStore(pg, "tenant-b")
	require.NoError(t, err)
	foreign, err := other.ClaimRawParseJobs(t.Context(), "worker", 2, time.Minute)
	require.NoError(t, err)
	require.Len(t, foreign, 1)
	assert.Error(t, bound.CompleteRawParseJob(t.Context(), foreign[0]))
	assert.Error(t, bound.HeartbeatRawParseJob(t.Context(), foreign[0], time.Minute))
	assert.Error(t, bound.RetryRawParseJob(t.Context(), foreign[0], time.Now(), "retry", "retry"))
	assert.Error(t, bound.FailRawParseJob(t.Context(), foreign[0], "failed", "failed"))
	require.NoError(t, bound.HeartbeatRawParseJob(t.Context(), leases[0], time.Minute))
	require.NoError(t, bound.CompleteRawParseJob(t.Context(), leases[0]))
	var state string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT state FROM raw_ingest_jobs WHERE tenant_id='tenant-b'`).Scan(&state))
	assert.Equal(t, "leased", state)
	_, err = pg.ExecContext(t.Context(), `UPDATE raw_source_heads SET manifest_id=NULL,receipt=NULL,generation=0 WHERE tenant_id='tenant-b'; UPDATE raw_ingest_jobs SET state='ready',lease_owner='',lease_expires_at=NULL WHERE tenant_id='tenant-b'`)
	require.NoError(t, err)
	leases, err = bound.ClaimRawParseJobs(t.Context(), "worker", 2, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, leases)
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT state FROM raw_ingest_jobs WHERE tenant_id='tenant-b'`).Scan(&state))
	assert.Equal(t, "ready", state, "tenant A idle cleanup cannot retire tenant B obsolete jobs")
}

func TestHostedTenantRejectsDynamicVectorStorageBeforeMutation(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
	_, err := pg.ExecContext(t.Context(), `CREATE TABLE vector_chunks_123(doc_key text PRIMARY KEY); INSERT INTO vector_chunks_123 VALUES ('kept')`)
	require.NoError(t, err)
	require.ErrorContains(t, EnsureHostedTenant(t.Context(), pg, schema, "tenant-a"), "hosted vector schema is unsupported")
	var value string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT doc_key FROM vector_chunks_123`).Scan(&value))
	assert.Equal(t, "kept", value)
	var changed bool
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT to_regclass('hosted_tenant_binding') IS NOT NULL OR EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='sessions'::regclass AND attname='tenant_id')`).Scan(&changed))
	assert.False(t, changed)
}

func TestHostedTenantRuntimeRoleGate(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	for _, test := range []struct{ name, grant, revoke string }{
		{"bypass", `ALTER ROLE "` + f.role + `" BYPASSRLS`, `ALTER ROLE "` + f.role + `" NOBYPASSRLS`},
		{"superuser", `ALTER ROLE "` + f.role + `" SUPERUSER`, `ALTER ROLE "` + f.role + `" NOSUPERUSER`},
		{"ddl", `GRANT CREATE ON SCHEMA "` + f.schema + `" TO "` + f.role + `"`, `REVOKE CREATE ON SCHEMA "` + f.schema + `" FROM "` + f.role + `"`},
		{"truncate", `GRANT TRUNCATE ON sessions TO "` + f.role + `"`, `REVOKE TRUNCATE ON sessions FROM "` + f.role + `"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := f.admin.ExecContext(t.Context(), test.grant)
			require.NoError(t, err)
			assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
			_, err = f.admin.ExecContext(t.Context(), test.revoke)
			require.NoError(t, err)
			require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
		})
	}
	sibling := newHostedFixture(t, "tenant-b")
	_, err := f.admin.ExecContext(t.Context(), `GRANT "`+sibling.role+`" TO "`+f.role+`"`)
	require.NoError(t, err)
	assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
	_, err = f.admin.ExecContext(t.Context(), `REVOKE "`+sibling.role+`" FROM "`+f.role+`"`)
	require.NoError(t, err)
	_, err = f.admin.ExecContext(t.Context(), `GRANT USAGE ON SCHEMA "`+sibling.schema+`" TO "`+f.role+`"`)
	require.NoError(t, err)
	assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
	_, err = f.admin.ExecContext(t.Context(), `REVOKE USAGE ON SCHEMA "`+sibling.schema+`" FROM "`+f.role+`"`)
	require.NoError(t, err)
}

func TestHostedTenantAdoptsLegacyAndEnforcesRelationships(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
	_, err := pg.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES('preserved','project','device','claude'); INSERT INTO starred_sessions(session_id) VALUES('preserved'); INSERT INTO session_frustration_counts(session_id,session_version,rules_version,marker_count) VALUES ('preserved','old',1,1)`)
	require.NoError(t, err)
	var journalExists bool
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT to_regclass('usage_session_changes') IS NOT NULL`).Scan(&journalExists))
	require.True(t, journalExists, "adopt a schema with a usage journal")
	require.NoError(t, EnsureHostedTenant(t.Context(), pg, schema, "tenant-a"))
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT to_regclass('usage_session_changes') IS NOT NULL`).Scan(&journalExists))
	assert.False(t, journalExists, "hosted adoption removes the legacy journal")
	var countsExist bool
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT to_regclass('session_frustration_counts') IS NOT NULL`).Scan(&countsExist))
	assert.False(t, countsExist, "hosted adoption removes derived frustration counts")
	var journalTriggers int
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_trigger WHERE tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace=$1::regnamespace) AND tgname LIKE 'trg_uc_%'`, schema).Scan(&journalTriggers))
	assert.Zero(t, journalTriggers, "hosted adoption removes legacy journal triggers")
	var id, tenant string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT session_id,tenant_id FROM starred_sessions`).Scan(&id, &tenant))
	assert.Equal(t, "preserved", id)
	assert.Equal(t, "tenant-a", tenant)
	_, err = pg.ExecContext(t.Context(), `INSERT INTO starred_sessions(tenant_id,session_id) VALUES('tenant-b','preserved')`)
	assert.Error(t, err)
	// Missing device/source relationships are enforced even for an owner.
	_, err = pg.ExecContext(t.Context(), `INSERT INTO raw_source_heads(tenant_id,device_id,provider,configured_root_id,source_key,source_key_sha256) VALUES('tenant-a','missing','claude','root','source',repeat('a',64))`)
	assert.Error(t, err)
	_, err = pg.ExecContext(t.Context(), `DELETE FROM sessions WHERE id='preserved'`)
	require.NoError(t, err)
	var count int
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM starred_sessions`).Scan(&count))
	assert.Zero(t, count, "composite FK retains legacy CASCADE")
}

func newHostedLegacyFixture(t *testing.T) *sql.DB {
	t.Helper()
	schema := fmt.Sprintf("hosted_legacy_%x", rand.Uint64())
	pg, err := Open(t.Context(), testPGURL(t), schema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pg.ExecContext(context.WithoutCancel(t.Context()), `DROP SCHEMA "`+schema+`" CASCADE`)
		assert.NoError(t, err)
		assert.NoError(t, pg.Close())
	})
	require.NoError(t, EnsureSchema(t.Context(), pg, schema))
	return pg
}

func TestHostedTenantCustodyRoundTrip(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	auth, err := NewTenantRawDeviceAuthStore(f.runtime, f.tenant)
	require.NoError(t, err)
	service, err := rawsync.NewDeviceAuthService(auth, time.Hour)
	require.NoError(t, err)
	enrollment, err := service.EnrollDevice(t.Context(), f.tenant, "device")
	require.NoError(t, err)
	custody, err := NewTenantRawIngestStore(f.runtime, f.tenant)
	require.NoError(t, err)
	object := rawIngestObject(t, "a", 1)
	require.NoError(t, custody.RecordVerifiedObject(t.Context(), enrollment.Identity, object))
	manifest := rawIngestManifest(t, enrollment.Identity, "capture-a", "", rawIngestCapturedAt(), object)
	_, err = custody.CommitManifest(t.Context(), manifest, "v1")
	require.NoError(t, err)
	leases, err := custody.ClaimRawParseJobs(t.Context(), "worker", 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, leases, 1)
	require.NoError(t, custody.CompleteRawParseJob(t.Context(), leases[0]))
	var state string
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT state FROM raw_ingest_jobs`).Scan(&state))
	assert.Equal(t, "complete", state)
}

func TestHostedTenantReadStore(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES('read-id','kept','device','claude')`)
	require.NoError(t, err)
	store, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	defer store.Close()
	session, err := store.GetSession(t.Context(), "read-id")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "kept", session.Project)
	_, err = NewHostedStore(t.Context(), f.dsn, f.schema, "tenant-b", false)
	assert.Error(t, err)
}

func TestHostedTenantRejectsPrivilegedFunctions(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	_, err := f.admin.ExecContext(t.Context(), `CREATE FUNCTION privileged_read() RETURNS integer LANGUAGE sql SECURITY DEFINER AS 'SELECT 1'`)
	require.NoError(t, err)
	assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
}

func TestHostedTenantProvisioningUsesOneConnection(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
	pg.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, EnsureHostedTenant(ctx, pg, schema, "tenant-a"))
}

func TestHostedTenantUpgradeInstallsTablesBeforeCatalogCheck(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ table, index string }{
		{"friction_findings", "idx_friction_findings_session"},
		{"commit_links", "idx_commit_links_sha"},
		{"retained_commit_links", "idx_retained_commit_links_sha"},
	} {
		t.Run(tt.table, func(t *testing.T) {
			f := newHostedFixture(t, "tenant-a")
			_, err := f.admin.ExecContext(t.Context(), `DROP TABLE `+tt.table)
			require.NoError(t, err)

			require.NoError(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, f.tenant))
			for _, relation := range []string{tt.table, tt.index} {
				var exists bool
				require.NoError(t, f.admin.QueryRowContext(t.Context(), `SELECT to_regclass(format('%I.%I',$1::text,$2::text)) IS NOT NULL`, f.schema, relation).Scan(&exists))
				assert.True(t, exists, relation)
			}
			require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
		})
	}
}

// Hosted schemas provisioned before pricing_meta kept the OpenRouter
// ownership list as a model_pricing row and the pricing times as text.
// Provisioning, for an adopted mirror and for an already bound tenant,
// moves the list into a tenant-protected pricing_meta and types the times.
func TestHostedTenantProvisioningUpgradesOldPricingLayout(t *testing.T) {
	oldLayout := func(t *testing.T, db *sql.DB, tenantColumn, tenantValue string) {
		t.Helper()
		for _, statement := range []string{
			`DROP TABLE pricing_meta`,
			`ALTER TABLE model_pricing DROP COLUMN updated_at`,
			`ALTER TABLE model_pricing ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
			`INSERT INTO model_pricing (` + tenantColumn + `model_pattern, updated_at) VALUES
				(` + tenantValue + `'_openrouter_models', '["or/model-a"]'),
				(` + tenantValue + `'acme/model', '2026-07-01T00:00:02Z')`,
		} {
			_, err := db.ExecContext(t.Context(), statement)
			require.NoError(t, err, statement)
		}
	}
	// Only pushes, which run as the owner, read pricing_meta; the runtime
	// role reads prices.
	upgraded := func(t *testing.T, owner, runtime *sql.DB) {
		t.Helper()
		var owned string
		require.NoError(t, owner.QueryRowContext(t.Context(),
			`SELECT value FROM pricing_meta WHERE key = '_openrouter_models'`,
		).Scan(&owned))
		assert.Equal(t, `["or/model-a"]`, owned)
		var patterns []string
		rows, err := runtime.QueryContext(t.Context(), `SELECT model_pattern FROM model_pricing`)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var pattern string
			require.NoError(t, rows.Scan(&pattern))
			patterns = append(patterns, pattern)
		}
		require.NoError(t, rows.Err())
		assert.Equal(t, []string{"acme/model"}, patterns)
		require.NoError(t, CheckSchemaCompat(t.Context(), runtime),
			"typed pricing times pass the reader's schema check")
	}

	t.Run("bound tenant", func(t *testing.T) {
		f := newHostedFixture(t, "tenant-a")
		oldLayout(t, f.admin, "tenant_id, ", "'tenant-a', ")
		require.NoError(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, f.tenant))
		require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
		upgraded(t, f.admin, f.runtime)
	})
	t.Run("adopted mirror", func(t *testing.T) {
		pg := newHostedLegacyFixture(t)
		var schema string
		require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
		oldLayout(t, pg, "", "")
		require.NoError(t, EnsureHostedTenant(t.Context(), pg, schema, "tenant-a"))
		upgraded(t, pg, pg)
	})
}

func TestHostedTenantConcurrentProvisioning(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 5)
	for range 5 {
		go func() { done <- EnsureHostedTenant(ctx, pg, schema, "tenant-a") }()
	}
	for range 5 {
		require.NoError(t, <-done)
	}
	var count int
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM hosted_tenant_binding`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestHostedTenantFailedAdoptionRollsBack(t *testing.T) {
	t.Parallel()
	pg := newHostedLegacyFixture(t)
	var schema string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
	legacy, err := NewRawIngestStore(pg)
	require.NoError(t, err)
	identity := rawIngestIdentity(t, "tenant-a")
	object := rawIngestObject(t, "a", 1)
	require.NoError(t, legacy.RecordVerifiedObject(t.Context(), identity, object))
	manifest := rawIngestManifest(t, identity, "capture-a", "", rawIngestCapturedAt(), object)
	_, err = legacy.CommitManifest(t.Context(), manifest, "v1")
	require.NoError(t, err)
	// Legacy library callers may have stored custody before device enrollment.
	// The new required relationship cannot invent an authenticated device.
	require.ErrorContains(t, EnsureHostedTenant(t.Context(), pg, schema, "tenant-a"), "foreign key")
	var changed bool
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT to_regclass('hosted_tenant_binding') IS NOT NULL OR EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='sessions'::regclass AND attname='tenant_id')`).Scan(&changed))
	assert.False(t, changed)
	var count int
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM raw_manifests`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestHostedTenantRejectsColumnOnlyPrivileges(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	table := fmt.Sprintf("hosted_column_%x", rand.Uint64())
	_, err := f.admin.ExecContext(t.Context(), `CREATE TABLE public."`+table+`"(value text); INSERT INTO public."`+table+`" VALUES ('sibling-row')`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.admin.ExecContext(context.WithoutCancel(t.Context()), `DROP TABLE public."`+table+`"`)
		assert.NoError(t, err)
	})
	for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "REFERENCES"} {
		t.Run(privilege, func(t *testing.T) {
			_, err := f.admin.ExecContext(t.Context(), `GRANT `+privilege+`(value) ON public."`+table+`" TO "`+f.role+`"`)
			require.NoError(t, err)
			if privilege == "SELECT" {
				var value string
				require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT value FROM public."`+table+`"`).Scan(&value))
				assert.Equal(t, "sibling-row", value)
			}
			assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
			_, err = f.admin.ExecContext(t.Context(), `REVOKE `+privilege+`(value) ON public."`+table+`" FROM "`+f.role+`"`)
			require.NoError(t, err)
			require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
		})
	}
	_, err = f.admin.ExecContext(t.Context(), `GRANT REFERENCES(id) ON sessions TO "`+f.role+`"`)
	require.NoError(t, err)
	assert.Error(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
}

func TestHostedTenantTemporaryTableCannotShadowSessions(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	f.runtime.SetMaxOpenConns(1)
	_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES('fixed-id','protected','device','claude')`)
	require.NoError(t, err)
	conn, err := f.runtime.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	var beforePID int
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&beforePID))
	_, err = conn.ExecContext(t.Context(), `CREATE TEMPORARY TABLE sessions(id text,project text); INSERT INTO pg_temp.sessions VALUES('fixed-id','shadow')`)
	require.NoError(t, err)
	var project string
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT project FROM sessions WHERE id='fixed-id'`).Scan(&project))
	assert.Equal(t, "protected", project)
	require.NoError(t, conn.Close())
	require.NoError(t, CheckHostedTenant(t.Context(), f.runtime, f.schema, f.tenant))
	var afterPID int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT pg_backend_pid(),project FROM sessions WHERE id='fixed-id'`).Scan(&afterPID, &project))
	assert.Equal(t, beforePID, afterPID, "exercise reuse of the connection holding the temporary table")
	assert.Equal(t, "protected", project)
}

// setHostedFixturePassword supplies a fresh credential for SCRAM test servers.
// Suppress statement/parameter logging only in this provisioning transaction;
// the secret is bound as a parameter and never appears in a SQL literal here.
func setHostedFixturePassword(t *testing.T, admin *sql.DB, role string) string {
	t.Helper()
	var random [32]byte
	_, err := cryptorand.Read(random[:])
	require.NoError(t, err)
	password := hex.EncodeToString(random[:])
	tx, err := admin.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), `SET LOCAL log_statement='none';
 SET LOCAL log_min_duration_statement=-1; SET LOCAL log_min_duration_sample=-1;
 SET LOCAL log_min_error_statement='panic'; SET LOCAL log_parameter_max_length=0;
 SET LOCAL log_parameter_max_length_on_error=0; SET LOCAL password_encryption='scram-sha-256'`)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `SELECT set_config('hosted_test.role',$1,true),set_config('hosted_test.password',$2,true)`, role, password)
	require.True(t, err == nil, "binding synthetic runtime credential failed")
	_, err = tx.ExecContext(t.Context(), `DO $credential$ BEGIN
 EXECUTE format('ALTER ROLE %I PASSWORD %L',current_setting('hosted_test.role'),current_setting('hosted_test.password'));
 END $credential$`)
	require.True(t, err == nil, "provisioning synthetic runtime credential failed")
	require.NoError(t, tx.Commit())
	return password
}

func TestHostedTenantRejectsIncompleteSearchPath(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	quoted, err := quoteIdentifier(f.schema)
	require.NoError(t, err)
	dsn, err := appendConnParams(f.dsn, map[string]string{"search_path": quoted, "agentsview.tenant_id": f.tenant})
	require.NoError(t, err)
	unpinned, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	defer unpinned.Close()
	assert.Error(t, CheckHostedTenant(t.Context(), unpinned, f.schema, f.tenant), "schema-only path leaves temporary relations implicitly first")
}

func TestHostedTenantUpgradeInstallsAutomationTracking(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	_, err := f.admin.ExecContext(t.Context(), `DROP TRIGGER trg_sessions_automation_audit ON sessions;
 DROP INDEX idx_sessions_automation_audit; ALTER TABLE sessions DROP COLUMN automation_audit_hash`)
	require.NoError(t, err)
	require.NoError(t, EnsureHostedTenant(t.Context(), f.admin, f.schema, f.tenant))
	current, err := automationAuditSchemaCurrentPG(t.Context(), f.admin)
	require.NoError(t, err)
	assert.True(t, current)
}

func TestHostedTenantUpgradeReconcilesAutomatedHeadlessReviews(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-a")
	ctx := t.Context()

	_, err := f.admin.ExecContext(ctx, `INSERT INTO raw_corpus_state(tenant_id, singleton, corpus_revision) VALUES ($1, 1, 10)
		ON CONFLICT (singleton) DO UPDATE SET corpus_revision = 10`, f.tenant)
	require.NoError(t, err)
	_, err = f.admin.ExecContext(ctx, `INSERT INTO sessions (
			tenant_id, id, machine, project, agent, entrypoint, source_session_id,
			first_message, relationship_type,
			user_message_count, is_automated, provenance_kind,
			parser_relationship_type, relationship_inferred
		) VALUES
		($1, 'raw-row-panel', 'hosted', 'proj', 'claude', 'sdk-cli', 'panel-uuid-1',
		 'You are a code reviewer. Review this change.', 'subagent',
		 1, TRUE, 'raw', NULL, FALSE),
		($1, 'raw-row-native-child', 'hosted', 'proj', 'claude', 'sdk-cli', 'agent-child-1',
		 'You are a code reviewer. Review this change.', 'subagent',
		 1, TRUE, 'raw', NULL, FALSE)`, f.tenant)
	require.NoError(t, err)
	_, err = f.admin.ExecContext(ctx, `DELETE FROM sync_metadata WHERE key = $1`, db.ClassifierHashKey)
	require.NoError(t, err)

	require.NoError(t, EnsureHostedTenant(ctx, f.admin, f.schema, f.tenant))

	var rel, parserRel string
	var inferred bool
	require.NoError(t, f.admin.QueryRowContext(ctx, `SELECT relationship_type, COALESCE(parser_relationship_type, ''), relationship_inferred
		FROM sessions WHERE id = 'raw-row-panel'`).Scan(&rel, &parserRel, &inferred))
	assert.Empty(t, rel, "automated headless review moves to Automated")
	assert.Equal(t, "subagent", parserRel)
	assert.True(t, inferred)

	require.NoError(t, f.admin.QueryRowContext(ctx, `SELECT relationship_type FROM sessions WHERE id = 'raw-row-native-child'`).Scan(&rel))
	assert.Equal(t, "subagent", rel, "raw-projected native agent-* child stays Subagents via source_session_id")

	var revAfterUpgrade int64
	require.NoError(t, f.admin.QueryRowContext(ctx, `SELECT corpus_revision FROM raw_corpus_state WHERE singleton = 1`).Scan(&revAfterUpgrade))
	assert.Greater(t, revAfterUpgrade, int64(10), "reclassifying raw rows advances corpus_revision")

	require.NoError(t, EnsureHostedTenant(ctx, f.admin, f.schema, f.tenant))
	var revAfterNoop int64
	require.NoError(t, f.admin.QueryRowContext(ctx, `SELECT corpus_revision FROM raw_corpus_state WHERE singleton = 1`).Scan(&revAfterNoop))
	assert.Equal(t, revAfterUpgrade, revAfterNoop, "idempotent upgrade without changes leaves corpus_revision unchanged")
}

func TestHostedToolIndexBuildKeepsWritesOpen(t *testing.T) {
	f := newHostedFixture(t, "tenant-index-writes")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, BuildToolSearchIndexes(ctx, f.admin, f.schema, false))
	_, err := f.runtime.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent) VALUES('first','p','m','claude'),('second','p','m','claude'); INSERT INTO messages(session_id,ordinal,role,content) VALUES('first',0,'assistant','first'),('second',0,'assistant','second')`)
	require.NoError(t, err)
	for _, index := range toolSearchIndexesPG {
		_, err := f.admin.ExecContext(ctx, `DROP INDEX `+index.name)
		require.NoError(t, err)
	}
	cfg, err := pgx.ParseConfig(testPGURL(t))
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = "public"
	cfg.RuntimeParams["application_name"] = "hosted-tool-index-builder"
	gate := &toolIndexGate{ready: make(chan struct{}), proceed: make(chan struct{})}
	cfg.Tracer = gate
	owner := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = owner.Close() })
	result := make(chan error, 1)
	go func() { result <- BuildToolSearchIndexes(ctx, owner, f.schema, false) }()
	select {
	case <-gate.ready:
	case <-ctx.Done():
		t.Fatal("index build did not start")
	}
	blocker, err := f.runtime.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	lockCtx, stopLock := context.WithTimeout(ctx, 2*time.Second)
	defer stopLock()
	_, err = blocker.ExecContext(lockCtx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('first',0,'Read','Read','first')`)
	require.NoError(t, err)
	close(gate.proceed)
	require.Eventually(t, func() bool {
		var waiting bool
		err := f.admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='hosted-tool-index-builder' AND wait_event_type='Lock' AND query LIKE 'CREATE INDEX%')`).Scan(&waiting)
		return err == nil && waiting
	}, 20*time.Second, 10*time.Millisecond)
	writeCtx, stopWrite := context.WithTimeout(ctx, 2*time.Second)
	defer stopWrite()
	_, err = f.runtime.ExecContext(writeCtx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('second',0,'Read','Read','second')`)
	require.NoError(t, err)
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-result)
	for _, index := range toolSearchIndexesPG {
		require.True(t, pgIndexValid(ctx, f.admin, f.schema, index.name), index.name)
	}
}

func TestHostedToolIndexTimeoutCanRetry(t *testing.T) {
	f := newHostedFixture(t, "tenant-index-timeout")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, BuildToolSearchIndexes(ctx, f.admin, f.schema, false))
	_, err := f.runtime.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent) VALUES('first','p','m','claude'),('second','p','m','claude'); INSERT INTO messages(session_id,ordinal,role,content) VALUES('first',0,'assistant','first'),('second',0,'assistant','second')`)
	require.NoError(t, err)
	_, err = f.admin.ExecContext(ctx, `DROP INDEX idx_tool_calls_input_trgm`)
	require.NoError(t, err)
	cfg, err := pgx.ParseConfig(testPGURL(t))
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = "public"
	cfg.RuntimeParams["statement_timeout"] = "1s"
	gate := &toolIndexGate{ready: make(chan struct{}), proceed: make(chan struct{})}
	cfg.Tracer = gate
	owner := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = owner.Close() })
	result := make(chan error, 1)
	go func() { result <- BuildToolSearchIndexes(ctx, owner, f.schema, false) }()
	select {
	case <-gate.ready:
	case <-ctx.Done():
		t.Fatal("index build did not start")
	}
	blocker, err := f.runtime.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('first',0,'Read','Read','first')`)
	require.NoError(t, err)
	close(gate.proceed)
	require.Error(t, <-result)
	require.False(t, pgIndexValid(ctx, f.admin, f.schema, "idx_tool_calls_input_trgm"))
	_, err = f.runtime.ExecContext(ctx, `INSERT INTO tool_calls(session_id,message_ordinal,tool_name,category,input_json) VALUES('second',0,'Read','Read','second')`)
	require.NoError(t, err)
	require.NoError(t, blocker.Commit())
	require.NoError(t, BuildToolSearchIndexes(ctx, f.admin, f.schema, false))
	require.True(t, pgIndexValid(ctx, f.admin, f.schema, "idx_tool_calls_input_trgm"))
}
