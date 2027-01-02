package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// Backend is the PostgreSQL (and CockroachDB) replica. It adapts this
// package's connection, schema, push, and status functions to the
// storage.Replica contract; it holds no state.
type Backend struct{}

var _ storage.Replica = Backend{}

func (Backend) Name() string { return "pg" }

func (Backend) DisplayName() string { return "PostgreSQL" }

// StoresFriction reports that pushes copy Friction Log findings.
func (Backend) StoresFriction() bool { return true }

// Targets lists the configured [pg.NAME] sections, default first, or one
// unnamed default target for a legacy [pg] block or no block at all.
func (Backend) Targets(cfg config.Config) ([]storage.ReplicaTargetRef, error) {
	names, defaultName, err := cfg.PGTargetNames()
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return []storage.ReplicaTargetRef{{IsDefault: true}}, nil
	}
	refs := make([]storage.ReplicaTargetRef, 0, len(names))
	for _, name := range names {
		refs = append(refs, storage.ReplicaTargetRef{
			Name:      name,
			IsDefault: name == defaultName,
		})
	}
	return refs, nil
}

func (Backend) ResolveTarget(
	cfg config.Config, ref storage.ReplicaTargetRef,
) (storage.ConfiguredReplica, error) {
	var (
		pg  config.PGConfig
		err error
	)
	if ref.Name == "" {
		pg, err = cfg.ResolvePG()
	} else {
		pg, err = cfg.ResolvePGTarget(ref.Name)
	}
	if err != nil {
		return storage.ConfiguredReplica{}, err
	}
	return storage.ConfiguredReplica{
		ReplicaTargetRef: ref,
		Target:           ReplicaTarget(pg),
		Projects:         pg.Projects,
		ExcludeProjects:  pg.ExcludeProjects,
	}, nil
}

// ReplicaTarget maps a resolved [pg] section onto the connection identity a
// push or serve uses.
func ReplicaTarget(pg config.PGConfig) storage.ReplicaTarget {
	return storage.ReplicaTarget{
		URL:           pg.URL,
		Schema:        pg.Schema,
		MachineName:   pg.MachineName,
		AllowInsecure: pg.AllowInsecure,
		PushVectors:   pg.PushVectorsEnabled(),
	}
}

// ValidateTarget accepts every target: PostgreSQL transport security is
// negotiated by sslmode at connect time, not rejected up front.
func (Backend) ValidateTarget(storage.ReplicaTarget) error { return nil }

func rejectClickHouseTuning(t config.ClickHouseTuning) error {
	if t != (config.ClickHouseTuning{}) {
		return errors.New("clickhouse tuning settings are not accepted by PostgreSQL targets")
	}
	return nil
}

