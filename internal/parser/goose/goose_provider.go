package goose

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.DBBackedProviderFactory{
		Def:            parser.CloneAgentDef(def),
		Spec:           gooseProviderSpec,
		NormalizeRoots: normalizeGooseRoots,
		Tracker: &sourceset.SqliteChangeTracker{
			Agent: parser.AgentGoose,
			Open: func(_ context.Context, dbPath string, stableSnapshot bool) (*sql.DB, error) {
				return openGooseDB(dbPath, stableSnapshot)
			},
			Schema: gooseCursorSchema,
		},
	}
}

func gooseProviderCapabilities() parser.Capabilities {
	source := sourceset.DBBackedSourceCapabilities(parser.CapabilityNotApplicable)
	// Watcher events use the bounded producer-row cursor below. Stored source
	// hints would enumerate every archived virtual member for each WAL event.
	source.StoredSourceHints = parser.CapabilityUnsupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

func gooseProviderSpec(stableSnapshot bool) sourceset.DBBackedProviderSpec {
	return sourceset.DBBackedProviderSpec{
		Agent:  parser.AgentGoose,
		DBName: parser.GooseDBName,
		FindDB: gooseDBPath,
		StreamMeta: func(
			ctx context.Context,
			dbPath string,
			yield func(sourceset.DBBackedSessionMeta) error,
		) error {
			return forEachGooseSessionMeta(ctx, dbPath, stableSnapshot, yield)
		},
		MetaForID: func(
			ctx context.Context, dbPath, sessionID string,
		) (sourceset.DBBackedSessionMeta, bool, error) {
			return gooseSessionMeta(ctx, dbPath, sessionID, stableSnapshot)
		},
		Parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]parser.ParseResult, error) {
			result, err := parseGooseSession(ctx, dbPath, sessionID, machine, stableSnapshot)
			if err != nil || result == nil {
				return nil, err
			}
			return []parser.ParseResult{*result}, nil
		},
		FingerprintHash: func(ctx context.Context, dbPath, sessionID string) (string, bool, error) {
			return gooseSessionFingerprint(ctx, dbPath, sessionID, stableSnapshot)
		},
		Caps: gooseProviderCapabilities(),
	}
}

func normalizeGooseRoots(roots []string) []string {
	cleaned := sourceset.CleanJSONLRoots(roots)
	out := make([]string, 0, len(cleaned))
	seen := make(map[string]struct{}, len(cleaned))
	for _, root := range cleaned {
		normalized := normalizeGooseRoot(root)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out
}

func normalizeGooseRoot(root string) string {
	root = filepath.Clean(root)
	if root == "" || root == "." {
		return ""
	}
	if filepath.Base(root) == parser.GooseDBName {
		return filepath.Dir(root)
	}
	candidates := []string{
		root,
		filepath.Join(root, "sessions"),
		filepath.Join(root, "data", "sessions"),
	}
	for _, candidate := range candidates {
		if parser.IsRegularFile(filepath.Join(candidate, parser.GooseDBName)) {
			return candidate
		}
	}
	switch filepath.Base(root) {
	case "sessions":
		return root
	case "data":
		return filepath.Join(root, "sessions")
	default:
		// A goose_dirs entry may point at the path root when no more specific
		// existing path or conventional basename identifies its shape.
		return filepath.Join(root, "data", "sessions")
	}
}

func gooseDBPath(dir string) string {
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, parser.GooseDBName)
	if !parser.IsRegularFile(path) {
		return ""
	}
	return path
}

// GooseSQLiteVirtualPath identifies one Goose session inside sessions.db.
func GooseSQLiteVirtualPath(dbPath, sessionID string) string {
	return parser.VirtualSourcePath(dbPath, sessionID)
}

func openGooseDB(dbPath string, stableSnapshot bool) (*sql.DB, error) {
	immutable := "0"
	if stableSnapshot {
		immutable = "1"
	}
	dsn := "file:" + parser.SqliteURIPath(dbPath) + "?mode=ro&immutable=" + immutable + "&_busy_timeout=3000"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening goose sessions database %s: %w", dbPath, err)
	}
	return db, nil
}

func gooseCursorSchema(
	ctx context.Context, db *sql.DB,
) (int, []sourceset.SqliteCursorTable, error) {
	version, err := gooseSchemaVersion(ctx, db)
	if err != nil {
		return 0, nil, err
	}
	hasUsage, err := gooseTableExists(ctx, db, "usage_ledger")
	if err != nil {
		return 0, nil, err
	}
	tables := []sourceset.SqliteCursorTable{
		{
			Name: "sessions", RowID: "rowid", SessionID: "id",
			Identity: "CAST(id AS TEXT)",
		},
		{
			Name: "messages", RowID: "id", SessionID: "session_id",
			Identity: "session_id || char(31) || COALESCE(message_id, '') || char(31) || created_timestamp",
		},
	}
	if hasUsage {
		tables = append(tables, sourceset.SqliteCursorTable{
			Name: "usage_ledger", RowID: "id", SessionID: "session_id",
			Identity: "session_id || char(31) || COALESCE(model, '') || char(31) || created_timestamp",
		})
	}
	return version, tables, nil
}
