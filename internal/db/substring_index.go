package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"runtime"
	"slices"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/db/trigrampack"
	"go.kenn.io/agentsview/internal/searchtext"
)

// The substring index lists, for each three-character sequence, the messages
// whose text contains it. A substring search intersects the lists for
// the pattern's sequences instead of reading every message body. detail=none
// keeps only message IDs, about a fifth of the indexed text, and the search
// checks each candidate with LIKE or, for terms with cased non-ASCII
// letters, a Go function. The index only has to return a superset.
// Dialogue text and thinking text get separate tables because a detail=none
// table cannot tell which column a sequence came from.
const schemaSubstringIndex = `
CREATE VIEW IF NOT EXISTS message_trigram_source AS
SELECT id, session_id, agentsview_search_text(COALESCE(dialogue_text, content)) AS content,
    agentsview_search_text(thinking_text) AS thinking FROM messages;
CREATE VIRTUAL TABLE IF NOT EXISTS message_trigram_fts USING fts5(
    content,
    content='message_trigram_source', content_rowid='id',
    tokenize='trigram', detail='none', columnsize=0
);
CREATE VIRTUAL TABLE IF NOT EXISTS thinking_trigram_fts USING fts5(
    thinking,
    content='message_trigram_source', content_rowid='id',
    tokenize='trigram', detail='none', columnsize=0
);
CREATE TRIGGER IF NOT EXISTS messages_trigram_ai AFTER INSERT ON messages BEGIN
    INSERT INTO message_trigram_fts(rowid, content)
        VALUES (new.id, agentsview_search_text(COALESCE(new.dialogue_text, new.content)));
    INSERT INTO thinking_trigram_fts(rowid, thinking) VALUES (new.id, agentsview_search_text(new.thinking_text));
END;
` + messagesTrigramADTriggerDDL + `
CREATE TRIGGER IF NOT EXISTS messages_trigram_au
AFTER UPDATE OF content, dialogue_text, thinking_text ON messages BEGIN
    INSERT INTO message_trigram_fts(message_trigram_fts, rowid, content)
        SELECT 'delete', old.id, agentsview_search_text(COALESCE(old.dialogue_text, old.content))
        WHERE COALESCE(old.dialogue_text, old.content) IS NOT COALESCE(new.dialogue_text, new.content);
    INSERT INTO message_trigram_fts(rowid, content)
        SELECT new.id, agentsview_search_text(COALESCE(new.dialogue_text, new.content))
        WHERE COALESCE(old.dialogue_text, old.content) IS NOT COALESCE(new.dialogue_text, new.content);
    INSERT INTO thinking_trigram_fts(thinking_trigram_fts, rowid, thinking)
        SELECT 'delete', old.id, agentsview_search_text(old.thinking_text) WHERE old.thinking_text IS NOT new.thinking_text;
    INSERT INTO thinking_trigram_fts(rowid, thinking)
        SELECT new.id, agentsview_search_text(new.thinking_text) WHERE old.thinking_text IS NOT new.thinking_text;
END;
`

// messagesTrigramADTriggerDDL mirrors message row removals into the trigram
// substring FTS tables.
const messagesTrigramADTriggerDDL = `
CREATE TRIGGER IF NOT EXISTS messages_trigram_ad AFTER DELETE ON messages BEGIN
    INSERT INTO message_trigram_fts(message_trigram_fts, rowid, content)
        VALUES ('delete', old.id, agentsview_search_text(COALESCE(old.dialogue_text, old.content)));
    INSERT INTO thinking_trigram_fts(thinking_trigram_fts, rowid, thinking)
        VALUES ('delete', old.id, agentsview_search_text(old.thinking_text));
END;
`

// substringBuildCursorKey holds the last message ID that a build in batches has
// indexed. It exists only while such a build is unfinished.
const substringBuildCursorKey = "message_substring_build"

// substringBuildSchema is schemaSubstringIndex under other names, so searches
// never read an incomplete index. Its triggers leave messages after the cursor
// to a later batch, because deleting a row that was never added corrupts an
// FTS5 index.
var substringBuildSchema = func() string {
	const cursor = "(SELECT value FROM stats WHERE key='" + substringBuildCursorKey + "')"
	return strings.NewReplacer(
		"message_trigram_fts", "message_trigram_build",
		"thinking_trigram_fts", "thinking_trigram_build",
		"messages_trigram_a", "messages_trigram_build_a",
		"AFTER DELETE ON messages BEGIN", "AFTER DELETE ON messages WHEN old.id <= "+cursor+" BEGIN",
		"ON messages BEGIN", "ON messages WHEN new.id <= "+cursor+" BEGIN",
	).Replace(schemaSubstringIndex)
}()

var dropSubstringBuildTriggersSQL = []string{
	"DROP TRIGGER IF EXISTS messages_trigram_build_ai",
	"DROP TRIGGER IF EXISTS messages_trigram_build_ad",
	"DROP TRIGGER IF EXISTS messages_trigram_build_au",
}

var dropSubstringBuildSQL = append(slices.Clone(dropSubstringBuildTriggersSQL),
	"DROP TABLE IF EXISTS message_trigram_build",
	"DROP TABLE IF EXISTS thinking_trigram_build",
	"DELETE FROM stats WHERE key='"+substringBuildCursorKey+"'",
)

var dropLiveSubstringIndexSQL = append(slices.Clone(dropSubstringBuildSQL),
	"DROP TRIGGER IF EXISTS messages_trigram_ai",
	"DROP TRIGGER IF EXISTS messages_trigram_ad",
	"DROP TRIGGER IF EXISTS messages_trigram_au",
	"DROP TABLE IF EXISTS message_trigram_fts",
	"DROP TABLE IF EXISTS thinking_trigram_fts",
	"DROP VIEW IF EXISTS message_trigram_source",
)

// Interrupted builds use the same source view as the completed indexes.
var substringTables = []string{"message_trigram_fts", "thinking_trigram_fts", "message_trigram_build", "thinking_trigram_build"}

var DropSubstringIndexSQL = append(slices.Clone(dropLiveSubstringIndexSQL),
	"DROP TABLE IF EXISTS message_trigram_fts_retired_data",
	"DROP TABLE IF EXISTS thinking_trigram_fts_retired_data",
	"DROP TABLE IF EXISTS message_trigram_build_retired_data",
	"DROP TABLE IF EXISTS thinking_trigram_build_retired_data",
)

const (
	ToolSubstringStateKey         = "tool_substring_index_ready"
	toolSubstringVersion          = "2"
	toolSubstringReady            = toolSubstringVersion + ":ready"
	defaultSubstringBatchBytes    = 1 << 20
	toolSubstringPackMinBytes     = 8 << 10
	toolSubstringLargeHashTrigger = 64 << 10
	toolSubstringBuildHashSize    = 12 << 20
	ToolSubstringDefaultHashSize  = 1 << 20
	toolSubstringBuildAutomerge   = 8
	ToolSubstringDefaultAutomerge = 4
)

