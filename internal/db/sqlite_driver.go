package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"

	"go.kenn.io/agentsview/internal/parser"
	corerecall "go.kenn.io/agentsview/internal/recall"
	"go.kenn.io/agentsview/internal/searchtext"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/search/textmatch"
)

const (
	SQLiteUsageDriverName   = "agentsview_sqlite3"
	SQLiteArchiveDriverName = "agentsview_archive_sqlite3"
)

// SimpleFTSJiebaMu serializes the two upstream entry points that share
// cppjieba's module-global dictionary state: jieba_dict and jieba_query.
// The simple FTS tokenizer used by MATCH, trigger maintenance, and rebuilds
// does not read that state; it tokenizes documents directly by code point.
var SimpleFTSJiebaMu sync.Mutex

var ArchiveSQLiteDriver *sqlite3.SQLiteDriver

func init() {
	sql.Register(SQLiteUsageDriverName, &sqlite3.SQLiteDriver{
		ConnectHook: configureSQLiteConnection,
	})
	drv := &sqlite3.SQLiteDriver{ConnectHook: configureArchiveSQLiteConnection}
	if SimpleFTSRuntimeConfig.Available() {
		drv.Extensions = []string{SimpleFTSRuntimeConfig.libraryPath}
	}
	sql.Register(SQLiteArchiveDriverName, drv)
	ArchiveSQLiteDriver = drv
}

type archiveWriterConnector struct {
	dsn string
}

func (c *archiveWriterConnector) Driver() driver.Driver { return ArchiveSQLiteDriver }

func (c *archiveWriterConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := ArchiveSQLiteDriver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	sqlite := conn.(*sqlite3.SQLiteConn)
	if err := configureArchiveWriterConnection(sqlite); err != nil {
		_ = sqlite.Close()
		return nil, err
	}
	return sqlite, nil
}

func configureArchiveWriterConnection(conn *sqlite3.SQLiteConn) error {
	if _, err := conn.Exec(fmt.Sprintf("PRAGMA journal_size_limit = %d", walJournalSizeLimitBytes), nil); err != nil {
		return fmt.Errorf("setting journal_size_limit: %w", err)
	}
	if !SimpleFTSRuntimeConfig.Available() {
		return nil
	}
	// A new archive has no schema yet. Initialization installs the triggers
	// after creating the index; replacements restore them when it exists.
	rows, err := conn.Query("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('messages_cjk_fts', 'messages', 'image_text_cache', 'sessions', 'messages_cjk_fts_pending_sessions', 'stats')", nil)
	if err != nil {
		return fmt.Errorf("checking CJK FTS schema: %w", err)
	}
	values := make([]driver.Value, 1)
	err = rows.Next(values)
	_ = rows.Close()
	if err != nil {
		return fmt.Errorf("checking CJK FTS schema: %w", err)
	}
	if values[0].(int64) == 6 {
		if _, err := conn.Exec(schemaCJKFTSTriggers, nil); err != nil {
			return fmt.Errorf("installing CJK FTS triggers: %w", err)
		}
	}
	return nil
}

func openArchiveWriter(path string) *sql.DB {
	return openArchiveWriterDSN(MakeDSN(path, false))
}

func openArchiveWriterDSN(dsn string) *sql.DB {
	// Reserve the writer lock before transaction reads. A deferred upgrade can
	// fail immediately while a reader briefly locks the WAL to reread its header.
	writer := sql.OpenDB(&archiveWriterConnector{dsn: dsn + "&_txlock=immediate"})
	writer.SetMaxOpenConns(1)
	return writer
}

// Each pool uses the configured archive driver and the DB's shared registry,
// so reads from retired pools remain visible after Reopen.
type archiveReaderConnector struct {
	dsn   string
	reads *readRegistry
}

func (c *archiveReaderConnector) Driver() driver.Driver { return ArchiveSQLiteDriver }

func (c *archiveReaderConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := ArchiveSQLiteDriver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &DiagnosticReaderConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), reads: c.reads}, nil
}

func (db *DB) openReader(path string) *sql.DB {
	// Serving readers repeatedly execute the same session and transcript SQL.
	return db.OpenReaderDSN(MakeDSN(path, true) + "&_stmt_cache_size=64")
}

func (db *DB) OpenReaderDSN(dsn string) *sql.DB {
	reader := sql.OpenDB(&archiveReaderConnector{dsn: dsn, reads: &db.reads})
	configureReaderPool(reader)
	return reader
}