func (Backend) NewPusher(
	ctx context.Context, target storage.ReplicaTarget, local *archivedb.DB,
	opts storage.PusherOptions,
) (storage.Pusher, error) {
	// The PostgreSQL push has a fixed batch size, so a requested one would
	// be silently ignored.
	if target.PushBatchSize != 0 {
		return nil, fmt.Errorf(
			"push_batch_size is a ClickHouse setting; PostgreSQL push does not accept it (got %d)",
			target.PushBatchSize,
		)
	}
	if err := rejectClickHouseTuning(target.ClickHouseTuning); err != nil {
		return nil, err
	}
	s, err := New(
		ctx, target.URL, target.Schema, local,
		target.MachineName, target.AllowInsecure, opts,
	)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (Backend) OpenStore(
	ctx context.Context, target storage.ReplicaTarget,
) (storage.ReplicaStore, error) {
	if err := rejectClickHouseTuning(target.ClickHouseTuning); err != nil {
		return nil, err
	}
	store, err := NewStore(ctx, target.URL, target.Schema, target.AllowInsecure)
	if err != nil {
		return nil, err
	}
	return store, nil
}

// OpenServeStore connects, migrates the schema when the role may write,
// verifies schema and data-version compatibility, and probes whether the role
// can persist generated insights.
func (Backend) OpenServeStore(
	ctx context.Context, target storage.ReplicaTarget,
) (storage.ReplicaStore, error) {
	if err := rejectClickHouseTuning(target.ClickHouseTuning); err != nil {
		return nil, err
	}
	store, err := NewStore(ctx, target.URL, target.Schema, target.AllowInsecure)
	if err != nil {
		return nil, err
	}
	if err := sizeServePool(ctx, store.DB(), store.cockroach); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := prepareServeStore(ctx, store, target.Schema); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// serveSchemaError explains a failed schema check to the serve operator.
// A role without access to the schema or a table needs grants; recreating
// the schema would not help and would discard the pushed data.
func serveSchemaError(err error, schema string) error {
	if isInsufficientPrivilege(err) {
		return serveGrantError(err, schema)
	}
	return fmt.Errorf(
		"schema incompatible: %w\n"+
			"Drop and recreate the PG schema, then run "+
			"'agentsview replica pg push --full' to repopulate",
		err,
	)
}

// serveGrantError asks for the grants a serve role needs to read the
// schema. A denial can name the schema itself, which SELECT on its tables
// does not fix, so the advice names both grants. The serve role usually
// cannot grant them to itself.
func serveGrantError(err error, schema string) error {
	ident, identErr := quoteIdentifier(schema)
	if identErr != nil {
		ident = "<schema>"
	}
	return fmt.Errorf(
		"serve role cannot read the schema: %w\n"+
			"Ask the schema owner or a database administrator to grant the serve role\n"+
			"USAGE on the schema and SELECT on its tables:\n"+
			"  GRANT USAGE ON SCHEMA %s TO <serve role>;\n"+
			"  GRANT SELECT ON ALL TABLES IN SCHEMA %s TO <serve role>;\n"+
			"then run 'agentsview replica pg serve' again",
		err, ident, ident,
	)
}

var errNoSchemaUsage = errors.New("the role has no USAGE privilege on the schema")

// checkSchemaUsage fails when the role cannot use an existing schema.
// PostgreSQL leaves such a schema out of the search path, so the schema
// check would see missing tables and functions and ask for a rebuild. A
// schema that does not exist passes; the schema check reports it.
func checkSchemaUsage(ctx context.Context, pg *sql.DB, schema string) error {
	var usable bool
	err := pg.QueryRowContext(ctx,
		`SELECT has_schema_privilege(oid, 'USAGE') FROM pg_namespace WHERE nspname = $1`,
		schema,
	).Scan(&usable)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking access to the PG schema: %w", err)
	}
	if !usable {
		return errNoSchemaUsage
	}
	return nil
}

func prepareServeStore(ctx context.Context, store *Store, schema string) error {
	pool, err := store.requireOwnedPool()
	if err != nil {
		return err
	}
	readOnly := false
	base, err := EnsureServeBaseSchema(ctx, pool, schema)
	if err != nil {
		if !IsReadOnlyError(err) {
			return fmt.Errorf("schema migration failed: %w", err)
		}
		readOnly = true
	} else {
		store.scheduleServeMaintenance(schema, base)
	}
	if err := checkSchemaUsage(ctx, pool, schema); err != nil {
		if errors.Is(err, errNoSchemaUsage) {
			return serveGrantError(err, schema)
		}
		return err
	}
	if err := CheckSchemaCompat(ctx, pool); err != nil {
		return serveSchemaError(err, schema)
	}
	if err := CheckDataVersionCompat(ctx, pool); err != nil {
		return err
	}
	if readOnly {
		pending, err := pgUsageCountersBackfillPending(ctx, pool, schema, false)
		if err != nil {
			return fmt.Errorf("checking PostgreSQL usage counter readiness: %w", err)
		}
		if pending {
			store.scheduleReadOnlyUsageCounterWatch(schema)
		}
	}
	if err := store.DetectInsightGenerationAvailability(ctx); err != nil {
		return fmt.Errorf(
			"probing insight generation capability: %w", err,
		)
	}
	store.DetectFrictionAvailability(ctx)
	if store.FrictionAvailable() {
		if err := store.reconcilePGOrphanAndTrashedFrictionSessions(ctx); err != nil {
			if IsReadOnlyError(err) {
				// Role can insert/update friction tables but lacks a cleanup
				// privilege (such as DELETE on insights or filing state); keep
				// read-time filtering active so deleted data stays hidden.
				store.runtimeState().frictionAvailable.Store(false)
			} else {
				return fmt.Errorf("reconciling friction sessions: %w", err)
			}
		}
	}
	return nil
}

// Status reads the PostgreSQL counters and echoes the archive-side watermark.
// A watermark read failure is a warning, not a status failure: the
// watermark is informational while the PostgreSQL query proves connectivity.
func (b Backend) Status(
	ctx context.Context, local *archivedb.DB, target storage.ConfiguredReplica,
	projects, excludeProjects []string,
) (storage.ReplicaStatus, error) {
	lastPush := ""
	if local != nil {
		var err error
		lastPush, err = b.LastPushAt(ctx, local, target, projects, excludeProjects)
		if err != nil {
			log.Printf("warning: reading last_push_at: %v", err)
			lastPush = ""
		}
	}
	status, err := ReadStatus(
		ctx, target.Target.URL, target.Target.Schema, target.Target.MachineName,
		target.Target.AllowInsecure, lastPush,
	)
	if err != nil {
		return storage.ReplicaStatus{}, err
	}
	return storage.ReplicaStatus{Rows: []storage.StatusRow{
		{Label: "Machine:", Value: status.Machine},
		{Label: "Last push:", Value: db.ValueOrNever(status.LastPushAt)},
		{Label: "PG sessions:", Value: strconv.Itoa(status.PGSessions)},
		{Label: "PG messages:", Value: strconv.Itoa(status.PGMessages)},
	}}, nil
}

// LastPushAt reads the per-target watermark PostgreSQL pushes keep in the
// archive's sync state.
func (Backend) LastPushAt(
	ctx context.Context, local *archivedb.DB, target storage.ConfiguredReplica,
	projects, excludeProjects []string,
) (string, error) {
	if local == nil {
		return "", nil
	}
	return ReadLastPushAt(
		ctx, local, target.SyncStateTarget(), projects, excludeProjects,
		target.MigrateLegacySyncState(),
	)
}

// VectorGenerations lists the embedding generations pushed to store, oldest
// first. A database where pgvector was never installed has no
// vector_generations table and reports none.
func (Backend) VectorGenerations(
	ctx context.Context, store storage.ReplicaStore,
) ([]storage.VectorGenerationInfo, error) {
	pgStore, err := asStore(store)
	if err != nil {
		return nil, err
	}
	pool, err := pgStore.requireOwnedPool()
	if err != nil {
		return nil, err
	}
	return ListVectorGenerationInfo(ctx, pool)
}

// OpenVectorSearcher serves the pushed generation matching gen.Fingerprint.
// A registered generation whose chunk table is missing (a push interrupted
// between registering the generation and creating the table) degrades like
// a fingerprint miss: wiring a searcher against it would fail every query
// with a missing-relation error instead of a clear unavailable reason.
func (Backend) OpenVectorSearcher(
	ctx context.Context, store storage.ReplicaStore, gen storage.VectorGenerationInfo,
	maxInputChars int, encode storage.VectorQueryEncoder,
) (db.VectorSearcher, string, error) {
	pgStore, err := asStore(store)
	if err != nil {
		return nil, "", err
	}
	pool, err := pgStore.requireOwnedPool()
	if err != nil {
		return nil, "", err
	}
	hasHalfvec, version, err := vectorHalfvecAvailable(ctx, pool)
	if err != nil {
		return nil, "", err
	}
	if reason := vectorUnavailableReason(hasHalfvec, version); reason != "" {
		return nil, reason, nil
	}
	genID, dim, ok, err := LookupVectorGeneration(ctx, pool, gen.Fingerprint)
	if err != nil {
		return nil, "", fmt.Errorf("looking up PG vector generation: %w", err)
	}
	if !ok {
		return nil, "PostgreSQL has no embedding generation matching fingerprint " + gen.Fingerprint, nil
	}
	tableOK, err := VectorChunkTableExists(ctx, pool, genID)
	if err != nil {
		return nil, "", fmt.Errorf("probing PG vector chunk table: %w", err)
	}
	if !tableOK {
		return nil, fmt.Sprintf(
			"PG generation %d matches fingerprint %s but its chunk table is "+
				"missing (interrupted push?)", genID, gen.Fingerprint), nil
	}
	return NewVectorSearcher(pool, genID, dim, maxInputChars, encode), "", nil
}

// asStore unwraps the concrete PostgreSQL store a replica-neutral caller
// holds. The contract passes stores as storage.ReplicaStore so shared code
// never imports this package; only this backend opens them, so any other
// type is a programming error.
func asStore(store storage.ReplicaStore) (*Store, error) {
	if hosted, ok := store.(*HostedStore); ok {
		return hosted.physical, nil
	}
	pgStore, ok := store.(*Store)
	if !ok {
		return nil, fmt.Errorf("pg store is %T, not *postgres.Store", store)
	}
	return pgStore, nil
}
