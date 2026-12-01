// ABOUTME: Provider for Freebuff Desktop: one WAL-mode SQLite store per
// ABOUTME: project directory, each holding many threads. Discovery expands the
// ABOUTME: projects root into its per-project stores and fans every thread out
// ABOUTME: as its own virtual source.
package parser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// newFreebuffDesktopProviderFactory builds the provider factory. The change
// tracker is owned by the factory so short-lived provider instances share the
// same bounded cursors.
func newFreebuffDesktopProviderFactory(def AgentDef) ProviderFactory {
	return dbBackedProviderFactory{
		def:            cloneAgentDef(def),
		spec:           freebuffDesktopProviderSpec,
		normalizeRoots: normalizeFreebuffDesktopRoots,
		tracker: &sqliteChangeTracker{
			agent:  AgentFreebuffDesktop,
			open:   openFreebuffDesktopDB,
			schema: freebuffDesktopCursorSchema,
		},
	}
}

func freebuffDesktopProviderCapabilities() Capabilities {
	source := dbBackedSourceCapabilities(CapabilityNotApplicable)
	// Watcher events use the bounded row cursor below, so scheduling stored
	// path hints would enumerate every archived thread for each WAL event.
	source.StoredSourceHints = CapabilityUnsupported
	source.SharedSessionIDs = CapabilitySupported
	// A present database is authoritative for a thread's absence: the desktop
	// app deletes threads rather than losing them, so a missing thread retires
	// its archived session instead of leaving a permanent orphan.
	// ExplicitDeletionOnly stays unsupported for that reason; a database that
	// is itself gone is covered by PersistentArchive above, which keeps its
	// archived threads without treating the vanished file as a deletion.
	return Capabilities{
		Source: source,
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			GitBranch:            CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			Model:                CapabilitySupported,
			AggregateUsageEvents: CapabilitySupported,
			TerminationStatus:    CapabilitySupported,
			// The store records no parent reference between threads, so
			// Relationships is not applicable rather than unsupported: no
			// session in this provider sets ParentSessionID.
			Relationships: CapabilityNotApplicable,
			// This is a database, not a line stream, so there are no
			// malformed lines to count.
			MalformedLineCount: CapabilityNotApplicable,
		},
		Sync: ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

func freebuffDesktopProviderSpec(stableSnapshot bool) dbBackedProviderSpec {
	return dbBackedProviderSpec{
		agent:  AgentFreebuffDesktop,
		dbName: FreebuffDesktopDBName,
		findDB: freebuffDesktopDBPath,
		streamMeta: func(
			ctx context.Context, dbPath string, yield func(dbBackedSessionMeta) error,
		) error {
			return forEachFreebuffDesktopSessionMeta(ctx, dbPath, stableSnapshot, yield)
		},
		metaForID: func(
			ctx context.Context, dbPath, id string,
		) (dbBackedSessionMeta, bool, error) {
			return freebuffDesktopSessionMeta(ctx, dbPath, id, stableSnapshot)
		},
		parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]ParseResult, error) {
			session, messages, err := parseFreebuffDesktopSession(
				ctx, dbPath, sessionID, machine, stableSnapshot,
			)
			if err != nil || session == nil {
				return nil, err
			}
			// The sync engine writes usage rows only from ParseResult
			// .UsageEvents; the ParsedSession field feeds ID validation.
			return []ParseResult{{
				Session:     *session,
				Messages:    messages,
				UsageEvents: session.UsageEvents,
			}}, nil
		},
		fingerprintHash: func(
			ctx context.Context, dbPath, sessionID string,
		) (string, bool, error) {
			return freebuffDesktopSessionFingerprint(
				ctx, dbPath, sessionID, stableSnapshot,
			)
		},
		storeSupported: func(ctx context.Context, dbPath string) (bool, error) {
			return freebuffDesktopStoreSupported(ctx, dbPath, stableSnapshot)
		},
		// The parser also reads project.json beside the store for the
		// project's working directory, and capture copies only the
		// database. A replay would therefore attribute threads to the
		// container directory instead of their project until capture can
		// carry that sidecar, so this store opts out of raw capture.
		noRawCapture: true,
		caps:         freebuffDesktopProviderCapabilities(),
	}
}