// Each batch has a row limit and separate byte limits for small and large
// (>= 8 KiB) rows. Packing then ends the batch
// once it has queued toolSubstringPackedBatchBytes for SQLite. Serial unit
// tests shrink them and must not call t.Parallel().
var (
	ToolSubstringBatchRows              = 1024
	toolSubstringSmallBatchBytes  int64 = defaultSubstringBatchBytes
	toolSubstringLargeBatchBytes  int64 = 64 << 20
	toolSubstringPackedBatchBytes       = defaultSubstringBatchBytes
)

// SetToolSubstringBatchRowsForTest overrides ToolSubstringBatchRows so tests
// outside this package can cross a batch boundary with a few rows. It returns
// a func restoring the previous value. Callers must not run in parallel.
func SetToolSubstringBatchRowsForTest(rows int) (restore func()) {
	prev := ToolSubstringBatchRows
	ToolSubstringBatchRows = rows
	return func() { ToolSubstringBatchRows = prev }
}

type toolSubstringField struct{ Index, source, column string }

var ToolSubstringFields = []toolSubstringField{
	{"tool_input_trigram_fts", "tool_calls", "input_json"},
	{"tool_result_trigram_fts", "tool_calls", "result_content"},
	{"tool_event_trigram_fts", "tool_result_events", "content"},
}

func toolSubstringDDL(f toolSubstringField) string {
	return fmt.Sprintf(`CREATE VIRTUAL TABLE IF NOT EXISTS %[1]s USING fts5(%[3]s, content='', contentless_delete=1, tokenize='trigram', detail='none');
CREATE TRIGGER IF NOT EXISTS %[1]s_ai AFTER INSERT ON %[2]s BEGIN
 INSERT INTO %[1]s(rowid, %[3]s) VALUES(new.id, agentsview_search_text(new.%[3]s)); END;
CREATE TRIGGER IF NOT EXISTS %[1]s_ad AFTER DELETE ON %[2]s BEGIN
 DELETE FROM %[1]s WHERE rowid=old.id; END;
CREATE TRIGGER IF NOT EXISTS %[1]s_au AFTER UPDATE OF %[3]s ON %[2]s WHEN old.%[3]s IS NOT new.%[3]s BEGIN
 DELETE FROM %[1]s WHERE rowid=old.id;
 INSERT INTO %[1]s(rowid, %[3]s) VALUES(new.id, agentsview_search_text(new.%[3]s)); END;`, f.Index, f.source, f.column)
}

func DropToolSubstringSQL() []string {
	var stmts []string
	for _, f := range ToolSubstringFields {
		for _, suffix := range []string{"_ai", "_ad", "_au"} {
			stmts = append(stmts, "DROP TRIGGER IF EXISTS "+f.Index+suffix)
		}
		stmts = append(stmts, "DROP TABLE IF EXISTS "+f.Index)
	}
	return stmts
}

func HasToolSubstringIndex(ctx context.Context, q RecallQueryRower) bool {
	return hasBuiltIndex(ctx, q, ToolSubstringStateKey, toolSubstringReady,
		"tool_input_trigram_fts", "tool_result_trigram_fts", "tool_event_trigram_fts")
}

// hasBuiltIndex reports whether stateKey holds ready and every table can be read.
func hasBuiltIndex(ctx context.Context, q RecallQueryRower, stateKey, ready string, tables ...string) bool {
	var built bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM stats WHERE key=? AND CAST(value AS TEXT)=?)", stateKey, ready).Scan(&built); err != nil || !built {
		return false
	}
	reads := make([]string, len(tables))
	rows := make([]any, len(tables))
	for i, table := range tables {
		reads[i] = "(SELECT 1 FROM " + table + " LIMIT 1)"
		rows[i] = new(sql.NullInt64)
	}
	return q.QueryRowContext(ctx, "SELECT "+strings.Join(reads, ", ")).Scan(rows...) == nil
}

// PrepareToolSubstringIndex creates missing tables and resumes incomplete builds.
func PrepareToolSubstringIndex(ctx context.Context, w *WriteHandle) (bool, error) {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	pending, err := prepareToolSubstringIndexTx(ctx, tx)
	if err != nil {
		return false, err
	}
	return pending, tx.Commit()
}

func toolIndexState(ctx context.Context, tx *sql.Tx) (int, sql.NullString, error) {
	var count int
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')), (SELECT CAST(value AS TEXT) FROM stats WHERE key=?)`, ToolSubstringStateKey).Scan(&count, &state); err != nil {
		return 0, state, err
	}
	return count, state, nil
}

func newerToolIndex(state sql.NullString) bool {
	return state.Valid && !strings.HasPrefix(state.String, toolSubstringVersion+":")
}

