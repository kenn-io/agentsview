package alma

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// NewProviderFactory returns the provider for Alma. Each thread is one source,
// "<db>#<threadID>", which also yields the thread's subagent sessions.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.DBBackedProviderFactory{
		Def:  parser.CloneAgentDef(def),
		Spec: providerSpec,
		Tracker: &sourceset.SqliteChangeTracker{
			Agent: parser.AgentAlma,
			Open: func(_ context.Context, dbPath string, stableSnapshot bool) (*sql.DB, error) {
				return openDB(dbPath, stableSnapshot)
			},
			Schema: cursorSchema,
		},
	}
}

func openDB(dbPath string, stableSnapshot bool) (*sql.DB, error) {
	conn, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{
		StableSnapshot: stableSnapshot,
		BusyTimeoutMS:  parser.LiveStoreBusyTimeoutMS,
	})
	if err != nil {
		return nil, fmt.Errorf("opening Alma database %s: %w", dbPath, err)
	}
	return conn, nil
}

// cursorSchema names the tables whose new rows mark a thread as changed. Alma
// adds a turn's usage row when the turn ends, so a finished reply is read then.
func cursorSchema(ctx context.Context, conn *sql.DB) (int, []sourceset.SqliteCursorTable, error) {
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
		return 0, nil, fmt.Errorf("reading Alma schema version: %w", err)
	}
	return version, []sourceset.SqliteCursorTable{
		{Name: "chat_messages", RowID: "rowid", Identity: "id", SessionID: "thread_id"},
		{Name: "usage_records", RowID: "rowid", Identity: "id", SessionID: "thread_id"},
		{Name: "aux_usage_records", RowID: "rowid", Identity: "id", SessionID: "COALESCE(thread_id, '')"},
	}, nil
}

func providerSpec(stableSnapshot bool) sourceset.DBBackedProviderSpec {
	return sourceset.DBBackedProviderSpec{
		Agent:  parser.AgentAlma,
		DBName: DBName,
		FindDB: func(root string) string {
			if path := filepath.Join(root, DBName); root != "" && parser.IsRegularFile(path) {
				return path
			}
			return ""
		},
		StreamMeta: func(
			ctx context.Context, dbPath string, yield func(sourceset.DBBackedSessionMeta) error,
		) error {
			metas, err := listThreads(ctx, dbPath, stableSnapshot, "")
			if err != nil {
				return err
			}
			for _, meta := range metas {
				if err := yield(meta); err != nil {
					return err
				}
			}
			return nil
		},
		MetaForID: func(
			ctx context.Context, dbPath, threadID string,
		) (sourceset.DBBackedSessionMeta, bool, error) {
			metas, err := listThreads(ctx, dbPath, stableSnapshot, " AND t.id = ?", threadID)
			if err != nil || len(metas) == 0 {
				return sourceset.DBBackedSessionMeta{}, false, err
			}
			return metas[0], true, nil
		},
		FingerprintHash: func(ctx context.Context, dbPath, threadID string) (string, bool, error) {
			return fingerprintThread(ctx, dbPath, threadID, stableSnapshot)
		},
		Parse: func(
			ctx context.Context, dbPath, threadID, machine string,
		) ([]parser.ParseResult, error) {
			return parseThread(ctx, dbPath, threadID, machine, stableSnapshot)
		},
		// A subagent session comes from its thread's source.
		NormalizeRaw: func(raw string) string {
			threadID, _, _ := strings.Cut(raw, subagentMarker)
			return threadID
		},
		Caps: capabilities(),
	}
}

// listThreads lists the threads that may be archived. Incognito threads and
// threads without messages are left out.
func listThreads(
	ctx context.Context, dbPath string, stableSnapshot bool, filter string, args ...any,
) ([]sourceset.DBBackedSessionMeta, error) {
	conn, err := openDB(dbPath, stableSnapshot)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	metas, err := queryAll(ctx, conn, `
		SELECT t.id, t.updated_at FROM chat_threads t
		WHERE COALESCE(t.is_incognito, 0) = 0
		  AND EXISTS (SELECT 1 FROM chat_messages m WHERE m.thread_id = t.id)`+filter+`
		ORDER BY t.id`, args,
		func(rows *sql.Rows, meta *sourceset.DBBackedSessionMeta) error {
			var updated string
			if err := rows.Scan(&meta.SessionID, &updated); err != nil {
				return err
			}
			meta.VirtualPath = parser.VirtualSourcePath(dbPath, meta.SessionID)
			meta.FileMtime = parser.ParseTimestamp(updated).UnixNano()
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("listing Alma threads: %w", err)
	}
	return metas, nil
}

// fingerprintThread hashes the rows a thread's sessions are built from. Alma does
// not touch the update time in every message write, so the content is needed.
func fingerprintThread(
	ctx context.Context, dbPath, threadID string, stableSnapshot bool,
) (string, bool, error) {
	conn, err := openDB(dbPath, stableSnapshot)
	if err != nil {
		return "", false, err
	}
	defer conn.Close()
	hash := sha256.New()
	rows := 0
	for _, query := range []string{
		`SELECT json_array(t.title, t.model, t.reasoning_effort, t.metadata, t.updated_at,
		        t.is_generating, w.path, w.worktree_branch)
		 FROM chat_threads t LEFT JOIN workspaces w ON w.id = t.workspace_id WHERE t.id = ?`,
		`SELECT concat_ws(char(31), id, message, metadata, timestamp, parent_tool_call_id)
		 FROM chat_messages WHERE thread_id = ? ORDER BY rowid`,
		`SELECT json_array(message_id, model, input_tokens, output_tokens,
		        cached_input_tokens, cache_write_input_tokens, reasoning_tokens)
		 FROM usage_records WHERE thread_id = ? ORDER BY rowid`,
		`SELECT json_array(id, model, input_tokens, output_tokens,
		        cached_input_tokens, cache_write_input_tokens, reasoning_tokens)
		 FROM aux_usage_records WHERE thread_id = ? ORDER BY rowid`,
	} {
		values, err := queryAll(ctx, conn, query, []any{threadID},
			func(rows *sql.Rows, value *string) error { return rows.Scan(value) })
		if err != nil {
			return "", false, fmt.Errorf("fingerprinting Alma thread %s: %w", threadID, err)
		}
		rows += len(values)
		for _, value := range values {
			_, _ = fmt.Fprintf(hash, "%d:%s", len(value), value)
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), rows > 0, nil
}

func capabilities() parser.Capabilities {
	source := sourceset.DBBackedSourceCapabilities(parser.CapabilitySupported)
	// Database events use the change tracker instead of stored path hints.
	source.StoredSourceHints = parser.CapabilityUnsupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