// freebuffDesktopStoreSupported reports whether a present store has the shape
// this parser reads. It opens the store only to validate the schema; a
// missing file is not its concern and reports supported so the ordinary
// missing-container handling stays in charge.
func freebuffDesktopStoreSupported(
	ctx context.Context, dbPath string, stableSnapshot bool,
) (bool, error) {
	if !IsRegularFile(dbPath) {
		return true, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return false, err
	}
	defer db.Close()
	if err := validateFreebuffDesktopSchema(ctx, db, dbPath); err != nil {
		if freebuffDesktopStoreUnsupported(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// normalizeFreebuffDesktopRoots expands configured roots into the directories
// that hold a store. The desktop app keeps one store per project beneath its
// projects directory, so the default root is a container of stores rather than
// a store itself. A root that already holds a database, or a path to the
// database file itself, is kept as the directory that owns it; the configured
// file is returned as that directory's origin so the machine label attached to
// it keeps matching. A root whose children hold no store is left intact: a
// missing directory is an empty expansion, never a discovery failure.
//
// The expansion reads the filesystem, so it is re-evaluated whenever the sync
// engine reconstructs the provider for a pass. A project directory created
// after startup therefore arrives on the next scheduled reconcile, which is why
// this agent opts into PeriodicReconcile.
func normalizeFreebuffDesktopRoots(
	roots []string,
) ([]string, map[string]string) {
	cleaned := cleanJSONLRoots(roots)
	out := make([]string, 0, len(cleaned))
	seen := make(map[string]struct{}, len(cleaned))
	// origins keeps the configured spelling of a root that named a store file.
	// The operator labels that path in session_sources, so a session must keep
	// pointing at it after the root collapses onto the owning directory.
	origins := make(map[string]string, len(cleaned))
	add := func(dir string) {
		dir = filepath.Clean(dir)
		if dir == "" || dir == "." {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		out = append(out, dir)
	}
	for _, root := range cleaned {
		root = filepath.Clean(root)
		if root == "" || root == "." {
			continue
		}
		if filepath.Base(root) == FreebuffDesktopDBName {
			add(filepath.Dir(root))
			origins[filepath.Dir(root)] = root
			continue
		}
		if IsRegularFile(filepath.Join(root, FreebuffDesktopDBName)) {
			add(root)
			continue
		}
		children := freebuffDesktopStoreDirs(root)
		if len(children) == 0 {
			add(root)
			continue
		}
		for _, child := range children {
			add(child)
		}
	}
	return out, origins
}

// freebuffDesktopStoreDirs lists the direct child directories of root that hold
// a store, in name order. Only one level is expanded: the desktop app writes
// projects/<project-slug>-<project-uuid>/desktop-v2.db and nothing deeper.
func freebuffDesktopStoreDirs(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		child := filepath.Join(root, entry.Name())
		if IsRegularFile(filepath.Join(child, FreebuffDesktopDBName)) {
			dirs = append(dirs, child)
		}
	}
	return dirs
}

// freebuffDesktopDBPath returns the store inside dir, or "" when dir holds no
// supported generation. Only the generation this parser reads is accepted, so
// a future desktop-v3 store is refused rather than read as v2.
func freebuffDesktopDBPath(dir string) string {
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, FreebuffDesktopDBName)
	if !IsRegularFile(path) {
		return ""
	}
	return path
}

// freebuffDesktopVirtualPath addresses one thread inside one store.
func freebuffDesktopVirtualPath(dbPath, threadID string) string {
	return VirtualSourcePath(dbPath, threadID)
}

// forEachFreebuffDesktopSessionMeta streams one lightweight row per thread.
func forEachFreebuffDesktopSessionMeta(
	ctx context.Context,
	dbPath string,
	stableSnapshot bool,
	yield func(dbBackedSessionMeta) error,
) error {
	if !IsRegularFile(dbPath) {
		return nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := validateFreebuffDesktopSchema(ctx, db, dbPath); err != nil {
		if freebuffDesktopStoreUnsupported(err) {
			return nil
		}
		return err
	}
	rows, err := db.QueryContext(ctx, freebuffDesktopSessionMetaSelect)
	if err != nil {
		return fmt.Errorf("listing freebuff desktop threads: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id    string
			mtime int64
		)
		if err := rows.Scan(&id, &mtime); err != nil {
			return fmt.Errorf("scanning freebuff desktop thread meta: %w", err)
		}
		observeStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(dbBackedSessionMeta{
			SessionID:   id,
			VirtualPath: freebuffDesktopVirtualPath(dbPath, id),
			FileMtime:   freebuffDesktopMtimeNS(mtime),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// freebuffDesktopSessionMetaQuery is the meta select without the FOR UPDATE
// tail, kept in one place so discovery and lookup cannot drift.
const freebuffDesktopSessionMetaQuery = `
	SELECT t.id,
	       MAX(COALESCE(t.updated_at, 0),
	           COALESCE((SELECT MAX(m.ts) FROM messages m
	                      WHERE m.thread_id = t.id), 0)) AS mtime
	  FROM threads t`

const freebuffDesktopSessionMetaSelect = freebuffDesktopSessionMetaQuery +
	"\n GROUP BY t.id ORDER BY t.created_at, t.id"

// freebuffDesktopSessionMeta resolves one thread's meta, reporting false when
// the thread is gone.
func freebuffDesktopSessionMeta(
	ctx context.Context, dbPath, threadID string, stableSnapshot bool,
) (dbBackedSessionMeta, bool, error) {
	if !IsRegularFile(dbPath) {
		return dbBackedSessionMeta{}, false, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return dbBackedSessionMeta{}, false, err
	}
	defer db.Close()
	if err := validateFreebuffDesktopSchema(ctx, db, dbPath); err != nil {
		if freebuffDesktopStoreUnsupported(err) {
			return dbBackedSessionMeta{}, false, nil
		}
		return dbBackedSessionMeta{}, false, err
	}
	var (
		id    string
		mtime int64
	)
	err = db.QueryRowContext(
		ctx, freebuffDesktopSessionMetaQuery+
			" WHERE t.id = ? GROUP BY t.id", threadID,
	).Scan(&id, &mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return dbBackedSessionMeta{}, false, nil
	}
	if err != nil {
		return dbBackedSessionMeta{}, false, fmt.Errorf(
			"reading freebuff desktop thread meta %s: %w", threadID, err,
		)
	}
	return dbBackedSessionMeta{
		SessionID:   id,
		VirtualPath: freebuffDesktopVirtualPath(dbPath, id),
		FileMtime:   freebuffDesktopMtimeNS(mtime),
	}, true, nil
}

// freebuffDesktopMtimeNS converts the store's millisecond epoch to the nanosecond
// value the provider contract uses. A zero row means the store never stamped
// the thread, which must not read as 1970.
func freebuffDesktopMtimeNS(value int64) int64 {
	if value <= 0 {
		return 0
	}
	return freebuffDesktopTimestamp(value).UnixNano()
}

// freebuffDesktopSessionFingerprint hashes the thread row and every message row
// it owns. The store's timestamps are millisecond-resolution and a turn's parts
// and usage are rewritten in place while it streams, so the stat path cannot
// see a same-millisecond edit. Hashing the rows is what makes this provider's
// usage totals observable: without it a turn whose metrics arrive after its
// message row would never be re-read.
//
// Only what the parser reads goes into the hash. The store's updated_at and
// last_turn_finished_at are bookkeeping stamps the app rewrites on its own
// schedule; neither reaches the parsed session except through the thread's
// reported mtime, which is where a restamp is noticed. Because the hash covers
// the whole parse input, the sync engine treats a matching hash as proof the
// stored session is current even when that reported mtime moved (see
// providerFingerprintHashEstablishesFreshness), so a restamp alone re-reads no
// transcript and rewrites no rows.
func freebuffDesktopSessionFingerprint(
	ctx context.Context, dbPath, threadID string, stableSnapshot bool,
) (string, bool, error) {
	if !IsRegularFile(dbPath) {
		return "", false, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return "", false, err
	}
	defer db.Close()
	// Validate before querying: a foreign or future store must report an
	// unknown member, never a read failure that fails the whole pass.
	if err := validateFreebuffDesktopSchema(ctx, db, dbPath); err != nil {
		if freebuffDesktopStoreUnsupported(err) {
			return "", false, nil
		}
		return "", false, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	thread, err := scanFreebuffDesktopThread(tx.QueryRowContext(
		ctx, freebuffDesktopThreadSelect+" WHERE t.id = ?", threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf(
			"fingerprinting freebuff desktop thread %s: %w", threadID, err,
		)
	}
	hasher := sha256.New()
	for _, value := range []string{
		thread.id, thread.projectID, thread.title, thread.status, thread.model,
		thread.branch, thread.lastTurnOutcome,
		strconv.FormatInt(thread.createdAt, 10),
		// The run state holds the tool results, so a turn that gained one
		// must change the fingerprint even though no row was inserted.
		thread.harnessState,
		freebuffDesktopProjectPath(ctx, tx, dbPath, thread.projectID),
	} {
		freebuffDesktopWriteFingerprintField(hasher, value)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT CAST(seq AS TEXT), COALESCE(role, ''), COALESCE(parts_json, ''),
		       COALESCE(attachments_json, ''), COALESCE(metrics_json, ''),
		       CAST(COALESCE(ts, 0) AS TEXT)
		  FROM messages WHERE thread_id = ? ORDER BY seq
	`, threadID)
	if err != nil {
		return "", false, fmt.Errorf(
			"fingerprinting freebuff desktop messages for %s: %w", threadID, err,
		)
	}
	defer rows.Close()
	for rows.Next() {
		var values [6]string
		if err := rows.Scan(
			&values[0], &values[1], &values[2],
			&values[3], &values[4], &values[5],
		); err != nil {
			return "", false, fmt.Errorf(
				"scanning freebuff desktop fingerprint message: %w", err,
			)
		}
		for _, value := range values {
			freebuffDesktopWriteFingerprintField(hasher, value)
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), true, nil
}

// freebuffDesktopWriteFingerprintField length-prefixes one value so adjacent
// fields cannot be confused for one another.
func freebuffDesktopWriteFingerprintField(hasher interface{ Write([]byte) (int, error) }, value string) {
	_, _ = hasher.Write([]byte(strconv.Itoa(len(value))))
	_, _ = hasher.Write([]byte{':'})
	_, _ = hasher.Write([]byte(value))
}

// freebuffDesktopCursorSchema describes the bounded watcher cursors. The store
// vendors no migration table, so the version is the shape the parser depends
// on: the number of columns it reads that the schema actually has. A build
// that adds or drops one of them moves the version and invalidates the cursors.
func freebuffDesktopCursorSchema(
	ctx context.Context, db *sql.DB,
) (int, []sqliteCursorTable, error) {
	version := 0
	required := map[string][]string{
		"threads": {
			"id", "title", "status", "model", "branch", "created_at",
			"updated_at", "last_turn_finished_at", "last_turn_outcome",
			"harness_state",
		},
		"messages": {
			"seq", "thread_id", "role", "parts_json", "attachments_json",
			"metrics_json", "ts",
		},
	}
	tables := make([]sqliteCursorTable, 0, len(required))
	for _, name := range []string{"threads", "messages"} {
		present, err := freebuffDesktopTableColumns(ctx, db, name)
		if err != nil {
			return 0, nil, err
		}
		for _, column := range required[name] {
			if present[column] {
				version++
			}
		}
		tables = append(tables, sqliteCursorTable{
			name: name, rowID: "rowid", sessionID: freebuffDesktopCursorOwner(name),
			identity: freebuffDesktopCursorIdentity(name),
		})
	}
	return version, tables, nil
}

// freebuffDesktopCursorOwner names the column that attributes a row to a
// thread. threads is its own session; messages carry thread_id.
func freebuffDesktopCursorOwner(table string) string {
	if table == "threads" {
		return "id"
	}
	return "thread_id"
}

// freebuffDesktopCursorIdentity identifies a row so a reused rowid is detected.
// The timestamp belongs in the identity because a rewritten message keeps its
// seq but advances its time.
func freebuffDesktopCursorIdentity(table string) string {
	if table == "threads" {
		return "CAST(id AS TEXT)"
	}
	return "thread_id || char(31) || COALESCE(role, '') || char(31) || " +
		"CAST(COALESCE(ts, 0) AS TEXT)"
}