func dropToolIndexTx(ctx context.Context, tx *sql.Tx) error {
	for _, f := range ToolSubstringFields {
		if err := detachFTSData(ctx, tx, f.Index, f.Index); err != nil {
			return err
		}
	}
	for _, stmt := range DropToolSubstringSQL() {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key=?", ToolSubstringStateKey)
	return err
}

func prepareToolSubstringIndexTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	// Lock before reading state so concurrent builders cannot stale the snapshot.
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=value WHERE key=?", ToolSubstringStateKey); err != nil {
		return false, err
	}
	var available bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_module_list WHERE name='fts5')`).Scan(&available); err != nil {
		return false, err
	}
	if !available {
		return false, nil
	}
	pending, err := scopedUpgradePending(ctx, tx)
	if err != nil {
		return false, err
	}
	if pending {
		return false, nil
	}
	// Prepared before the tool version check, so a tool index from a newer
	// build cannot skip the title index.
	namesPending, err := prepareSessionNameIndexTx(ctx, tx)
	if err != nil {
		return false, err
	}
	count, state, err := toolIndexState(ctx, tx)
	if err != nil {
		return false, err
	}
	if state.Valid && strings.HasPrefix(state.String, "1:") {
		// Version 1 indexed raw images. Replace its triggers before resuming
		// the normal batched build, even if the old build was unfinished.
		count = 0
	} else if newerToolIndex(state) {
		return namesPending, nil
	}
	if count == len(ToolSubstringFields) && state.Valid && state.String == toolSubstringReady {
		return namesPending, nil
	}
	if count != len(ToolSubstringFields) {
		if err := dropToolIndexTx(ctx, tx); err != nil {
			return false, err
		}
		for _, f := range ToolSubstringFields {
			if _, err := tx.ExecContext(ctx, toolSubstringDDL(f)); err != nil {
				return false, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO stats(key,value) VALUES(?, ?)", ToolSubstringStateKey, toolSubstringVersion+":0:0"); err != nil {
		return false, err
	}
	return true, nil
}

// trigramPackMaxWorkers bounds parallel packing goroutines so memory stays
// small (each worker holds ~300 KiB of scratch tables).
const trigramPackMaxWorkers = 8

type toolSubstringRow struct {
	id      int64
	content string
}

// toolSubstringBuilder holds reusable per-worker trigram packing state across
// batches of a tool substring index build. Callers discard it when the build
// finishes so scratch memory is not retained.
type toolSubstringBuilder struct {
	packers      []*trigrampack.Packer
	raisedConfig [3]bool
}

func NewToolSubstringBuilder() *toolSubstringBuilder {
	return &toolSubstringBuilder{}
}

func (b *toolSubstringBuilder) ensurePackers(n int) {
	for len(b.packers) < n {
		b.packers = append(b.packers, trigrampack.New())
	}
}

// packRows deduplicates trigrams for each row in parallel.
func (b *toolSubstringBuilder) packRows(rows []toolSubstringRow) []string {
	out := make([]string, len(rows))
	if len(rows) == 0 {
		return out
	}
	if len(rows) == 1 {
		b.ensurePackers(1)
		out[0] = b.packers[0].Pack(searchtext.WithoutInlineImages(rows[0].content))
		return out
	}
	workers := min(runtime.GOMAXPROCS(0), trigramPackMaxWorkers, len(rows))
	b.ensurePackers(workers)
	jobs := make(chan int, len(rows))
	for i := range rows {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(pk *trigrampack.Packer) {
			defer wg.Done()
			for idx := range jobs {
				out[idx] = pk.Pack(searchtext.WithoutInlineImages(rows[idx].content))
			}
		}(b.packers[w])
	}
	wg.Wait()
	return out
}

// discoverToolSubstringBuilder runs discovery for a repair that has no builder,
// because a queued repair can follow a discovery that failed before it created
// the index. It sets the builder only when discovery succeeds with work pending.
func discoverToolSubstringBuilder(ctx context.Context, w *WriteHandle, builder **toolSubstringBuilder) error {
	if *builder != nil {
		return nil
	}
	pending, err := PrepareToolSubstringIndex(ctx, w)
	if err == nil && pending {
		*builder = NewToolSubstringBuilder()
	}
	return err
}

// repairToolSubstringBatch builds one batch, reusing an earlier discovery.
func repairToolSubstringBatch(ctx context.Context, w *WriteHandle, builder **toolSubstringBuilder) (bool, error) {
	if err := discoverToolSubstringBuilder(ctx, w, builder); err != nil || *builder == nil {
		return err == nil, err
	}
	return BuildToolSubstringBatch(ctx, w, *builder)
}

type toolSubstringCursor struct {
	field int
	id    int64
}

// BuildToolSubstringBatch bounds each transaction by source rows and bytes.
// The session title index builds first, one batch per call.
// The builder carries packing scratch space and FTS5 config state across the
// batches of one build.
func BuildToolSubstringBatch(ctx context.Context, w *WriteHandle, builder *toolSubstringBuilder) (bool, error) {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Acquire the write lock before reading the cursor, so concurrent builders
	// wait for the latest committed state instead of upgrading a stale snapshot.
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=value WHERE key=?", ToolSubstringStateKey); err != nil {
		return false, err
	}
	if cleaned, err := deleteRetiredFTSBatchTx(ctx, tx, "tool_input_trigram_fts", "tool_result_trigram_fts", "tool_event_trigram_fts", SessionNameIndexTable); err != nil {
		return false, err
	} else if cleaned {
		return false, tx.Commit()
	}
	if built, err := buildSessionNameBatchTx(ctx, tx); err != nil {
		return false, err
	} else if built {
		return false, tx.Commit()
	}
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT CAST(value AS TEXT) FROM stats WHERE key=?)", ToolSubstringStateKey).Scan(&state); err != nil {
		return false, err
	}
	if newerToolIndex(state) {
		// A newer build's tool index leaves nothing here to build.
		return true, tx.Commit()
	}
	if !strings.HasPrefix(state.String, toolSubstringVersion+":") {
		return false, fmt.Errorf("unknown tool substring index version %q", state.String)
	}
	if state.String == toolSubstringReady {
		return true, tx.Commit()
	}
	var next toolSubstringCursor
	if _, err := fmt.Sscanf(state.String, toolSubstringVersion+":%d:%d", &next.field, &next.id); err != nil {
		return false, fmt.Errorf("invalid tool substring cursor %q", state.String)
	}
	for next.field < len(ToolSubstringFields) {
		f := ToolSubstringFields[next.field]
		last, hasSmall, hasLarge, err := selectToolSubstringBatchTx(ctx, tx, f, next.id)
		if err != nil {
			return false, err
		}
		if last == 0 {
			next.field++
			next.id = 0
			continue
		}
		var large []packedToolRow
		if hasLarge {
			if large, last, err = packLargeToolSubstringRowsTx(ctx, tx, f, next.id, last, builder); err != nil {
				return false, err
			}
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+f.Index+" WHERE rowid > ? AND rowid <= ?", next.id, last); err != nil {
			return false, err
		}
		if hasSmall {
			if _, err = tx.ExecContext(ctx,
				"INSERT INTO "+f.Index+"(rowid, "+f.column+") SELECT id, agentsview_search_text("+f.column+") FROM "+f.source+" WHERE id > ? AND id <= ? AND octet_length("+f.column+") >= 3 AND octet_length("+f.column+") < ?",
				next.id, last, toolSubstringPackMinBytes,
			); err != nil {
				return false, err
			}
		}
		if err := insertPackedToolSubstringRowsTx(ctx, tx, next.field, f, large, builder); err != nil {
			return false, err
		}
		next.id = last
		if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=? WHERE key=?", fmt.Sprintf("%s:%d:%d", toolSubstringVersion, next.field, next.id), ToolSubstringStateKey); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if err := restoreToolSubstringFTSConfigTx(ctx, tx); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE stats SET value=? WHERE key=?", toolSubstringReady, ToolSubstringStateKey); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func selectToolSubstringBatchTx(
	ctx context.Context, tx *sql.Tx, f toolSubstringField, afterID int64,
) (last int64, hasSmall, hasLarge bool, err error) {
	// octet_length reads the record header without loading overflow pages.
	rows, err := tx.QueryContext(ctx,
		"SELECT id, octet_length("+f.column+") FROM "+f.source+" WHERE id > ? ORDER BY id LIMIT ?",
		afterID, ToolSubstringBatchRows,
	)
	if err != nil {
		return 0, false, false, err
	}
	defer rows.Close()
	var smallBytes, largeBytes int64
	count := 0
	for rows.Next() {
		var id int64
		var n sql.NullInt64
		if err = rows.Scan(&id, &n); err != nil {
			return 0, false, false, err
		}
		rowBytes := n.Int64
		if last != 0 {
			if rowBytes >= toolSubstringPackMinBytes {
				if largeBytes+rowBytes > toolSubstringLargeBatchBytes {
					break
				}
			} else if rowBytes >= 3 {
				if smallBytes+rowBytes > toolSubstringSmallBatchBytes {
					break
				}
			}
		}
		last = id
		count++
		if rowBytes >= toolSubstringPackMinBytes {
			largeBytes += rowBytes
			hasLarge = true
		} else if rowBytes >= 3 {
			smallBytes += rowBytes
			hasSmall = true
		}
		if count >= ToolSubstringBatchRows || smallBytes >= toolSubstringSmallBatchBytes || largeBytes >= toolSubstringLargeBatchBytes {
			break
		}
	}
	if err = rows.Err(); err != nil {
		return 0, false, false, err
	}
	return last, hasSmall, hasLarge, rows.Close()
}

// packedToolRow is one large row's packed text, ready to insert.
type packedToolRow struct {
	id   int64
	text string
}

// packLargeToolSubstringRowsTx reads the large rows in (afterID, lastID] in
// id order and packs them in parallel groups. It keeps rows until their packed
// text reaches toolSubstringPackedBatchBytes and returns the id of the last
// row it kept as the batch's new end; otherwise it returns lastID. A group
// packed past that row is read and packed again by the next batch.
func packLargeToolSubstringRowsTx(
	ctx context.Context, tx *sql.Tx, f toolSubstringField, afterID, lastID int64,
	builder *toolSubstringBuilder,
) (kept []packedToolRow, end int64, err error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT id, "+f.column+" FROM "+f.source+" WHERE id > ? AND id <= ? AND octet_length("+f.column+") >= ? ORDER BY id",
		afterID, lastID, toolSubstringPackMinBytes,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	packedBytes := 0
	full := false
	// keep appends packed rows in order and stops once they reach the budget.
	// It runs only while the budget is unspent, so a batch's first row is
	// always kept and one oversized row still makes progress.
	keep := func(group []toolSubstringRow) {
		for i, text := range builder.packRows(group) {
			kept = append(kept, packedToolRow{id: group[i].id, text: text})
			packedBytes += len(text)
			end = group[i].id
			if full = packedBytes >= toolSubstringPackedBatchBytes; full {
				return
			}
		}
	}
	group := make([]toolSubstringRow, 0, trigramPackMaxWorkers)
	for !full && rows.Next() {
		var r toolSubstringRow
		if err = rows.Scan(&r.id, &r.content); err != nil {
			return nil, 0, err
		}
		if group = append(group, r); len(group) == trigramPackMaxWorkers {
			keep(group)
			group = group[:0]
		}
	}
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	if !full && len(group) > 0 {
		keep(group)
	}
	if !full {
		end = lastID
	}
	return kept, end, rows.Close()
}

func insertPackedToolSubstringRowsTx(
	ctx context.Context, tx *sql.Tx, fieldIdx int, f toolSubstringField,
	kept []packedToolRow, builder *toolSubstringBuilder,
) error {
	if len(kept) == 0 {
		return nil
	}
	// Raise FTS5 hashsize and automerge only when a packed document is large
	// enough to overflow FTS5's 1 MiB default hash table mid-row. Small-row
	// batches keep the 1 MiB default because SQLite's fts5HashKey2 saturates
	// ~15 bits for 3-byte ASCII trigrams.
	if !builder.raisedConfig[fieldIdx] && slices.ContainsFunc(kept, func(r packedToolRow) bool {
		return len(r.text) >= toolSubstringLargeHashTrigger
	}) {
		if err := setToolSubstringFTSConfigTx(ctx, tx, f.Index, toolSubstringBuildHashSize, toolSubstringBuildAutomerge); err != nil {
			return err
		}
		builder.raisedConfig[fieldIdx] = true
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO "+f.Index+"(rowid, "+f.column+") VALUES(?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range kept {
		if len(r.text) < 3 {
			continue
		}
		if _, err := stmt.ExecContext(ctx, r.id, r.text); err != nil {
			return err
		}
	}
	return nil
}

func restoreToolSubstringFTSConfigTx(ctx context.Context, tx *sql.Tx) error {
	for _, f := range ToolSubstringFields {
		if err := setToolSubstringFTSConfigTx(ctx, tx, f.Index, ToolSubstringDefaultHashSize, ToolSubstringDefaultAutomerge); err != nil {
			return err
		}
	}
	return nil
}

func setToolSubstringFTSConfigTx(ctx context.Context, tx *sql.Tx, index string, hashsize, automerge int) error {
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("INSERT INTO %[1]s(%[1]s, rank) VALUES('hashsize', %d)", index, hashsize),
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		fmt.Sprintf("INSERT INTO %[1]s(%[1]s, rank) VALUES('automerge', %d)", index, automerge),
	)
	return err
}

const legacySubstringViewSQL = `EXISTS(SELECT 1 FROM sqlite_master WHERE type='view' AND name='message_trigram_source'
				AND instr(sql, 'agentsview_search_text') = 0)`

// ensureSubstringIndex builds the substring index once for an archive that
// lacks it, after column migrations have added thinking_text. The build reads
// every message body, so a large archive waits for it on the first writable
// open after an upgrade. Builds without FTS5 keep scanning bodies.
func ensureSubstringIndex(ctx context.Context, w *WriteHandle, progress OpenProgressFunc, deferBuild bool) (bool, error) {
	var available, exists, unfinished, legacy bool
	if err := w.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM pragma_module_list WHERE name = 'fts5'),
			EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='message_trigram_fts'),
			EXISTS(SELECT 1 FROM stats WHERE key = ?),
			`+legacySubstringViewSQL, substringBuildCursorKey,
	).Scan(&available, &exists, &unfinished, &legacy); err != nil {
		return false, fmt.Errorf("checking substring index: %w", err)
	}
	if available && legacy {
		// Retire the old tables with the first batch, off the daemon startup path.
		if deferBuild {
			return true, nil
		}
		exists = false
	}
	if available && exists && unfinished {
		// An older release built its own index beside an unfinished build.
		for _, stmt := range dropSubstringBuildSQL {
			if _, err := w.ExecContext(ctx, stmt); err != nil {
				return false, fmt.Errorf("removing unfinished substring index: %w", err)
			}
		}
	}
	if !available || exists {
		return false, nil
	}
	if deferBuild {
		var hasMessages bool
		if err := w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages)`).Scan(&hasMessages); err != nil {
			return false, fmt.Errorf("checking messages for substring index: %w", err)
		}
		if hasMessages {
			return true, nil
		}
	}
	progress.report("Building substring search index")
	log.Print("building SQLite substring search index; scanning all messages")
	return false, rebuildSubstringIndex(ctx, w)
}

// rebuildSubstringIndex replaces the index, its triggers, and its contents in
// one transaction, so readers see either no index or a complete one.
func rebuildSubstringIndex(ctx context.Context, w *WriteHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := append(append([]string{}, DropSubstringIndexSQL...),
		schemaSubstringIndex,
		"INSERT INTO message_trigram_fts(message_trigram_fts) VALUES('rebuild')",
		"INSERT INTO thinking_trigram_fts(thinking_trigram_fts) VALUES('rebuild')",
	)
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("building substring index: %w", err)
		}
	}
	return tx.Commit()
}

// buildSubstringIndexBatch adds one batch of messages to an index under
// temporary names, and gives it its real name once no message is left. Each
// batch is one short transaction, so other writes wait for a batch and not for
// the whole build. A stopped build continues after the last batch.
func buildSubstringIndexBatch(ctx context.Context, w *WriteHandle) (done bool, err error) {
	if missing, err := ensureSubstringIndex(ctx, w, nil, true); err != nil || !missing {
		return err == nil, err
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if cleaned, err := deleteRetiredFTSBatchTx(ctx, tx, substringTables...); err != nil {
		return false, err
	} else if cleaned {
		return false, tx.Commit()
	}
	var legacy bool
	if err := tx.QueryRowContext(ctx, "SELECT "+legacySubstringViewSQL).Scan(&legacy); err != nil {
		return false, err
	}
	if legacy {
		for _, table := range substringTables {
			if err := detachFTSData(ctx, tx, table, table); err != nil {
				return false, err
			}
		}
		for _, stmt := range dropLiveSubstringIndexSQL {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return false, fmt.Errorf("retiring raw message trigram index: %w", err)
			}
		}
		return false, tx.Commit()
	}
	started, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO stats(key, value) VALUES(?, 0)", substringBuildCursorKey)
	if err != nil {
		return false, err
	}
	if n, err := started.RowsAffected(); err != nil {
		return false, err
	} else if n > 0 {
		log.Print("building SQLite substring search index in the background; scanning all messages")
		if _, err := tx.ExecContext(ctx, substringBuildSchema); err != nil {
			return false, fmt.Errorf("creating substring index: %w", err)
		}
	}
	var after int64
	if err := tx.QueryRowContext(ctx, "SELECT value FROM stats WHERE key=?", substringBuildCursorKey).Scan(&after); err != nil {
		return false, err
	}
	last, err := substringBatchEndTx(ctx, tx, after, `SELECT id, octet_length(COALESCE(dialogue_text, content)) + octet_length(thinking_text)
		FROM messages WHERE id > ? ORDER BY id LIMIT ?`)
	if err != nil {
		return false, err
	}
	// Rows without thinking text count too: FTS5 reports corruption once more
	// rows are deleted than were added.
	stmts := []string{
		fmt.Sprintf("INSERT INTO message_trigram_build(rowid, content) SELECT id, content FROM message_trigram_source WHERE id > %d AND id <= %d", after, last),
		fmt.Sprintf("INSERT INTO thinking_trigram_build(rowid, thinking) SELECT id, thinking FROM message_trigram_source WHERE id > %d AND id <= %d", after, last),
		fmt.Sprintf("UPDATE stats SET value=%d WHERE key='%s'", last, substringBuildCursorKey),
	}
	if last == after {
		done = true
		stmts = slices.Concat(
			dropSubstringBuildTriggersSQL,
			[]string{
				"ALTER TABLE message_trigram_build RENAME TO message_trigram_fts",
				"ALTER TABLE thinking_trigram_build RENAME TO thinking_trigram_fts",
				schemaSubstringIndex,
				"DELETE FROM stats WHERE key='" + substringBuildCursorKey + "'",
			},
		)
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return false, fmt.Errorf("building substring index: %w", err)
		}
	}
	return done, tx.Commit()
}

// substringBatchEndTx returns the last message ID of the batch after the given
// ID, or that ID when no message is left. The limits match the tool index, and
// a larger message gets a batch of its own.
func substringBatchEndTx(ctx context.Context, tx *sql.Tx, after int64, query string) (int64, error) {
	rows, err := tx.QueryContext(ctx, query, after, ToolSubstringBatchRows)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	last := after
	var total int64
	for rows.Next() {
		var id, size int64
		if err := rows.Scan(&id, &size); err != nil {
			return 0, err
		}
		if total += size; last != after && total > defaultSubstringBatchBytes {
			break
		}
		last = id
	}
	return last, rows.Err()
}

// HasSubstringIndex reports whether both index tables exist and load on this
// connection. Archives that a writable open has not upgraded yet, and bulk
// imports that dropped the index, fall back to scanning bodies.
func (db *DB) HasSubstringIndex(ctx context.Context, q RecallQueryRower) bool {
	var message, thinking sql.NullInt64
	var legacy bool
	err := q.QueryRowContext(ctx,
		"SELECT (SELECT 1 FROM message_trigram_fts LIMIT 1), (SELECT 1 FROM thinking_trigram_fts LIMIT 1), "+legacySubstringViewSQL).Scan(&message, &thinking, &legacy)
	return err == nil && !legacy
}

// substringIndexDropped reports whether err came from a query that named a
// substring index table after DropFTS removed it.
func substringIndexDropped(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no such table: message_trigram_fts") ||
		strings.Contains(msg, "no such table: thinking_trigram_fts") ||
		strings.Contains(msg, "no such table: tool_input_trigram_fts") ||
		strings.Contains(msg, "no such table: tool_result_trigram_fts") ||
		strings.Contains(msg, "no such table: tool_event_trigram_fts")
}

// SearchWithSubstringCandidates chooses index filters for literals and runs
// search with them in the same snapshot. A missing index is retried as a scan.
func SearchWithSubstringCandidates[T any](
	ctx context.Context, db *DB, f ContentSearchFilter, groups [][]string,
	search func(*sql.Tx, SubstringCandidateFilters) (T, error),
) (T, error) {
	return SearchWithSubstringProbe(ctx, db, f, groups, nil, search)
}

func SearchWithSubstringProbe[T any](
	ctx context.Context, db *DB, f ContentSearchFilter, groups [][]string,
	probe func(*sql.Tx) (T, bool, error),
	search func(*sql.Tx, SubstringCandidateFilters) (T, error),
) (T, error) {
	attempt := func() (T, error) {
		snapshot, err := db.BeginMessageSnapshot(ctx)
		if err != nil {
			var zero T
			return zero, err
		}
		defer func() { _ = snapshot.Close() }()
		if probe != nil {
			out, done, err := probe(snapshot.Tx)
			if err != nil || done {
				return out, err
			}
		}
		candidates, err := db.SubstringCandidates(ctx, snapshot.Tx, f, groups, SubstringMaterializeLimit, ToolSubstringCandidateLimit, ToolSubstringInitialLimit)
		if err != nil {
			var zero T
			return zero, err
		}
		return search(snapshot.Tx, candidates)
	}
	return RetryWhenSubstringIndexDropped(attempt)
}

// RetryWhenSubstringIndexDropped runs attempt, and runs it once more when it
// named a substring index table an archive import dropped after the attempt
// chose to use the index. The second attempt finds no index and scans.
func RetryWhenSubstringIndexDropped[T any](attempt func() (T, error)) (T, error) {
	out, err := attempt()
	if substringIndexDropped(err) {
		return attempt()
	}
	return out, err
}

// MaxSubstringIndexTrigrams bounds the lists one lookup intersects. Fewer
// sequences only widen the candidate set, which the LIKE check then narrows.
const MaxSubstringIndexTrigrams = 32

// SubstringIndexQuery returns a case-insensitive FTS5 query for the literals.
// It reports false when none has a trigram the index can look up.
func SubstringIndexQuery(literals ...string) (string, bool) {
	seen := make(map[string]struct{})
	var terms []string
	var runs [][]rune
	for _, literal := range literals {
		runes := []rune(literal)
		if len(runes) >= 3 && !strings.ContainsRune(literal, 0) {
			runs = append(runs, runes)
		}
	}
	for offset := 0; len(runs) > 0 && len(terms) < MaxSubstringIndexTrigrams; offset++ {
		remaining := runs[:0]
		for _, run := range runs {
			if offset+3 > len(run) {
				continue
			}
			remaining = append(remaining, run)
			trigram := string(run[offset : offset+3])
			if _, ok := seen[trigram]; ok {
				continue
			}
			seen[trigram] = struct{}{}
			terms = append(terms, `"`+strings.ReplaceAll(trigram, `"`, `""`)+`"`)
			if len(terms) == MaxSubstringIndexTrigrams {
				break
			}
		}
		runs = remaining
	}
	return strings.Join(terms, " AND "), len(terms) > 0
}