func configureSQLiteConnection(conn *sqlite3.SQLiteConn) error {
	// Tool inputs and call summaries can be NULL. Preserve NULL for scans.
	if err := conn.RegisterFunc("agentsview_search_text", func(value any) any {
		if text, ok := value.(string); ok {
			return searchtext.WithoutInlineImages(text)
		}
		return value
	}, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_prompt_pin_text", promptPinText, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_has_prompt_images", hasPromptImages, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_terms_contains", func(text, term string) bool {
		text = strings.Map(stringutil.LowerSearchRune, text)
		term = strings.Map(stringutil.LowerSearchRune, term)
		return strings.Contains(text, term)
	}, true); err != nil {
		return err
	}
	// The search indexes hold this fold, so every writer needs it.
	if err := conn.RegisterFunc("agentsview_fold_text", textmatch.Fold, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_text_contains", func(text, folded string) bool {
		return strings.Contains(textmatch.Fold(text), folded)
	}, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_virtual_member", func(agent, path string) bool {
		base := path[strings.LastIndexAny(path, `/\`)+1:]
		return strings.Contains(base, "#") && !isPlainTranscript(parser.AgentType(agent), path)
	}, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_transcript_may_contain", transcriptMayContain, false); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_local_date", func(message, session, zone string) string {
		_, date, _ := (AnalyticsFilter{Timezone: zone}).ResolveSkillRowTime(message, session)
		return date
	}, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_trend_timestamp", func(message, started, created string) string {
		_, value := TrendTimestamp(message, started, created)
		return value
	}, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc(
		"agentsview_timestamp_unix_micro",
		sqliteTimestampUnixMicro,
		true,
	); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_aligned_checkpoint", blockAlignedSHA256State, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_tool_payload_expired", func(timestamp string, cutoff int64) bool {
		return ToolPayloadExpired(timestamp, time.UnixMicro(cutoff))
	}, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_stored_root_within", storedRootWithin, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc(
		"agentsview_usage_output_tokens",
		sqliteUsageOutputTokens,
		true,
	); err != nil {
		return err
	}
	if err := conn.RegisterFunc(
		"agentsview_usage_web_search_requests",
		ParseUsageWebSearchRequests,
		true,
	); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_phrase_match", phraseMatch, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_recall_has_token", corerecall.HasToken, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_top_session_started_order", func(raw string) string {
		// Match GroupTopSessions, including nanoseconds, offsets, and invalid dates.
		started, _ := time.Parse(time.RFC3339Nano, raw)
		// Flip the sign bit so lexicographic order matches signed seconds.
		return fmt.Sprintf("%016x%08x", uint64(started.Unix())^(1<<63), started.Nanosecond())
	}, true); err != nil {
		return err
	}
	return conn.RegisterFunc("agentsview_read_path", parser.ResolveReadPath, true)
}

func configureArchiveSQLiteConnection(conn *sqlite3.SQLiteConn) error {
	if err := configureSQLiteConnection(conn); err != nil {
		return err
	}
	if err := conn.RegisterFunc("agentsview_fold_path", FoldFilePath, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc(
		"agentsview_cjk_fts_fingerprint",
		func() string { return SimpleFTSRuntimeConfig.Fingerprint },
		true,
	); err != nil {
		return fmt.Errorf("registering CJK FTS fingerprint: %w", err)
	}
	if !SimpleFTSRuntimeConfig.Available() {
		return nil
	}

	// Upstream reads jieba_dict_path only while constructing/using
	// jieba_query's process-global cppjieba instance. Serialize the setter
	// with every internal jieba_query call. MATCH and index maintenance use
	// SimpleTokenizer::tokenize and do not consult this path.
	SimpleFTSJiebaMu.Lock()
	defer SimpleFTSJiebaMu.Unlock()
	if _, err := conn.Exec(
		"SELECT jieba_dict(?)",
		[]driver.Value{SimpleFTSRuntimeConfig.dictionaryPath},
	); err != nil {
		return fmt.Errorf("configuring simple FTS5 dictionaries: %w", err)
	}
	return nil
}

func sqliteTimestampUnixMicro(raw string) any {
	timestamp, ok := ParseStoredTimestamp(raw)
	if !ok {
		return nil
	}
	return timestamp.UTC().UnixMicro()
}

func sqliteUsageOutputTokens(tokenJSON string) int {
	_, outputTokens, _, _ := ParseUsageTokenCounters(tokenJSON)
	return outputTokens
}