// literalEscapedQuery widens query to rows holding LiteralEscapedText.
func literalEscapedQuery(query string) string {
	var b strings.Builder
	b.WriteString("(" + query + ")")
	for _, alt := range LiteralEscapedText {
		alternate, _ := SubstringIndexQuery(alt)
		b.WriteString(" OR (" + alternate + ")")
	}
	return b.String()
}

func SubstringIndexGroupsQuery(groups [][]string) (string, bool) {
	if len(groups) == 1 {
		return SubstringIndexQuery(groups[0]...)
	}
	var parts []string
	for _, group := range groups {
		query, ok := SubstringIndexQuery(group...)
		if !ok {
			return "", false
		}
		parts = append(parts, "("+query+")")
	}
	return strings.Join(parts, " OR "), true
}

// SubstringFilter is an optional SQL condition and its arguments.
type SubstringFilter struct {
	SQL      string
	Args     []any
	sessions string
	ids      string
	rows     int64
	Empty    bool
}

type scopeCount struct {
	rows     int64
	complete bool
}

type scopedToolRetry struct {
	index              int
	temp, alias, query string
	limit, toolLimit   int64
}

// SubstringCandidateFilters limit content search branches to indexed candidates.
type SubstringCandidateFilters struct {
	retries                                             []scopedToolRetry
	counts                                              map[string]scopeCount
	Message, Thinking, ToolInput, ToolResult, ToolEvent SubstringFilter
	Sessions                                            *ContentSessions
	Narrow                                              func(context.Context, *sql.Tx, []string) ([]ContentSession, bool, error)
}

// substringIndexMaxShare is the largest fraction, as 1/n, of source rows in
// a search's scope that the index may list before the branch scans instead.
const substringIndexMaxShare = 4

// Above this list size, reading a session batch costs less than probing the list.
var SubstringCandidateBatchThreshold int64 = 1024

// ToolSubstringCandidateLimit bounds cached tool IDs independently of archive
// size, with one extra ID to detect overflow.
const ToolSubstringCandidateLimit = 4_000_000

const ToolSubstringInitialLimit = 1024

const toolSubstringGrowthFactor = 16

// SubstringCandidates returns conditions for rows that may contain the
// literals, ignoring case. A branch scans when its index is unavailable, the
// literal is too short, candidates exceed a quarter of its scoped rows, or a
// tool candidate list exceeds toolLimit (4 million in production).
// Message candidates above limit are walked unfiltered even if they are under
// a quarter of the scope, avoiding a count of the whole scope.
// Count candidates across the archive first. If that rules out a tool
// index, a project or date search can retry inside its session scope.
// The limits are parameters so tests can exercise sizing with small fixtures.
func (db *DB) SubstringCandidates(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, groups [][]string, limit, toolLimit, initialToolLimit int64,
) (SubstringCandidateFilters, error) {
	var out SubstringCandidateFilters
	sessions, err := NewContentSessions(ctx, tx, f)
	if err != nil {
		return out, err
	}
	out.Sessions = sessions
	if f.SessionID != "" {
		return out, nil
	}
	var query string
	var ok bool
	if (f.Mode == "" || f.Mode == "substring") && len(groups) == 1 && len(groups[0]) == 1 {
		query, ok = TermsIndexQuery(groups[0][0])
	} else {
		query, ok = SubstringIndexGroupsQuery(groups)
	}
	if !ok {
		return out, nil
	}
	messageIndex := (f.MessageRowPredicate() != "" || HasSource(f, "thinking")) && db.HasSubstringIndex(ctx, tx)
	branchLimit := limit
	if messageIndex {
		scopeMessages, exact, err := sessions.MessagesAtLeast(ctx, limit*substringIndexMaxShare)
		if err != nil {
			return out, err
		}
		if exact {
			branchLimit = min(limit, scopeMessages/substringIndexMaxShare)
		}
	}
	for _, branch := range []struct {
		table   string
		temp    string
		enabled bool
		filter  *SubstringFilter
	}{
		{"message_trigram_fts", "content_sub_cands_msg", f.MessageRowPredicate() != "", &out.Message},
		{"thinking_trigram_fts", "content_sub_cands_think", HasSource(f, "thinking"), &out.Thinking},
	} {
		if !messageIndex || !branch.enabled {
			continue
		}
		n, err := materializeSubstringCandidates(ctx, tx, branch.table, branch.temp, query, branchLimit, "", nil)
		if err != nil {
			return out, err
		}
		if n == 0 {
			branch.filter.Empty = true
			continue
		}
		if n <= branchLimit {
			*branch.filter = candidateFilter(branch.temp, "m", "messages", n, SubstringCandidateBatchThreshold)
		}
	}
	if HasToolSubstringIndex(ctx, tx) {
		if f.Mode == "literal" || f.Operation != "" {
			query = literalEscapedQuery(query)
		}
		initialLimit := min(initialToolLimit, toolLimit)
		branches := []struct {
			field               toolSubstringField
			source, alias, temp string
			filter              *SubstringFilter
		}{
			{ToolSubstringFields[0], "tool_input", "tc", "content_sub_cands_ti", &out.ToolInput},
			{ToolSubstringFields[1], "tool_result", "tc", "content_sub_cands_tr", &out.ToolResult},
			{ToolSubstringFields[2], "tool_result", "tre", "content_sub_cands_te", &out.ToolEvent},
		}
		// Reuse either an exact count or a known lower bound across fields.
		out.counts = make(map[string]scopeCount)
		for i, branch := range branches {
			if !HasSource(f, branch.source) || branch.filter == &out.ToolResult && !f.ToolResultLegacyBranches() {
				continue
			}
			n, err := materializeSubstringCandidates(ctx, tx, branch.field.Index, branch.temp, query, initialLimit, "", nil)
			if err != nil {
				return out, err
			}
			if n == 0 {
				branch.filter.Empty = true
				continue
			}
			// Common operation matches fill a page faster by scanning than by growing the candidate list.
			if f.Operation != "" && n > initialLimit {
				continue
			}
			candidateLimit := initialLimit
			// Each fill returns at most candidateLimit+1 IDs; the extra ID signals overflow.
			// count.rows is exact when complete and a lower bound otherwise.
			// Larger fills share the snapshot and cannot lose the first candidate.
			for n <= toolLimit {
				required := n * substringIndexMaxShare
				count := out.counts[branch.field.source]
				if count.complete && count.rows < required {
					break
				}
				growing := n > candidateLimit
				if growing {
					candidateLimit = min(candidateLimit*toolSubstringGrowthFactor, toolLimit)
					if !count.complete && count.rows < (candidateLimit+1)*substringIndexMaxShare {
						var listed int64
						err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+branch.field.Index+` WHERE `+branch.field.Index+` MATCH ? LIMIT ?)`, query, candidateLimit+1).Scan(&listed)
						if err != nil {
							return out, fmt.Errorf("counting substring candidates: %w", err)
						}
						required = listed * substringIndexMaxShare
					}
				}
				if count.rows < required && !count.complete {
					count.rows, count.complete, err = sessions.rowsAtLeast(ctx, branch.field.source, required)
					if err != nil {
						return out, err
					}
					out.counts[branch.field.source] = count
				}
				if count.rows < n*substringIndexMaxShare {
					break
				}
				if !growing {
					*branch.filter = candidateFilter(branch.temp, branch.alias, branch.field.source, n, limit)
					break
				}
				if count.complete {
					candidateLimit = min(candidateLimit, count.rows/substringIndexMaxShare)
				}
				n, err = materializeSubstringCandidates(ctx, tx, branch.field.Index, branch.temp, query, candidateLimit, "", nil)
				if err != nil {
					return out, err
				}
			}
			if branch.filter.SQL == "" && (f.Project != "" || f.Date != "" || f.DateFrom != "" || f.DateTo != "") {
				out.retries = append(out.retries, scopedToolRetry{i, branch.temp, branch.alias, query, limit, toolLimit})
			}
		}
	}
	if f.Mode != "literal" {
		out.Narrow = out.SessionNarrower(f, groups, db.ReadAhead)
	}
	return out, nil
}

// RetryInScope restricts common tool matches to the selected sessions
// when the first batch didn't fill the page.
func (c *SubstringCandidateFilters) RetryInScope(ctx context.Context, tx *sql.Tx) error {
	filters := [...]*SubstringFilter{&c.ToolInput, &c.ToolResult, &c.ToolEvent}
	for _, retry := range c.retries {
		field := ToolSubstringFields[retry.index]
		filter := filters[retry.index]
		// max(id) cheaply estimates archive size. Gaps can let a larger
		// scope through, but the fill still stops at its own row limit.
		var last int64
		if err := tx.QueryRowContext(ctx, "SELECT max(id) FROM "+field.source).Scan(&last); err != nil {
			return err
		}
		cutoff := (last-1)/substringIndexMaxShare + 1
		count := c.counts[field.source]
		if !count.complete && count.rows < cutoff {
			var err error
			count.rows, count.complete, err = c.Sessions.rowsAtLeast(ctx, field.source, cutoff)
			if err != nil {
				return err
			}
			c.counts[field.source] = count
		}
		if count.rows == 0 || count.rows >= cutoff {
			continue
		}
		limit := min(count.rows/substringIndexMaxShare, retry.toolLimit)
		ids := "SELECT id FROM " + field.source + " INDEXED BY idx_" + field.source + "_session WHERE session_id IN (SELECT id FROM sessions WHERE " + c.Sessions.where + ")"
		n, err := materializeSubstringCandidates(ctx, tx, field.Index, retry.temp, retry.query, limit, ids, c.Sessions.args)
		if err != nil {
			return err
		}
		if n == 0 {
			filter.Empty = true
		} else if n <= limit {
			*filter = candidateFilter(retry.temp, retry.alias, field.source, n, retry.limit)
		}
	}
	return nil
}

// materializeSubstringCandidates writes a bounded candidate set into the search snapshot.
func materializeSubstringCandidates(ctx context.Context, tx *sql.Tx, table, temp, query string, limit int64, ids string, args []any) (int64, error) {
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS `+temp+` (id INTEGER PRIMARY KEY)`); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+temp); err != nil {
		return 0, err
	}
	var prefix, where string
	if ids != "" {
		// Bound the FTS scan by the scope's ID range. Unary + keeps FTS
		// driving the query instead of probing it once per scoped ID.
		prefix = "WITH scoped AS MATERIALIZED (" + ids + ") "
		where = " AND rowid BETWEEN (SELECT min(id) FROM scoped) AND (SELECT max(id) FROM scoped) AND +rowid IN (SELECT id FROM scoped)"
	}
	res, err := tx.ExecContext(ctx, prefix+`INSERT INTO `+temp+`(id) SELECT rowid FROM `+table+` WHERE `+table+` MATCH ?`+where+` LIMIT ?`, append(slices.Clip(args), query, limit+1)...)
	if err != nil {
		return 0, fmt.Errorf("content search: %w", err)
	}
	return res.RowsAffected()
}

func candidateFilter(temp, alias, table string, n, threshold int64) SubstringFilter {
	prefix := ""
	if n > threshold {
		prefix = "+"
	}
	filter := SubstringFilter{SQL: " AND " + prefix + alias + ".id IN (SELECT id FROM " + temp + ")", sessions: "SELECT session_id FROM " + table + " WHERE id IN (SELECT id FROM " + temp + ")", rows: n}
	if table == "messages" {
		filter.ids = "SELECT id FROM " + temp
	}
	return filter
}

// SessionNarrower returns nil unless every searched branch has a
// bounded candidate set.
func (c *SubstringCandidateFilters) SessionNarrower(f ContentSearchFilter, groups [][]string, readAhead func(context.Context, MessageRowsQuerier, string, ...any)) func(context.Context, *sql.Tx, []string) ([]ContentSession, bool, error) {
	var queries, idQueries []string
	var count int64
	branches := []struct {
		read   bool
		filter SubstringFilter
	}{
		{f.MessageRowPredicate() != "", c.Message},
		{HasSource(f, "thinking"), c.Thinking},
		{HasSource(f, "tool_input"), c.ToolInput},
		{HasSource(f, "tool_result") && f.ToolResultLegacyBranches(), c.ToolResult},
		{HasSource(f, "tool_result"), c.ToolEvent},
	}
	for _, branch := range branches {
		if !branch.read || branch.filter.Empty {
			continue
		}
		if branch.filter.sessions == "" {
			return nil
		}
		count += branch.filter.rows
		if count > SubstringMaterializeLimit {
			return nil
		}
		queries = append(queries, branch.filter.sessions)
		if branch.filter.ids != "" {
			idQueries = append(idQueries, branch.filter.ids)
		}
	}
	images := (HasSource(f, "tool_result") && f.ImageTextBranches()) || HasSource(f, "messages")
	sessions := c.Sessions
	return func(ctx context.Context, tx *sql.Tx, visited []string) ([]ContentSession, bool, error) {
		for _, query := range idQueries {
			readAhead(ctx, tx, query)
		}
		parts := append([]string(nil), queries...)
		var args []any
		if images {
			conditions := []string{"c.succeeded = 1"}
			var alternatives []string
			var literalArgs []any
			for _, group := range groups {
				var terms []string
				for _, literal := range CapRegexLiterals(group) {
					if IsASCIITerm(literal) {
						terms = append(terms, "instr(lower(c.text), lower(?)) > 0")
					} else {
						terms = append(terms, "agentsview_terms_contains(c.text, ?)")
					}
					literalArgs = append(literalArgs, literal)
				}
				if len(terms) == 0 {
					alternatives = nil
					break
				}
				alternatives = append(alternatives, "("+strings.Join(terms, " AND ")+")")
			}
			if len(alternatives) > 0 {
				conditions = append(conditions, "("+strings.Join(alternatives, " OR ")+")")
				args = append(args, literalArgs...)
			}
			conditions = append(conditions, "EXISTS (SELECT 1 FROM sessions WHERE id = o.session_id AND ("+sessions.where+"))")
			args = append(args, sessions.args...)
			parts = append(parts, "SELECT o.session_id FROM image_text_cache c JOIN image_text_occurrences o ON o.image_hash = c.image_hash WHERE "+strings.Join(conditions, " AND "))
		}
		if len(parts) == 0 {
			return nil, true, nil
		}
		rows, err := tx.QueryContext(ctx, strings.Join(parts, " UNION ALL "), args...)
		if err != nil {
			return nil, false, fmt.Errorf("listing candidate sessions: %w", err)
		}
		defer rows.Close()
		ids := make(map[string]struct{})
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, false, fmt.Errorf("scanning candidate session: %w", err)
			}
			ids[id] = struct{}{}
			if int64(len(ids)) > SubstringMaterializeLimit {
				return nil, false, nil
			}
		}
		if err := rows.Err(); err != nil {
			return nil, false, fmt.Errorf("listing candidate sessions: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, false, err
		}
		for _, id := range visited {
			delete(ids, id)
		}
		if len(ids) == 0 {
			return nil, true, nil
		}
		candidateIDs := make([]string, 0, len(ids))
		for id := range ids {
			candidateIDs = append(candidateIDs, id)
		}
		list, err := json.Marshal(candidateIDs)
		if err != nil {
			return nil, false, err
		}
		args = append([]any{string(list)}, sessions.args...)
		query := "SELECT id, message_count FROM sessions WHERE id IN (SELECT value FROM json_each(?)) AND (" + sessions.where + ") ORDER BY " + contentSessionRecencyOrder
		matched, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, false, fmt.Errorf("listing narrowed sessions: %w", err)
		}
		defer matched.Close()
		var kept []ContentSession
		for matched.Next() {
			var session ContentSession
			if err := matched.Scan(&session.ID, &session.Messages); err != nil {
				return nil, false, fmt.Errorf("scanning narrowed session: %w", err)
			}
			kept = append(kept, session)
		}
		return kept, true, matched.Err()
	}
}

// SubstringIndexSelective reports whether table lists at most a
// substringIndexMaxShare share of scopeRows for query. The capped count stops
// as soon as it passes that share.
func (db *DB) SubstringIndexSelective(
	ctx context.Context, q RecallQueryRower, table, query string, scopeRows int64,
) (bool, error) {
	limit := scopeRows / substringIndexMaxShare
	listed, err := SubstringIndexHits(ctx, q, table, query, int(limit)+1)
	if err != nil {
		return false, err
	}
	return int64(listed) <= limit, nil
}

// TermsRareHits bounds the index count used to select the search path.
var TermsRareHits = 2048

type TermsIndexEntry struct {
	Query string
	Hits  int
}

// SubstringIndexHits counts index entries up to cap.
func SubstringIndexHits(ctx context.Context, q RecallQueryRower, table, query string, limit int) (int, error) {
	var hits int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+table+` WHERE `+table+` MATCH ? LIMIT ?)`, query, limit).Scan(&hits)
	if err != nil {
		return 0, fmt.Errorf("counting substring candidates: %w", err)
	}
	return hits, nil
}

// TermsIndexQueries counts each indexable term within a capped index probe.
func (db *DB) TermsIndexQueries(ctx context.Context, q RecallQueryRower, f ContentSearchFilter, terms []string) (map[string]TermsIndexEntry, error) {
	if f.SessionID != "" || !db.HasSubstringIndex(ctx, q) {
		return nil, nil
	}
	indexed := make(map[string]TermsIndexEntry, len(terms))
	for _, term := range terms {
		query, ok := TermsIndexQuery(term)
		if !ok {
			continue
		}
		hits, err := SubstringIndexHits(ctx, q, "message_trigram_fts", query, TermsRareHits+1)
		if err != nil {
			return nil, err
		}
		indexed[term] = TermsIndexEntry{Query: query, Hits: hits}
	}
	return indexed, nil
}

// ToolIndexReady reports whether the tool text index is built and readable.
func (db *DB) ToolIndexReady(ctx context.Context) bool {
	return HasToolSubstringIndex(ctx, db.Reader())
}

// importWriterCacheKiB and importWALAutocheckpointPages apply to the writer
// connection while a first import loads the archive. Rows of one session land
// on random pages of more than thirty indexes, so the usual 8 MiB cache writes
// the same page to the WAL several times in one transaction, and a checkpoint
// every 1,000 pages copies it into the archive again after each batch.
const (
	importWriterCacheKiB         = 64 * 1024
	importWALAutocheckpointPages = 32 * 1024
	DefaultWALAutocheckpoint     = 1000
)

// SuspendImportIndexes prepares an archive for its first import. It drops the
// tool text index and, while the archive has no sessions, the message index,
// because building them at the end costs less than updating them for each row.
// It also lets the writer connection use more memory and WAL. Searches scan the
// text meanwhile. Call ResumeImportIndexes after the import. A killed import
// needs no cleanup: the next daemon start finds the indexes missing.
func (db *DB) SuspendImportIndexes(ctx context.Context) error {
	db.Mu.Lock()
	defer db.Mu.Unlock()
	w := db.Writer()
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=value WHERE key=?", ToolSubstringStateKey); err != nil {
		return err
	}
	_, state, err := toolIndexState(ctx, tx)
	if err != nil || newerToolIndex(state) {
		return err
	}
	if err := dropToolIndexTx(ctx, tx); err != nil {
		return err
	}
	var hasSessions bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions)").Scan(&hasSessions); err != nil {
		return err
	}
	if !hasSessions {
		for _, stmt := range DropSubstringIndexSQL {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.SearchIndexRepairPending.Store(false)
	db.toolSubstringRepairPending.Store(false)
	return setImportWriterLimits(ctx, w, importWriterCacheKiB, importWALAutocheckpointPages)
}

// ResumeImportIndexes ends SuspendImportIndexes. The repair loop builds the
// missing indexes and tries again when that fails.
func (db *DB) ResumeImportIndexes(ctx context.Context) error {
	db.SearchIndexRepairPending.Store(true)
	db.signalSearchRepair()
	err := func() error {
		db.Mu.Lock()
		defer db.Mu.Unlock()
		return setImportWriterLimits(ctx, db.Writer(), -SQLiteCacheSizeKiB, DefaultWALAutocheckpoint)
	}()
	if errors.Is(err, ErrWriterClosed) {
		err = nil // A reopened writer has the usual limits.
	}
	return errors.Join(err, db.QueueToolIndexRepair(ctx))
}

func setImportWriterLimits(ctx context.Context, w *WriteHandle, cacheKiB, checkpointPages int) error {
	for _, pragma := range []string{
		fmt.Sprintf("PRAGMA cache_size = %d", -cacheKiB),
		fmt.Sprintf("PRAGMA wal_autocheckpoint = %d", checkpointPages),
	} {
		if _, err := w.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("%s: %w", pragma, err)
		}
	}
	return nil
}
